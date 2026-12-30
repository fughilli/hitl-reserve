// Package engine implements the reservation state machine for one host: a FIFO
// admission queue over one or more reservable units, each with a single active
// slot, heartbeat leases, capability/type best-fit placement, and lifecycle
// callbacks into a runner.Runner to bring each unit's environment up/down. With a
// single unit it degenerates to a plain single-slot FIFO.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/topology"
)

// maintenanceMarker is the file, under the manager's state dir, whose presence
// cordons the host. It persists cordoned state across a daemon restart: on New the
// manager reads it and comes up cordoned, so a maintenance window survives the
// restart it exists to cover, until explicitly released.
const maintenanceMarker = "maintenance"

// reasonLeaseExpired is the release reason the reaper uses; such a hold's length
// is the lease, not real work, so it is kept out of the hold-time estimate.
const reasonLeaseExpired = "lease expired (no heartbeat)"

// ErrNotFound is returned for an unknown reservation id.
var ErrNotFound = errors.New("reservation not found")

// Hook receives host-level lifecycle callbacks: OnFirstActive fires when the host
// transitions from fully idle to having any active reservation; OnAllIdle fires
// when the last active reservation ends. Both must be idempotent and best-effort
// (an error is logged, never fails a reservation). Use it to toggle a shared
// facility around activity — e.g. bring a provisioning access point up while the
// host is in use and down when it goes idle. Nil disables it.
type Hook interface {
	OnFirstActive(context.Context) error
	OnAllIdle(context.Context) error
}

// Manager owns all reservation state. Methods are safe for concurrent use.
//
// The mutex is held across runner Start/Stop (a few seconds of container
// lifecycle). Reservations are infrequent, so this serialization is fine.
type Manager struct {
	host      string
	workspace string
	lease     time.Duration
	run       runner.Runner
	units     []runner.Unit
	shared    []api.SharedResourceInfo // advertised in Status (refreshable)
	provision *api.ProvisioningNetwork // advertised in Status (or nil)
	hook      Hook

	// maxConcurrent caps how many reservations may be Active at once on this host,
	// even when more units are free. 0 = unlimited (bounded only by unit count).
	maxConcurrent int
	// classCap caps how many reservations may be Active at once per unit CLASS (the
	// unit's Type, e.g. "esp32c6" vs "led-mapper-pi"), layered under maxConcurrent.
	// A class with no entry is bounded only by maxConcurrent and its unit count. This
	// lets a host protect a per-class shared resource (the USB bus the USB boards
	// share) without one class's work idling another class's free units.
	classCap map[string]int
	// The flag values maxConcurrent/classCap started from, and where the live ones
	// came from (see limits.go).
	defaultMax      int
	defaultClassCap map[string]int
	limitsSource    string
	limitsSetAt     *time.Time
	limitsSetBy     string
	limitsReason    string
	// adopting holds active reservations restored from queue.json whose
	// environments Recover has not yet checked (see persist.go).
	adopting map[string][]runner.Unit
	// partialSpec: env id -> unit name of environments adopted without a full unit
	// spec (persisted by an older daemon); completed in SyncUnits.
	partialSpec map[string]string
	// lastAdopted / lastDropped are what the last Recover re-adopted or dropped.
	cAdopted, cAdoptDropped uint64

	// stateDir is where the maintenance marker persists (empty = no persistence, the
	// marker is kept in memory only — used by tests and marker-less deployments).
	stateDir string
	// crashBootIDPath, when set, enables the unclean-boot cordon (WithCrashCordon).
	crashBootIDPath string
	uptimePath      string          // "" = DefaultUptimePath
	hostClock       *hostClock      // running time, nil without the crash cordon
	probedNow       map[string]bool // components this process has probed
	crash           *crashState     // a maintenance window opened after the host went down

	// slow is the status from just before a runner Start/Stop that is running now (they
	// take seconds, under mu); nil otherwise. See Status.
	slow atomic.Pointer[api.Status]

	mu    sync.Mutex
	items []*api.Reservation  // admission order; several may be Active (one per unit)
	keys  map[string]string   // id -> SSH pubkey (not serialized out)
	want  map[string]string   // id -> pinned unit name ("" = any)
	typ   map[string]string   // id -> pinned unit type ("" = any)
	caps  map[string][]string // id -> required capabilities (nil = none)
	// members are every reservation's unit slots (see shape.go): one for a plain
	// request (mirroring want/typ/caps, which hold member 0), several for a shaped
	// one. within is the shape's colocation constraint ("" = none).
	members map[string][]member
	within  map[string]string

	// cordoned, when set, stops the admission path from activating any queued
	// reservation: new reserves still queue and hold a position, active reservations
	// keep running and drain naturally, but nothing new promotes to active until the
	// host is uncordoned. It is the "maintenance mode" flag. Guarded by mu.
	cordoned bool
	// drained is closed (and re-made on the next cordon) whenever the active count
	// reaches zero while cordoned, so a waiter blocking on full drain wakes.
	drained chan struct{}

	// Priority scheduling (see priority.go). aging is each class's virtual-arrival
	// offset; holdEst the per-unit-type mean hold (ETA input); progress/lastPos the
	// per-waiter progress clock and last computed Position.
	now         func() time.Time
	aging       map[string]time.Duration
	defaultHold time.Duration
	holdEst     map[string]time.Duration
	progress    map[string]time.Time
	lastPos     map[string]int

	// Colocation domains (see domains.go): the expanded registry, the defaults for
	// units declaring none, and the scarcity rule.
	domains         topology.Tree
	defaultDomains  []string
	scarceOverrides map[string]bool
	scarceMax       int

	// lastPersisted is the last queue body written (see persist.go).
	lastPersisted []byte

	// Planner (see plan.go): mode/tuning, per-key hold history, and each
	// reservation's estimate_key / expected_seconds.
	planCfg  PlannerConfig
	est      estimator
	estKey   map[string]string
	expected map[string]int
	// firstPlanned: each queued reservation's first planned start; slip: how far
	// grants land from it (plan_export.go).
	firstPlanned map[string]time.Time
	slip         SlipStats

	// Capacity accounting (see capacity.go).
	capsAlias map[string]string
	capa      capacity

	// Monotonic lifecycle counters, exported via Metrics().
	cReservations  uint64
	cActivations   uint64
	cReleases      uint64
	cLeaseExpiries uint64
	cStartFailures uint64
	// Health counters for the concurrency advisor (package autocap): active holds
	// that ended, those that ended by lease expiry, and held units that went
	// missing from a discovery scan (counted once per disappearance).
	cHoldEnds     uint64
	cHoldsLost    uint64
	cBusyDropouts uint64
	missingBusy   map[string]bool
	// suggested is the advisor's latest output, shown in Limits (never applied).
	suggested *api.SuggestedLimits

	// Unit health (health.go): per-component records, components under a probe or
	// awaiting their post-release check, the recent state changes, and snapshots of
	// reservations failed as rig-down (so GET still explains them).
	healthOn     bool
	healthTh     health.Thresholds
	healthRecs   map[string]health.Record
	probing      map[string]bool
	gate         map[string]bool
	healthKick   chan struct{}
	healthEvents []api.HealthEvent
	ended        map[string]*api.Reservation
	endedOrder   []string
	cProbes      uint64
	cProbeFails  uint64
	cSuspensions uint64
	cResumes     uint64
	cRigDown     uint64
	// cBoardMismatch counts reservations failed because a granted board's tty
	// belonged to another board (boardbind.go).
	cBoardMismatch uint64

	// The provisioning AP's health (aphealth.go): nil when the check is off.
	ap         *health.APWatch
	thermal    *thermalGuard // host temperature guard (thermal.go); nil = off
	apCap      string
	cAPSamples uint64
	cAPFails   uint64
	cAPDowns   uint64
	// apNoToolWarned: the AP could not be read for a missing tool (logged once).
	apNoToolWarned bool

	// Dev yields to CI (devyield.go): the classes that may not backfill past a
	// higher-class waiter, the dev hold limit while CI waits (0 = none), and how
	// many dev holds that limit has released.
	backfillGuard map[string]bool
	devHoldLimit  time.Duration
	cDevYields    uint64
}

// Option configures a Manager.
type Option func(*Manager)

// WithUnits sets the units this host hands out. Order is the tie-break when
// several are free. A host may legitimately start with zero units and gain them
// at runtime (via discovery / seeding through SyncUnits).
func WithUnits(units []runner.Unit) Option {
	return func(m *Manager) { m.units = append([]runner.Unit(nil), units...) }
}

// WithProvisioningNetwork advertises an onboarding network in Status (see
// api.ProvisioningNetwork), so a holder can provision a DUT onto it with no
// out-of-band credentials.
func WithProvisioningNetwork(p *api.ProvisioningNetwork) Option {
	return func(m *Manager) { m.provision = p }
}

// WithWorkspace tags the host with a logical grouping (repo/fleet name), surfaced
// in Status and metrics so several projects' hosts can share one dashboard.
func WithWorkspace(ws string) Option { return func(m *Manager) { m.workspace = ws } }

// WithSharedResources advertises the host's shared resources in Status.
func WithSharedResources(s []api.SharedResourceInfo) Option {
	return func(m *Manager) { m.shared = append([]api.SharedResourceInfo(nil), s...) }
}

// WithHook wires host-level activation callbacks (see Hook).
func WithHook(h Hook) Option { return func(m *Manager) { m.hook = h } }

// WithMaxConcurrent caps how many reservations may be Active at once on this host,
// even when more units are free — protecting a weak host or a shared resource (USB
// bus, radio, CPU) from N-wide load. 0 (default) means unlimited, bounded only by
// unit count. Surplus reservations wait in the admission queue and activate as
// active ones release, so throughput is preserved; only peak concurrency is bounded.
func WithMaxConcurrent(n int) Option {
	return func(m *Manager) { m.maxConcurrent = n }
}

// WithMaxConcurrentPerClass caps concurrently-Active reservations per unit class
// (keyed by runner.Unit.Type), under the host-wide WithMaxConcurrent cap. A class
// absent from caps (or mapped to <= 0) is uncapped at the class level. Admission
// stays FIFO: a queued reservation whose candidate units are all in a capped-out
// class is skipped (it keeps its position) and the earliest waiter that CAN run
// takes the slot, so a class at its cap never head-of-line-blocks another class's
// free units. Within a class, waiters activate strictly in admission order.
func WithMaxConcurrentPerClass(caps map[string]int) Option {
	return func(m *Manager) {
		m.classCap = map[string]int{}
		for k, v := range caps {
			if v > 0 {
				m.classCap[k] = v
			}
		}
	}
}

// WithStateDir sets the directory the maintenance marker persists under (see
// Cordon). When set, New reads the marker on startup so the host comes back
// cordoned across a daemon restart. Empty (the default) keeps cordoned state in
// memory only — it does not survive a restart.
func WithStateDir(dir string) Option {
	return func(m *Manager) { m.stateDir = dir }
}

// New creates a Manager. lease is the heartbeat window: a reservation whose holder
// stops heartbeating for longer than lease is reaped (active holders and queued
// waiters alike).
func New(host string, lease time.Duration, run runner.Runner, opts ...Option) *Manager {
	m := &Manager{
		host: host, lease: lease, run: run,
		keys: map[string]string{}, want: map[string]string{},
		typ: map[string]string{}, caps: map[string][]string{},
		members: map[string][]member{}, within: map[string]string{},
		est: newEstimator(), estKey: map[string]string{}, expected: map[string]int{},
		firstPlanned: map[string]time.Time{},
		planCfg:      PlannerConfig{Mode: PlannerOff},
		drained:      make(chan struct{}),
		now:          time.Now, aging: map[string]time.Duration{}, defaultHold: DefaultHold,
		holdEst: map[string]time.Duration{}, progress: map[string]time.Time{},
		lastPos: map[string]int{}, capsAlias: map[string]string{}, capa: newCapacity(),
		adopting: map[string][]runner.Unit{}, partialSpec: map[string]string{},
		missingBusy: map[string]bool{},
		healthRecs:  map[string]health.Record{}, probing: map[string]bool{}, gate: map[string]bool{},
		healthKick: make(chan struct{}, 1), ended: map[string]*api.Reservation{},
	}
	for k, v := range DefaultAging {
		m.aging[k] = v
	}
	WithBackfillGuard(DefaultBackfillGuard)(m)
	for k, v := range DefaultCapsClassAliases {
		m.capsAlias[k] = v
	}
	m.scarceMax = DefaultScarceMaxUnits
	for _, o := range opts {
		o(m)
	}
	if m.uptimePath == "" {
		m.uptimePath = DefaultUptimePath
	}
	m.expandDomains()
	for i := range m.units {
		m.normalizeUnit(&m.units[i])
	}
	m.loadLimits()
	m.loadHealth()
	m.loadQueue()
	// Persisted cordon: if the marker survives from a previous run, start cordoned so
	// a maintenance window holds across the restart it was taken for.
	if m.markerPath() != "" {
		if _, err := os.Stat(m.markerPath()); err == nil {
			m.cordoned = true
			log.Printf("maintenance: found marker %s; starting cordoned", m.markerPath())
		}
	}
	m.syncAvailLocked()
	if m.checkUncleanBoot() {
		m.openCrashCordonLocked() // (before the cordon: a cordon already on means manual only)
		m.Cordon()                // persisted: survives further restarts until released
	} else {
		m.loadCrashLocked()
	}
	return m
}

// markerPath is the maintenance marker's absolute path, or "" when no state dir is
// configured (in-memory cordon only).
func (m *Manager) markerPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, maintenanceMarker)
}

// SetSharedResources refreshes the advertised shared resources (e.g. after a
// runtime channel-map change).
func (m *Manager) SetSharedResources(s []api.SharedResourceInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shared = append([]api.SharedResourceInfo(nil), s...)
}

// Units returns the configured unit names (for request validation / display).
func (m *Manager) Units() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.units))
	for i, u := range m.units {
		out[i] = u.Name
	}
	return out
}

// HasUnit reports whether name is one of the host's units.
func (m *Manager) HasUnit(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.units {
		if u.Name == name {
			return true
		}
	}
	return false
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Recover clears any stale environments from a previous run, then starts whatever
// the restored queue (see persist.go) can run. If ctx ends first, the caller must exit
// without using the Manager: running environments are left for the next daemon.
func (m *Manager) Recover(ctx context.Context) error {
	err := m.adoptOrCleanup(ctx)
	if ctx.Err() != nil {
		return err // stopped meanwhile: start nothing, the next daemon recovers
	}
	m.mu.Lock()
	m.resumePartialLocked(ctx)
	m.reconcileLocked(ctx)
	m.mu.Unlock()
	return err
}

// Reserve enqueues a new reservation and reconciles (may activate it immediately).
func (m *Manager) Reserve(ctx context.Context, req api.ReserveRequest) *api.Reservation {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	exp := now.Add(m.lease)
	class, known := api.NormalizePriority(req.Priority)
	if !known {
		log.Printf("reserve: unknown priority %q from owner %q; using %q", req.Priority, req.Owner, class)
	}
	r := &api.Reservation{
		ID:             newID(),
		Priority:       class,
		Owner:          req.Owner,
		OwnerEmail:     req.OwnerEmail,
		Actor:          req.Actor,
		IdentitySource: req.IdentitySource,
		State:          api.StateQueued,
		CreatedAt:      now,
		ExpiresAt:      &exp, // queued waiters carry a lease too, so a dead client is reaped
	}
	mbs, within, err := membersOf(req)
	if err != nil {
		// The daemon validates shapes (Feasible) before calling Reserve; a library
		// caller gets the error back as a released snapshot.
		return &api.Reservation{ID: r.ID, Owner: r.Owner, State: api.StateReleased, CreatedAt: now,
			Priority: class, Message: err.Error()}
	}
	m.keys[r.ID] = req.SSHPublicKey
	m.members[r.ID] = mbs
	if req.EstimateKey != "" {
		m.estKey[r.ID] = req.EstimateKey
	}
	if req.Shape != nil && req.Shape.ExpectedSeconds > 0 {
		m.expected[r.ID] = req.Shape.ExpectedSeconds
	}
	if within != "" {
		m.within[r.ID] = within
	}
	if len(mbs) > 1 {
		r.Size = len(mbs)
	}
	if mbs[0].want != "" {
		m.want[r.ID] = mbs[0].want
	}
	if mbs[0].typ != "" {
		m.typ[r.ID] = mbs[0].typ
	}
	if len(mbs[0].caps) > 0 {
		m.caps[r.ID] = mbs[0].caps
	}
	m.items = append(m.items, r)
	m.cReservations++
	m.capOnReserveLocked(r)
	m.progress[r.ID] = now
	if req.Shape != nil {
		log.Printf("reserve: id=%s owner=%q class=%s shape=%s queued", r.ID, r.Owner, class, describeShape(mbs, within))
	} else {
		log.Printf("reserve: id=%s owner=%q class=%s unit=%q type=%q caps=%v queued",
			r.ID, r.Owner, class, req.Unit, req.UnitType, req.RequireCaps)
	}
	m.reconcileLocked(ctx)
	if v := m.viewLocked(r.ID); v != nil {
		return v
	}
	if v, ok := m.ended[r.ID]; ok { // failed as rig-down: only suspended units serve it
		cp := *v
		return &cp
	}
	// reconcile dropped it (an immediate start failed). Surface that as a released
	// snapshot rather than nil, so the caller gets a diagnosable response.
	return &api.Reservation{ID: r.ID, Owner: r.Owner, State: api.StateReleased, CreatedAt: now,
		Priority: class, Message: "failed to start environment"}
}

// Get returns a snapshot of one reservation.
func (m *Manager) Get(id string) (*api.Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.viewLocked(id); v != nil {
		return v, nil
	}
	if v, ok := m.ended[id]; ok {
		cp := *v
		return &cp, nil
	}
	return nil, ErrNotFound
}

// ErrNotActive is returned for a reservation that exists but is still queued.
var ErrNotActive = errors.New("reservation is not active")

// ActiveUnit returns a copy of the unit an ACTIVE reservation holds. It returns
// ErrNotFound for an unknown id and ErrNotActive for a queued one.
func (m *Manager) ActiveUnit(id string) (runner.Unit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.findLocked(id)
	if r == nil {
		return runner.Unit{}, ErrNotFound
	}
	if r.State != api.StateActive {
		return runner.Unit{}, ErrNotActive
	}
	for _, u := range m.units {
		if u.Name == r.Unit {
			return u, nil
		}
	}
	return runner.Unit{Name: r.Unit, Type: r.UnitType}, nil
}

// Heartbeat extends a reservation's lease (queued or active).
func (m *Manager) Heartbeat(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.findLocked(id)
	if r == nil {
		return ErrNotFound
	}
	if r.State == api.StateActive || r.State == api.StateQueued {
		exp := m.now().Add(m.lease)
		r.ExpiresAt = &exp
	}
	return nil
}

// AppendNote appends a timestamped note to a reservation's scratchpad and returns
// the updated snapshot. author may be empty. Works in any non-terminal state.
func (m *Manager) AppendNote(id, author, text string) (*api.Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.findLocked(id)
	if r == nil {
		return nil, ErrNotFound
	}
	r.Scratchpad = append(r.Scratchpad, api.Note{Time: m.now(), Author: author, Text: text})
	m.persistLocked()
	return m.viewLocked(id), nil
}

// SetAnnotation sets (or overwrites) one free-form annotation on a reservation and
// returns the updated snapshot. The daemon does not interpret the key; it is for a
// deployment to attach its own metadata (e.g. a URL to an external view).
func (m *Manager) SetAnnotation(id, key, val string) (*api.Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.findLocked(id)
	if r == nil {
		return nil, ErrNotFound
	}
	if r.Annotations == nil {
		r.Annotations = map[string]string{}
	}
	r.Annotations[key] = val
	m.persistLocked()
	return m.viewLocked(id), nil
}

// Release ends a reservation. If active, its environment is torn down and the next
// compatible waiter is promoted.
func (m *Manager) Release(ctx context.Context, id, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.indexLocked(id)
	if idx < 0 {
		return ErrNotFound
	}
	r := m.items[idx]
	wasActive := r.State == api.StateActive
	m.cReleases++
	log.Printf("release: id=%s class=%s reason=%q wasActive=%v", id, r.Priority, reason, wasActive)
	if reason == reasonLeaseExpired && m.apOnLocked() {
		m.ap.Withdraw(id) // its client is gone: its DUTs not joining says nothing of the AP
	}
	if wasActive {
		m.cHoldEnds++
		if reason == reasonLeaseExpired {
			m.cHoldsLost++
		}
		for i := range unitsOf(r) {
			var err error
			m.slowLocked(func() { err = m.run.Stop(ctx, envID(id, i)) })
			if err != nil {
				log.Printf("release: stop environment %s: %v", envID(id, i), err)
			}
		}
		if r.StartedAt != nil && reason != reasonLeaseExpired {
			m.recordHoldLocked(r.UnitType, m.now().Sub(*r.StartedAt))
			m.recordEstimateLocked(r, m.now().Sub(*r.StartedAt))
		}
		outcome := OutcomeReleased
		switch reason {
		case reasonLeaseExpired:
			outcome = OutcomeExpired
		case ReasonCancelled:
			outcome = OutcomeCancelled
		}
		m.capOnHoldEndLocked(r, outcome)
	} else {
		m.capOnAbandonLocked(r)
	}
	held := unitsOf(r)
	m.removeLocked(id)
	if wasActive {
		m.gateUnitsLocked(held) // checked before the next grant
		for _, unit := range held {
			m.markUnitProgressLocked(unit) // the queue is draining for every waiter this unit serves
		}
	}
	m.reconcileLocked(ctx)
	if wasActive && !m.anyActiveLocked() {
		m.hookAllIdle(ctx)
		m.signalDrainedLocked()
	}
	return nil
}

// signalDrainedLocked wakes anyone blocked on full drain (Cordon(wait)) by closing
// the drained channel, when the host is cordoned and no reservation is active.
// Called on the active->idle edge. Idempotent: a re-cordon installs a fresh channel.
func (m *Manager) signalDrainedLocked() {
	if !m.cordoned {
		return
	}
	select {
	case <-m.drained: // already closed
	default:
		close(m.drained)
	}
}

// ReapExpired releases every reservation whose lease has lapsed — active holders
// (tearing their environment down) and queued waiters (dequeuing them) alike. Call
// periodically. Sweeping the whole queue keeps a dead waiter from stranding a slot.
// With a dev hold limit set, it then releases the over-limit dev holds a waiting
// CI reservation needs (devyield.go).
func (m *Manager) ReapExpired(ctx context.Context) {
	m.mu.Lock()
	now := m.now()
	var expired []string
	for _, r := range m.items {
		if r.ExpiresAt != nil && now.After(*r.ExpiresAt) {
			expired = append(expired, r.ID)
		}
	}
	m.cLeaseExpiries += uint64(len(expired))
	m.mu.Unlock()
	for _, id := range expired {
		_ = m.Release(ctx, id, reasonLeaseExpired)
	}
	m.yieldDevHolds(ctx)
}

// SyncUnits reconciles the live unit set to units — the hook discovery uses for
// hot-plug. It adds newly-attached units, drops detached ones (tearing down any
// reservation on a removed unit that is idle), preserves in-place units (and their
// live environments), adopts a changed spec on an idle unit, and reconciles so a
// waiter lands on a freshly-attached unit. A busy unit is retained even if it
// momentarily drops out of discovery (a resetting board), pruned once idle.
// Returns the added/removed names for logging.
func (m *Manager) SyncUnits(ctx context.Context, units []runner.Unit) (added, removed []string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	units = append([]runner.Unit(nil), units...)
	for i := range units {
		m.normalizeUnit(&units[i])
	}
	byName := map[string]runner.Unit{}
	for _, u := range units {
		byName[u.Name] = u
	}
	cur := map[string]bool{}
	for _, u := range m.units {
		cur[u.Name] = true
	}

	changed := false
	var kept []runner.Unit
	for _, u := range m.units {
		if nu, ok := byName[u.Name]; ok {
			if !sameSpec(u, nu) && !m.unitBusyLocked(u.Name) {
				kept = append(kept, nu)
				changed = true
			} else {
				kept = append(kept, u)
			}
			continue
		}
		if m.unitBusyLocked(u.Name) {
			kept = append(kept, u) // never tear down a live session over a discovery blip
			if !m.missingBusy[u.Name] {
				m.missingBusy[u.Name] = true
				m.cBusyDropouts++
				log.Printf("discovery: held unit %s missing from the scan (dropout)", u.Name)
			}
			continue
		}
		removed = append(removed, u.Name)
		m.evictUnitLocked(u.Name)
	}
	for _, u := range units {
		delete(m.missingBusy, u.Name)
		if !cur[u.Name] {
			kept = append(kept, u)
			added = append(added, u.Name)
		}
	}
	m.units = kept
	m.syncAvailLocked()
	m.resumePartialLocked(ctx)
	for _, name := range added {
		m.markUnitProgressLocked(name)
	}
	if len(added) > 0 || len(removed) > 0 || changed {
		m.reconcileLocked(ctx)
	}
	return added, removed
}

// BoardProbe reads a component's attached board for Status (live sysfs); a
// package var so tests can stand in boards.
var BoardProbe = runner.ProbeBoard

// Status returns the host overview: every unit with its holder, plus a summary.
//
// It never waits for an environment to start or stop: meanwhile it answers with the
// state from just before that call.
func (m *Manager) Status() api.Status {
	for {
		if s := m.slow.Load(); s != nil {
			return *s
		}
		if m.mu.TryLock() {
			defer m.mu.Unlock()
			return m.statusLocked()
		}
		time.Sleep(time.Millisecond) // mu is held briefly, or slow is about to be set
	}
}

// slowLocked runs a runner call that may take seconds, with Status served meanwhile.
func (m *Manager) slowLocked(call func()) {
	s := m.statusLocked()
	m.slow.Store(&s)
	defer m.slow.Store(nil)
	call()
}

func (m *Manager) statusLocked() api.Status {
	s := api.Status{
		Host:          m.host,
		Workspace:     m.workspace,
		LeaseSeconds:  int(m.lease.Seconds()),
		Shared:        m.shared,
		Provisioning:  m.provision,
		Cordoned:      m.cordoned,
		Draining:      m.cordoned && m.anyActiveLocked(),
		MaxConcurrent: m.maxConcurrent,
		Domains:       m.domainsCopy(),
		ScarceCaps:    m.scarceCapsLocked(),
		Features:      m.featuresLocked(),
		Thermal:       m.thermalViewLocked(),
	}
	s.QueueByClass = map[string]int{}
	s.PriorityAgingSeconds = map[string]int{}
	for _, c := range api.PriorityClasses {
		s.QueueByClass[c] = 0
		s.PriorityAgingSeconds[c] = int(m.aging[c].Seconds())
	}
	for _, r := range m.items {
		if r.State == api.StateQueued {
			s.QueueByClass[r.Priority]++
		}
	}
	if len(m.classCap) > 0 {
		s.MaxConcurrentPerClass = map[string]int{}
		for k, v := range m.classCap {
			s.MaxConcurrentPerClass[k] = v
		}
	}
	lim := m.limitsLocked()
	s.Limits = &lim
	holders := map[string]*api.Reservation{}
	for _, r := range m.items {
		if r.State == api.StateActive {
			v := m.viewLocked(r.ID)
			for _, u := range unitsOf(r) {
				holders[u] = v
			}
		}
	}
	held := m.heldComponentsLocked()
	for i := range m.units {
		u := &m.units[i]
		us := api.UnitStatus{
			Name:         u.Name,
			Type:         u.Type,
			Kind:         u.Kind,
			PinOnly:      u.PinOnly,
			Capabilities: u.Capabilities,
			Active:       holders[u.Name],
			Domains:      m.domains.Closure(u.Domains),
			Health:       m.unitHealthLocked(u),
		}
		if us.Active == nil {
			us.BlockedBy = blockedBy(u, held)
		}
		for _, c := range u.Components {
			cs := api.ComponentStatus{
				Name: c.Name, Type: c.Type, Kind: c.Kind, Capabilities: c.Capabilities,
				MatchSerial: c.MatchSerial, SerialPinned: c.MatchSerial != "",
			}
			if b, ok := BoardProbe(c); ok || b.DevicePath != "" || b.Port != "" {
				cs.DevicePath, cs.Port, cs.Serial = b.DevicePath, b.Port, b.Serial
			}
			if rec, ok := m.healthRecs[c.Name]; ok && m.healthOn {
				v := rec.View()
				cs.Health = &v
			}
			us.SerialPinned = us.SerialPinned || cs.SerialPinned
			us.Components = append(us.Components, cs)
		}
		if us.Active == nil && us.BlockedBy == "" && !m.unitWithheldLocked(u) {
			s.FreeUnits++
		}
		s.Units = append(s.Units, us)
	}
	for _, r := range m.items {
		if r.State == api.StateQueued {
			s.QueueLength++
		}
	}
	s.SuspendedUnits = m.suspendedUnitsLocked()
	s.AP = m.apViewLocked()
	return s
}

// DeviceMetric is one unit's slice of a MetricsSnapshot.
type DeviceMetric struct {
	Name string
	Type string
	Busy bool
}

// ActiveReservation is one currently-active reservation's slice of a
// MetricsSnapshot. It carries the identity a dashboard needs to table the
// reservation and deep-link to its per-reservation status page: the ID (used to
// build /reservation/{id}/status.html), the Owner, and the Unit it landed on.
type ActiveReservation struct {
	ID         string
	Owner      string
	OwnerEmail string // attributable identity (see api.Reservation.OwnerEmail)
	Actor      string // "human" or "agent" (see api.Reservation.Actor)
	Unit       string
	UnitType   string
	AgeSecs    float64 // seconds since the reservation went active (0 if unknown)
}

// MetricsSnapshot is a point-in-time view of the manager for the /metrics endpoint.
type MetricsSnapshot struct {
	Host         string
	Workspace    string
	LeaseSeconds float64

	UnitsTotal  int
	UnitsBusy   int
	QueueDepth  int
	ActiveTotal int

	Units []DeviceMetric

	// Active is one entry per currently-active reservation, in ID order for
	// stable output.
	Active []ActiveReservation

	// Classes is one entry per scheduling class (api.PriorityClasses order).
	Classes []ClassMetric
	// Capacity is the demand/supply accounting (see capacity.go).
	Capacity CapacitySnapshot

	Reservations  uint64
	Activations   uint64
	Releases      uint64
	LeaseExpiries uint64
	StartFailures uint64
	DevYields     uint64 // dev holds released for waiting CI (devyield.go)
	// HoldEnds / HoldsLost / BusyDropouts feed the concurrency advisor: active holds
	// ended, those ended by lease expiry, and held units that dropped out of discovery.
	HoldEnds     uint64
	HoldsLost    uint64
	BusyDropouts uint64

	// Planner (plan.go): mode and plan slip.
	PlannerMode string
	Slip        SlipStats

	// Limits are the live concurrency limits (limits.go); Adopted/AdoptDropped the
	// actives the last start re-adopted or had to drop (persist.go).
	Limits       api.Limits
	Adopted      uint64
	AdoptDropped uint64

	// Health is each unit's health (nil when health checks are off) and
	// HealthCounters the probe/suspension counters (health.go).
	Health         []UnitHealthMetric
	HealthCounters HealthCounters
	// AP is the provisioning AP's health (aphealth.go); nil when not checked.
	AP *APMetric
	// Thermal is the host temperature guard; nil when off.
	Thermal *ThermalMetric
}

// Metrics returns a MetricsSnapshot for /metrics.
func (m *Manager) Metrics() MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	busy := map[string]bool{}
	active, queued := 0, 0
	now := m.now()
	var actives []ActiveReservation
	for _, r := range m.items {
		switch r.State {
		case api.StateActive:
			for _, u := range unitsOf(r) {
				busy[u] = true
			}
			active++
			age := 0.0
			if r.StartedAt != nil {
				age = now.Sub(*r.StartedAt).Seconds()
			}
			actives = append(actives, ActiveReservation{
				ID:         r.ID,
				Owner:      r.Owner,
				OwnerEmail: r.OwnerEmail,
				Actor:      r.Actor,
				Unit:       r.Unit,
				UnitType:   r.UnitType,
				AgeSecs:    age,
			})
		case api.StateQueued:
			queued++
		}
	}
	sort.Slice(actives, func(i, j int) bool { return actives[i].ID < actives[j].ID })
	snap := MetricsSnapshot{
		Host:          m.host,
		Workspace:     m.workspace,
		LeaseSeconds:  m.lease.Seconds(),
		UnitsTotal:    len(m.units),
		QueueDepth:    queued,
		ActiveTotal:   active,
		Reservations:  m.cReservations,
		Activations:   m.cActivations,
		Releases:      m.cReleases,
		LeaseExpiries: m.cLeaseExpiries,
		StartFailures: m.cStartFailures,
		DevYields:     m.cDevYields,
		HoldEnds:      m.cHoldEnds,
		HoldsLost:     m.cHoldsLost,
		BusyDropouts:  m.cBusyDropouts,
		PlannerMode:   m.planCfg.Mode,
		Slip:          m.slip,
		Active:        actives,
		Classes:       m.classMetricsLocked(),
		Capacity:      m.capacitySnapshotLocked(),
		Limits:        m.limitsLocked(),
		Adopted:       m.cAdopted,
		AdoptDropped:  m.cAdoptDropped,
	}
	for _, u := range m.units {
		b := busy[u.Name]
		if b {
			snap.UnitsBusy++
		}
		snap.Units = append(snap.Units, DeviceMetric{Name: u.Name, Type: u.Type, Busy: b})
	}
	snap.Health, snap.HealthCounters = m.healthMetricsLocked()
	snap.AP = m.apMetricLocked()
	snap.Thermal = m.thermalMetricLocked()
	return snap
}

// --- maintenance / drain --------------------------------------------------

// Cordon puts the host into maintenance mode: queued reservations stop activating
// (new reserves still queue and hold a position), while active reservations keep
// running and drain naturally via release or lease expiry. It writes the marker so
// the cordon survives a daemon restart (see New). Returns a snapshot of the drain
// state (see api.Maintenance). It is idempotent — cordoning an already-cordoned
// host just returns the current state.
func (m *Manager) Cordon() api.Maintenance {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.cordoned {
		m.cordoned = true
		m.drained = make(chan struct{}) // fresh drain latch for this window
		if p := m.markerPath(); p != "" {
			if err := os.MkdirAll(m.stateDir, 0o755); err != nil {
				log.Printf("maintenance: mkdir state dir: %v", err)
			}
			if err := os.WriteFile(p, []byte("cordoned\n"), 0o644); err != nil {
				log.Printf("maintenance: write marker %s: %v", p, err)
			}
		}
		log.Printf("maintenance: cordoned (marker=%q)", m.markerPath())
		m.syncAvailLocked()
	}
	// If already drained at cordon time, latch it so a waiter returns immediately.
	if !m.anyActiveLocked() {
		m.signalDrainedLocked()
	}
	return m.maintenanceLocked()
}

// Uncordon leaves maintenance mode: it removes the marker and lets queued
// reservations activate again, reconciling immediately so waiters that piled up
// during the window promote onto free units. Idempotent.
func (m *Manager) Uncordon(ctx context.Context) api.Maintenance {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.crash != nil { // released by hand
		log.Printf("maintenance: crash cordon (host went down %s) released by hand", m.crash.At.UTC().Format(time.RFC3339))
		m.crash = nil
		m.saveCrashLocked()
	}
	m.uncordonLocked(ctx)
	return m.maintenanceLocked()
}

func (m *Manager) uncordonLocked(ctx context.Context) {
	if m.cordoned {
		m.cordoned = false
		if p := m.markerPath(); p != "" {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				log.Printf("maintenance: remove marker %s: %v", p, err)
			}
		}
		log.Printf("maintenance: uncordoned; resuming activation")
		m.syncAvailLocked()
		// The queue resumes: restart every waiter's progress clock so the time spent
		// cordoned doesn't read as a stall the moment it's lifted.
		now := m.now()
		for _, r := range m.items {
			if r.State == api.StateQueued {
				m.progress[r.ID] = now
			}
		}
		m.reconcileLocked(ctx)
	}
}

// Maintenance returns the current cordon/drain snapshot.
func (m *Manager) Maintenance() api.Maintenance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maintenanceLocked()
}

// WaitDrained blocks until the host is fully drained (cordoned with no active
// reservation) or ctx is done, then returns the final snapshot. It is meant to be
// called right after Cordon by an operator draining the rig for maintenance. If the
// host is not cordoned it returns at once (there is no drain to wait for).
func (m *Manager) WaitDrained(ctx context.Context) api.Maintenance {
	for {
		m.mu.Lock()
		if !m.cordoned || !m.anyActiveLocked() {
			s := m.maintenanceLocked()
			m.mu.Unlock()
			return s
		}
		ch := m.drained
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return m.Maintenance()
		case <-ch:
		}
	}
}

// maintenanceLocked builds the current cordon/drain snapshot.
func (m *Manager) maintenanceLocked() api.Maintenance {
	active, queued := 0, 0
	for _, r := range m.items {
		switch r.State {
		case api.StateActive:
			active++
		case api.StateQueued:
			queued++
		}
	}
	mt := api.Maintenance{
		Cordoned: m.cordoned,
		Active:   active,
		Queued:   queued,
		Drained:  m.cordoned && active == 0,
	}
	if m.crash != nil && m.cordoned {
		mt.HostWentDown = m.crash.At.UTC().Format(time.RFC3339)
		mt.AutoRelease = m.crash.status
		if mt.AutoRelease == "" && m.crash.ManualOnly {
			mt.AutoRelease = "released only by hand: " + m.crash.Why
		}
	}
	return mt
}

// --- locked helpers -------------------------------------------------------

func (m *Manager) findLocked(id string) *api.Reservation {
	i := m.indexLocked(id)
	if i < 0 {
		return nil
	}
	return m.items[i]
}

func (m *Manager) indexLocked(id string) int {
	for i, r := range m.items {
		if r.ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) viewLocked(id string) *api.Reservation {
	i := m.indexLocked(id)
	if i < 0 {
		return nil
	}
	cp := *m.items[i]
	cp.Position = 0
	if cp.State == api.StateQueued {
		m.annotateQueuedLocked(&cp, m.queueModelLocked())
	}
	// Deep-copy the scratchpad and annotations so the returned snapshot never
	// aliases the live state a later AppendNote/SetAnnotation would mutate.
	if len(cp.Scratchpad) > 0 {
		cp.Scratchpad = append([]api.Note(nil), cp.Scratchpad...)
	}
	if len(cp.Annotations) > 0 {
		ann := make(map[string]string, len(cp.Annotations))
		for k, v := range cp.Annotations {
			ann[k] = v
		}
		cp.Annotations = ann
	}
	return &cp
}

func (m *Manager) unitBusyLocked(name string) bool {
	for _, r := range m.items {
		if r.State != api.StateActive {
			continue
		}
		for _, u := range unitsOf(r) {
			if u == name {
				return true
			}
		}
	}
	return false
}

// heldComponentsLocked maps each component name held by an active reservation to
// the unit holding it. Catalog component names are host-unique (the catalog
// rejects duplicates), so two units that list the same component share one piece
// of hardware — e.g. a lamp reservable alone and together with a phone. Holding a
// unit holds all its components, which makes every other unit that shares one of
// them unavailable until it is released.
func (m *Manager) heldComponentsLocked() map[string]string {
	held := map[string]string{}
	for _, r := range m.items {
		if r.State != api.StateActive {
			continue
		}
		for _, name := range unitsOf(r) {
			for i := range m.units {
				if m.units[i].Name != name {
					continue
				}
				for _, c := range m.units[i].Components {
					held[c.Name] = name
				}
			}
		}
	}
	return held
}

// blockedBy returns the unit holding one of u's components, or "" when all
// of u's components are free. A unit's own active reservation is not a block.
func blockedBy(u *runner.Unit, held map[string]string) string {
	for _, c := range u.Components {
		if h, ok := held[c.Name]; ok && h != u.Name {
			return h
		}
	}
	return ""
}

func (m *Manager) anyActiveLocked() bool {
	for _, r := range m.items {
		if r.State == api.StateActive {
			return true
		}
	}
	return false
}

// evictUnitLocked drops what's tied to a removed idle unit: it dequeues any waiter
// pinned to it by name (an unpinned waiter stays — another unit can serve it).
func (m *Manager) evictUnitLocked(name string) {
	var doomed []string
	for _, r := range m.items {
		if r.State != api.StateQueued {
			continue
		}
		for _, mb := range m.members[r.ID] {
			if mb.want == name {
				doomed = append(doomed, r.ID)
				break
			}
		}
	}
	for _, id := range doomed {
		log.Printf("evict: reservation %s dropped (unit %s removed)", id, name)
		if r := m.findLocked(id); r != nil {
			m.capOnAbandonLocked(r)
		}
		m.removeLocked(id)
	}
}

// reconcileLocked brings up environments for every queued reservation that can
// start, each fed its best-fitting free units. Loops until nothing more can start,
// so a batch of reservations fills all units and a failed start doesn't strand the
// rest. A shaped reservation starts all of its members or none.
func (m *Manager) reconcileLocked(ctx context.Context) {
	m.failRigDownLocked()
	for {
		wasIdle := !m.anyActiveLocked()
		units, head := m.nextAssignmentLocked()
		if head == nil {
			m.refreshProgressLocked()
			m.persistLocked()
			m.notePlanLocked()
			return
		}
		t0 := m.now()
		eps := make([]*api.Endpoint, 0, len(units))
		var startErr error
		failedOn := ""
		for i, unit := range units {
			var ep *api.Endpoint
			var err error
			m.slowLocked(func() {
				ep, err = m.run.Start(ctx, envID(head.ID, i), head.Owner, m.keys[head.ID], *unit)
			})
			if err != nil {
				startErr, failedOn = err, unit.Name
				for j := 0; j < i; j++ { // all or nothing: tear down the members already up
					var serr error
					m.slowLocked(func() { serr = m.run.Stop(ctx, envID(head.ID, j)) })
					if serr != nil {
						log.Printf("reconcile: stop %s after a failed gang start: %v", envID(head.ID, j), serr)
					}
				}
				break
			}
			eps = append(eps, ep)
		}
		if startErr != nil {
			log.Printf("reconcile: start environment for %s on %s failed: %v", head.ID, failedOn, startErr)
			m.cStartFailures++
			m.addBusyLocked(failedOn, head.Priority, OutcomeStartFailed, m.now().Sub(t0))
			head.Message = "failed to start environment: " + startErr.Error()
			m.recordStartMismatchLocked(head, startErr)
			m.removeLocked(head.ID)
			continue
		}
		now := m.now()
		m.observeWaitLocked(head, ResultActivated, now.Sub(head.CreatedAt))
		head.State = api.StateActive
		head.StartedAt = &now
		m.noteStartLocked(head.ID, now)
		m.noteAPGrantLocked(head, units, now)
		// Keep the heartbeat-driven expiry: activation is not a sign of life. Granting
		// a fresh lease here let a waiter whose client died while queued (a cancelled
		// CI job) hold the unit for one more full lease with nobody on it — on the
		// splanc fleet 99 such holds burned ~50 unit-hours in a week. A live client
		// heartbeats while queued, so its expiry is already recent.
		if head.ExpiresAt == nil {
			exp := now.Add(m.lease)
			head.ExpiresAt = &exp
		}
		ep0 := eps[0]
		head.Endpoint = ep0
		head.Unit = units[0].Name
		head.UnitType = units[0].Type
		if len(units) > 1 {
			head.Units, head.UnitTypes, head.Endpoints = nil, nil, nil
			for _, ep := range eps {
				if ep != nil {
					head.Endpoints = append(head.Endpoints, *ep)
				} else {
					head.Endpoints = append(head.Endpoints, api.Endpoint{})
				}
			}
			for _, u := range units {
				head.Units = append(head.Units, u.Name)
				head.UnitTypes = append(head.UnitTypes, u.Type)
			}
		}
		m.cActivations++
		if len(units) > 1 {
			log.Printf("reconcile: id=%s class=%s active units=%v endpoint=%s:%d (waited %s)",
				head.ID, head.Priority, head.Units, ep0.Host, ep0.Port, now.Sub(head.CreatedAt).Round(time.Second))
		} else {
			log.Printf("reconcile: id=%s class=%s active unit=%s endpoint=%s:%d (waited %s)",
				head.ID, head.Priority, head.Unit, ep0.Host, ep0.Port, now.Sub(head.CreatedAt).Round(time.Second))
		}
		if wasIdle {
			m.hookFirstActive(ctx)
		}
	}
}

// nextAssignmentLocked pairs the earliest queued waiter that can start now with its
// best-fitting free units (one per member), or (nil, nil). It considers every free
// unit so a waiter needing a later unit's capabilities still activates while an
// earlier free unit has no compatible work.
func (m *Manager) nextAssignmentLocked() ([]*runner.Unit, *api.Reservation) {
	// Cordoned for maintenance: never promote a queued reservation to active. Waiters
	// keep their positions and activate once uncordoned; active ones drain naturally.
	if m.cordoned {
		return nil, nil
	}
	// Too hot (thermal.go): nothing starts until the host has cooled down.
	if m.thermalBlocksLocked() {
		return nil, nil
	}
	// --planner=on: place by the plan (plan.go); off/shadow: greedy, below.
	if m.planCfg.Mode == PlannerOn {
		idx, r := m.nextPlannedLocked()
		if r == nil {
			return nil, nil
		}
		out := make([]*runner.Unit, len(idx))
		for k, i := range idx {
			out[k] = &m.units[i]
		}
		return out, r
	}
	busy, activeByClass := m.activeCountsLocked()
	// Per-host concurrency cap: don't activate beyond maxConcurrent active UNITS at
	// once, even when units are free. Surplus reservations stay queued and start as
	// active ones release. 0 = unlimited.
	if m.maxConcurrent > 0 && len(busy) >= m.maxConcurrent {
		return nil, nil
	}
	classRoom := map[string]int{}
	for t, c := range m.classCap {
		classRoom[t] = c - activeByClass[t]
	}
	// Scheduling order is the fairness rule: the FIRST queued waiter in priority-aged
	// order (virtual arrival = arrival + its class's aging offset; see priority.go)
	// that can start now wins. With every reservation in one priority class this is
	// plain admission order. A waiter blocked only by a unit-class cap, or a shape
	// waiting for enough units at once, keeps its place and is skipped (no
	// head-of-line blocking) — except that a guarded class (dev, by default) never
	// skips ahead onto a unit an earlier higher-class waiter could use (devyield.go).
	// Active reservations are never touched here (the opt-in dev hold limit in
	// ReapExpired is the only place a live hold is ended).
	// Units sharing a component with an active unit are unavailable too: one piece
	// of hardware is never handed to two reservations at once.
	held := m.heldComponentsLocked()
	var free []int
	for i := range m.units {
		if !busy[m.units[i].Name] && blockedBy(&m.units[i], held) == "" && !m.unitWithheldLocked(&m.units[i]) {
			free = append(free, i)
		}
	}
	now := m.now()
	// The waiters passed over so far (they could not start); a guarded class may
	// not take a unit one of a higher class among them could use (devyield.go).
	var earlier []*api.Reservation
	for _, r := range m.queuedOrderLocked() {
		// A waiter whose lease already lapsed has no client behind it: never start an
		// environment for it (the reaper releases it). Without this a reap sweep
		// promoted each dead waiter onto the unit the previous one freed, started a
		// container for nobody, then tore it down seconds later.
		if r.ExpiresAt != nil && now.After(*r.ExpiresAt) {
			continue
		}
		mbs := m.members[r.ID]
		if m.maxConcurrent > 0 && len(busy)+len(mbs) > m.maxConcurrent {
			earlier = append(earlier, r)
			continue
		}
		// Best-fit: the free units with the fewest capabilities beyond what each
		// member requires, so scarce over-provisioned units stay free for the work
		// that needs them; for a shape, inside one colocation group.
		a := m.assign(mbs, m.within[r.ID], free, classRoom)
		if a == nil || m.backfillBlockedLocked(r, a.units, earlier) {
			earlier = append(earlier, r)
			continue
		}
		out := make([]*runner.Unit, len(a.units))
		for k, i := range a.units {
			out[k] = &m.units[i]
		}
		return out, r
	}
	return nil, nil
}

// activeCountsLocked returns the units held by active reservations and the count
// per unit class. A held unit discovery has not re-listed yet (one re-adopted
// after a restart) is classed by the type the reservation recorded, so it still
// counts against its class cap.
func (m *Manager) activeCountsLocked() (map[string]bool, map[string]int) {
	typeOf := map[string]string{}
	for _, u := range m.units {
		typeOf[u.Name] = u.Type
	}
	busy := map[string]bool{}
	byClass := map[string]int{}
	for _, r := range m.items {
		if r.State != api.StateActive {
			continue
		}
		for i, u := range unitsOf(r) {
			if busy[u] {
				continue
			}
			busy[u] = true
			t, ok := typeOf[u]
			if !ok {
				if i < len(r.UnitTypes) {
					t = r.UnitTypes[i]
				} else {
					t = r.UnitType
				}
			}
			byClass[t]++
		}
	}
	return busy, byClass
}

// unitServesLocked reports whether unit could host any member of queued
// reservation r (see memberServes). Used for queue position, ETA and progress.
func (m *Manager) unitServesLocked(unit *runner.Unit, r *api.Reservation) bool {
	mbs, ok := m.members[r.ID]
	if !ok {
		mbs = []member{{want: m.want[r.ID], typ: m.typ[r.ID], caps: m.caps[r.ID]}}
	}
	for _, mb := range mbs {
		if memberServes(unit, mb) {
			return true
		}
	}
	return false
}

func (m *Manager) removeLocked(id string) {
	i := m.indexLocked(id)
	if i < 0 {
		return
	}
	m.items = append(m.items[:i], m.items[i+1:]...)
	delete(m.keys, id)
	delete(m.want, id)
	delete(m.typ, id)
	delete(m.caps, id)
	delete(m.members, id)
	delete(m.within, id)
	delete(m.estKey, id)
	delete(m.expected, id)
	delete(m.firstPlanned, id)
	delete(m.progress, id)
	delete(m.lastPos, id)
	delete(m.capa.reqClass, id)
}

func (m *Manager) hookFirstActive(ctx context.Context) {
	if m.hook == nil {
		return
	}
	if err := m.hook.OnFirstActive(ctx); err != nil {
		log.Printf("hook: OnFirstActive: %v", err)
	}
}

func (m *Manager) hookAllIdle(ctx context.Context) {
	if m.hook == nil {
		return
	}
	if err := m.hook.OnAllIdle(ctx); err != nil {
		log.Printf("hook: OnAllIdle: %v", err)
	}
}

// sameSpec reports whether two units carry the same runtime spec — the fields a
// re-seed can change that flow into the environment. Used to detect a re-seeded
// unit whose spec changed so an idle unit adopts it in place.
func sameSpec(a, b runner.Unit) bool {
	return a.Type == b.Type && a.Kind == b.Kind && a.PinOnly == b.PinOnly &&
		a.SSHPort == b.SSHPort &&
		reflect.DeepEqual(a.Capabilities, b.Capabilities) &&
		reflect.DeepEqual(a.Components, b.Components) &&
		reflect.DeepEqual(a.Env, b.Env) &&
		reflect.DeepEqual(a.Domains, b.Domains)
}

// extraCaps counts the capabilities a unit has beyond those required.
func extraCaps(have, need []string) int {
	req := make(map[string]bool, len(need))
	for _, c := range need {
		req[c] = true
	}
	n := 0
	for _, c := range have {
		if !req[c] {
			n++
		}
	}
	return n
}

// hasCaps reports whether have ⊇ need.
func hasCaps(have, need []string) bool {
	set := make(map[string]bool, len(have))
	for _, c := range have {
		set[c] = true
	}
	for _, c := range need {
		if !set[c] {
			return false
		}
	}
	return true
}

// SortUnitsByName is a small helper for callers assembling unit lists.
func SortUnitsByName(u []runner.Unit) {
	sort.Slice(u, func(i, j int) bool { return u[i].Name < u[j].Name })
}

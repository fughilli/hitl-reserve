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
	"time"

	"github.com/fughilli/hitl-reserve/api"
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

	// stateDir is where the maintenance marker persists (empty = no persistence, the
	// marker is kept in memory only — used by tests and marker-less deployments).
	stateDir string

	mu    sync.Mutex
	items []*api.Reservation  // admission order; several may be Active (one per unit)
	keys  map[string]string   // id -> SSH pubkey (not serialized out)
	want  map[string]string   // id -> pinned unit name ("" = any)
	typ   map[string]string   // id -> pinned unit type ("" = any)
	caps  map[string][]string // id -> required capabilities (nil = none)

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

	// Capacity accounting (see capacity.go).
	capsAlias map[string]string
	capa      capacity

	// Monotonic lifecycle counters, exported via Metrics().
	cReservations  uint64
	cActivations   uint64
	cReleases      uint64
	cLeaseExpiries uint64
	cStartFailures uint64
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
		drained: make(chan struct{}),
		now:     time.Now, aging: map[string]time.Duration{}, defaultHold: DefaultHold,
		holdEst: map[string]time.Duration{}, progress: map[string]time.Time{},
		lastPos: map[string]int{}, capsAlias: map[string]string{}, capa: newCapacity(),
	}
	for k, v := range DefaultAging {
		m.aging[k] = v
	}
	for k, v := range DefaultCapsClassAliases {
		m.capsAlias[k] = v
	}
	m.scarceMax = DefaultScarceMaxUnits
	for _, o := range opts {
		o(m)
	}
	m.expandDomains()
	for i := range m.units {
		m.normalizeUnit(&m.units[i])
	}
	// Persisted cordon: if the marker survives from a previous run, start cordoned so
	// a maintenance window holds across the restart it was taken for.
	if m.markerPath() != "" {
		if _, err := os.Stat(m.markerPath()); err == nil {
			m.cordoned = true
			log.Printf("maintenance: found marker %s; starting cordoned", m.markerPath())
		}
	}
	m.syncAvailLocked()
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

// Recover clears any stale environments from a previous run and starts fresh.
func (m *Manager) Recover(ctx context.Context) error {
	return m.run.Cleanup(ctx)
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
	m.keys[r.ID] = req.SSHPublicKey
	if req.Unit != "" {
		m.want[r.ID] = req.Unit
	}
	if req.UnitType != "" {
		m.typ[r.ID] = req.UnitType
	}
	if len(req.RequireCaps) > 0 {
		m.caps[r.ID] = append([]string(nil), req.RequireCaps...)
	}
	m.items = append(m.items, r)
	m.cReservations++
	m.capOnReserveLocked(r)
	m.progress[r.ID] = now
	log.Printf("reserve: id=%s owner=%q class=%s unit=%q type=%q caps=%v queued",
		r.ID, r.Owner, class, req.Unit, req.UnitType, req.RequireCaps)
	m.reconcileLocked(ctx)
	if v := m.viewLocked(r.ID); v != nil {
		return v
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
	if wasActive {
		if err := m.run.Stop(ctx, id); err != nil {
			log.Printf("release: stop environment for %s: %v", id, err)
		}
		if r.StartedAt != nil && reason != reasonLeaseExpired {
			m.recordHoldLocked(r.UnitType, m.now().Sub(*r.StartedAt))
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
	unit := r.Unit
	m.removeLocked(id)
	if wasActive {
		m.markUnitProgressLocked(unit) // the queue is draining for every waiter this unit serves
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
			continue
		}
		removed = append(removed, u.Name)
		m.evictUnitLocked(u.Name)
	}
	for _, u := range units {
		if !cur[u.Name] {
			kept = append(kept, u)
			added = append(added, u.Name)
		}
	}
	m.units = kept
	m.syncAvailLocked()
	for _, name := range added {
		m.markUnitProgressLocked(name)
	}
	if len(added) > 0 || len(removed) > 0 || changed {
		m.reconcileLocked(ctx)
	}
	return added, removed
}

// Status returns the host overview: every unit with its holder, plus a summary.
func (m *Manager) Status() api.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	holders := map[string]*api.Reservation{}
	for _, r := range m.items {
		if r.State == api.StateActive {
			holders[r.Unit] = m.viewLocked(r.ID)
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
		}
		if us.Active == nil {
			us.BlockedBy = blockedBy(u, held)
		}
		for _, c := range u.Components {
			us.Components = append(us.Components, api.ComponentStatus{
				Name: c.Name, Type: c.Type, Kind: c.Kind, Capabilities: c.Capabilities,
			})
		}
		if us.Active == nil && us.BlockedBy == "" {
			s.FreeUnits++
		}
		s.Units = append(s.Units, us)
	}
	for _, r := range m.items {
		if r.State == api.StateQueued {
			s.QueueLength++
		}
	}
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
			busy[r.Unit] = true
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
		Active:        actives,
		Classes:       m.classMetricsLocked(),
		Capacity:      m.capacitySnapshotLocked(),
	}
	for _, u := range m.units {
		b := busy[u.Name]
		if b {
			snap.UnitsBusy++
		}
		snap.Units = append(snap.Units, DeviceMetric{Name: u.Name, Type: u.Type, Busy: b})
	}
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
	return m.maintenanceLocked()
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
	return api.Maintenance{
		Cordoned: m.cordoned,
		Active:   active,
		Queued:   queued,
		Drained:  m.cordoned && active == 0,
	}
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
		if r.State == api.StateActive && r.Unit == name {
			return true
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
		for i := range m.units {
			if m.units[i].Name != r.Unit {
				continue
			}
			for _, c := range m.units[i].Components {
				held[c.Name] = r.Unit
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
		if r.State == api.StateQueued && m.want[r.ID] == name {
			doomed = append(doomed, r.ID)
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

// reconcileLocked brings up an environment on every free unit, each fed the
// earliest compatible waiter. Loops until no free unit has a waiter, so a batch of
// reservations fills all units and a failed start doesn't strand the rest.
func (m *Manager) reconcileLocked(ctx context.Context) {
	for {
		wasIdle := !m.anyActiveLocked()
		unit, head := m.nextAssignmentLocked()
		if unit == nil {
			m.refreshProgressLocked()
			return
		}
		t0 := m.now()
		ep, err := m.run.Start(ctx, head.ID, head.Owner, m.keys[head.ID], *unit)
		if err != nil {
			log.Printf("reconcile: start environment for %s on %s failed: %v", head.ID, unit.Name, err)
			m.cStartFailures++
			m.addBusyLocked(unit.Name, head.Priority, OutcomeStartFailed, m.now().Sub(t0))
			head.Message = "failed to start environment: " + err.Error()
			m.removeLocked(head.ID)
			continue
		}
		now := m.now()
		m.observeWaitLocked(head, ResultActivated, now.Sub(head.CreatedAt))
		head.State = api.StateActive
		head.StartedAt = &now
		// Keep the heartbeat-driven expiry: activation is not a sign of life. Granting
		// a fresh lease here let a waiter whose client died while queued (a cancelled
		// CI job) hold the unit for one more full lease with nobody on it — on the
		// splanc fleet 99 such holds burned ~50 unit-hours in a week. A live client
		// heartbeats while queued, so its expiry is already recent.
		if head.ExpiresAt == nil {
			exp := now.Add(m.lease)
			head.ExpiresAt = &exp
		}
		head.Endpoint = ep
		head.Unit = unit.Name
		head.UnitType = unit.Type
		m.cActivations++
		log.Printf("reconcile: id=%s class=%s active unit=%s endpoint=%s:%d (waited %s)",
			head.ID, head.Priority, unit.Name, ep.Host, ep.Port, now.Sub(head.CreatedAt).Round(time.Second))
		if wasIdle {
			m.hookFirstActive(ctx)
		}
	}
}

// nextAssignmentLocked pairs the earliest queued waiter that can run with the
// best-fitting free unit for it, or (nil, nil). It considers every free unit so a
// waiter needing a later unit's capabilities still activates while an earlier free
// unit has no compatible work.
func (m *Manager) nextAssignmentLocked() (*runner.Unit, *api.Reservation) {
	// Cordoned for maintenance: never promote a queued reservation to active. Waiters
	// keep their positions and activate once uncordoned; active ones drain naturally.
	if m.cordoned {
		return nil, nil
	}
	busy := map[string]bool{}
	activeByClass := map[string]int{}
	for _, r := range m.items {
		if r.State == api.StateActive {
			busy[r.Unit] = true
			activeByClass[r.UnitType]++
		}
	}
	// Per-host concurrency cap: don't activate beyond maxConcurrent environments at
	// once, even when units are free (len(busy) == the active-reservation count —
	// one active reservation per unit). Surplus reservations stay queued and start
	// as active ones release. 0 = unlimited.
	if m.maxConcurrent > 0 && len(busy) >= m.maxConcurrent {
		return nil, nil
	}
	// Scheduling order is the fairness rule: the FIRST queued waiter in priority-aged
	// order (virtual arrival = arrival + its class's aging offset; see priority.go)
	// that has a free, compatible unit in a unit class below its cap wins. With every
	// reservation in one priority class this is plain admission order. A waiter
	// blocked only by its unit-class cap keeps its place and is skipped (no
	// head-of-line blocking across unit classes); since every freed slot goes to the
	// earliest runnable waiter by a FIXED key, nothing can be starved by a stream of
	// later arrivals. Active reservations are never touched (no preemption).
	// Units sharing a component with an active unit are unavailable too: one piece
	// of hardware is never handed to two reservations at once.
	held := m.heldComponentsLocked()
	now := m.now()
	for _, r := range m.queuedOrderLocked() {
		// A waiter whose lease already lapsed has no client behind it: never start an
		// environment for it (the reaper releases it). Without this a reap sweep
		// promoted each dead waiter onto the unit the previous one freed, started a
		// container for nobody, then tore it down seconds later.
		if r.ExpiresAt != nil && now.After(*r.ExpiresAt) {
			continue
		}
		best := -1
		bestExtra := 0
		for i := range m.units {
			if busy[m.units[i].Name] || blockedBy(&m.units[i], held) != "" || !m.unitServesLocked(&m.units[i], r) {
				continue
			}
			if c, ok := m.classCap[m.units[i].Type]; ok && activeByClass[m.units[i].Type] >= c {
				continue // this unit's class is at its concurrency cap
			}
			// Best-fit: the free unit with the fewest capabilities beyond what this
			// reservation requires, so scarce over-provisioned units stay free for the
			// work that needs them.
			if extra := extraCaps(m.units[i].Capabilities, m.caps[r.ID]); best < 0 || extra < bestExtra {
				best, bestExtra = i, extra
			}
		}
		if best >= 0 {
			return &m.units[best], r
		}
	}
	return nil, nil
}

// unitServesLocked reports whether unit may host queued reservation r: it must
// match r's type pin (if any) and satisfy r's capability requirement, and name
// pinning is honored. A pin-only unit is reached only by an explicit target (a
// name or a type pin) — never by a bare "any unit" or a capability-only request.
func (m *Manager) unitServesLocked(unit *runner.Unit, r *api.Reservation) bool {
	if t := m.typ[r.ID]; t != "" && unit.Type != t {
		return false
	}
	if need := m.caps[r.ID]; len(need) > 0 && !hasCaps(unit.Capabilities, need) {
		return false
	}
	switch want := m.want[r.ID]; {
	case want == unit.Name:
		return true // pinned to this unit by name
	case want != "":
		return false // pinned to a different unit
	case m.typ[r.ID] != "":
		return true // pinned by type — an explicit target; opts in past pin-only
	default:
		return !unit.PinOnly // caps-only or unpinned: never a pin-only unit
	}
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

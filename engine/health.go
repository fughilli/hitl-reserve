package engine

// Unit health (package health): the host probes its idle units' components and
// withholds a unit whose probe fails, suspending it after the failure threshold.
// This file is the engine side: the records live here, under m.mu, so placement
// and health change together.
//
// Never hiding a failure is the point. A suspended unit shows in /status (its
// Health, Status.SuspendedUnits), GET /health (with the recent state changes) and
// /metrics; and a queued request that only suspended units could serve is failed
// at once as rig-down, its message naming each unit, why and since when, instead
// of waiting for hardware that is gone.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/runner"
)

// healthFile is where the records persist under the state dir, so a restart does
// not hand a suspended unit out again before its first probe.
const healthFile = "health.json"

// maxHealthEvents / maxEnded bound the event log and the failed-reservation
// tombstones.
const (
	maxHealthEvents = 200
	maxEnded        = 256
)

// ReasonRigDown prefixes the message of a reservation the daemon failed because
// only suspended units could serve it.
const ReasonRigDown = "rig-down: "

// WithHealth turns on unit health checks with these thresholds (see package
// health). The probes themselves run in a health.Monitor the daemon starts on
// this Manager; without one, nothing is ever probed and every unit stays ok.
func WithHealth(th health.Thresholds) Option {
	return func(m *Manager) {
		m.healthOn = true
		m.healthTh = th
	}
}

// HealthEnabled reports whether health checks are on.
func (m *Manager) HealthEnabled() bool { return m.healthOn }

// HealthKick fires when components are waiting for a check (a release); the
// monitor sweeps at once instead of at its next tick.
func (m *Manager) HealthKick() <-chan struct{} { return m.healthKick }

func (m *Manager) kickHealthLocked() {
	select {
	case m.healthKick <- struct{}{}:
	default:
	}
}

// componentLocked finds a component by name, with the units that include it.
func (m *Manager) componentLocked(name string) (runner.Component, []string, bool) {
	var c runner.Component
	var units []string
	found := false
	for i := range m.units {
		for _, uc := range m.units[i].Components {
			if uc.Name == name {
				if !found {
					c, found = uc, true
				}
				units = append(units, m.units[i].Name)
			}
		}
	}
	return c, units, found
}

// ProbeCandidates implements health.Target: every component of the host's units
// that no active reservation holds and no probe is running on. Components a
// release left waiting for a check come first, then failing ones, then the rest.
func (m *Manager) ProbeCandidates() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.healthOn {
		return nil
	}
	held := m.heldComponentsLocked()
	seen := map[string]bool{}
	var gated, failing, rest []string
	for i := range m.units {
		if m.unitBusyLocked(m.units[i].Name) {
			continue
		}
		for _, c := range m.units[i].Components {
			if seen[c.Name] || m.probing[c.Name] {
				continue
			}
			seen[c.Name] = true
			if _, h := held[c.Name]; h {
				continue
			}
			switch {
			case m.gate[c.Name]:
				gated = append(gated, c.Name)
			case !m.healthRecs[c.Name].Grantable():
				failing = append(failing, c.Name)
			default:
				rest = append(rest, c.Name)
			}
		}
	}
	return append(append(gated, failing...), rest...)
}

// BeginProbe implements health.Target: claim an idle component for one probe.
func (m *Manager) BeginProbe(name string) (runner.Component, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.healthOn || m.probing[name] {
		return runner.Component{}, false
	}
	if _, held := m.heldComponentsLocked()[name]; held {
		return runner.Component{}, false
	}
	c, units, ok := m.componentLocked(name)
	if !ok {
		return runner.Component{}, false
	}
	for _, u := range units {
		if m.unitBusyLocked(u) {
			return runner.Component{}, false
		}
	}
	m.probing[name] = true
	return c, true
}

// EndProbe implements health.Target: fold the result in, log and record a state
// change, and reconcile (a unit may have come back, or a waiter may now be
// rig-down).
func (m *Manager) EndProbe(ctx context.Context, name, kind string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.probing, name)
	delete(m.gate, name)
	if kind != "" {
		now := m.now()
		old := m.healthRecs[name]
		rec := m.healthTh.Observe(old, kind, err, now)
		m.healthRecs[name] = rec
		if m.probedNow == nil {
			m.probedNow = map[string]bool{}
		}
		m.probedNow[name] = true
		m.cProbes++
		if err != nil {
			m.cProbeFails++
		}
		from := old.State
		if from == "" {
			from = api.HealthOK
		}
		if from != rec.State {
			_, units, _ := m.componentLocked(name)
			ev := api.HealthEvent{Time: now, Component: name, Units: units, From: from, To: rec.State, Reason: rec.Reason}
			m.healthEvents = append(m.healthEvents, ev)
			if len(m.healthEvents) > maxHealthEvents {
				m.healthEvents = m.healthEvents[len(m.healthEvents)-maxHealthEvents:]
			}
			switch rec.State {
			case api.HealthSuspended:
				m.cSuspensions++
				log.Printf("health: SUSPENDED component=%s units=%v after %d failed %s probes (failing since %s): %s",
					name, units, rec.FailStreak, kind, rec.Since.UTC().Format(time.RFC3339), rec.Reason)
			case api.HealthOK:
				if from == api.HealthSuspended {
					m.cResumes++
				}
				log.Printf("health: %s -> ok component=%s units=%v", from, name, units)
			default:
				log.Printf("health: %s -> %s component=%s units=%v: %s", from, rec.State, name, units, rec.Reason)
			}
			m.saveHealthLocked()
		}
	}
	m.reconcileLocked(ctx)
	m.crashAutoReleaseLocked(ctx)
}

// gateUnitsLocked withholds the named units' components until each has passed a
// check (a released unit is checked before its next grant: a unit that broke
// under a reservation is caught before it fails the next one).
func (m *Manager) gateUnitsLocked(names []string) {
	if !m.healthOn {
		return
	}
	for _, n := range names {
		for i := range m.units {
			if m.units[i].Name != n {
				continue
			}
			for _, c := range m.units[i].Components {
				m.gate[c.Name] = true
			}
		}
	}
	m.kickHealthLocked()
}

// unitWithheldLocked reports whether u may not be granted now: a component is
// failing (suspect or suspended), being probed, or awaiting its post-release check.
func (m *Manager) unitWithheldLocked(u *runner.Unit) bool {
	if !m.healthOn {
		return false
	}
	for _, c := range u.Components {
		if m.probing[c.Name] || m.gate[c.Name] || !m.healthRecs[c.Name].Grantable() {
			return true
		}
	}
	return m.apBlocksLocked(u)
}

// unitSuspendedLocked reports whether a component of u is suspended.
func (m *Manager) unitSuspendedLocked(u *runner.Unit) bool {
	if !m.healthOn {
		return false
	}
	for _, c := range u.Components {
		if m.healthRecs[c.Name].State == api.HealthSuspended {
			return true
		}
	}
	return false
}

// unitHealthLocked is u's health: its worst component's (suspended beats suspect
// beats ok). nil when health checks are off.
func (m *Manager) unitHealthLocked(u *runner.Unit) *api.UnitHealth {
	if !m.healthOn {
		return nil
	}
	rank := map[string]int{api.HealthOK: 0, api.HealthSuspect: 1, api.HealthSuspended: 2}
	var worst *api.UnitHealth
	worstRank := -1
	for _, c := range u.Components {
		rec, ok := m.healthRecs[c.Name]
		if !ok {
			continue
		}
		v := rec.View()
		if r := rank[v.State]; r > worstRank {
			worstRank = r
			v.Component = c.Name
			worst = &v
		}
	}
	if worst == nil {
		return &api.UnitHealth{State: api.HealthOK}
	}
	if worst.State == api.HealthOK {
		worst.Component = ""
	}
	return worst
}

// describeSuspendedLocked renders why u is suspended, for a rig-down message.
func (m *Manager) describeSuspendedLocked(u *runner.Unit) string {
	for _, c := range u.Components {
		rec := m.healthRecs[c.Name]
		if rec.State != api.HealthSuspended {
			continue
		}
		return fmt.Sprintf("%s (%s: %s; failing since %s, suspended at %s after %d failed probes)",
			u.Name, c.Name, rec.Reason, rec.Since.UTC().Format(time.RFC3339),
			rec.SuspendedAt.UTC().Format(time.RFC3339), rec.FailStreak)
	}
	return u.Name
}

// rigDownLocked returns, for a queued reservation, the descriptions of the
// down units (suspended, or needing an AP that is down) that are the only ones
// able to serve one of its members, or nil when every member has some unit that
// is not down (or none at all: that is BlockedNoUnit, a different failure).
func (m *Manager) rigDownLocked(r *api.Reservation) []string {
	if m.thermalRigDownLocked() {
		return []string{m.describeHotLocked()}
	}
	if !m.healthOn {
		return nil
	}
	mbs, ok := m.members[r.ID]
	if !ok {
		mbs = []member{{want: m.want[r.ID], typ: m.typ[r.ID], caps: m.caps[r.ID]}}
	}
	for _, mb := range mbs {
		var cands []*runner.Unit
		for i := range m.units {
			if memberServes(&m.units[i], mb) {
				cands = append(cands, &m.units[i])
			}
		}
		if len(cands) == 0 {
			continue
		}
		var why []string
		for _, u := range cands {
			switch {
			case m.unitSuspendedLocked(u):
				why = append(why, m.describeSuspendedLocked(u))
			case m.apBlocksLocked(u):
				why = append(why, m.describeAPDownLocked(u))
			default:
				why = nil
			}
			if why == nil {
				break
			}
		}
		if why != nil {
			return why
		}
	}
	// A gang also needs enough units at once: when the units that could serve one of
	// its members, minus the down ones, are fewer than its members, it can never
	// start (rig-2, 2026-12-26: a 4-board gang with one of its 4 C6s off the bus).
	// Counted without colocation constraints, so this only ever under-reports.
	if len(mbs) > 1 {
		var up int
		var why []string
		for i := range m.units {
			u := &m.units[i]
			serves := false
			for _, mb := range mbs {
				if memberServes(u, mb) {
					serves = true
					break
				}
			}
			if !serves {
				continue
			}
			switch {
			case m.unitSuspendedLocked(u):
				why = append(why, m.describeSuspendedLocked(u))
			case m.apBlocksLocked(u):
				why = append(why, m.describeAPDownLocked(u))
			default:
				up++
			}
		}
		if why != nil && up < len(mbs) {
			return append([]string{fmt.Sprintf("a %d-unit request with %d units up", len(mbs), up)}, why...)
		}
	}
	return nil
}

// failRigDownLocked fails every queued reservation that only suspended units
// could serve: state released, message "rig-down: ..." naming them. The snapshot
// stays readable (GET /reservation/{id}) so the client reports the reason.
func (m *Manager) failRigDownLocked() {
	if !m.healthOn && !m.thermalRigDownLocked() {
		return
	}
	var doomed []*api.Reservation
	var whys [][]string
	for _, r := range m.items {
		if r.State != api.StateQueued {
			continue
		}
		if why := m.rigDownLocked(r); why != nil {
			doomed = append(doomed, r)
			whys = append(whys, why)
		}
	}
	for i, r := range doomed {
		msg := ReasonRigDown + "every unit on " + m.host + " that can serve this request is down by the host's health checks: " +
			strings.Join(whys[i], "; ")
		if m.thermalRigDownLocked() {
			msg = ReasonRigDown + m.host + " is " + strings.Join(whys[i], "; ")
		}
		log.Printf("health: reservation %s failed: %s", r.ID, msg)
		v := m.viewLocked(r.ID)
		v.State = api.StateReleased
		v.Message = msg
		v.Blocked = api.BlockedSuspended
		v.Position = 0
		v.EtaSeconds = nil
		m.recordEndedLocked(v)
		m.cRigDown++
		m.capOnAbandonLocked(r)
		m.removeLocked(r.ID)
	}
}

// recordEndedLocked keeps a snapshot of a reservation the daemon ended without
// its client asking (rig-down), so GET still answers with the reason.
func (m *Manager) recordEndedLocked(v *api.Reservation) {
	if _, ok := m.ended[v.ID]; !ok {
		m.endedOrder = append(m.endedOrder, v.ID)
	}
	m.ended[v.ID] = v
	for len(m.endedOrder) > maxEnded {
		delete(m.ended, m.endedOrder[0])
		m.endedOrder = m.endedOrder[1:]
	}
}

// Health returns the GET /health report.
func (m *Manager) Health() api.HealthReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	rep := api.HealthReport{
		Host: m.host, Enabled: m.healthOn,
		SuspendAfter: m.healthTh.SuspendAfter, ResumeAfter: m.healthTh.ResumeAfter,
		Components: map[string]api.UnitHealth{},
		Events:     append([]api.HealthEvent(nil), m.healthEvents...),
	}
	for name, rec := range m.healthRecs {
		rep.Components[name] = rec.View()
	}
	rep.SuspendedUnits = m.suspendedUnitsLocked()
	rep.AP = m.apViewLocked()
	rep.Thermal = m.thermalViewLocked()
	return rep
}

func (m *Manager) suspendedUnitsLocked() []string {
	var out []string
	for i := range m.units {
		if m.unitSuspendedLocked(&m.units[i]) {
			out = append(out, m.units[i].Name)
		}
	}
	sort.Strings(out)
	return out
}

// UnitHealthMetric is one unit's health for /metrics.
type UnitHealthMetric struct {
	Unit, Type, State, Component, Probe string
	Since                               time.Time
}

// HealthCounters are the monotonic health counters for /metrics.
type HealthCounters struct {
	Enabled                                     bool
	Probes, ProbeFailures, Suspensions, Resumes uint64
	RigDownFailures                             uint64
	BoardMismatches                             uint64
}

func (m *Manager) healthMetricsLocked() ([]UnitHealthMetric, HealthCounters) {
	hc := HealthCounters{Enabled: m.healthOn, Probes: m.cProbes, ProbeFailures: m.cProbeFails,
		Suspensions: m.cSuspensions, Resumes: m.cResumes, RigDownFailures: m.cRigDown, BoardMismatches: m.cBoardMismatch}
	if !m.healthOn {
		return nil, hc
	}
	var out []UnitHealthMetric
	for i := range m.units {
		u := &m.units[i]
		h := m.unitHealthLocked(u)
		um := UnitHealthMetric{Unit: u.Name, Type: u.Type, State: h.State, Component: h.Component, Probe: h.Probe}
		if h.Since != nil {
			um.Since = *h.Since
		}
		out = append(out, um)
	}
	return out, hc
}

func (m *Manager) healthPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, healthFile)
}

// saveHealthLocked persists the records (best effort: a failed write only loses
// them across a restart, where the first sweep re-learns them).
func (m *Manager) saveHealthLocked() {
	p := m.healthPath()
	if p == "" {
		return
	}
	b, err := json.MarshalIndent(m.healthRecs, "", " ")
	if err != nil {
		return
	}
	if err := writeFileAtomic(p, b); err != nil {
		log.Printf("health: persist %s: %v", p, err)
	}
}

// loadHealth restores persisted records (only failing ones matter: an ok record
// is re-learned by the first sweep).
func (m *Manager) loadHealth() {
	p := m.healthPath()
	if p == "" || !m.healthOn {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	recs := map[string]health.Record{}
	if err := json.Unmarshal(b, &recs); err != nil {
		log.Printf("health: ignoring unreadable %s: %v", p, err)
		return
	}
	for name, rec := range recs {
		if rec.State == api.HealthSuspended || rec.State == api.HealthSuspect {
			m.healthRecs[name] = rec
			log.Printf("health: restored %s component=%s (%s)", rec.State, name, rec.Reason)
		}
	}
}

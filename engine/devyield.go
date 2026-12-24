package engine

// Dev work yields to waiting CI.
//
// Two gaps let a dev (interactive / agent) reservation starve CI on a shared rig,
// both seen on the splanc fleet on 2026-12-24:
//
//  1. BACKFILL. The greedy admission path skips a waiter that can't start yet (a
//     3-board shape with 2 boards free) and starts the next one that can. That is
//     what keeps boards busy, but it also let a dev soak's single-board requests,
//     ordered an hour behind seven queued CI shapes, take the boards those shapes
//     were waiting for: 3 of the rig's 5 boards went to the soak for ~55 min and no
//     3-board shape could start. The backfill guard closes that: a waiter in a
//     guarded class (default: dev) may not start on a unit that an EARLIER waiter of
//     a HIGHER class could use. Aging still bounds dev's wait: once a dev waiter's
//     virtual arrival is ahead of a CI waiter's, it is no longer skipping it.
//
//  2. LONG HOLDS. Nothing bounds how long an active reservation runs. A dev soak
//     that arrives at an idle rig and takes every board holds them as long as it
//     heartbeats, while CI queues behind it. With --dev-hold-limit set, a dev hold
//     that has run past the limit is released when a CI waiter that has queued for
//     at least DevYieldWait could start on the units it frees. Only the dev holds
//     whose units that CI waiter would actually be granted are released, and only
//     when releasing them is enough for it to start. Off by default: this is the
//     one place the engine ends an active reservation that is still heartbeating.

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// DefaultBackfillGuard is the set of classes that may not backfill past an earlier
// waiter of a higher class.
var DefaultBackfillGuard = []string{api.PriorityDev}

// DevYieldWait is how long a CI waiter must have queued before an over-limit dev
// hold is released for it (see WithDevHoldLimit): short CI waits are normal and
// not worth ending someone's session for.
const DevYieldWait = 10 * time.Minute

// ReasonDevYield is the Release reason of a dev hold released for waiting CI.
const ReasonDevYield = "dev hold limit: released for waiting CI"

// WithBackfillGuard sets the classes that may not start on a unit an earlier,
// higher-class waiter could use (see the file comment). An empty list turns the
// guard off; unknown class names are ignored.
func WithBackfillGuard(classes []string) Option {
	return func(m *Manager) {
		m.backfillGuard = map[string]bool{}
		for _, c := range classes {
			if n, ok := api.NormalizePriority(strings.TrimSpace(c)); ok {
				m.backfillGuard[n] = true
			}
		}
	}
}

// WithDevHoldLimit bounds a dev hold while CI waits (see the file comment). 0 =
// no bound (the default).
func WithDevHoldLimit(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.devHoldLimit = d
		}
	}
}

// classRank orders the scheduling classes: 0 = highest (merge-queue).
func classRank(c string) int {
	for i, p := range api.PriorityClasses {
		if p == c {
			return i
		}
	}
	return len(api.PriorityClasses)
}

// neverFitsLocked reports whether queued r can never start on this host (so it
// must not hold other work back): its shape no longer fits any unit set, or it
// needs more units than the host cap ever allows.
func (m *Manager) neverFitsLocked(r *api.Reservation) bool {
	if len(m.candidatesLocked(r)) == 0 || m.shapeUnservableLocked(r.ID) {
		return true
	}
	return m.maxConcurrent > 0 && len(m.members[r.ID]) > m.maxConcurrent
}

// backfillBlockedLocked reports whether queued r, about to start on units, would
// take a unit from an earlier waiter of a higher class (earlier = the waiters
// ahead of r in scheduling order that could not start this pass).
func (m *Manager) backfillBlockedLocked(r *api.Reservation, units []int, earlier []*api.Reservation) bool {
	if !m.backfillGuard[r.Priority] {
		return false
	}
	rank := classRank(r.Priority)
	for _, q := range earlier {
		if classRank(q.Priority) >= rank || m.neverFitsLocked(q) {
			continue
		}
		for _, i := range units {
			if m.unitServesLocked(&m.units[i], q) {
				return true
			}
		}
	}
	return false
}

// devYieldVictimsLocked returns the over-limit dev holds to release so the first
// eligible CI waiter can start, or nil (see WithDevHoldLimit).
func (m *Manager) devYieldVictimsLocked() []string {
	if m.devHoldLimit <= 0 || m.cordoned {
		return nil
	}
	now := m.now()
	over := map[string]*api.Reservation{} // unit name -> over-limit dev holder
	for _, r := range m.items {
		if r.State == api.StateActive && r.Priority == api.PriorityDev &&
			r.StartedAt != nil && now.Sub(*r.StartedAt) >= m.devHoldLimit {
			for _, u := range unitsOf(r) {
				over[u] = r
			}
		}
	}
	if len(over) == 0 {
		return nil
	}
	busy, activeByClass := m.activeCountsLocked()
	held := m.heldComponentsLocked()
	classRoom := map[string]int{}
	for t, c := range m.classCap {
		classRoom[t] = c - activeByClass[t]
	}
	var free, freeable []int
	freedRoom := map[string]int{}
	for t, n := range classRoom {
		freedRoom[t] = n
	}
	for i := range m.units {
		u := &m.units[i]
		if m.unitWithheldLocked(u) {
			continue
		}
		switch {
		case !busy[u.Name] && blockedBy(u, held) == "":
			free = append(free, i)
			freeable = append(freeable, i)
		case over[u.Name] != nil:
			freeable = append(freeable, i)
			if _, capped := freedRoom[u.Type]; capped {
				freedRoom[u.Type]++
			}
		}
	}
	activeAfter := len(busy) - len(over)
	for _, q := range m.queuedOrderLocked() {
		if q.Priority == api.PriorityDev || now.Sub(q.CreatedAt) < DevYieldWait {
			continue
		}
		if q.ExpiresAt != nil && now.After(*q.ExpiresAt) {
			continue
		}
		if m.neverFitsLocked(q) {
			continue
		}
		mbs := m.members[q.ID]
		if m.assign(mbs, m.within[q.ID], free, classRoom) != nil {
			continue // it can start without anyone yielding (caps aside)
		}
		if m.maxConcurrent > 0 && activeAfter+len(mbs) > m.maxConcurrent {
			continue
		}
		a := m.assign(mbs, m.within[q.ID], freeable, freedRoom)
		if a == nil {
			continue
		}
		seen := map[string]bool{}
		var victims []string
		for _, i := range a.units {
			if r := over[m.units[i].Name]; r != nil && !seen[r.ID] {
				seen[r.ID] = true
				victims = append(victims, r.ID)
			}
		}
		if len(victims) > 0 {
			log.Printf("dev-yield: %s (class=%s, queued %s) starts once dev holds %v (over %s) yield",
				q.ID, q.Priority, now.Sub(q.CreatedAt).Round(time.Second), victims, m.devHoldLimit)
			return victims
		}
	}
	return nil
}

// yieldDevHolds releases the over-limit dev holds a waiting CI reservation needs
// (see WithDevHoldLimit). Called from the periodic reaper.
func (m *Manager) yieldDevHolds(ctx context.Context) {
	m.mu.Lock()
	victims := m.devYieldVictimsLocked()
	m.cDevYields += uint64(len(victims))
	m.mu.Unlock()
	for _, id := range victims {
		_ = m.Release(ctx, id, ReasonDevYield)
	}
}

package engine

// Bringing environments up and down without holding the manager's lock.
//
// A container start takes seconds, a gang's several times that. A grant therefore
// takes its units under the lock (nobody else can get them) and, with WithAsyncStart,
// brings the environments up in the background: POST /reserve answers at once and
// every other request is served meanwhile. Clients see such a reservation as queued
// until all of its environments run; one that is released, or whose lease lapses,
// before that is torn down as soon as its start ends. Tear-downs run outside the lock
// too; the units stay taken until they are done.

import (
	"context"
	"log"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// startingMessage is what a client sees while its environments come up.
const startingMessage = "starting its environment"

// startOp is one grant whose environments are coming up.
type startOp struct {
	units     []runner.Unit
	at        time.Time
	abandoned string // the release reason, once released during the start
}

// WithAsyncStart brings environments up in the background (the daemon's mode).
// Without it a grant is complete when the call that made it returns.
func WithAsyncStart() Option { return func(m *Manager) { m.async = true } }

// Close stops granting and waits for the starts under way, so that their
// environments are on record for the next daemon to take over.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	m.starts.Wait()
}

// visibleLocked is findLocked for clients: a reservation already released is gone
// for them, even while its environments are still coming up or going down.
func (m *Manager) visibleLocked(id string) *api.Reservation {
	if op := m.starting[id]; m.stopping[id] || (op != nil && op.abandoned != "") {
		return nil
	}
	return m.findLocked(id)
}

// runningLocked reports whether r's environments are up.
func (m *Manager) runningLocked(r *api.Reservation) bool {
	return r.State == api.StateActive && m.starting[r.ID] == nil && !m.stopping[r.ID]
}

// asStarting turns the snapshot of a grant that is coming up into what its client
// sees: first in the queue, due now, and nothing to connect to yet.
func asStarting(cp *api.Reservation, now time.Time) {
	at := now
	if cp.StartedAt != nil {
		at = *cp.StartedAt
	}
	eta := 0
	cp.State, cp.Message, cp.Position, cp.EtaSeconds = api.StateQueued, startingMessage, 1, &eta
	cp.ProgressAt, cp.SinceProgressSeconds = &at, int(now.Sub(at).Seconds())
	ungrant(cp)
}

// ungrant clears what a grant filled in.
func ungrant(r *api.Reservation) {
	r.StartedAt, r.Endpoint, r.Unit, r.UnitType = nil, nil, "", ""
	r.Units, r.UnitTypes, r.Endpoints = nil, nil, nil
}

// reconcileLocked grants every queued reservation that can start its best-fitting free
// units and brings its environments up. Loops until nothing more can start, so a batch
// of reservations fills all units and a failed start doesn't strand the rest. A shaped
// reservation starts all of its members or none.
func (m *Manager) reconcileLocked(ctx context.Context) {
	m.failRigDownLocked()
	for {
		units, head := m.nextAssignmentLocked()
		if head == nil {
			m.refreshProgressLocked()
			m.persistLocked()
			m.notePlanLocked()
			return
		}
		op := m.takeUnitsLocked(head, units)
		id, owner, key := head.ID, head.Owner, m.keys[head.ID]
		if !m.async {
			eps, failedOn, err := m.startEnvs(ctx, id, owner, key, op.units)
			m.finishStartLocked(ctx, id, eps, failedOn, err)
			continue
		}
		m.starts.Add(1)
		go func() {
			defer m.starts.Done()
			eps, failedOn, err := m.startEnvs(ctx, id, owner, key, op.units)
			m.mu.Lock()
			defer m.mu.Unlock()
			m.finishStartLocked(ctx, id, eps, failedOn, err)
			m.reconcileLocked(ctx)
			m.idleLocked(ctx)
		}()
	}
}

// takeUnitsLocked grants units to r: from here on they are taken.
func (m *Manager) takeUnitsLocked(r *api.Reservation, units []*runner.Unit) *startOp {
	now := m.now()
	op := &startOp{at: now}
	r.State, r.StartedAt = api.StateActive, &now
	r.Unit, r.UnitType = units[0].Name, units[0].Type
	r.Units, r.UnitTypes, r.Endpoints = nil, nil, nil
	for _, u := range units {
		op.units = append(op.units, *u)
		if len(units) > 1 {
			r.Units = append(r.Units, u.Name)
			r.UnitTypes = append(r.UnitTypes, u.Type)
		}
	}
	m.starting[r.ID] = op
	return op
}

// startEnvs brings up one environment per unit, all or none. m.mu may be held or not.
func (m *Manager) startEnvs(ctx context.Context, id, owner, key string, units []runner.Unit) ([]*api.Endpoint, string, error) {
	eps := make([]*api.Endpoint, 0, len(units))
	for i, unit := range units {
		m.runMu.Lock()
		ep, err := m.run.Start(ctx, envID(id, i), owner, key, unit)
		m.runMu.Unlock()
		if err != nil {
			m.stopEnvs(ctx, id, i)
			return nil, unit.Name, err
		}
		eps = append(eps, ep)
	}
	return eps, "", nil
}

// stopEnvs tears down the first n environments of id. m.mu may be held or not.
func (m *Manager) stopEnvs(ctx context.Context, id string, n int) {
	for i := 0; i < n; i++ {
		m.runMu.Lock()
		err := m.run.Stop(ctx, envID(id, i))
		m.runMu.Unlock()
		if err != nil {
			log.Printf("stop environment %s: %v", envID(id, i), err)
		}
	}
}

// finishStartLocked completes a grant whose start has ended. It gives m.mu up for the
// tear-down of one that was released meanwhile.
func (m *Manager) finishStartLocked(ctx context.Context, id string, eps []*api.Endpoint, failedOn string, startErr error) {
	r, op := m.findLocked(id), m.starting[id]
	now := m.now()
	if startErr != nil {
		log.Printf("reconcile: start environment for %s on %s failed: %v", id, failedOn, startErr)
		m.cStartFailures++
		m.addBusyLocked(failedOn, r.Priority, OutcomeStartFailed, now.Sub(op.at))
		ungrant(r)
		r.State = api.StateQueued // it never became active
		r.Message = "failed to start environment: " + startErr.Error()
		m.recordStartMismatchLocked(r, startErr)
		delete(m.starting, id)
		m.removeLocked(id)
		return
	}
	if op.abandoned != "" {
		m.mu.Unlock()
		m.stopEnvs(ctx, id, len(op.units))
		m.mu.Lock()
		delete(m.starting, id)
		m.endLocked(r, op.abandoned, false)
		return
	}
	first := true
	for _, o := range m.items {
		if o != r && m.runningLocked(o) {
			first = false
		}
	}
	delete(m.starting, id)
	r.StartedAt = &now
	m.observeWaitLocked(r, ResultActivated, now.Sub(r.CreatedAt))
	m.noteStartLocked(id, now)
	units := make([]*runner.Unit, len(op.units))
	for i := range op.units {
		units[i] = &op.units[i]
	}
	m.noteAPGrantLocked(r, units, now)
	// Keep the heartbeat-driven expiry: activation is not a sign of life. Granting
	// a fresh lease here let a waiter whose client died while queued (a cancelled
	// CI job) hold the unit for one more full lease with nobody on it — on the
	// splanc fleet 99 such holds burned ~50 unit-hours in a week. A live client
	// heartbeats while queued, so its expiry is already recent.
	if r.ExpiresAt == nil {
		exp := now.Add(m.lease)
		r.ExpiresAt = &exp
	}
	r.Endpoint = eps[0]
	if len(eps) > 1 {
		for _, ep := range eps {
			if ep == nil {
				ep = &api.Endpoint{}
			}
			r.Endpoints = append(r.Endpoints, *ep)
		}
	}
	m.cActivations++
	if len(eps) > 1 {
		log.Printf("reconcile: id=%s class=%s active units=%v endpoint=%s:%d (waited %s)",
			id, r.Priority, r.Units, eps[0].Host, eps[0].Port, now.Sub(r.CreatedAt).Round(time.Second))
	} else {
		log.Printf("reconcile: id=%s class=%s active unit=%s endpoint=%s:%d (waited %s)",
			id, r.Priority, r.Unit, eps[0].Host, eps[0].Port, now.Sub(r.CreatedAt).Round(time.Second))
	}
	if first {
		m.hookFirstActive(ctx)
	}
}

// Release ends a reservation. If active, its environments are torn down and the next
// compatible waiter is promoted; it returns once that is done. If its environments are
// still coming up it returns at once, and they are torn down when their start ends.
func (m *Manager) Release(ctx context.Context, id, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.visibleLocked(id)
	if r == nil {
		return ErrNotFound
	}
	op := m.starting[id]
	wasActive := r.State == api.StateActive && op == nil
	log.Printf("release: id=%s class=%s reason=%q wasActive=%v starting=%v", id, r.Priority, reason, wasActive, op != nil)
	if op != nil {
		op.abandoned = reason
		m.persistLocked()
		return nil
	}
	if wasActive {
		m.stopping[id] = true
		m.persistLocked()
		n := len(unitsOf(r))
		m.mu.Unlock()
		m.stopEnvs(ctx, id, n)
		m.mu.Lock()
		delete(m.stopping, id)
	}
	m.endLocked(r, reason, wasActive)
	m.reconcileLocked(ctx)
	if wasActive {
		m.idleLocked(ctx)
	}
	return nil
}

// endLocked books the end of r, whose environments are gone, and frees its units.
// ran: it had become active (not merely started for a client that had left).
func (m *Manager) endLocked(r *api.Reservation, reason string, ran bool) {
	m.cReleases++
	if reason == reasonLeaseExpired && m.apOnLocked() {
		m.ap.Withdraw(r.ID) // its client is gone: its DUTs not joining says nothing of the AP
	}
	if ran {
		m.cHoldEnds++
		if reason == reasonLeaseExpired {
			m.cHoldsLost++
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
	m.removeLocked(r.ID)
	if len(held) > 0 {
		m.gateUnitsLocked(held) // checked before the next grant
		for _, unit := range held {
			m.markUnitProgressLocked(unit) // the queue is draining for every waiter this unit serves
		}
	}
}

// idleLocked tells the hook and anyone waiting for a drain once nothing is held.
func (m *Manager) idleLocked(ctx context.Context) {
	if m.anyActiveLocked() {
		return
	}
	if m.hostUp {
		m.hookAllIdle(ctx)
	}
	m.signalDrainedLocked()
}

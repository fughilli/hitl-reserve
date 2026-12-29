package engine

// Board binding (runner/boardbind.go): a reservation holds the boards it was
// granted by USB serial. When the runner finds a granted board's tty now belongs
// to another board (a re-enumeration handed the name to a neighbour), it has
// already cut the environment's access; the engine then fails the reservation as
// rig-down, naming both serials, so the test fails on the rig rather than on the
// lamp, and the other board's holder is left alone.

import (
	"context"
	"errors"
	"log"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// CheckBoards asks the runner to re-check every active environment's boards and
// fails each reservation whose board was replaced. A no-op for a runner that
// doesn't bind boards. Call it often (the daemon polls every second): the check
// is a few sysfs reads per held board.
func (m *Manager) CheckBoards(ctx context.Context) {
	bc, ok := m.run.(runner.BoardChecker)
	if !ok {
		return
	}
	type env struct{ res, id string }
	m.mu.Lock()
	var envs []env
	for _, r := range m.items {
		if !m.runningLocked(r) {
			continue
		}
		for i := range unitsOf(r) {
			envs = append(envs, env{r.ID, envID(r.ID, i)})
		}
	}
	m.mu.Unlock()
	failed := map[string]bool{}
	for _, e := range envs {
		if failed[e.res] {
			continue
		}
		err := bc.CheckBoards(ctx, e.id)
		var mm *runner.BoardMismatchError
		if !errors.As(err, &mm) {
			continue
		}
		failed[e.res] = true
		m.failBoardMismatch(ctx, e.res, mm)
	}
}

// failBoardMismatch ends active reservation id as rig-down for mm.
func (m *Manager) failBoardMismatch(ctx context.Context, id string, mm *runner.BoardMismatchError) {
	msg := ReasonRigDown + mm.Error()
	m.mu.Lock()
	v := m.viewLocked(id)
	m.mu.Unlock()
	if v == nil {
		return
	}
	log.Printf("boards: reservation %s failed: %s", id, msg)
	if err := m.Release(ctx, id, msg); err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v.State = api.StateReleased
	v.Message = msg
	v.Endpoint, v.Endpoints = nil, nil
	m.recordEndedLocked(v)
	m.cBoardMismatch++
}

// recordStartFailureLocked keeps r, whose start on unit failed, as an ended
// reservation with the reason, so that its client does not just find it gone. A board's
// tty that already belonged to another board counts as rig-down.
func (m *Manager) recordStartFailureLocked(r *api.Reservation, unit string, err error) {
	cp := *r
	ungrant(&cp)
	cp.State, cp.Position, cp.EtaSeconds = api.StateReleased, 0, nil
	cp.Message = "failed to start environment on " + m.host + " unit " + unit + ": " + runner.PublicReason(err)
	var mm *runner.BoardMismatchError
	if errors.As(err, &mm) {
		cp.Message = ReasonRigDown + mm.Error()
		m.cBoardMismatch++
	}
	m.recordEndedLocked(&cp)
}

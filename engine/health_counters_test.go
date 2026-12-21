package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// The advisor's health counters: holds ended, holds lost to lease expiry (only
// ACTIVE holds; a queued waiter expiring is a cancelled CI job, not rig stress),
// and held units dropping out of discovery (once per disappearance).
func TestHealthCounters(t *testing.T) {
	c := newClock()
	m, _ := leaseMgr(c, 5*time.Minute, "u0", "u1")
	ctx := context.Background()

	a := m.Reserve(ctx, req("a"))
	m.Reserve(ctx, req("b"))
	q := m.Reserve(ctx, req("q")) // queued
	if q.State != api.StateQueued {
		t.Fatalf("q should queue: %s", q.State)
	}
	m.Release(ctx, a.ID, "done")
	if s := m.Metrics(); s.HoldEnds != 1 || s.HoldsLost != 0 {
		t.Fatalf("after a release: %d/%d", s.HoldEnds, s.HoldsLost)
	}
	// b and q stop heartbeating (q was promoted onto u0 when a released).
	c.advance(6 * time.Minute)
	m.ReapExpired(ctx)
	if s := m.Metrics(); s.HoldEnds != 3 || s.HoldsLost != 2 {
		t.Fatalf("after reaping two active holds: %d/%d", s.HoldEnds, s.HoldsLost)
	}

	// Plain releases count as ended, not lost.
	x := m.Reserve(ctx, req("x"))
	y := m.Reserve(ctx, req("y"))
	z := m.Reserve(ctx, req("z")) // queued
	m.Release(ctx, x.ID, "done")
	m.Release(ctx, y.ID, "done")
	if zz, err := m.Get(z.ID); err != nil || zz.State != api.StateActive {
		t.Fatalf("z should be active: %+v %v", zz, err)
	}
	m.Release(ctx, z.ID, "done")
	if s := m.Metrics(); s.HoldEnds != 6 || s.HoldsLost != 2 {
		t.Fatalf("plain releases: %d/%d", s.HoldEnds, s.HoldsLost)
	}

	// A queued waiter that expires (a cancelled CI job) counts nowhere.
	p1 := m.Reserve(ctx, req("p1"))
	p2 := m.Reserve(ctx, req("p2"))
	w := m.Reserve(ctx, req("w"))
	c.advance(4 * time.Minute)
	if err := m.Heartbeat(p1.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Heartbeat(p2.ID); err != nil {
		t.Fatal(err)
	}
	c.advance(2 * time.Minute)
	m.ReapExpired(ctx)
	if _, err := m.Get(w.ID); err != ErrNotFound {
		t.Fatalf("w should be reaped: %v", err)
	}
	if s := m.Metrics(); s.HoldEnds != 6 || s.HoldsLost != 2 {
		t.Fatalf("a queued expiry is not a hold: %d/%d", s.HoldEnds, s.HoldsLost)
	}
	m.Release(ctx, p1.ID, "done")
	m.Release(ctx, p2.ID, "done")

	// Dropouts: a held unit missing from scans counts once, and again only after it
	// came back and vanished again. An idle unit vanishing is a removal, not a dropout.
	h := m.Reserve(ctx, api.ReserveRequest{Owner: "h", Unit: "u0"})
	if h.State != api.StateActive {
		t.Fatalf("h: %s", h.State)
	}
	u0, u1 := runner.Unit{Name: "u0"}, runner.Unit{Name: "u1"}
	m.SyncUnits(ctx, []runner.Unit{u1})
	m.SyncUnits(ctx, []runner.Unit{u1})
	if s := m.Metrics(); s.BusyDropouts != 1 {
		t.Fatalf("one disappearance: %d", s.BusyDropouts)
	}
	m.SyncUnits(ctx, []runner.Unit{u0, u1})
	m.SyncUnits(ctx, []runner.Unit{u1})
	if s := m.Metrics(); s.BusyDropouts != 2 {
		t.Fatalf("second disappearance: %d", s.BusyDropouts)
	}
	m.Release(ctx, h.ID, "done")
	m.SyncUnits(ctx, []runner.Unit{u0})
	if s := m.Metrics(); s.BusyDropouts != 2 || s.HoldEnds != 9 {
		t.Fatalf("idle unit removal is not a dropout: %d", s.BusyDropouts)
	}
}

// A suggestion is display only: it shows in Limits and Status and changes neither
// the live cap nor admission.
func TestSuggestedLimitsAreDisplayOnly(t *testing.T) {
	ctx := context.Background()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(fourUnits()), WithMaxConcurrent(2))
	var ids []string
	for _, o := range []string{"a", "b", "c", "d"} {
		ids = append(ids, m.Reserve(ctx, req(o)).ID)
	}
	m.SetSuggestedLimits(&api.SuggestedLimits{Mode: "advisory", MaxConcurrent: 4, Target: 4, Reasons: []string{"r"}})
	if a, q := states(t, m, ids...); a != 2 || q != 2 {
		t.Fatalf("a suggestion must not admit anything: %d/%d", a, q)
	}
	l := m.Limits()
	if l.MaxConcurrent != 2 || l.Source != api.LimitsSourceFlags || l.Suggested == nil || l.Suggested.MaxConcurrent != 4 {
		t.Fatalf("limits: %+v", l)
	}
	if st := m.Status(); st.Limits == nil || st.Limits.Suggested == nil || st.MaxConcurrent != 2 {
		t.Fatalf("status: %+v", st.Limits)
	}
	m.Release(ctx, ids[0], "done")
	if a, q := states(t, m, ids[1:]...); a != 2 || q != 1 {
		t.Fatalf("admission still follows the live cap: %d/%d", a, q)
	}
	m.SetSuggestedLimits(nil)
	if m.Limits().Suggested != nil {
		t.Fatal("nil clears the suggestion")
	}
}

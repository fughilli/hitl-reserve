package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/runner"
)

// fourC6 is rig-2's pool: four C6s, one of which (c6-11f914) falls off the bus.
func fourC6() []runner.Unit {
	var us []runner.Unit
	for _, n := range []string{"c6-fa0324", "c6-003f08", "c6-11f914", "c6-10ffcc"} {
		us = append(us, runner.Unit{Name: n, Type: "esp32c6", Kind: "usb",
			Components: []runner.Component{{Name: n, Type: "esp32c6", Kind: "usb"}}})
	}
	return us
}

func c6Gang(owner string, n int) api.ReserveRequest {
	return api.ReserveRequest{Owner: owner, SSHPublicKey: "k",
		Shape: &api.Shape{Members: []api.ShapeMember{{UnitType: "esp32c6", Count: n}}}}
}

// A known board kept by discovery after it left the bus (discovery/known.go) is
// probed like any board: its device is missing, so it is suspended and listed in
// /health and Status (what the CI verdict reads), with the reason and since when.
// A request pinned to it, and a gang that needs more boards than are up, fail as
// rig-down; a gang that still fits on the healthy boards does not.
func TestMissingKnownBoardIsSuspendedAndRigDownForWhatNeedsIt(t *testing.T) {
	clk := newClock()
	m := New("hitl-rig-2", time.Hour, newFakeRunner(), WithUnits(fourC6()), WithClock(clk.now),
		WithHealth(health.Thresholds{SuspendAfter: 2, ResumeAfter: 2}))
	fc := &fakeChecker{broken: map[string]string{
		"c6-11f914": "device /dev/serial/by-path/platform-xhci-hcd.1-usb-0:2.2:1.0 missing",
	}}
	mon := &health.Monitor{Target: m, Checker: fc}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		mon.Sweep(ctx)
		clk.advance(15 * time.Second)
	}
	if got := strings.Join(m.Health().SuspendedUnits, ","); got != "c6-11f914" {
		t.Fatalf("/health suspended_units = %q, want c6-11f914", got)
	}
	if got := strings.Join(m.Status().SuspendedUnits, ","); got != "c6-11f914" {
		t.Fatalf("status suspended = %q", got)
	}
	h := unitStatus(m, "c6-11f914").Health
	if !strings.Contains(h.Reason, "missing") || h.Since == nil {
		t.Fatalf("health lacks the missing reason / since: %+v", h)
	}

	pinned := m.Reserve(ctx, api.ReserveRequest{Owner: "ci-pin", SSHPublicKey: "k", Unit: "c6-11f914"})
	if pinned.State != api.StateReleased || !strings.HasPrefix(pinned.Message, ReasonRigDown) {
		t.Fatalf("request pinned to the missing board: %+v", pinned)
	}
	four := m.Reserve(ctx, c6Gang("mesh_4", 4))
	if four.State != api.StateReleased || four.Blocked != api.BlockedSuspended ||
		!strings.Contains(four.Message, "a 4-unit request with 3 units up") ||
		!strings.Contains(four.Message, "c6-11f914") {
		t.Fatalf("4-board gang with 3 boards up: %+v", four)
	}
	three := m.Reserve(ctx, c6Gang("mesh_3", 3))
	if three.State != api.StateActive {
		t.Fatalf("3-board gang should run on the 3 healthy boards: %+v", three)
	}
	if n := m.Metrics().HealthCounters.RigDownFailures; n != 2 {
		t.Fatalf("rig-down failures = %d, want 2", n)
	}
}

// A gang that waits for busy (not down) boards is not rig-down.
func TestGangWaitingForBusyBoardsIsNotRigDown(t *testing.T) {
	clk := newClock()
	m := New("hitl-rig-2", time.Hour, newFakeRunner(), WithUnits(fourC6()), WithClock(clk.now),
		WithHealth(health.Thresholds{SuspendAfter: 2, ResumeAfter: 2}))
	ctx := context.Background()
	one := m.Reserve(ctx, typed("ci-1", "esp32c6"))
	if one.State != api.StateActive {
		t.Fatalf("single: %+v", one)
	}
	four := m.Reserve(ctx, c6Gang("mesh_4", 4))
	if four.State != api.StateQueued || four.Blocked == api.BlockedSuspended {
		t.Fatalf("gang behind a busy board: %+v", four)
	}
}

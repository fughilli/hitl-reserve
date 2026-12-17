package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// A request no unit set on the host can serve must never spin the scheduler or
// hold up the queue, in any planner mode, and its client must be told (Blocked =
// no-unit, which the client turns into a prompt failure) rather than wait out its
// stall timeout.

func unservableModes() map[string]Option {
	return map[string]Option{
		PlannerOff:    WithPlanner(PlannerConfig{Mode: PlannerOff}),
		PlannerShadow: WithPlanner(PlannerConfig{Mode: PlannerShadow}),
		PlannerOn:     WithPlanner(PlannerConfig{Mode: PlannerOn}),
	}
}

func TestUnservableWaiterNeverHoldsTheQueue(t *testing.T) {
	for mode, opt := range unservableModes() {
		t.Run(mode, func(t *testing.T) {
			units, dom := rigBench()
			clk := newSimClock()
			m := New("h", time.Hour, newFakeRunner(), WithUnits(units), dom, WithClock(clk.now), opt)
			ctx := context.Background()
			busy := m.Reserve(ctx, gang("busy", 5, "")) // every board busy
			// Queued first, never servable: a type no unit has.
			sdr := m.Reserve(ctx, api.ReserveRequest{Owner: "sdr", SSHPublicKey: "k", UnitType: "hackrf"})
			later := m.Reserve(ctx, gang("mesh", 2, "rf"))
			if sdr.State != api.StateQueued || later.State != api.StateQueued {
				t.Fatalf("setup: %s %s", sdr.State, later.State)
			}
			if v, _ := m.Get(sdr.ID); v.Blocked != api.BlockedNoUnit || v.EtaSeconds != nil {
				t.Fatalf("unservable waiter: blocked=%q eta=%v", v.Blocked, v.EtaSeconds)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = m.Release(ctx, busy.ID, "done")
				m.Replan(ctx)
				_ = m.Schedule()
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("release/replan with an unservable waiter at the head did not return")
			}
			if v, _ := m.Get(later.ID); v.State != api.StateActive {
				t.Fatalf("the servable gang behind it must start, got %s", v.State)
			}
			for _, s := range m.Schedule().Slots {
				if s.ID == sdr.ID && len(s.Units) != 0 {
					t.Fatalf("an unservable request must have no planned slot: %+v", s)
				}
			}
			q := m.Quote(api.ReserveRequest{Owner: "q", SSHPublicKey: "k", UnitType: "hackrf"})
			if q.Feasible {
				t.Fatalf("quote for an unservable request = %+v", q)
			}
		})
	}
}

// A queued gang whose colocation group shrinks below its size (hot-unplug) can no
// longer be granted, although each member alone still has candidates: it must be
// reported Blocked=no-unit (it used to look like an ordinary waiter).
func TestShapeMadeUnservableByUnplugIsBlocked(t *testing.T) {
	for mode, opt := range unservableModes() {
		t.Run(mode, func(t *testing.T) {
			units, dom := rigBench()
			m := New("h", time.Hour, newFakeRunner(), WithUnits(units), dom, opt)
			ctx := context.Background()
			// Keep the gang queued: a-0 and all of rig b are busy.
			a0 := m.Reserve(ctx, pin("x", "a-0"))
			b := m.Reserve(ctx, gang("b", 2, "ap:b"))
			g := m.Reserve(ctx, gang("mesh", 3, "rf")) // only rig a has 3 boards
			if v, _ := m.Get(g.ID); v.State != api.StateQueued || v.Blocked != "" {
				t.Fatalf("servable gang: %+v", v)
			}
			// rig a's idle analyzer board is unplugged: no AP has 3 boards any more.
			var left []runner.Unit
			for _, u := range units {
				if u.Name != "a-la" {
					left = append(left, u)
				}
			}
			m.SyncUnits(ctx, left)
			v, _ := m.Get(g.ID)
			if v.State != api.StateQueued || v.Blocked != api.BlockedNoUnit || v.EtaSeconds != nil {
				t.Fatalf("gang of 3 with 2 boards left on any AP: state=%s blocked=%q eta=%v", v.State, v.Blocked, v.EtaSeconds)
			}
			// Releasing rig b does not help it, and nothing spins.
			_ = m.Release(ctx, b.ID, "done")
			m.Replan(ctx)
			if v, _ := m.Get(g.ID); v.State != api.StateQueued {
				t.Fatalf("unservable gang must not start: %s", v.State)
			}
			// It becomes an ordinary waiter again when the board returns, and starts.
			m.SyncUnits(ctx, units)
			if v, _ := m.Get(g.ID); v.Blocked != "" && v.State == api.StateQueued {
				t.Fatalf("board back: blocked=%q", v.Blocked)
			}
			_ = m.Release(ctx, a0.ID, "done")
			m.Replan(ctx)
			if v, _ := m.Get(g.ID); v.State != api.StateActive {
				t.Fatalf("gang should start once rig a has 3 free boards again, got %s", v.State)
			}
		})
	}
}

// The same for a queue restored over a smaller host (persist.go): the restored
// gang is blocked, and everything else restored still runs.
func TestRestoredUnservableShapeIsBlocked(t *testing.T) {
	dir := t.TempDir()
	units, dom := rigBench()
	ctx := context.Background()
	m := New("h", time.Hour, newFakeRunner(), WithUnits(units), dom, WithStateDir(dir))
	_ = m.Reserve(ctx, gang("hold", 5, ""))
	g := m.Reserve(ctx, gang("mesh", 3, "rf"))
	s := m.Reserve(ctx, req("single"))

	var small []runner.Unit
	for _, u := range units {
		if u.Name != "a-la" {
			small = append(small, u)
		}
	}
	m2 := New("h", time.Hour, newFakeRunner(), WithUnits(small), dom, WithStateDir(dir))
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := m2.Get(g.ID); v == nil || v.State != api.StateQueued || v.Blocked != api.BlockedNoUnit {
		t.Fatalf("restored gang that no longer fits: %+v", v)
	}
	if v, _ := m2.Get(s.ID); v == nil || v.State != api.StateActive {
		t.Fatalf("restored single should still start: %+v", v)
	}
}

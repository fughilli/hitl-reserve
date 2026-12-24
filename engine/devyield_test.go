package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

func c6s(n int) []runner.Unit {
	var out []runner.Unit
	for i := 0; i < n; i++ {
		out = append(out, c6("c6-"+string(rune('a'+i))))
	}
	return out
}

func prioGang(owner, class string, n int) api.ReserveRequest {
	r := gang(owner, n, "")
	r.Priority = class
	return r
}

func devC6(owner string) api.ReserveRequest { return prioTyped(owner, api.PriorityDev, "esp32c6") }

// The 2026-12-24 rig-2 case: a CI 3-board shape waits behind a running one with 2
// of 5 boards free; a dev single that arrives later must not take one of those 2
// (it would leave the shape short when the running one ends). Once the shape has
// started, the dev request gets the board that is left.
func TestBackfillGuardKeepsDevOffBoardsCIWaitsFor(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(5))
	ctx := context.Background()
	g0 := m.Reserve(ctx, prioGang("mesh-a", api.PriorityMergeQueue, 3))
	g1 := m.Reserve(ctx, prioGang("mesh-b", api.PriorityPRCI, 3))
	clk.advance(time.Minute)
	dev := m.Reserve(ctx, devC6("soak"))
	if state(t, m, g0.ID) != api.StateActive || state(t, m, g1.ID) != api.StateQueued {
		t.Fatalf("setup: want g0 active, g1 queued")
	}
	if s := state(t, m, dev.ID); s != api.StateQueued {
		t.Fatalf("dev single started (%s) on a board the queued CI shape needs", s)
	}
	mustRelease(t, m, g0.ID)
	if state(t, m, g1.ID) != api.StateActive {
		t.Fatal("the CI shape should start once the running one ends")
	}
	if state(t, m, dev.ID) != api.StateActive {
		t.Fatal("dev should take a board left over once no CI waits for it")
	}
}

// Without the guard (an empty list) the old greedy backfill is unchanged.
func TestBackfillGuardOff(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(5), WithBackfillGuard(nil))
	ctx := context.Background()
	m.Reserve(ctx, prioGang("mesh-a", api.PriorityMergeQueue, 3))
	m.Reserve(ctx, prioGang("mesh-b", api.PriorityPRCI, 3))
	clk.advance(time.Minute)
	dev := m.Reserve(ctx, devC6("soak"))
	if state(t, m, dev.ID) != api.StateActive {
		t.Fatal("with the guard off a dev single backfills a free board")
	}
}

// Only guarded classes are held back: a pr-ci single still backfills past a
// waiting merge-queue shape by default.
func TestBackfillGuardDefaultIsDevOnly(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(5))
	ctx := context.Background()
	m.Reserve(ctx, prioGang("mesh-a", api.PriorityMergeQueue, 3))
	m.Reserve(ctx, prioGang("mesh-b", api.PriorityMergeQueue, 3))
	clk.advance(time.Minute)
	ci := m.Reserve(ctx, prioTyped("single", api.PriorityPRCI, "esp32c6"))
	if state(t, m, ci.ID) != api.StateActive {
		t.Fatal("a pr-ci single should still backfill (guard default is dev only)")
	}
}

// A CI waiter that can never start on this host (a 6-board shape on 5 boards)
// does not hold dev back.
func TestBackfillGuardIgnoresUnfittableWaiter(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(5))
	ctx := context.Background()
	big := m.Reserve(ctx, prioGang("huge", api.PriorityPRCI, 6))
	clk.advance(time.Minute)
	dev := m.Reserve(ctx, devC6("soak"))
	if state(t, m, big.ID) != api.StateQueued {
		t.Fatal("setup: the 6-board shape should queue")
	}
	if state(t, m, dev.ID) != api.StateActive {
		t.Fatal("an unfittable CI waiter must not block dev")
	}
}

// Aging still bounds dev's wait: a dev waiter whose virtual arrival is ahead of
// the CI shape's is not skipping it, so it starts; one behind it waits.
func TestBackfillGuardRespectsAging(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ciAfter  time.Duration // CI shape arrives this long after the dev waiter
		devStart bool
	}{
		{"dev aged ahead of CI", 50 * time.Minute, true}, // dev 0+60 < CI 50+20
		{"CI ahead of dev", 10 * time.Minute, false},     // CI 10+20 < dev 0+60
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, clk := newPrioManager(t, c6s(3))
			ctx := context.Background()
			var holds []string
			for _, o := range []string{"h0", "h1", "h2"} {
				holds = append(holds, m.Reserve(ctx, prioTyped(o, api.PriorityPRCI, "esp32c6")).ID)
			}
			dev := m.Reserve(ctx, devC6("soak"))
			clk.advance(tc.ciAfter)
			ci := m.Reserve(ctx, prioGang("mesh", api.PriorityPRCI, 3))
			mustRelease(t, m, holds[0])
			if got := state(t, m, dev.ID) == api.StateActive; got != tc.devStart {
				t.Fatalf("dev active = %v, want %v", got, tc.devStart)
			}
			if state(t, m, ci.ID) != api.StateQueued {
				t.Fatal("the CI shape cannot fit on one free board")
			}
		})
	}
}

// The 06:1x case: a dev soak took every board of an idle rig. With a dev hold
// limit, once the soak has run past it and a CI shape has waited DevYieldWait,
// the reaper releases exactly the dev holds the shape needs, and it starts.
func TestDevHoldLimitYieldsToWaitingCI(t *testing.T) {
	m, fr, clk := newPrioManager(t, c6s(4), WithDevHoldLimit(30*time.Minute))
	ctx := context.Background()
	var devs []string
	for i := 0; i < 4; i++ {
		devs = append(devs, m.Reserve(ctx, devC6("soak")).ID)
	}
	clk.advance(time.Minute)
	ci := m.Reserve(ctx, prioGang("mesh", api.PriorityPRCI, 3))

	clk.advance(20 * time.Minute) // CI waited 20 min, dev held 21: under the limit
	m.ReapExpired(ctx)
	for _, id := range devs {
		if state(t, m, id) != api.StateActive {
			t.Fatalf("dev hold %s released before the limit", id)
		}
	}
	clk.advance(10 * time.Minute) // dev held 31 min
	m.ReapExpired(ctx)
	if state(t, m, ci.ID) != api.StateActive {
		t.Fatal("the CI shape should start on the boards the over-limit dev holds freed")
	}
	left := 0
	for _, id := range devs {
		if state(t, m, id) == api.StateActive {
			left++
		} else if !fr.stopped[id] {
			t.Fatalf("released dev hold %s was not torn down", id)
		}
	}
	if left != 1 {
		t.Fatalf("%d dev holds left, want 1 (only the 3 the shape needs yield)", left)
	}
	if got := m.cDevYields; got != 3 {
		t.Fatalf("cDevYields = %d, want 3", got)
	}
}

// Off by default: no limit, no release, however long CI waits.
func TestDevHoldLimitOffByDefault(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(2))
	ctx := context.Background()
	a := m.Reserve(ctx, devC6("soak"))
	b := m.Reserve(ctx, devC6("soak"))
	ci := m.Reserve(ctx, prioTyped("ci", api.PriorityPRCI, "esp32c6"))
	clk.advance(5 * time.Hour)
	m.ReapExpired(ctx)
	if state(t, m, a.ID) != api.StateActive || state(t, m, b.ID) != api.StateActive || state(t, m, ci.ID) != api.StateQueued {
		t.Fatal("without --dev-hold-limit an active hold is never ended")
	}
}

// Nobody yields when it would not let the CI waiter start: here the shape needs 3
// boards and only 2 are held by over-limit dev work (the others by CI). Nor does
// a dev hold under the limit, nor one a short CI wait asks for.
func TestDevHoldLimitOnlyWhenItLetsCIStart(t *testing.T) {
	m, _, clk := newPrioManager(t, c6s(4), WithDevHoldLimit(30*time.Minute))
	ctx := context.Background()
	d0 := m.Reserve(ctx, devC6("soak"))
	d1 := m.Reserve(ctx, devC6("soak"))
	m.Reserve(ctx, prioTyped("ci-0", api.PriorityPRCI, "esp32c6"))
	m.Reserve(ctx, prioTyped("ci-1", api.PriorityPRCI, "esp32c6"))
	ci := m.Reserve(ctx, prioGang("mesh", api.PriorityPRCI, 3))
	clk.advance(2 * time.Hour)
	m.ReapExpired(ctx)
	if state(t, m, d0.ID) != api.StateActive || state(t, m, d1.ID) != api.StateActive {
		t.Fatal("dev holds released although freeing them cannot start the CI shape")
	}
	if state(t, m, ci.ID) != api.StateQueued {
		t.Fatal("setup: the CI shape should still wait")
	}

	// A single CI waiter that queued only 5 min ago: under DevYieldWait.
	m2, _, clk2 := newPrioManager(t, c6s(1), WithDevHoldLimit(30*time.Minute))
	d := m2.Reserve(ctx, devC6("soak"))
	clk2.advance(time.Hour)
	c := m2.Reserve(ctx, prioTyped("ci", api.PriorityPRCI, "esp32c6"))
	clk2.advance(5 * time.Minute)
	m2.ReapExpired(ctx)
	if state(t, m2, d.ID) != api.StateActive || state(t, m2, c.ID) != api.StateQueued {
		t.Fatal("a CI waiter under DevYieldWait must not end a dev hold")
	}
	clk2.advance(6 * time.Minute)
	m2.ReapExpired(ctx)
	if state(t, m2, c.ID) != api.StateActive {
		t.Fatal("after DevYieldWait the over-limit dev hold yields")
	}
}

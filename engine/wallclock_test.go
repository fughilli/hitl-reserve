package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// tickingClock advances on every read, like a wall clock: any code that plans at
// one instant and compares against another read sees the difference.
type tickingClock struct{ t time.Time }

func (c *tickingClock) now() time.Time { c.t = c.t.Add(time.Microsecond); return c.t }

// Regression: with a real clock, planner=on never started anything. Placement read
// "now", then planned at a later read, so every slot planned to start "now" looked
// a few ns in the future. The frozen test clocks hid it.
func TestPlannerOnStartsWithATickingClock(t *testing.T) {
	units, dom := rigBench()
	clk := &tickingClock{t: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)}
	m := New("h", time.Hour, newFakeRunner(), WithUnits(units), dom, WithClock(clk.now),
		WithPlanner(PlannerConfig{Mode: PlannerOn}))
	ctx := context.Background()
	s := m.Reserve(ctx, req("single"))
	if s.State != api.StateActive {
		t.Fatalf("a single on an idle host must start at once, got %s", s.State)
	}
	g := m.Reserve(ctx, gang("mesh", 2, "rf"))
	if g.State != api.StateActive {
		t.Fatalf("a gang with free boards must start at once, got %s", g.State)
	}
	q := m.Quote(gang("q", 2, "rf"))
	if q.StartSeconds == nil || *q.StartSeconds != 0 {
		t.Fatalf("a quote that fits now must say 0 s, got %v", q.StartSeconds)
	}
}

// The type-mean fallback estimate is floored like the per-key ones: a hold of a
// few ms (a test, an aborted run) must not plan the next request for a few ms.
func TestFallbackEstimateIsFloored(t *testing.T) {
	m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithDefaultHold(time.Millisecond),
		WithPlanner(PlannerConfig{Mode: PlannerShadow}))
	m.mu.Lock()
	defer m.mu.Unlock()
	if got := m.estimateLocked(&api.Reservation{ID: "x", UnitType: "esp32c6"}); got != minEstimate {
		t.Fatalf("floored fallback estimate = %s, want %s", got, minEstimate)
	}
}

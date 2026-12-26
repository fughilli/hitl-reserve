package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

type simClock struct{ t time.Time }

func (c *simClock) now() time.Time          { return c.t }
func (c *simClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newSimClock() *simClock { return &simClock{t: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)} }

func plannerOn(after time.Duration) Option {
	return WithPlanner(PlannerConfig{Mode: PlannerOn, ReserveAfter: after, ScarcePenalty: DefaultScarcePenalty})
}

func expect(r api.ReserveRequest, secs int) api.ReserveRequest {
	if r.Shape == nil {
		r.Shape = &api.Shape{Members: []api.ShapeMember{{Unit: r.Unit, UnitType: r.UnitType, RequireCaps: r.RequireCaps}}}
		r.Unit, r.UnitType, r.RequireCaps = "", "", nil
	}
	r.Shape.ExpectedSeconds = secs
	return r
}

func three() []runner.Unit { return []runner.Unit{c6("u0"), c6("u1"), c6("u2")} }

// The starvation case the planner exists for: a stream of single jobs keeps at least
// one of three boards busy, so a greedy engine never has three free at once.
func TestPlannerGangNotStarvedBySingles(t *testing.T) {
	run := func(opt Option) time.Duration {
		clk := newSimClock()
		m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now), opt)
		ctx := context.Background()
		// Staggered singles: one ends every 5 min, each replaced by a fresh one.
		var live []string
		for i := 0; i < 3; i++ {
			r := m.Reserve(ctx, expect(req("s"), 900))
			live = append(live, r.ID)
			clk.advance(5 * time.Minute)
		}
		g := m.Reserve(ctx, expect(gang("mesh", 3, ""), 600))
		created := clk.now()
		for step := 0; step < 40; step++ {
			// The oldest single ends; a new one arrives at once.
			_ = m.Release(ctx, live[0], "done")
			live = live[1:]
			if v, _ := m.Get(g.ID); v.State == api.StateActive {
				return clk.now().Sub(created)
			}
			n := m.Reserve(ctx, expect(req("s"), 900))
			if n.State == api.StateActive {
				live = append(live, n.ID)
			} else {
				live = append(live, n.ID) // queued behind the gang; will start later
			}
			clk.advance(5 * time.Minute)
			m.Replan(ctx)
			if v, _ := m.Get(g.ID); v.State == api.StateActive {
				return clk.now().Sub(created)
			}
		}
		return -1
	}
	if w := run(WithPlanner(PlannerConfig{Mode: PlannerOff})); w != -1 {
		t.Fatalf("greedy should starve the gang in this pattern, but it started after %s", w)
	}
	w := run(plannerOn(0))
	if w < 0 || w > 15*time.Minute {
		t.Fatalf("planner: gang should start once the 3 running singles drain (<=15 min), got %s", w)
	}
}

// Conservative backfill: a short job may start in front of a binding gang slot only
// if it ends before the slot; a long one must wait.
func TestPlannerBackfillOnlyIntoHoles(t *testing.T) {
	clk := newSimClock()
	m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now), plannerOn(0))
	ctx := context.Background()
	a := m.Reserve(ctx, expect(req("a"), 1200)) // ends in 20 min
	g := m.Reserve(ctx, expect(gang("mesh", 3, ""), 600))
	if g.State != api.StateQueued {
		t.Fatal("gang must wait for u-a")
	}
	short := m.Reserve(ctx, expect(req("short"), 600)) // fits before the gang's slot
	long := m.Reserve(ctx, expect(req("long"), 3600))  // would delay the gang
	if short.State != api.StateActive {
		t.Fatalf("a job that ends before the gang's slot should backfill, got %s", short.State)
	}
	if long.State != api.StateQueued {
		t.Fatalf("a job that would push the gang's slot back must wait, got %s", long.State)
	}
	sch := m.Schedule()
	var gs *api.ScheduleSlot
	for i := range sch.Slots {
		if sch.Slots[i].ID == g.ID {
			gs = &sch.Slots[i]
		}
		if sch.Slots[i].ID == short.ID && !sch.Slots[i].Running {
			t.Fatal("backfilled job should be running")
		}
	}
	if gs == nil || !gs.Binding || len(gs.Units) != 3 || !gs.Start.Equal(clk.now().Add(20*time.Minute)) {
		t.Fatalf("gang slot = %+v", gs)
	}
	_ = a
	// The planned long job's slot is after the gang.
	for _, s := range sch.Slots {
		if s.ID == long.ID && s.Start.Before(gs.End) {
			t.Fatalf("long job planned before the gang ends: %+v", s)
		}
	}
}

// reserve-after: a young gang's slot is an ETA, so singles keep flowing; once it has
// waited reserve_after it becomes binding and the boards are kept for it.
func TestPlannerReserveAfter(t *testing.T) {
	clk := newSimClock()
	m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now), plannerOn(30*time.Minute))
	ctx := context.Background()
	_ = m.Reserve(ctx, expect(req("a"), 1200))
	g := m.Reserve(ctx, expect(gang("mesh", 3, ""), 600))
	long := m.Reserve(ctx, expect(req("long"), 3600))
	if long.State != api.StateActive {
		t.Fatalf("young (non-binding) gang must not hold boards back, got %s", long.State)
	}
	for _, s := range m.Schedule().Slots {
		if s.ID == g.ID && s.Binding {
			t.Fatal("gang slot should not be binding yet")
		}
	}
	clk.advance(31 * time.Minute)
	late := m.Reserve(ctx, expect(req("late"), 3600))
	// The first single (20 min) has ended in the plan's view; a long newcomer must
	// not take the freed board in front of the now-binding gang.
	m.Replan(ctx)
	if v, _ := m.Get(late.ID); v.State == api.StateActive {
		t.Fatal("binding gang slot must keep boards back from a long newcomer")
	}
	found := false
	for _, s := range m.Schedule().Slots {
		if s.ID == g.ID {
			found = s.Binding
		}
	}
	if !found {
		t.Fatal("gang slot should be binding after reserve_after")
	}
}

// scarce-first: when the analyzer board frees up, a queued analyzer job gets it even
// though a plain job queued first (greedy FIFO hands it to the plain job).
func TestPlannerScarceFirst(t *testing.T) {
	run := func(opt Option) (plainUnit string, laState api.State) {
		clk := newSimClock()
		units := []runner.Unit{c6("p0"), c6("la", "logic-analyzer-led-strip")}
		m := New("h", time.Hour, newFakeRunner(), WithUnits(units), WithClock(clk.now), opt)
		ctx := context.Background()
		_ = m.Reserve(ctx, expect(api.ReserveRequest{Owner: "x", SSHPublicKey: "k", Unit: "p0"}, 300))
		hold := m.Reserve(ctx, expect(api.ReserveRequest{Owner: "h", SSHPublicKey: "k", Unit: "la"}, 300))
		plain := m.Reserve(ctx, expect(req("plain"), 600))
		laJob := m.Reserve(ctx, expect(api.ReserveRequest{Owner: "la", SSHPublicKey: "k",
			RequireCaps: []string{"logic-analyzer-led-strip"}}, 600))
		_ = m.Release(ctx, hold.ID, "done")
		pv, _ := m.Get(plain.ID)
		lv, _ := m.Get(laJob.ID)
		return pv.Unit, lv.State
	}
	if u, st := run(WithPlanner(PlannerConfig{Mode: PlannerOff})); u != "la" || st != api.StateQueued {
		t.Fatalf("greedy baseline: plain job takes the analyzer board (got %q, analyzer job %s)", u, st)
	}
	if u, st := run(plannerOn(0)); u != "" || st != api.StateActive {
		t.Fatalf("scarce-first: analyzer job gets the analyzer board, plain waits (got plain on %q, analyzer job %s)", u, st)
	}
}

func TestQuoteDoesNotQueue(t *testing.T) {
	clk := newSimClock()
	m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now),
		WithPlanner(PlannerConfig{Mode: PlannerShadow}))
	ctx := context.Background()
	_ = m.Reserve(ctx, expect(req("a"), 1200))
	q := m.Quote(expect(gang("mesh", 3, ""), 600))
	if !q.Feasible || q.StartSeconds == nil || *q.StartSeconds != 1200 || len(q.Units) != 3 || q.EstimateSeconds != 600 {
		t.Fatalf("quote = %+v", q)
	}
	q2 := m.Quote(expect(req("b"), 60))
	if q2.StartSeconds == nil || *q2.StartSeconds != 0 {
		t.Fatalf("a single fits now: %+v", q2)
	}
	if m.Status().QueueLength != 0 || len(m.members) != 1 {
		t.Fatalf("quote left state behind: queue=%d members=%d", m.Status().QueueLength, len(m.members))
	}
	bad := m.Quote(gang("x", 4, ""))
	if bad.Feasible || bad.Reason == "" {
		t.Fatalf("4 boards on a 3-board host: %+v", bad)
	}
}

func TestShadowKeepsGreedyPlacement(t *testing.T) {
	run := func(mode string) []string {
		clk := newSimClock()
		m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now),
			WithPlanner(PlannerConfig{Mode: mode, ReserveAfter: 0}))
		ctx := context.Background()
		var states []string
		_ = m.Reserve(ctx, expect(req("a"), 1200))
		g := m.Reserve(ctx, expect(gang("mesh", 3, ""), 600))
		l := m.Reserve(ctx, expect(req("long"), 3600))
		states = append(states, string(g.State), string(l.State))
		return states
	}
	off, shadow := run(PlannerOff), run(PlannerShadow)
	if strings.Join(off, ",") != strings.Join(shadow, ",") {
		t.Fatalf("shadow changed placement: off=%v shadow=%v", off, shadow)
	}
	if on := run(PlannerOn); on[1] != string(api.StateQueued) {
		t.Fatalf("sanity: planner on should hold the long job back, got %v", on)
	}
}

func TestEstimatesLearnPerKey(t *testing.T) {
	clk := newSimClock()
	m := New("h", time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now),
		WithPlanner(PlannerConfig{Mode: PlannerShadow}))
	ctx := context.Background()
	for _, d := range []time.Duration{2, 4, 6, 8, 10} {
		r := req("ci@host-a")
		r.EstimateKey = "mesh_gang_test"
		v := m.Reserve(ctx, r)
		clk.advance(d * time.Minute)
		_ = m.Release(ctx, v.ID, "done")
	}
	r := req("ci@host-b")
	r.EstimateKey = "mesh_gang_test"
	v := m.Reserve(ctx, r)
	m.mu.Lock()
	got := m.estimateLocked(m.items[0])
	m.mu.Unlock()
	if got != 8*time.Minute {
		t.Fatalf("p75 of 2,4,6,8,10 min = 8 min, got %s", got)
	}
	_ = v
	// Owner without @host shares history across hosts.
	o := req("ci@host-c")
	m.mu.Lock()
	keys := m.estimateKeys(&api.Reservation{ID: "x", Owner: o.Owner})
	m.mu.Unlock()
	if !strings.HasPrefix(keys[0], "o:ci|") {
		t.Fatalf("owner key should drop @host: %v", keys)
	}
}

func TestOverrunExtendsPlan(t *testing.T) {
	clk := newSimClock()
	m := New("h", time.Hour, newFakeRunner(), WithUnits([]runner.Unit{c6("u0")}), WithClock(clk.now),
		WithPlanner(PlannerConfig{Mode: PlannerShadow}))
	ctx := context.Background()
	_ = m.Reserve(ctx, expect(req("a"), 600))
	clk.advance(20 * time.Minute) // 10 min past its estimate
	sch := m.Schedule()
	if got := sch.Slots[0].End.Sub(clk.now()); got != 2*time.Minute+30*time.Second {
		t.Fatalf("overrunning job: plan end = now + 25%% of estimate (2m30s), got %s", got)
	}
}

func TestScheduleFrame(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s := api.Schedule{GeneratedAt: now, Units: []api.ScheduleUnit{{Name: "u0"}, {Name: "u1"}}, Slots: []api.ScheduleSlot{
		{ID: "a", Owner: "x", Shape: "esp32c6", Units: []string{"u0"}, Start: now.Add(-time.Minute), End: now.Add(10 * time.Minute), Running: true},
		{ID: "g", Owner: "mesh", Shape: "2×esp32c6 within rf", Units: []string{"u0", "u1"}, Start: now.Add(10 * time.Minute), End: now.Add(20 * time.Minute), Binding: true},
	}}
	rows := ScheduleFrame(s, map[string]string{"u0": "ap:a"})
	if len(rows) != 3 {
		t.Fatalf("rows at now, +10, +20 min: %v", rows)
	}
	if rows[0]["ap:a · u0"] != "esp32c6 x #a" || rows[0]["u1"] != nil {
		t.Fatalf("row 0 = %v", rows[0])
	}
	want := "2×esp32c6 within rf mesh #g (planned, binding)"
	if rows[1]["ap:a · u0"] != want || rows[1]["u1"] != want {
		t.Fatalf("row 1 = %v", rows[1])
	}
	if rows[2]["ap:a · u0"] != nil || rows[2]["u1"] != nil {
		t.Fatalf("row 2 should be free: %v", rows[2])
	}
}

func TestStatusAdvertisesQuote(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits(three()), WithPlanner(PlannerConfig{Mode: PlannerShadow}))
	if f := m.Status().Features; len(f) != 2 || f[1] != "quote" {
		t.Fatalf("features = %v", f)
	}
}

// rig-2, 2026-12-26 (train 1226-462): 3-board gangs waited 104 min on a 4-board rig with
// a 5-min reserve while 59 younger jobs started on their boards. A binding slot only
// reserved [start, end): each board that freed before the slot's start (the last
// running hold's EXPECTED end) was a hole a younger job could take if its estimate
// fitted, and any of those that overran pushed the slot back. Once a gang has waited
// reserve_after, every board of its slot is held from the moment it frees up.
func TestPlannerWaitedGangHoldsBoardsAsTheyFree(t *testing.T) {
	type result struct {
		youngStarted bool
		gangWait     time.Duration
	}
	run := func(fixed bool) result {
		clk := newSimClock()
		m := New("h", 4*time.Hour, newFakeRunner(), WithUnits(three()), WithClock(clk.now), plannerOn(5*time.Minute))
		if !fixed {
			m.planCfg.HoldNoBoards = true // the old rule, for contrast
		}
		ctx := context.Background()
		// The three boards free one at a time: +2, +4 and +10 min (estimates exact).
		// Pinned, so each hold learns under its own shape key and the estimates stay
		// as declared.
		pin := func(owner, unit string, secs int) *api.Reservation {
			r := req(owner)
			r.Unit = unit
			return m.Reserve(ctx, expect(r, secs))
		}
		a := pin("a", "u0", 120)
		b := pin("b", "u1", 240)
		c := pin("c", "u2", 600)
		g := m.Reserve(ctx, expect(gang("mesh_apply_at_skew", 3, ""), 330))
		created := clk.now()
		// u-a frees at +2 min; the gang has not waited reserve_after yet.
		clk.advance(2 * time.Minute)
		_ = m.Release(ctx, a.ID, "done")
		// u-b frees at +6 min (b overran); the gang has now waited 6 min > 5 min.
		clk.advance(4 * time.Minute)
		_ = m.Release(ctx, b.ID, "done")
		// A younger single whose 3-min estimate fits before the gang's slot (+10).
		y := m.Reserve(ctx, expect(req("young"), 180))
		res := result{}
		if v, _ := m.Get(y.ID); v.State == api.StateActive {
			res.youngStarted = true
		}
		// c ends on time at +10; the young job (if it started) overruns to +13.
		clk.advance(4 * time.Minute)
		_ = m.Release(ctx, c.ID, "done")
		m.Replan(ctx)
		if v, _ := m.Get(g.ID); v.State == api.StateActive {
			res.gangWait = clk.now().Sub(created)
			return res
		}
		clk.advance(3 * time.Minute)
		_ = m.Release(ctx, y.ID, "done")
		m.Replan(ctx)
		if v, _ := m.Get(g.ID); v.State == api.StateActive {
			res.gangWait = clk.now().Sub(created)
		}
		return res
	}
	old := run(false)
	if !old.youngStarted || old.gangWait != 13*time.Minute {
		t.Fatalf("contrast (old rule): want the young job to backfill and the gang to start at +13 min, got %+v", old)
	}
	got := run(true)
	if got.youngStarted {
		t.Fatal("a board the waited gang's slot needs went to a younger job")
	}
	if got.gangWait != 10*time.Minute {
		t.Fatalf("waited gang should start the moment its last board frees (+10 min), got %s", got.gangWait)
	}
}

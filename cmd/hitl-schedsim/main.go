// Command hitl-schedsim replays a job trace (tools/schedsim/trace.py output)
// through the REAL engine (package engine) with a simulated clock and a no-op
// runner, and prints per-shape queue-wait statistics in the same JSON shape as
// tools/schedsim/sim.py, so the Go engine can be checked against the Python model.
//
// One engine holds every unit of the fleet file, with its colocation domains, so
// the replay is the engine's own placement over the whole fleet (the analogue of
// sim.py --policy atomic until the planner lands). Gangs are shaped requests
// colocated within an "rf" domain; single jobs are plain requests.
//
// Usage: hitl-schedsim -trace trace.json -fleet fleet.json [-json out.json]
package main

import (
	"container/heap"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/runner"
)

// Job is one trace job (see tools/schedsim/trace.py).
type Job struct {
	ID        string   `json:"id"`
	Owner     string   `json:"owner"`
	Prio      string   `json:"prio"`
	Arrival   float64  `json:"arrival"`
	N         int      `json:"n"`
	Type      string   `json:"type"`
	Caps      []string `json:"caps"`
	Pins      []string `json:"pins"`
	Coloc     string   `json:"coloc"`
	Work      float64  `json:"work"`
	DeadLease bool     `json:"dead_lease"`
}

// Trace is the trace file.
type Trace struct {
	T0   float64 `json:"t0"`
	Jobs []Job   `json:"jobs"`
}

// FleetUnit / Fleet mirror tools/schedsim/fleet-*.json.
type FleetUnit struct {
	Name    string   `json:"name"`
	Host    string   `json:"host"`
	Type    string   `json:"type"`
	PinOnly bool     `json:"pin_only"`
	Domains []string `json:"domains"`
	Caps    []string `json:"caps"`
}

type Fleet struct {
	Domains map[string]api.DomainInfo `json:"domains"`
	Units   []FleetUnit               `json:"units"`
}

// ShapeStats / Metrics mirror sim.py's metrics JSON.
type ShapeStats struct {
	Jobs     int     `json:"jobs"`
	WaitP50  float64 `json:"wait_p50"`
	WaitP90  float64 `json:"wait_p90"`
	WaitP99  float64 `json:"wait_p99"`
	WaitMax  float64 `json:"wait_max"`
	Over1h   int     `json:"over_1h"`
	IdleHeld float64 `json:"idle_held"`
}

type Metrics struct {
	Policy         string                `json:"policy"`
	Jobs           int                   `json:"jobs"`
	Unstarted      int                   `json:"unstarted"`
	MakespanH      float64               `json:"makespan_h"`
	C6BusyUtil     float64               `json:"c6_busy_util"`
	IdleHeldBoardS float64               `json:"idle_held_board_s"`
	WaitAllP50     float64               `json:"wait_all_p50"`
	WaitAllP90     float64               `json:"wait_all_p90"`
	WaitAllMax     float64               `json:"wait_all_max"`
	Shapes         map[string]ShapeStats `json:"shapes"`
	// Plan slip (shadow/on): grants with a planned start and their mean slip.
	SlipGrants uint64  `json:"slip_grants,omitempty"`
	SlipMeanS  float64 `json:"slip_mean_s,omitempty"`
}

// ShapeOf is sim.py's shape_of.
func ShapeOf(j Job) string {
	switch {
	case j.N > 1 && len(j.Pins) > 0:
		return fmt.Sprintf("gang x%d pinned", j.N)
	case j.N > 1:
		return fmt.Sprintf("gang x%d", j.N)
	case j.Type == "led-mapper-pi":
		return "pi"
	case contains(j.Caps, "logic-analyzer-led-strip"):
		return "c6 + analyzer"
	case len(j.Pins) > 0:
		return "c6 pinned"
	}
	return "c6 x1"
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// Request builds the reservation request a job makes.
func Request(j Job) api.ReserveRequest {
	r := api.ReserveRequest{Owner: j.Owner, SSHPublicKey: "ssh-ed25519 AAAA replay", Priority: j.Prio}
	if j.N <= 1 {
		if len(j.Pins) > 0 {
			r.Unit = j.Pins[0]
		} else {
			r.UnitType, r.RequireCaps = j.Type, j.Caps
		}
		return r
	}
	sh := &api.Shape{}
	if len(j.Pins) > 0 {
		for _, p := range j.Pins {
			sh.Members = append(sh.Members, api.ShapeMember{Unit: p})
		}
	} else {
		sh.Members = []api.ShapeMember{{UnitType: j.Type, RequireCaps: j.Caps, Count: j.N}}
	}
	if j.Coloc != "" && j.Coloc != "any" {
		sh.Colocation = &api.Colocation{Within: "rf"}
	}
	r.Shape = sh
	return r
}

type nopRunner struct{}

func (nopRunner) Start(_ context.Context, id, _, _ string, u runner.Unit) (*api.Endpoint, error) {
	return &api.Endpoint{Host: u.Name, Port: 22}, nil
}
func (nopRunner) Stop(context.Context, string) error { return nil }
func (nopRunner) Cleanup(context.Context) error      { return nil }

type event struct {
	t   float64
	seq int
	job int    // arrival: job index; finish: -1
	rid string // finish: reservation id
}

type evq []event

func (q evq) Len() int { return len(q) }
func (q evq) Less(i, j int) bool {
	if q[i].t != q[j].t {
		return q[i].t < q[j].t
	}
	return q[i].seq < q[j].seq
}
func (q evq) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *evq) Push(x any)   { *q = append(*q, x.(event)) }
func (q *evq) Pop() any     { o := *q; x := o[len(o)-1]; *q = o[:len(o)-1]; return x }

// Options configure a replay.
type Options struct {
	Planner engine.PlannerConfig
	// Tick is the simulated interval of the daemon's periodic Replan (the reaper
	// ticker, 15 s); 0 = only on events.
	Tick float64
}

// Replay runs the trace through one engine over the fleet and returns metrics.
func Replay(tr Trace, fl Fleet) (Metrics, error) { return ReplayWith(tr, fl, Options{}) }

// ReplayWith is Replay with planner options.
func ReplayWith(tr Trace, fl Fleet, o Options) (Metrics, error) {
	var units []runner.Unit
	for _, fu := range fl.Units {
		units = append(units, runner.Unit{Name: fu.Name, Type: fu.Type, PinOnly: fu.PinOnly, Capabilities: fu.Caps,
			Domains: fu.Domains, Components: []runner.Component{{Name: fu.Name}}})
	}
	now := tr.T0
	clock := func() time.Time { return time.Unix(0, int64(now*1e9)).UTC() }
	m := engine.New("replay", 1e6*time.Hour, nopRunner{}, engine.WithUnits(units),
		engine.WithDomains(fl.Domains, nil), engine.WithClock(clock), engine.WithPlanner(o.Planner))
	ctx := context.Background()

	q := &evq{}
	seq := 0
	for i, j := range tr.Jobs {
		seq++
		heap.Push(q, event{t: j.Arrival, seq: seq, job: i})
	}
	if o.Tick > 0 && len(tr.Jobs) > 0 {
		seq++
		heap.Push(q, event{t: tr.Jobs[0].Arrival + o.Tick, seq: seq, job: -2})
	}
	pending := map[string]int{} // reservation id -> job index (queued)
	jobOf := map[string]int{}
	start := make([]float64, len(tr.Jobs))
	for i := range start {
		start[i] = math.NaN()
	}
	held := map[string]float64{} // unit -> busy seconds
	c6 := map[string]bool{}
	for _, u := range fl.Units {
		if u.Type == "esp32c6" {
			c6[u.Name] = true
		}
	}
	unitsHeld := map[string][]string{}
	end := tr.T0
	scan := func() {
		for rid, ji := range pending {
			r, err := m.Get(rid)
			if err != nil {
				delete(pending, rid)
				continue
			}
			if r.State != api.StateActive {
				continue
			}
			delete(pending, rid)
			start[ji] = now
			us := r.Units
			if len(us) == 0 {
				us = []string{r.Unit}
			}
			unitsHeld[rid] = us
			seq++
			heap.Push(q, event{t: now + tr.Jobs[ji].Work, seq: seq, job: -1, rid: rid})
		}
	}
	for q.Len() > 0 {
		ev := heap.Pop(q).(event)
		now = ev.t
		if ev.job == -2 {
			// Periodic replan; keep ticking only while there is other work left.
			m.Replan(ctx)
			scan()
			if len(pending) > 0 || q.Len() > 0 {
				seq++
				heap.Push(q, event{t: now + o.Tick, seq: seq, job: -2})
			}
			continue
		}
		if ev.job >= 0 {
			j := tr.Jobs[ev.job]
			req := Request(j)
			if req.Shape != nil {
				if err := m.Feasible(req); err != nil {
					log.Printf("job %s infeasible: %v", j.ID, err)
					continue
				}
			}
			r := m.Reserve(ctx, req)
			if r.State == api.StateReleased {
				log.Printf("job %s released at reserve: %s", j.ID, r.Message)
				continue
			}
			pending[r.ID] = ev.job
			jobOf[r.ID] = ev.job
		} else {
			for _, u := range unitsHeld[ev.rid] {
				if c6[u] {
					held[u] += tr.Jobs[jobOf[ev.rid]].Work
				}
			}
			if now > end {
				end = now
			}
			if err := m.Release(ctx, ev.rid, "released by holder"); err != nil {
				return Metrics{}, err
			}
		}
		scan()
	}

	met := Metrics{Policy: "go-engine/" + m.PlannerMode(), Shapes: map[string]ShapeStats{}}
	sl := m.Metrics().Slip
	met.SlipGrants = sl.Count
	if sl.Count > 0 {
		met.SlipMeanS = sl.Sum / float64(sl.Count)
	}
	by := map[string][]float64{}
	var all []float64
	for i, j := range tr.Jobs {
		if math.IsNaN(start[i]) {
			met.Unstarted++
			continue
		}
		w := start[i] - j.Arrival
		by[ShapeOf(j)] = append(by[ShapeOf(j)], w)
		all = append(all, w)
	}
	met.Jobs = len(all)
	for s, ws := range by {
		st := ShapeStats{Jobs: len(ws), WaitP50: pct(ws, 50), WaitP90: pct(ws, 90), WaitP99: pct(ws, 99), WaitMax: pct(ws, 100)}
		for _, w := range ws {
			if w > 3600 {
				st.Over1h++
			}
		}
		met.Shapes[s] = st
	}
	met.WaitAllP50, met.WaitAllP90, met.WaitAllMax = pct(all, 50), pct(all, 90), pct(all, 100)
	span := end - tr.T0
	met.MakespanH = span / 3600
	busy := 0.0
	for _, v := range held {
		busy += v
	}
	if span > 0 && len(c6) > 0 {
		met.C6BusyUtil = busy / (float64(len(c6)) * span)
	}
	return met, nil
}

// pct is sim.py's linear-interpolated percentile.
func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	k := float64(len(s)-1) * p / 100
	f := math.Floor(k)
	c := math.Min(f+1, float64(len(s)-1))
	return s[int(f)] + (s[int(c)]-s[int(f)])*(k-f)
}

func main() {
	tracePath := flag.String("trace", "", "trace JSON (tools/schedsim/trace.py)")
	fleetPath := flag.String("fleet", "", "fleet JSON (tools/schedsim/fleet-*.json)")
	out := flag.String("json", "", "write metrics JSON here")
	planner := flag.String("planner", engine.PlannerOff, "planner mode: off | shadow | on")
	reserveAfter := flag.Duration("reserve-after", engine.DefaultReserveAfter, "planner reserve-after")
	scarcePenalty := flag.Duration("scarce-penalty", engine.DefaultScarcePenalty, "planner scarce penalty")
	tick := flag.Duration("tick", 15*time.Second, "simulated periodic replan interval (0 = events only)")
	flag.Parse()
	log.SetFlags(0)
	var tr Trace
	var fl Fleet
	if err := readJSON(*tracePath, &tr); err != nil {
		log.Fatal(err)
	}
	if err := readJSON(*fleetPath, &fl); err != nil {
		log.Fatal(err)
	}
	log.SetOutput(discardUnlessVerbose())
	met, err := ReplayWith(tr, fl, Options{
		Planner: engine.PlannerConfig{Mode: *planner, ReserveAfter: *reserveAfter, ScarcePenalty: *scarcePenalty},
		Tick:    tick.Seconds(),
	})
	log.SetOutput(os.Stderr)
	if err != nil {
		log.Fatal(err)
	}
	if *out != "" {
		b, _ := json.MarshalIndent(met, "", " ")
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Printf("%s jobs=%d unstarted=%d all p50=%.1fm p90=%.1fm max=%.1fm c6 held=%.0f%%",
		met.Policy, met.Jobs, met.Unstarted, met.WaitAllP50/60, met.WaitAllP90/60, met.WaitAllMax/60, met.C6BusyUtil*100)
	if met.SlipGrants > 0 {
		fmt.Printf(" slip mean=%.1fm over %d grants", met.SlipMeanS/60, met.SlipGrants)
	}
	fmt.Println()
	var names []string
	for s := range met.Shapes {
		names = append(names, s)
	}
	sort.Strings(names)
	for _, s := range names {
		v := met.Shapes[s]
		fmt.Printf("  %-18s n=%4d p50=%6.1fm p90=%6.1fm p99=%6.1fm max=%6.1fm >1h=%3d\n", s, v.Jobs, v.WaitP50/60, v.WaitP90/60, v.WaitP99/60, v.WaitMax/60, v.Over1h)
	}
}

func readJSON(path string, v any) error {
	if path == "" {
		return fmt.Errorf("missing path")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// discardUnlessVerbose silences the engine's per-reservation log lines (thousands
// per replay) unless $HITL_SCHEDSIM_VERBOSE is set.
func discardUnlessVerbose() *os.File {
	if os.Getenv("HITL_SCHEDSIM_VERBOSE") != "" {
		return os.Stderr
	}
	f, _ := os.Open(os.DevNull)
	return f
}

package engine

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// rigBench: two rigs' worth of C6s on ONE host (so one engine sees both AP
// domains), plus an analyzer-tapped board on rig a.
func rigBench() ([]runner.Unit, Option) {
	mk := func(name, ap string, caps ...string) runner.Unit {
		u := c6(name, caps...)
		u.Domains = []string{ap}
		return u
	}
	units := []runner.Unit{
		mk("a-0", "ap:a"), mk("a-1", "ap:a"), mk("a-la", "ap:a", "logic-analyzer-led-strip"),
		mk("b-0", "ap:b"), mk("b-1", "ap:b"),
	}
	tree := map[string]api.DomainInfo{"ap:a": {Kind: "rf"}, "ap:b": {Kind: "rf"}, "rack": {Kind: "rack"}}
	return units, WithDomains(tree, nil)
}

func gang(owner string, n int, within string, caps ...string) api.ReserveRequest {
	r := req(owner)
	r.Shape = &api.Shape{Members: []api.ShapeMember{{UnitType: "esp32c6", Count: n, RequireCaps: caps}}}
	if within != "" {
		r.Shape.Colocation = &api.Colocation{Within: within}
	}
	return r
}

func sameDomain(t *testing.T, units []string) {
	t.Helper()
	p := units[0][0]
	for _, u := range units {
		if u[0] != p {
			t.Fatalf("units %v span colocation domains", units)
		}
	}
}

func TestGangGrantedAtomicallyInOneDomain(t *testing.T) {
	units, dom := rigBench()
	fr := newFakeRunner()
	m := New("h", time.Minute, fr, WithUnits(units), dom)
	ctx := context.Background()

	g := m.Reserve(ctx, gang("mesh", 2, "rf"))
	if g.State != api.StateActive || len(g.Units) != 2 || len(g.Endpoints) != 2 || g.Size != 2 {
		t.Fatalf("gang = %+v", g)
	}
	sameDomain(t, g.Units)
	if g.Unit != g.Units[0] || g.Endpoint == nil || *g.Endpoint != g.Endpoints[0] {
		t.Fatalf("member 0 not mirrored into unit/endpoint: %+v", g)
	}
	// Best fit: the analyzer board is not used for a gang that doesn't need it.
	for _, u := range g.Units {
		if u == "a-la" {
			t.Fatalf("gang took the analyzer board: %v", g.Units)
		}
	}
	// Distinct environments per member: <id> and <id>-1.
	if _, ok := fr.started[g.ID]; !ok {
		t.Fatalf("member 0 env not started under the reservation id: %v", fr.started)
	}
	if _, ok := fr.started[g.ID+"-1"]; !ok {
		t.Fatalf("member 1 env not started under id-1: %v", fr.started)
	}
	// Status shows both units held by the gang.
	held := 0
	for _, u := range m.Status().Units {
		if u.Active != nil && u.Active.ID == g.ID {
			held++
		}
	}
	if held != 2 {
		t.Fatalf("status shows %d units held by the gang", held)
	}
	if err := m.Release(ctx, g.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if !fr.stopped[g.ID] || !fr.stopped[g.ID+"-1"] {
		t.Fatalf("release did not stop every member: %v", fr.stopped)
	}
}

func TestGangNeverHoldsPartially(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	ctx := context.Background()
	// Take one board on each rig: no rig has 3 free boards of the same domain.
	a := m.Reserve(ctx, pin("x", "a-0"))
	b := m.Reserve(ctx, pin("y", "b-0"))
	g := m.Reserve(ctx, gang("mesh", 3, "rf"))
	if g.State != api.StateQueued {
		t.Fatalf("3-gang should queue, got %s", g.State)
	}
	for _, u := range m.Status().Units {
		if u.Active != nil && u.Active.ID == g.ID {
			t.Fatalf("queued gang holds %s", u.Name)
		}
	}
	// A single job behind it still uses a free board (no head-of-line blocking).
	s := m.Reserve(ctx, req("single"))
	if s.State != api.StateActive {
		t.Fatalf("single should start on a free board, got %s", s.State)
	}
	// Free rig b entirely: still only 2 on b. Free rig a: a-0 + a-1 + a-la = 3.
	_ = m.Release(ctx, b.ID, "done")
	if v, _ := m.Get(g.ID); v.State != api.StateQueued {
		t.Fatalf("gang started without 3 boards in one domain")
	}
	_ = m.Release(ctx, a.ID, "done")
	_ = m.Release(ctx, s.ID, "done")
	v, _ := m.Get(g.ID)
	if v.State != api.StateActive || len(v.Units) != 3 {
		t.Fatalf("gang should hold rig a's 3 boards now, got %+v", v)
	}
	sameDomain(t, v.Units)
}

func TestGangWithoutColocationMaySpanDomains(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	g := m.Reserve(context.Background(), gang("any", 5, ""))
	if g.State != api.StateActive || len(g.Units) != 5 {
		t.Fatalf("5 boards without colocation = %+v", g)
	}
}

func TestMixedMembersAndPins(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	r := req("mixed")
	r.Shape = &api.Shape{
		Members: []api.ShapeMember{
			{RequireCaps: []string{"logic-analyzer-led-strip"}},
			{UnitType: "esp32c6", Count: 1},
		},
		Colocation: &api.Colocation{Within: "rf"},
	}
	g := m.Reserve(context.Background(), r)
	if g.State != api.StateActive || g.Units[0] != "a-la" || g.Units[1][0] != 'a' {
		t.Fatalf("analyzer member + one more on the same AP = %+v", g)
	}

	p := req("pinned")
	p.Shape = &api.Shape{Members: []api.ShapeMember{{Unit: "b-1"}, {Unit: "b-0"}}}
	pg := m.Reserve(context.Background(), p)
	if pg.State != api.StateActive || !reflect.DeepEqual(pg.Units, []string{"b-1", "b-0"}) {
		t.Fatalf("pins in member order = %+v", pg)
	}
}

func TestDomainNameColocation(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	g := m.Reserve(context.Background(), gang("named", 2, "ap:b"))
	got := append([]string(nil), g.Units...)
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"b-0", "b-1"}) {
		t.Fatalf("within ap:b = %v", g.Units)
	}
}

func TestColocationKindWithoutRegistryIsTheHost(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits([]runner.Unit{c6("x"), c6("y"), c6("z")}))
	g := m.Reserve(context.Background(), gang("mesh", 3, "rf"))
	if g.State != api.StateActive || len(g.Units) != 3 {
		t.Fatalf("no registry: the host is one colocation scope, got %+v", g)
	}
}

func TestGangStartFailureIsAllOrNothing(t *testing.T) {
	units, dom := rigBench()
	fr := newFakeRunner()
	fr.failUnit = "b-1"
	m := New("h", time.Minute, fr, WithUnits(units), dom)
	r := req("p")
	r.Shape = &api.Shape{Members: []api.ShapeMember{{Unit: "b-0"}, {Unit: "b-1"}}}
	g := m.Reserve(context.Background(), r)
	if g.State != api.StateReleased {
		t.Fatalf("a gang whose member fails to start must not activate, got %s", g.State)
	}
	if len(fr.started) != 0 || !fr.stopped[g.ID] {
		t.Fatalf("member 0 not torn down after member 1 failed: started=%v stopped=%v", fr.started, fr.stopped)
	}
}

func TestGangRespectsCaps(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom, WithMaxConcurrentPerClass(map[string]int{"esp32c6": 2}))
	ctx := context.Background()
	one := m.Reserve(ctx, req("one"))
	g := m.Reserve(ctx, gang("mesh", 2, "rf"))
	if one.State != api.StateActive || g.State != api.StateQueued {
		t.Fatalf("class cap 2 with 1 active must queue a 2-gang: %s %s", one.State, g.State)
	}
	_ = m.Release(ctx, one.ID, "done")
	if v, _ := m.Get(g.ID); v.State != api.StateActive {
		t.Fatalf("gang should start once the cap has room, got %s", v.State)
	}

	m2 := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom, WithMaxConcurrent(2))
	if err := m2.Feasible(gang("big", 3, "")); err == nil || !errors.Is(err, ErrBadShape) {
		t.Fatalf("3 units over --max-concurrent 2 must be infeasible, got %v", err)
	}
}

func TestFeasible(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	for name, r := range map[string]api.ReserveRequest{
		"4 on one AP":     gang("x", 4, "rf"),
		"unknown pin":     {Owner: "x", SSHPublicKey: "k", Shape: &api.Shape{Members: []api.ShapeMember{{Unit: "nope"}}}},
		"empty":           {Owner: "x", SSHPublicKey: "k", Shape: &api.Shape{}},
		"top-level+shape": {Owner: "x", SSHPublicKey: "k", Unit: "a-0", Shape: &api.Shape{Members: []api.ShapeMember{{}}}},
		"pin with count":  {Owner: "x", SSHPublicKey: "k", Shape: &api.Shape{Members: []api.ShapeMember{{Unit: "a-0", Count: 2}}}},
	} {
		if err := m.Feasible(r); !errors.Is(err, ErrBadShape) {
			t.Errorf("%s: want ErrBadShape, got %v", name, err)
		}
	}
	if err := m.Feasible(gang("x", 3, "rf")); err != nil {
		t.Fatalf("3 on rig a is feasible: %v", err)
	}
	// Feasible ignores what is busy right now.
	_ = m.Reserve(context.Background(), gang("hold", 5, ""))
	if err := m.Feasible(gang("x", 3, "rf")); err != nil {
		t.Fatalf("busy units don't make a shape infeasible: %v", err)
	}
}

func TestSingleRequestsUnchanged(t *testing.T) {
	units, dom := rigBench()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom)
	r := m.Reserve(context.Background(), req("plain"))
	if r.State != api.StateActive || r.Units != nil || r.Endpoints != nil || r.Size != 0 {
		t.Fatalf("a plain request must look exactly as before: %+v", r)
	}
}

func TestQueuePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	units, dom := rigBench()
	ctx := context.Background()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom, WithStateDir(dir))
	act := m.Reserve(ctx, gang("active", 5, ""))
	q1 := m.Reserve(ctx, gang("mesh", 2, "rf"))
	q2 := m.Reserve(ctx, req("single"))
	_, _ = m.AppendNote(q2.ID, "me", "hello")
	if act.State != api.StateActive || q1.State != api.StateQueued || q2.State != api.StateQueued {
		t.Fatalf("setup: %s %s %s", act.State, q1.State, q2.State)
	}

	fr := newFakeRunner() // cannot re-adopt (no runner.Adopter)
	m2 := New("h", time.Minute, fr, WithUnits(units), dom, WithStateDir(dir))
	g, err := m2.Get(q1.ID)
	if err != nil || g.State != api.StateQueued || g.Size != 2 {
		t.Fatalf("queued gang not restored: %+v %v", g, err)
	}
	s, _ := m2.Get(q2.ID)
	if s == nil || len(s.Scratchpad) != 1 {
		t.Fatalf("queued single not restored with its notes: %+v", s)
	}
	// Recover starts what can run, in the old order, with the old members.
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Get(act.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a runner that cannot re-adopt must drop the old active on Recover: %v", err)
	}
	g, _ = m2.Get(q1.ID)
	if g.State != api.StateActive || len(g.Units) != 2 {
		t.Fatalf("restored gang should start on Recover: %+v", g)
	}
	sameDomain(t, g.Units)
	s, _ = m2.Get(q2.ID)
	if s.State != api.StateActive {
		t.Fatalf("restored single should start: %s", s.State)
	}

	// The restart's leases restart at one lease, so a client that heartbeats keeps it.
	m3 := New("h", time.Minute, newFakeRunner(), WithUnits(units), dom, WithStateDir(t.TempDir()))
	if m3.Status().QueueLength != 0 {
		t.Fatal("fresh state dir should start empty")
	}
}

func TestCorruptQueueFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := writeFileAtomic(dir+"/"+queueFile, []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	m := New("h", time.Minute, newFakeRunner(), WithUnits([]runner.Unit{c6("x")}), WithStateDir(dir))
	if m.Status().QueueLength != 0 {
		t.Fatal("corrupt file should be ignored")
	}
}

func TestStatusAdvertisesShapes(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits([]runner.Unit{c6("x")}))
	if f := m.Status().Features; !reflect.DeepEqual(f, []string{"shape"}) {
		t.Fatalf("features = %v", f)
	}
}

// keyedRunner is a host whose sessions are told apart only by ssh key (a Mac).
type keyedRunner struct{ *fakeRunner }

func (keyedRunner) SharesSessionByKey() bool { return true }

func TestMultiUnitShapeRefusedWhereSessionsShareTheKey(t *testing.T) {
	units, dom := rigBench()
	m := New("mac", time.Minute, keyedRunner{newFakeRunner()}, WithUnits(units), dom)

	err := m.Feasible(gang("soak", 2, "rf"))
	if !errors.Is(err, ErrBadShape) || !strings.Contains(err.Error(), "reserve each unit separately") {
		t.Fatalf("two units on one key: err = %v", err)
	}
	if err := m.Feasible(gang("soak", 1, "")); err != nil {
		t.Fatalf("one unit is unambiguous: %v", err)
	}
	if f := m.Status().Features; len(f) != 0 {
		t.Fatalf("features = %v; clients would send shapes", f)
	}
	// Other hosts still take both.
	if err := New("pi", time.Minute, newFakeRunner(), WithUnits(units), dom).Feasible(gang("mesh", 2, "rf")); err != nil {
		t.Fatal(err)
	}
}

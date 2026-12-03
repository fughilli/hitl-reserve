package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// A bench where units overlap on hardware: two phones that can each be reserved
// alone or together with one shared lamp, plus an unrelated board.
func overlappingBench() []runner.Unit {
	phoneA := runner.Component{Name: "phone-a"}
	phoneB := runner.Component{Name: "phone-b"}
	lamp := runner.Component{Name: "lamp"}
	board := runner.Component{Name: "board"}
	return []runner.Unit{
		{Name: "phone-a", Components: []runner.Component{phoneA}, Capabilities: []string{"phone"}},
		{Name: "phone-b", Components: []runner.Component{phoneB}, Capabilities: []string{"phone"}},
		{Name: "phone-a+lamp", Components: []runner.Component{phoneA, lamp}, Capabilities: []string{"phone", "lamp"}},
		{Name: "phone-b+lamp", Components: []runner.Component{phoneB, lamp}, Capabilities: []string{"phone", "lamp"}},
		{Name: "lamp", Components: []runner.Component{lamp}, Capabilities: []string{"lamp"}},
		{Name: "board", Components: []runner.Component{board}, Capabilities: []string{"board"}},
	}
}

func pin(owner, unit string) api.ReserveRequest {
	return api.ReserveRequest{Owner: owner, SSHPublicKey: "k", Unit: unit}
}

func TestSharedComponentBlocksOverlappingUnits(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits(overlappingBench()))
	ctx := context.Background()

	a := m.Reserve(ctx, pin("a", "phone-a+lamp"))
	if a.State != api.StateActive {
		t.Fatalf("phone-a+lamp should activate, got %s", a.State)
	}
	// Each of these shares phone-a or the lamp with the active unit.
	for _, u := range []string{"phone-a", "phone-b+lamp", "lamp"} {
		r := m.Reserve(ctx, pin("x-"+u, u))
		if r.State != api.StateQueued {
			t.Fatalf("%s shares hardware with phone-a+lamp and must queue, got %s", u, r.State)
		}
	}
	// Disjoint hardware is still usable concurrently.
	for _, u := range []string{"phone-b", "board"} {
		r := m.Reserve(ctx, pin("y-"+u, u))
		if r.State != api.StateActive {
			t.Fatalf("%s shares nothing with phone-a+lamp and should activate, got %s", u, r.State)
		}
	}
}

func TestSharedComponentReleaseUnblocks(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits(overlappingBench()))
	ctx := context.Background()

	a := m.Reserve(ctx, pin("a", "lamp"))
	b := m.Reserve(ctx, pin("b", "phone-a+lamp"))
	if a.State != api.StateActive || b.State != api.StateQueued {
		t.Fatalf("want lamp active and phone-a+lamp queued, got %s / %s", a.State, b.State)
	}
	if err := m.Release(ctx, a.ID, "done"); err != nil {
		t.Fatal(err)
	}
	bv, _ := m.Get(b.ID)
	if bv.State != api.StateActive || bv.Unit != "phone-a+lamp" {
		t.Fatalf("after the lamp is released phone-a+lamp should activate, got %s on %q", bv.State, bv.Unit)
	}
}

func TestSharedComponentCapsRequestSkipsBlockedUnit(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits(overlappingBench()))
	ctx := context.Background()

	// Hold phone-a alone; a caps-only "phone" request must not land on a unit that
	// includes phone-a, and should take phone-b (the tightest free fit).
	m.Reserve(ctx, pin("a", "phone-a"))
	r := m.Reserve(ctx, api.ReserveRequest{Owner: "b", SSHPublicKey: "k", RequireCaps: []string{"phone"}})
	if r.State != api.StateActive || r.Unit != "phone-b" {
		t.Fatalf("caps request should land on phone-b, got %s on %q", r.State, r.Unit)
	}
	// Now both phones are held: a lamp+phone request has nowhere to go.
	q := m.Reserve(ctx, api.ReserveRequest{Owner: "c", SSHPublicKey: "k", RequireCaps: []string{"phone", "lamp"}})
	if q.State != api.StateQueued {
		t.Fatalf("phone+lamp request should queue while both phones are held, got %s on %q", q.State, q.Unit)
	}
}

func TestStatusReportsBlockedUnits(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits(overlappingBench()))
	ctx := context.Background()
	m.Reserve(ctx, pin("a", "phone-a+lamp"))

	s := m.Status()
	want := map[string]string{
		"phone-a":      "phone-a+lamp",
		"phone-b+lamp": "phone-a+lamp",
		"lamp":         "phone-a+lamp",
		"phone-a+lamp": "", // active, not blocked
		"phone-b":      "",
		"board":        "",
	}
	for _, u := range s.Units {
		if got := u.BlockedBy; got != want[u.Name] {
			t.Errorf("unit %s: BlockedBy=%q, want %q", u.Name, got, want[u.Name])
		}
	}
	// Only phone-b and board are immediately available.
	if s.FreeUnits != 2 {
		t.Fatalf("FreeUnits=%d, want 2", s.FreeUnits)
	}
}

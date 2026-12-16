package main

import (
	"testing"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
)

func tinyFleet() Fleet {
	u := func(name, ap string, caps ...string) FleetUnit {
		return FleetUnit{Name: name, Host: "h", Type: "esp32c6", Domains: []string{ap}, Caps: append([]string{"flash"}, caps...)}
	}
	return Fleet{
		Domains: map[string]api.DomainInfo{"ap:a": {Kind: "rf"}, "ap:b": {Kind: "rf"}},
		Units:   []FleetUnit{u("a0", "ap:a"), u("a1", "ap:a"), u("a2", "ap:a", "logic-analyzer-led-strip"), u("b0", "ap:b"), u("b1", "ap:b")},
	}
}

func TestReplayGangsAreAtomicAndColocated(t *testing.T) {
	tr := Trace{T0: 0, Jobs: []Job{
		{ID: "s0", Owner: "x", Prio: "pr-ci", Arrival: 0, N: 1, Type: "esp32c6", Work: 100},
		{ID: "s1", Owner: "x", Prio: "pr-ci", Arrival: 0, N: 1, Type: "esp32c6", Work: 100},
		{ID: "g", Owner: "mesh", Prio: "pr-ci", Arrival: 1, N: 3, Type: "esp32c6", Coloc: "rig", Work: 300},
		{ID: "la", Owner: "cap", Prio: "pr-ci", Arrival: 2, N: 1, Type: "esp32c6", Caps: []string{"logic-analyzer-led-strip"}, Work: 50},
	}}
	met, err := Replay(tr, tinyFleet())
	if err != nil {
		t.Fatal(err)
	}
	if met.Unstarted != 0 || met.Jobs != 4 {
		t.Fatalf("all jobs should run: %+v", met)
	}
	// The singles take a0/a1 (best fit: not the analyzer board); the gang needs all
	// three of rig a (rig b has only two), so it waits for the singles (100 s) and
	// the analyzer job (2..52 s), then starts at 100.
	if g := met.Shapes["gang x3"]; g.Jobs != 1 || g.WaitMax != 99 {
		t.Fatalf("gang wait = %+v", g)
	}
	if la := met.Shapes["c6 + analyzer"]; la.WaitMax != 0 {
		t.Fatalf("analyzer job should start at once on the free analyzer board: %+v", la)
	}
}

func TestRequestShapes(t *testing.T) {
	if r := Request(Job{N: 1, Type: "esp32c6"}); r.Shape != nil || r.UnitType != "esp32c6" {
		t.Fatalf("single = %+v", r)
	}
	if r := Request(Job{N: 1, Pins: []string{"u"}}); r.Unit != "u" {
		t.Fatalf("pinned single = %+v", r)
	}
	r := Request(Job{N: 2, Type: "esp32c6", Coloc: "rig"})
	if r.Shape == nil || r.Shape.Size() != 2 || r.Shape.Colocation.Within != "rf" {
		t.Fatalf("gang = %+v", r)
	}
	r = Request(Job{N: 2, Pins: []string{"p", "q"}, Coloc: "rig"})
	if r.Shape.Members[0].Unit != "p" || r.Shape.Members[1].Unit != "q" {
		t.Fatalf("pinned gang = %+v", r.Shape)
	}
}

func TestReplayPlannerOnStartsEveryJob(t *testing.T) {
	tr := Trace{T0: 0, Jobs: []Job{
		{ID: "s0", Owner: "x", Prio: "pr-ci", Arrival: 0, N: 1, Type: "esp32c6", Work: 600},
		{ID: "g", Owner: "mesh", Prio: "pr-ci", Arrival: 1, N: 3, Type: "esp32c6", Coloc: "rig", Work: 300},
		{ID: "s1", Owner: "x", Prio: "pr-ci", Arrival: 2, N: 1, Type: "esp32c6", Work: 6000},
	}}
	met, err := ReplayWith(tr, tinyFleet(), Options{Planner: engine.PlannerConfig{Mode: engine.PlannerOn}, Tick: 15})
	if err != nil {
		t.Fatal(err)
	}
	if met.Unstarted != 0 || met.Policy != "go-engine/on" {
		t.Fatalf("%+v", met)
	}
}

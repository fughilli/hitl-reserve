package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/identity"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/shared"
)

func planServer(t *testing.T, mode string) (*httptest.Server, *engine.Manager) {
	t.Helper()
	units := []runner.Unit{
		{Name: "c6-a", Type: "esp32c6", Domains: []string{"ap:r"}},
		{Name: "c6-b", Type: "esp32c6", Domains: []string{"ap:r"}},
	}
	mgr := engine.New("rig", time.Hour, noopRunner{}, engine.WithUnits(units),
		engine.WithDomains(map[string]api.DomainInfo{"ap:r": {Kind: "rf"}}, nil),
		engine.WithPlanner(engine.PlannerConfig{Mode: mode}))
	srv := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil))
	t.Cleanup(srv.Close)
	return srv, mgr
}

func getJSONCode(t *testing.T, url string, v any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v != nil {
		_ = json.NewDecoder(resp.Body).Decode(v)
	}
	return resp.StatusCode
}

func TestScheduleAndQuoteOffMeans404(t *testing.T) {
	srv, _ := planServer(t, engine.PlannerOff)
	if c := getJSONCode(t, srv.URL+"/schedule", nil); c != http.StatusNotFound {
		t.Fatalf("/schedule with the planner off = %d, want 404 (clients fall back)", c)
	}
	resp, err := http.Post(srv.URL+"/quote", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/quote with the planner off = %d", resp.StatusCode)
	}
}

func TestScheduleAndQuoteShadow(t *testing.T) {
	srv, _ := planServer(t, engine.PlannerShadow)
	code, a, _ := postReserve(t, srv.URL, api.ReserveRequest{Owner: "a", SSHPublicKey: "k"})
	if code != http.StatusAccepted || a.State != api.StateActive {
		t.Fatalf("reserve: %d %+v", code, a)
	}
	gangReq := api.ReserveRequest{Owner: "mesh", SSHPublicKey: "k", Shape: &api.Shape{
		Members: []api.ShapeMember{{UnitType: "esp32c6", Count: 2}}, Colocation: &api.Colocation{Within: "rf"}}}
	_, g, _ := postReserve(t, srv.URL, gangReq)

	var sch api.Schedule
	if c := getJSONCode(t, srv.URL+"/schedule", &sch); c != http.StatusOK {
		t.Fatalf("/schedule = %d", c)
	}
	if sch.Mode != engine.PlannerShadow || len(sch.Units) != 2 || len(sch.Slots) != 2 {
		t.Fatalf("schedule = %+v", sch)
	}
	if !sch.Slots[0].Running || sch.Slots[0].ID != a.ID || sch.Slots[1].ID != g.ID || len(sch.Slots[1].Units) != 2 {
		t.Fatalf("slots = %+v", sch.Slots)
	}
	var frame []map[string]any
	if c := getJSONCode(t, srv.URL+"/schedule?format=frame", &frame); c != http.StatusOK || len(frame) < 2 {
		t.Fatalf("frame = %d %v", c, frame)
	}
	if _, ok := frame[0]["ap:r · c6-a"]; !ok {
		t.Fatalf("frame columns should be '<domain> · <unit>': %v", frame[0])
	}

	body, _ := json.Marshal(gangReq)
	resp, err := http.Post(srv.URL+"/quote", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var q api.Quote
	_ = json.NewDecoder(resp.Body).Decode(&q)
	if !q.Feasible || q.StartSeconds == nil || *q.StartSeconds <= 0 || len(q.Units) != 2 {
		t.Fatalf("quote for a second gang behind the first = %+v", q)
	}
}

func TestScheduleLogAppendsLines(t *testing.T) {
	_, mgr := planServer(t, engine.PlannerShadow)
	p := filepath.Join(t.TempDir(), "schedule.jsonl")
	for i := 0; i < 2; i++ {
		if err := appendScheduleLine(mgr, p); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s api.Schedule
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil || s.Host != "rig" {
			t.Fatalf("line %d: %v %+v", n, err, s)
		}
		n++
	}
	if n != 2 {
		t.Fatalf("want 2 lines, got %d", n)
	}
}

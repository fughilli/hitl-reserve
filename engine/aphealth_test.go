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

// apBench: two C6s that need the AP (wss-app) and a C5 that does not.
func apBench() []runner.Unit {
	c := func(n string) runner.Component { return runner.Component{Name: n, Kind: "usb"} }
	return []runner.Unit{
		{Name: "c6-a", Type: "esp32c6", Capabilities: []string{"chip:esp32c6", "wss-app"}, Components: []runner.Component{c("c6-a")}},
		{Name: "c6-b", Type: "esp32c6", Capabilities: []string{"chip:esp32c6", "wss-app"}, Components: []runner.Component{c("c6-b")}},
		{Name: "c5-a", Type: "esp32c5", Capabilities: []string{"chip:esp32c5", "flash"}, Components: []runner.Component{c("c5-a")}},
	}
}

// A dead AP (train 1223-302: USB fine, no DUT can join) takes the rig down for
// the units that need it, without suspending any unit; units that do not need
// it keep serving; a station joining brings it back.
func TestAPDownIsRigDownWithoutSuspendingUnits(t *testing.T) {
	clk := newClock()
	th := health.Thresholds{SuspendAfter: 3, ResumeAfter: 2}
	w := health.NewAPWatch("ap0", th)
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
	mon := &health.Monitor{Target: m, Checker: &fakeChecker{broken: map[string]string{}}}
	ctx := context.Background()
	mon.Sweep(ctx)

	// Three reservations of AP units; no DUT ever joins (old stations only).
	stale := health.APSample{Authorized: 1, NewestAssoc: clk.now().Add(-3 * time.Hour)}
	for i := 0; i < 3; i++ {
		r := m.Reserve(ctx, typed("ci", "esp32c6"))
		if r.State != api.StateActive {
			t.Fatalf("grant %d: %+v", i, r)
		}
		m.ObserveAP(ctx, stale)
		clk.advance(time.Minute)
		if err := m.Release(ctx, r.ID, "test failed: DUT never joined Wi-Fi"); err != nil {
			t.Fatal(err)
		}
		mon.Sweep(ctx) // post-release gate
	}
	if st := m.Status(); st.AP == nil || st.AP.State != api.HealthOK {
		t.Fatalf("AP judged inside the grace period: %+v", st.AP)
	}
	clk.advance(health.DefaultAPGrace)
	for i := 0; i < th.SuspendAfter; i++ {
		m.ObserveAP(ctx, stale)
		clk.advance(15 * time.Second)
	}

	st := m.Status()
	if st.AP == nil || st.AP.State != api.HealthSuspended || st.AP.Component != "ap0" || st.AP.Probe != health.ProbeAP {
		t.Fatalf("Status.AP = %+v, want ap0 suspended (down)", st.AP)
	}
	if len(st.SuspendedUnits) != 0 {
		t.Fatalf("a down AP suspended units: %v", st.SuspendedUnits)
	}
	if h := unitStatus(m, "c6-a").Health; h == nil || h.State != api.HealthOK {
		t.Fatalf("c6-a's own health changed: %+v", h)
	}
	if st.FreeUnits != 1 { // c5-a only
		t.Fatalf("free units %d, want 1 (AP units are not free while the AP is down)", st.FreeUnits)
	}

	r := m.Reserve(ctx, typed("ci", "esp32c6"))
	if r.State != api.StateReleased || r.Blocked != api.BlockedSuspended {
		t.Fatalf("esp32c6 request with the AP down: %+v", r)
	}
	for _, want := range []string{ReasonRigDown, "c6-a (needs the host's Wi-Fi AP ap0, which is down: AP ap0: no station has joined", "c6-b (needs", "down since"} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("rig-down message lacks %q: %s", want, r.Message)
		}
	}
	if c5 := m.Reserve(ctx, typed("ci", "esp32c5")); c5.State != api.StateActive {
		t.Fatalf("a unit that does not need the AP stopped serving: %+v", c5)
	}

	rep := m.Health()
	if rep.AP == nil || rep.AP.State != api.HealthSuspended {
		t.Fatalf("GET /health AP = %+v", rep.AP)
	}
	var ev *api.HealthEvent
	for i := range rep.Events {
		if rep.Events[i].Component == "ap:ap0" && rep.Events[i].To == api.HealthSuspended {
			ev = &rep.Events[i]
		}
	}
	if ev == nil || strings.Join(ev.Units, ",") != "c6-a,c6-b" {
		t.Fatalf("no AP down event naming the AP units: %+v", rep.Events)
	}
	snap := m.Metrics()
	if snap.AP == nil || snap.AP.State != api.HealthSuspended || snap.AP.DownCount != 1 || snap.HealthCounters.RigDownFailures != 1 {
		t.Fatalf("metrics: AP=%+v counters=%+v", snap.AP, snap.HealthCounters)
	}

	// A retrying DUT gets in: the AP is back after ResumeAfter samples.
	joined := health.APSample{Authorized: 2, NewestAssoc: clk.now().Add(-5 * time.Second)}
	for i := 0; i < th.ResumeAfter; i++ {
		m.ObserveAP(ctx, joined)
		clk.advance(15 * time.Second)
	}
	if st := m.Status(); st.AP.State != api.HealthOK {
		t.Fatalf("AP not back: %+v", st.AP)
	}
	if r := m.Reserve(ctx, typed("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("esp32c6 after the AP came back: %+v", r)
	}
}

// A queued request for AP units fails as rig-down when the AP goes down under it.
func TestAPDownFailsQueuedWaiter(t *testing.T) {
	clk := newClock()
	th := health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}
	w := health.NewAPWatch("ap0", th)
	w.MinDemand = 2
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
	mon := &health.Monitor{Target: m, Checker: &fakeChecker{broken: map[string]string{}}}
	ctx := context.Background()
	mon.Sweep(ctx)
	a := m.Reserve(ctx, typed("ci-1", "esp32c6"))
	b := m.Reserve(ctx, typed("ci-2", "esp32c6"))
	q := m.Reserve(ctx, typed("ci-3", "esp32c6"))
	if a.State != api.StateActive || b.State != api.StateActive || q.State != api.StateQueued {
		t.Fatalf("setup: %s %s %s", a.State, b.State, q.State)
	}
	clk.advance(health.DefaultAPGrace)
	m.ObserveAP(ctx, health.APSample{})
	v, err := m.Get(q.ID)
	if err != nil || v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) {
		t.Fatalf("queued waiter with the AP down: %+v %v", v, err)
	}
}

// Without WithHealth, or without the option, the AP check is inert.
func TestAPCheckOffIsInert(t *testing.T) {
	clk := newClock()
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now),
		WithAPHealth(health.NewAPWatch("ap0", health.Thresholds{SuspendAfter: 1}), ""))
	m.ObserveAP(context.Background(), health.APSample{Err: errStr("gone")})
	if st := m.Status(); st.AP != nil {
		t.Fatalf("AP reported with health off: %+v", st.AP)
	}
	if r := m.Reserve(context.Background(), typed("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("reserve: %+v", r)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

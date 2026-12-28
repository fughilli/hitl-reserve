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
	// Pinned serials (documentation MACs) are the DUTs' base MACs.
	c := func(n, mac string) runner.Component { return runner.Component{Name: n, Kind: "usb", MatchSerial: mac} }
	return []runner.Unit{
		{Name: "c6-a", Type: "esp32c6", Capabilities: []string{"chip:esp32c6", "wss-app"}, Components: []runner.Component{c("c6-a", "00:00:5e:00:53:0a")}},
		{Name: "c6-b", Type: "esp32c6", Capabilities: []string{"chip:esp32c6", "wss-app"}, Components: []runner.Component{c("c6-b", "00:00:5e:00:53:0b")}},
		{Name: "c5-a", Type: "esp32c5", Capabilities: []string{"chip:esp32c5", "flash"}, Components: []runner.Component{c("c5-a", "00:00:5e:00:53:0c")}},
	}
}

// typedCI is typed as a CI job asks: only CI grants are demand on the AP.
func typedCI(owner, typ string) api.ReserveRequest {
	r := typed(owner, typ)
	r.Priority = api.PriorityPRCI
	return r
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

	// Three reservations of AP units; no DUT ever joins, while a stranger (a
	// randomized MAC) keeps joining and c6-a stays associated from before.
	stale := health.APSample{Authorized: 2, Joins: map[string]time.Time{
		"00:00:5e:00:53:0a": clk.now().Add(-3 * time.Hour), "02:00:00:00:00:99": clk.now()}}
	for i := 0; i < 3; i++ {
		r := m.Reserve(ctx, typedCI("ci", "esp32c6"))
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

	r := m.Reserve(ctx, typedCI("ci", "esp32c6"))
	if r.State != api.StateReleased || r.Blocked != api.BlockedSuspended {
		t.Fatalf("esp32c6 request with the AP down: %+v", r)
	}
	for _, want := range []string{ReasonRigDown, "c6-a (needs the host's Wi-Fi AP ap0, which is down: AP ap0: none of the DUTs of 3 reservations", "c6-b (needs", "down since"} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("rig-down message lacks %q: %s", want, r.Message)
		}
	}
	if c5 := m.Reserve(ctx, typedCI("ci", "esp32c5")); c5.State != api.StateActive {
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
	joined := health.APSample{Authorized: 2, Joins: map[string]time.Time{"00:00:5e:00:53:0b": clk.now().Add(-5 * time.Second)}}
	for i := 0; i < th.ResumeAfter; i++ {
		m.ObserveAP(ctx, joined)
		clk.advance(15 * time.Second)
	}
	if st := m.Status(); st.AP.State != api.HealthOK {
		t.Fatalf("AP not back: %+v", st.AP)
	}
	if r := m.Reserve(ctx, typedCI("ci", "esp32c6")); r.State != api.StateActive {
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
	a := m.Reserve(ctx, typedCI("ci-1", "esp32c6"))
	b := m.Reserve(ctx, typedCI("ci-2", "esp32c6"))
	q := m.Reserve(ctx, typedCI("ci-3", "esp32c6"))
	if a.State != api.StateActive || b.State != api.StateActive || q.State != api.StateQueued {
		t.Fatalf("setup: %s %s %s", a.State, b.State, q.State)
	}
	// Live clients (train 1223-302: tests running, heartbeating, DUTs unable to
	// join): their grants are demand.
	for el := time.Duration(0); el < health.DefaultAPGrace; el += 20 * time.Second {
		clk.advance(20 * time.Second)
		_ = m.Heartbeat(a.ID)
		_ = m.Heartbeat(b.ID)
	}
	m.ObserveAP(ctx, health.APSample{})
	v, err := m.Get(q.ID)
	if err != nil || v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) {
		t.Fatalf("queued waiter with the AP down: %+v %v", v, err)
	}
}

// Grants whose client went silent are not demand. A cancelled CI job leaves its
// just-granted reservations heartbeat-less until their lease expires, and nobody
// provisions their DUTs. Counting them took a healthy AP down: rig-2 2026-12-27
// (4 grants 02:12:53-59, last heartbeat 02:13:19, suspect 02:17:03, down
// 02:18:48) and rig-2 2026-12-26 (3 grants 21:08, last heartbeat 21:08:37,
// suspect 21:12:18, down 21:14:03).
func TestAPGrantsOfSilentClientsAreNotDemand(t *testing.T) {
	clk := newClock()
	th := health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}
	w := health.NewAPWatch("ap0", th)
	w.MinDemand = 2
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
	mon := &health.Monitor{Target: m, Checker: &fakeChecker{broken: map[string]string{}}}
	ctx := context.Background()
	mon.Sweep(ctx)
	a := m.Reserve(ctx, typedCI("ci-1", "esp32c6"))
	b := m.Reserve(ctx, typedCI("ci-2", "esp32c6"))
	q := m.Reserve(ctx, typedCI("ci-3", "esp32c6"))
	if a.State != api.StateActive || b.State != api.StateActive || q.State != api.StateQueued {
		t.Fatalf("setup: %s %s %s", a.State, b.State, q.State)
	}
	clk.advance(26 * time.Second) // the job's last heartbeat, then it is cancelled
	_ = m.Heartbeat(a.ID)
	_ = m.Heartbeat(b.ID)
	clk.advance(health.DefaultAPGrace) // 3m44s+ of silence when the AP is judged
	for i := 0; i < 8; i++ {
		m.ObserveAP(ctx, health.APSample{})
		clk.advance(15 * time.Second)
	}
	if w.Down() {
		t.Fatalf("AP down on grants of silent clients: %+v", w.Record())
	}
	if v, err := m.Get(q.ID); err != nil || v.State != api.StateQueued {
		t.Fatalf("queued waiter failed: %+v %v", v, err)
	}
}

// Dev grants are not demand: rig-1 2026-12-28 (four dev grants of two boards
// 08:40:12-08:50:05, live clients that joined their boards to another network,
// all released by their holder; suspect 08:54:13, down 08:56:01 to 09:40:28).
// CI grants of the same shape still take the AP down.
func TestAPDevGrantsAreNotDemand(t *testing.T) {
	for _, tc := range []struct {
		name string
		ask  func(owner, typ string) api.ReserveRequest
		down bool
	}{{"dev", typed, false}, {"ci", typedCI, true}} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newClock()
			th := health.Thresholds{SuspendAfter: 8, ResumeAfter: 2}
			w := health.NewAPWatch("ap0", th)
			m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
			mon := &health.Monitor{Target: m, Checker: &fakeChecker{broken: map[string]string{}}}
			ctx := context.Background()
			mon.Sweep(ctx)
			for visit := 0; visit < 2; visit++ {
				a := m.Reserve(ctx, tc.ask("bench-1", "esp32c6"))
				b := m.Reserve(ctx, tc.ask("bench-2", "esp32c6"))
				if a.State != api.StateActive || b.State != api.StateActive {
					t.Fatalf("visit %d: %s %s", visit, a.State, b.State)
				}
				clk.advance(2 * time.Minute)
				for _, id := range []string{a.ID, b.ID} {
					if err := m.Release(ctx, id, "released by holder"); err != nil {
						t.Fatal(err)
					}
				}
				mon.Sweep(ctx)
			}
			clk.advance(health.DefaultAPGrace)
			for i := 0; i < th.SuspendAfter; i++ {
				m.ObserveAP(ctx, health.APSample{Authorized: 4})
				clk.advance(15 * time.Second)
			}
			if w.Down() != tc.down {
				t.Fatalf("AP down = %v, want %v: %+v", w.Down(), tc.down, w.Record())
			}
		})
	}
}

// A grant whose reservation ended by lease expiry is withdrawn: rig-5 2026-12-27
// (3 grants 02:17:58-02:18:03 of the same cancelled job, lease expired 02:18:28,
// suspect 02:22:11, down 02:23:56, suspended for about half an hour).
func TestAPGrantsOfExpiredLeasesAreWithdrawn(t *testing.T) {
	clk := newClock()
	th := health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}
	w := health.NewAPWatch("ap0", th)
	w.MinDemand = 2
	m := New("rig", 30*time.Second, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
	mon := &health.Monitor{Target: m, Checker: &fakeChecker{broken: map[string]string{}}}
	ctx := context.Background()
	mon.Sweep(ctx)
	a := m.Reserve(ctx, typedCI("ci-1", "esp32c6"))
	b := m.Reserve(ctx, typedCI("ci-2", "esp32c6"))
	if a.State != api.StateActive || b.State != api.StateActive {
		t.Fatalf("setup: %s %s", a.State, b.State)
	}
	clk.advance(31 * time.Second)
	m.ReapExpired(ctx)
	for _, id := range []string{a.ID, b.ID} {
		if v, err := m.Get(id); err == nil && v.State != api.StateReleased {
			t.Fatalf("lease did not expire: %+v", v)
		}
	}
	clk.advance(health.DefaultAPGrace)
	for i := 0; i < 8; i++ {
		m.ObserveAP(ctx, health.APSample{})
		clk.advance(15 * time.Second)
	}
	if w.Down() {
		t.Fatalf("AP down on grants of expired leases: %+v", w.Record())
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
	if r := m.Reserve(context.Background(), typedCI("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("reserve: %+v", r)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

// A missing iw never takes the AP down, however much demand is unmet.
func TestAPMissingToolNeverDown(t *testing.T) {
	clk := newClock()
	th := health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}
	w := health.NewAPWatch("ap0", th)
	w.MinDemand = 1
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(apBench()), WithClock(clk.now), WithHealth(th), WithAPHealth(w, ""))
	ctx := context.Background()
	if r := m.Reserve(ctx, typedCI("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("reserve: %+v", r)
	}
	clk.advance(time.Hour / 6)
	for i := 0; i < 10; i++ {
		m.ObserveAP(ctx, health.APSample{NoTool: "iw: executable file not found in $PATH"})
	}
	if st := m.Status(); st.AP.State != api.HealthOK || m.Metrics().AP.Samples != 0 {
		t.Fatalf("missing tool judged the AP: %+v", st.AP)
	}
}

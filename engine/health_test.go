package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/runner"
)

// fakeChecker scripts probe results per component (missing = pass) and records
// every component it was asked to probe.
type fakeChecker struct {
	broken map[string]string // component -> error text
	probed []string
}

func (f *fakeChecker) Probe(_ context.Context, c runner.Component) (string, error) {
	f.probed = append(f.probed, c.Name)
	if msg, ok := f.broken[c.Name]; ok {
		return health.ProbeADB, errors.New(msg)
	}
	return health.ProbeADB, nil
}

func (f *fakeChecker) touched(name string) bool {
	for _, p := range f.probed {
		if p == name {
			return true
		}
	}
	return false
}

// bench is a phone bench like the motivating one: two phone units, each a phone
// plus its C6, the phones alone (pin-only), and the C6s alone; moto-b is the phone
// that falls off USB.
func bench() []runner.Unit {
	c := func(n string) runner.Component { return runner.Component{Name: n, Kind: "usb"} }
	return []runner.Unit{
		{Name: "android-a", Type: "android-phone", Components: []runner.Component{c("moto-a"), c("c6-blue")}},
		{Name: "android-b", Type: "android-phone", Components: []runner.Component{c("moto-b"), c("c6-yellow")}},
		{Name: "moto-b", Type: "android-dev", PinOnly: true, Components: []runner.Component{c("moto-b")}},
		{Name: "c6-blue", Type: "esp32c6", Components: []runner.Component{c("c6-blue")}},
		{Name: "c6-yellow", Type: "esp32c6", Components: []runner.Component{c("c6-yellow")}},
	}
}

func newHealthBench(t *testing.T, th health.Thresholds, opts ...Option) (*Manager, *fakeChecker, *health.Monitor, *fakeClock) {
	t.Helper()
	clk := newClock()
	all := append([]Option{WithUnits(bench()), WithClock(clk.now), WithHealth(th)}, opts...)
	m := New("bench", time.Hour, newFakeRunner(), all...)
	fc := &fakeChecker{broken: map[string]string{}}
	return m, fc, &health.Monitor{Target: m, Checker: fc}, clk
}

func unitStatus(m *Manager, name string) api.UnitStatus {
	for _, u := range m.Status().Units {
		if u.Name == name {
			return u
		}
	}
	return api.UnitStatus{}
}

// A component held by an active reservation is never probed, not even when the
// same component belongs to another (idle) unit.
func TestReservedUnitNeverProbed(t *testing.T) {
	m, fc, mon, _ := newHealthBench(t, health.Thresholds{SuspendAfter: 3, ResumeAfter: 2})
	ctx := context.Background()
	r := m.Reserve(ctx, api.ReserveRequest{Owner: "ci", SSHPublicKey: "k", Unit: "android-b"})
	if r.State != api.StateActive {
		t.Fatalf("reserve android-b: %s", r.State)
	}
	mon.Sweep(ctx)
	for _, held := range []string{"moto-b", "c6-yellow"} {
		if fc.touched(held) {
			t.Fatalf("probed %s while android-b holds it (probed %v)", held, fc.probed)
		}
	}
	if !fc.touched("moto-a") || !fc.touched("c6-blue") {
		t.Fatalf("idle components not probed: %v", fc.probed)
	}
	// BeginProbe refuses a component that became held after the candidate list.
	if _, ok := m.BeginProbe("moto-b"); ok {
		t.Fatal("BeginProbe claimed a held component")
	}
}

// Flap hysteresis through placement: one failure withholds the unit (not granted,
// not suspended); a pass returns it; K failures in a row suspend it.
func TestFlapWithholdsWithoutSuspending(t *testing.T) {
	m, fc, mon, clk := newHealthBench(t, health.Thresholds{SuspendAfter: 3, ResumeAfter: 2})
	ctx := context.Background()
	for i, broken := range []bool{true, false, true, false, true, true} {
		if broken {
			fc.broken["moto-b"] = "adb -s B get-state: no devices"
		} else {
			delete(fc.broken, "moto-b")
		}
		mon.Sweep(ctx)
		clk.advance(15 * time.Second)
		h := unitStatus(m, "android-b").Health
		wantState := api.HealthOK
		if broken {
			wantState = api.HealthSuspect
		}
		if h == nil || h.State != wantState {
			t.Fatalf("step %d: android-b health %+v, want %s", i, h, wantState)
		}
	}
	if s := m.Status().SuspendedUnits; len(s) != 0 {
		t.Fatalf("never 3 failures in a row, yet suspended: %v", s)
	}
	// While suspect it is not granted: the pinned request waits instead.
	r := m.Reserve(ctx, api.ReserveRequest{Owner: "ci", SSHPublicKey: "k", Unit: "android-b"})
	if r.State != api.StateQueued {
		t.Fatalf("suspect unit granted: %s", r.State)
	}
	// Third failure in a row: suspended, and the pinned waiter fails as rig-down.
	mon.Sweep(ctx)
	got, err := m.Get(r.ID)
	if err != nil || got.State != api.StateReleased || !strings.HasPrefix(got.Message, ReasonRigDown) {
		t.Fatalf("pinned waiter on a suspended unit: %+v %v", got, err)
	}
}

// The motivating incident: android-b's phone is off USB. After K failures it is
// suspended (and every unit using that phone with it, but not its C6 alone); a
// request for android-phone still goes to android-a; once android-a is ALSO
// suspended, a request for the class fails at once as rig-down naming both.
func TestAllSuspendedClassIsRigDown(t *testing.T) {
	m, fc, mon, clk := newHealthBench(t, health.Thresholds{SuspendAfter: 2, ResumeAfter: 2})
	ctx := context.Background()
	fc.broken["moto-b"] = "adb -s B get-state: no devices/emulators found"
	for i := 0; i < 2; i++ {
		mon.Sweep(ctx)
		clk.advance(15 * time.Second)
	}
	st := m.Status()
	if strings.Join(st.SuspendedUnits, ",") != "android-b,moto-b" {
		t.Fatalf("suspended = %v, want android-b and moto-b (c6-yellow alone stays ok)", st.SuspendedUnits)
	}
	h := unitStatus(m, "android-b").Health
	if h.Component != "moto-b" || !strings.Contains(h.Reason, "no devices") || h.Since == nil || h.SuspendedAt == nil {
		t.Fatalf("android-b health lacks reason/time: %+v", h)
	}
	if st.FreeUnits != 3 { // android-a, c6-blue, c6-yellow
		t.Fatalf("free units %d, want 3 (suspended units are not free)", st.FreeUnits)
	}

	a := m.Reserve(ctx, typed("ci-1", "android-phone"))
	if a.State != api.StateActive || a.Unit != "android-a" {
		t.Fatalf("class request should land on the healthy unit: %+v", a)
	}
	// A second request queues behind android-a (android-b is suspended but
	// android-a will free up): no rig-down while a healthy unit can serve.
	b := m.Reserve(ctx, typed("ci-2", "android-phone"))
	if b.State != api.StateQueued || b.Blocked != "" {
		t.Fatalf("second request: %+v", b)
	}
	// android-a's phone dies under its reservation; the release gate catches it.
	fc.broken["moto-a"] = "adb -s A get-state: no devices/emulators found"
	if err := m.Release(ctx, a.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Get(b.ID); v.State != api.StateQueued {
		t.Fatalf("waiter granted a unit awaiting its post-release check: %+v", v)
	}
	mon.Sweep(ctx) // gate probe: fails -> suspect (still withheld)
	clk.advance(15 * time.Second)
	if v, _ := m.Get(b.ID); v.State != api.StateQueued {
		t.Fatalf("waiter granted a suspect unit: %+v", v)
	}
	mon.Sweep(ctx) // second failure -> suspended: every android-phone is suspended
	v, err := m.Get(b.ID)
	if err != nil || v.State != api.StateReleased || v.Blocked != api.BlockedSuspended {
		t.Fatalf("waiter should fail as rig-down: %+v %v", v, err)
	}
	for _, want := range []string{ReasonRigDown, "android-a (moto-a:", "android-b (moto-b:", "failing since", "suspended at"} {
		if !strings.Contains(v.Message, want) {
			t.Errorf("rig-down message lacks %q: %s", want, v.Message)
		}
	}
	// A new request for the class fails at once, in the reserve response itself.
	c := m.Reserve(ctx, typed("ci-3", "android-phone"))
	if c.State != api.StateReleased || !strings.HasPrefix(c.Message, ReasonRigDown) {
		t.Fatalf("new request for an all-suspended class: %+v", c)
	}
	// C6s are unaffected.
	if d := m.Reserve(ctx, typed("ci-4", "esp32c6")); d.State != api.StateActive {
		t.Fatalf("esp32c6 request: %+v", d)
	}
	snap := m.Metrics()
	if snap.HealthCounters.RigDownFailures != 2 || snap.HealthCounters.Suspensions != 2 {
		t.Fatalf("counters: %+v", snap.HealthCounters)
	}
}

// A suspended unit comes back by itself after M passing probes in a row, and a
// waiter that a healthy-but-busy unit was holding up then lands on it.
func TestAutoResume(t *testing.T) {
	m, fc, mon, clk := newHealthBench(t, health.Thresholds{SuspendAfter: 2, ResumeAfter: 3})
	ctx := context.Background()
	fc.broken["moto-b"] = "adb: no devices"
	mon.Sweep(ctx)
	mon.Sweep(ctx)
	if h := unitStatus(m, "android-b").Health; h.State != api.HealthSuspended {
		t.Fatalf("not suspended: %+v", h)
	}
	a := m.Reserve(ctx, typed("ci-1", "android-phone"))
	b := m.Reserve(ctx, typed("ci-2", "android-phone"))
	if a.Unit != "android-a" || b.State != api.StateQueued {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
	delete(fc.broken, "moto-b") // the phone is plugged back in
	for i := 0; i < 2; i++ {
		clk.advance(15 * time.Second)
		mon.Sweep(ctx)
		if h := unitStatus(m, "android-b").Health; h.State != api.HealthSuspended || h.PassStreak != i+1 {
			t.Fatalf("pass %d: %+v (still suspended until 3 passes)", i+1, h)
		}
	}
	clk.advance(15 * time.Second)
	mon.Sweep(ctx)
	if h := unitStatus(m, "android-b").Health; h.State != api.HealthOK {
		t.Fatalf("not resumed after 3 passes: %+v", h)
	}
	if v, _ := m.Get(b.ID); v.State != api.StateActive || v.Unit != "android-b" {
		t.Fatalf("waiter did not land on the resumed unit: %+v", v)
	}
	ev := m.Health().Events
	if len(ev) != 3 || ev[1].To != api.HealthSuspended || ev[2].From != api.HealthSuspended || ev[2].To != api.HealthOK {
		t.Fatalf("events: %+v", ev)
	}
	if got := m.Metrics().HealthCounters.Resumes; got != 1 {
		t.Fatalf("resumes = %d", got)
	}
}

// A released unit is withheld until it passes one check; a passing check frees it
// for the waiter at once.
func TestReleaseGate(t *testing.T) {
	m, _, mon, _ := newHealthBench(t, health.Thresholds{SuspendAfter: 3, ResumeAfter: 2})
	ctx := context.Background()
	a := m.Reserve(ctx, req2("ci-1", "c6-blue"))
	b := m.Reserve(ctx, req2("ci-2", "c6-blue"))
	if a.State != api.StateActive || b.State != api.StateQueued {
		t.Fatalf("a=%s b=%s", a.State, b.State)
	}
	select {
	case <-m.HealthKick():
		t.Fatal("kick before any release")
	default:
	}
	if err := m.Release(ctx, a.ID, "done"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.HealthKick():
	default:
		t.Fatal("release did not ask for a check")
	}
	if v, _ := m.Get(b.ID); v.State != api.StateQueued {
		t.Fatalf("granted before the post-release check: %s", v.State)
	}
	if got := m.ProbeCandidates(); len(got) == 0 || got[0] != "c6-blue" {
		t.Fatalf("gated component not probed first: %v", got)
	}
	mon.Sweep(ctx)
	if v, _ := m.Get(b.ID); v.State != api.StateActive {
		t.Fatalf("not granted after a passing check: %s", v.State)
	}
}

func req2(owner, unit string) api.ReserveRequest {
	r := req(owner)
	r.Unit = unit
	return r
}

// Suspension survives a daemon restart: the next daemon does not hand the unit
// out before its first probe.
func TestSuspensionPersists(t *testing.T) {
	dir := t.TempDir()
	m, fc, mon, _ := newHealthBench(t, health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}, WithStateDir(dir))
	fc.broken["moto-b"] = "adb: no devices"
	mon.Sweep(context.Background())
	if len(m.Status().SuspendedUnits) == 0 {
		t.Fatal("not suspended")
	}
	m2 := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithStateDir(dir),
		WithHealth(health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}))
	if got := strings.Join(m2.Status().SuspendedUnits, ","); got != "android-b,moto-b" {
		t.Fatalf("after restart suspended = %q", got)
	}
	r := m2.Reserve(context.Background(), req2("ci", "android-b"))
	if r.State != api.StateReleased || !strings.Contains(r.Message, "adb: no devices") {
		t.Fatalf("restored suspension not enforced: %+v", r)
	}
}

// With health off (the default) nothing is withheld and Status has no Health.
func TestHealthOffIsInert(t *testing.T) {
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()))
	if m.ProbeCandidates() != nil {
		t.Fatal("candidates with health off")
	}
	if h := unitStatus(m, "android-b").Health; h != nil {
		t.Fatalf("health with checks off: %+v", h)
	}
}

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

func thermalBench() []runner.Unit {
	c := func(n, mac string) runner.Component { return runner.Component{Name: n, Kind: "usb", MatchSerial: mac} }
	return []runner.Unit{
		{Name: "c6-a", Type: "esp32c6", Capabilities: []string{"chip:esp32c6"}, Components: []runner.Component{c("c6-a", "00:00:5e:00:53:1a")}},
		{Name: "c5-a", Type: "esp32c5", Capabilities: []string{"chip:esp32c5"}, Components: []runner.Component{c("c5-a", "00:00:5e:00:53:1c")}},
	}
}

func temp(c float64) ThermalReading { return ThermalReading{TempC: c, Sensor: "cpu-thermal"} }

func thermalState(t *testing.T, m *Manager) *api.HostThermal {
	t.Helper()
	th := m.Status().Thermal
	if th == nil {
		t.Fatal("Status.Thermal is nil with the guard on")
	}
	if h := m.Health().Thermal; h == nil || h.State != th.State {
		t.Fatalf("Health().Thermal %+v disagrees with Status %+v", h, th)
	}
	return th
}

func TestNextThermalStateHysteresis(t *testing.T) {
	cfg := DefaultThermal
	for _, c := range []struct {
		cur  string
		t    float64
		want string
	}{
		{api.ThermalOK, 60, api.ThermalOK},
		{api.ThermalOK, 80, api.ThermalWarm},
		{api.ThermalWarm, 84.9, api.ThermalWarm},
		{api.ThermalWarm, 85, api.ThermalHot},
		{api.ThermalHot, 84, api.ThermalHot}, // still cooling
		{api.ThermalHot, 75, api.ThermalHot}, // not yet below resume
		{api.ThermalHot, 74.9, api.ThermalOK},
		{api.ThermalWarm, 79.9, api.ThermalOK},
	} {
		if got := nextThermalState(c.cur, cfg, c.t); got != c.want {
			t.Errorf("%s at %.1f -> %s, want %s", c.cur, c.t, got, c.want)
		}
	}
	for _, bad := range []ThermalConfig{{80, 85, 85, time.Minute}, {90, 85, 75, time.Minute}, {0, 85, 75, time.Minute}, {80, 85, 75, 0}} {
		if bad.Validate() == nil {
			t.Errorf("%+v validated", bad)
		}
	}
	if DefaultThermal.Validate() != nil {
		t.Error("defaults invalid")
	}
}

// setupHot: one running hold per unit type, one waiter queued behind the C5.
func setupHot(t *testing.T) (*Manager, *fakeClock, api.Reservation, api.Reservation, api.Reservation) {
	t.Helper()
	clk := newClock()
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(thermalBench()), WithClock(clk.now), WithThermal(DefaultThermal))
	ctx := context.Background()
	if th := thermalState(t, m); th.State != api.ThermalUnreadable || th.Error == "" {
		t.Fatalf("before any reading: %+v, want unreadable with a reason (not cool)", th)
	}
	m.ObserveThermal(ctx, temp(60))
	if th := thermalState(t, m); th.State != api.ThermalOK || th.TempC != 60 || th.Sensor != "cpu-thermal" {
		t.Fatalf("at 60: %+v", th)
	}
	running := m.Reserve(ctx, typed("ci", "esp32c6"))
	busy := m.Reserve(ctx, typed("ci", "esp32c5"))
	queued := m.Reserve(ctx, typed("ci2", "esp32c5"))
	if running.State != api.StateActive || busy.State != api.StateActive || queued.State != api.StateQueued {
		t.Fatalf("setup: %s %s %s", running.State, busy.State, queued.State)
	}
	clk.advance(time.Minute)
	m.ObserveThermal(ctx, temp(81))
	if th := thermalState(t, m); th.State != api.ThermalWarm {
		t.Fatalf("at 81: %+v, want warm", th)
	}
	if state(t, m, queued.ID) != api.StateQueued {
		t.Fatal("warm alone ended a queued request")
	}
	clk.advance(time.Minute)
	m.ObserveThermal(ctx, temp(86.5))
	th := thermalState(t, m)
	if th.State != api.ThermalHot || th.PeakC != 86.5 || th.RigDownAt == nil || !th.RigDownAt.Equal(clk.now().Add(DefaultThermal.RigDownAfter)) {
		t.Fatalf("at 86.5: %+v, want hot with rig_down_at = now + limit", th)
	}
	return m, clk, *running, *busy, *queued
}

func blocked(t *testing.T, m *Manager, id string) string {
	t.Helper()
	v, err := m.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != api.StateQueued {
		t.Fatalf("%s: %s (%s), want still queued", id, v.State, v.Message)
	}
	return v.Blocked
}

// A short hot spell (rig 4 touches 81-88 °C for a few minutes under CI load)
// fails nothing: waiters keep their place marked Blocked "hot", new requests
// queue the same way, nothing starts while hot (not even on a freed unit), the
// host promises no start time, running holds keep running, and once it is below
// the resume threshold the waiters start.
func TestThermalShortHotSpellFailsNothing(t *testing.T) {
	m, clk, running, busy, queued := setupHot(t)
	ctx := context.Background()
	if b := blocked(t, m, queued.ID); b != api.BlockedHot {
		t.Fatalf("queued while hot: blocked %q, want %q", b, api.BlockedHot)
	}
	fresh := m.Reserve(ctx, typed("ci3", "esp32c6"))
	if fresh.State != api.StateQueued || fresh.Blocked != api.BlockedHot {
		t.Fatalf("new request while hot: %+v, want queued, blocked hot", fresh)
	}
	for _, tq := range m.QueueSummary().Types {
		if tq.EtaNewSeconds != nil {
			t.Fatalf("hot host promises a start time for %s: %v", tq.Type, tq.EtaNewSeconds)
		}
	}
	if err := m.Release(ctx, running.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if state(t, m, fresh.ID) != api.StateQueued {
		t.Fatal("a unit freed while hot was granted")
	}
	// Cooling, but not below resume, for 9 minutes: still hot, still waiting.
	for i := 0; i < 9; i++ {
		clk.advance(time.Minute)
		m.ObserveThermal(ctx, temp(78))
	}
	if th := thermalState(t, m); th.State != api.ThermalHot {
		t.Fatalf("at 78 after hot: %+v, want still hot", th)
	}
	// An unreadable sensor while hot never counts as cooled.
	m.ObserveThermal(ctx, ThermalReading{Err: errors.New("read failed")})
	if th := thermalState(t, m); th.State != api.ThermalHot || th.Error == "" {
		t.Fatalf("unreadable while hot: %+v, want hot with the error shown", th)
	}
	blocked(t, m, queued.ID)
	blocked(t, m, fresh.ID)
	clk.advance(30 * time.Second) // 9.5 min hot: still inside the limit
	m.ObserveThermal(ctx, temp(74))
	if th := thermalState(t, m); th.State != api.ThermalOK || th.RigDownAt != nil {
		t.Fatalf("at 74: %+v, want ok", th)
	}
	if state(t, m, fresh.ID) != api.StateActive {
		t.Fatal("waiter did not start after cooling")
	}
	if state(t, m, busy.ID) != api.StateActive || state(t, m, queued.ID) != api.StateQueued {
		t.Fatal("running hold cut, or the C5 waiter skipped its turn")
	}
	if met := m.Metrics().Thermal; met == nil || met.HotN != 1 || met.RigDownN != 0 || met.Fails != 1 || !met.Readable || met.PeakC != 86.5 {
		t.Fatalf("metrics: %+v", met)
	}
	var hot, warm int
	for _, e := range m.Health().Events {
		if e.Component == "host:thermal" {
			switch e.To {
			case api.ThermalHot:
				hot++
			case api.ThermalWarm:
				warm++
			}
		}
	}
	if hot != 1 || warm != 1 {
		t.Fatalf("thermal events: hot %d warm %d, want 1 and 1", hot, warm)
	}
}

// A host still hot after the limit fails its waiters, and new requests, as
// rig-down (CI retries elsewhere and counts rig trouble); running holds still
// finish; once cool, requests are granted again.
func TestThermalLongHotSpellIsRigDownAfterTheLimit(t *testing.T) {
	m, clk, running, busy, queued := setupHot(t)
	ctx := context.Background()
	clk.advance(DefaultThermal.RigDownAfter - time.Second)
	m.ObserveThermal(ctx, temp(88))
	if b := blocked(t, m, queued.ID); b != api.BlockedHot {
		t.Fatalf("one second before the limit: blocked %q", b)
	}
	clk.advance(time.Second)
	m.ObserveThermal(ctx, temp(88))
	v, err := m.Get(queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) || !strings.Contains(v.Message, "too hot") || v.Blocked != api.BlockedSuspended {
		t.Fatalf("waiter after the limit: %+v, want released rig-down naming the heat", v)
	}
	fresh := m.Reserve(ctx, typed("ci3", "esp32c6"))
	if fresh.State != api.StateReleased || !strings.HasPrefix(fresh.Message, ReasonRigDown) {
		t.Fatalf("new request after the limit: %+v, want rig-down at once", fresh)
	}
	for _, id := range []string{running.ID, busy.ID} {
		if state(t, m, id) != api.StateActive {
			t.Fatalf("running reservation %s was cut by heat", id)
		}
	}
	// Repeated readings don't count the same spell twice.
	clk.advance(time.Minute)
	m.ObserveThermal(ctx, temp(87))
	if met := m.Metrics().Thermal; met.RigDownN != 1 || met.HotN != 1 {
		t.Fatalf("metrics: %+v, want one hot spell, one rig-down", met)
	}
	clk.advance(time.Minute)
	m.ObserveThermal(ctx, temp(70))
	if err := m.Release(ctx, running.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if r := m.Reserve(ctx, typed("ci5", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("after cooling: %+v, want granted", r)
	}
	// A new spell starts its own limit.
	m.ObserveThermal(ctx, temp(90))
	if r := m.Reserve(ctx, typed("ci6", "esp32c6")); r.State != api.StateQueued || r.Blocked != api.BlockedHot {
		t.Fatalf("second spell, just started: %+v, want queued blocked hot", r)
	}
}

// An unreadable sensor is shown, never taken for cool or hot: work still starts.
func TestThermalUnreadableIsShownNotCool(t *testing.T) {
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(thermalBench()), WithClock(newClock().now), WithThermal(DefaultThermal))
	ctx := context.Background()
	m.ObserveThermal(ctx, temp(65))
	m.ObserveThermal(ctx, ThermalReading{Err: errors.New("no sensor matches /x")})
	th := thermalState(t, m)
	if th.State != api.ThermalUnreadable || !strings.Contains(th.Error, "no sensor") || th.TempC != 0 {
		t.Fatalf("%+v, want unreadable with the reason and no stale temperature", th)
	}
	if met := m.Metrics().Thermal; met.Readable {
		t.Fatalf("metrics say readable: %+v", met)
	}
	if r := m.Reserve(ctx, typed("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("unreadable blocked work: %+v", r)
	}
	m.ObserveThermal(ctx, temp(66))
	if th := thermalState(t, m); th.State != api.ThermalOK || th.Error != "" {
		t.Fatalf("readable again: %+v", th)
	}
}

// Cooling down never lifts the operator's maintenance cordon.
func TestThermalDoesNotTouchCordon(t *testing.T) {
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(thermalBench()), WithClock(newClock().now), WithThermal(DefaultThermal))
	ctx := context.Background()
	m.Cordon()
	m.ObserveThermal(ctx, temp(90))
	m.ObserveThermal(ctx, temp(60))
	if !m.Status().Cordoned {
		t.Fatal("cooling lifted the cordon")
	}
	if r := m.Reserve(ctx, typed("ci", "esp32c6")); r.State == api.StateActive {
		t.Fatalf("granted while cordoned: %+v", r)
	}
}

func TestThermalOffByDefault(t *testing.T) {
	m := New("rig", time.Hour, newFakeRunner(), WithUnits(thermalBench()))
	m.ObserveThermal(context.Background(), temp(99))
	if m.Status().Thermal != nil || m.Metrics().Thermal != nil {
		t.Fatal("guard reports while off")
	}
	if r := m.Reserve(context.Background(), typed("ci", "esp32c6")); r.State != api.StateActive {
		t.Fatalf("guard off but blocked: %+v", r)
	}
}

func TestReadThermalZones(t *testing.T) {
	dir := t.TempDir()
	zone := func(n, typ, val string) {
		d := filepath.Join(dir, n)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if typ != "" {
			os.WriteFile(filepath.Join(d, "type"), []byte(typ+"\n"), 0o644)
		}
		os.WriteFile(filepath.Join(d, "temp"), []byte(val), 0o644)
	}
	zone("thermal_zone0", "cpu-thermal", "81111\n")
	zone("thermal_zone1", "gpu-thermal", "74444\n")
	zone("thermal_zone2", "", "garbage")
	zone("thermal_zone3", "bogus", "-273000")
	rd := ReadThermalZones(filepath.Join(dir, "thermal_zone*", "temp"))
	if rd.Err != nil || rd.TempC != 81.111 || rd.Sensor != "cpu-thermal" {
		t.Fatalf("%+v, want 81.111 cpu-thermal", rd)
	}
	if rd := ReadThermalZones(filepath.Join(dir, "none*", "temp")); rd.Err == nil {
		t.Fatalf("no sensors: %+v, want an error", rd)
	}
	bad := t.TempDir()
	os.MkdirAll(filepath.Join(bad, "z"), 0o755)
	os.WriteFile(filepath.Join(bad, "z", "temp"), []byte("x"), 0o644)
	if rd := ReadThermalZones(filepath.Join(bad, "*", "temp")); rd.Err == nil || !strings.Contains(rd.Err.Error(), "no sensor readable") {
		t.Fatalf("only unreadable sensors: %+v", rd)
	}
}

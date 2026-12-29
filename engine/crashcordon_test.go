package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/health"
)

// A host that went down while the daemon ran (power cut, thermal poweroff: a new boot id)
// comes back cordoned, and stays so across restarts until released; a clean stop, or a
// daemon restart on the same boot, does not cordon.
func TestCrashCordon(t *testing.T) {
	dir := t.TempDir()
	boot := filepath.Join(dir, "boot_id")
	state := filepath.Join(dir, "state")
	setBoot := func(id string) {
		if err := os.WriteFile(boot, []byte(id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := func() *Manager {
		return New("h", time.Minute, nil, WithStateDir(state), WithCrashCordon(boot))
	}
	cordoned := func(m *Manager) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.cordoned
	}

	setBoot("boot-1")
	m := start() // first start ever: no marker
	if cordoned(m) {
		t.Fatal("first start cordoned")
	}
	m = start() // daemon crashed and restarted, same boot
	if cordoned(m) {
		t.Fatal("same-boot daemon restart cordoned")
	}
	m.StoppedCleanly()
	setBoot("boot-2") // planned reboot: the daemon was stopped first
	m = start()
	if cordoned(m) {
		t.Fatal("clean stop + reboot cordoned")
	}
	setBoot("boot-3") // the host went down while the daemon ran
	m = start()
	if !cordoned(m) {
		t.Fatal("host that went down did not come back cordoned")
	}
	m.StoppedCleanly()
	m = start() // still in maintenance until released (persisted like a manual cordon)
	if !cordoned(m) {
		t.Fatal("cordon lost across a restart")
	}
	m.Uncordon(context.Background())
	m = start()
	if cordoned(m) {
		t.Fatal("released host cordoned again")
	}
}

// Without the option (or a state dir) nothing is written and nothing is cordoned.
func TestCrashCordonOffByDefault(t *testing.T) {
	dir := t.TempDir()
	m := New("h", time.Minute, nil, WithStateDir(dir))
	m.StoppedCleanly()
	if _, err := os.Stat(filepath.Join(dir, runningMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker written without the option: %v", err)
	}
	m = New("h", time.Minute, nil, WithCrashCordon(filepath.Join(dir, "nope")))
	if m.cordoned {
		t.Fatal("cordoned without a state dir")
	}
}

// crashBench: a host whose previous run ended with the host going down (a new boot id), with
// the thermal guard and the DUT self-check on, on a fake clock. Returns the manager after the
// crash start, a probe helper and a restart helper (a later crash: bump the boot id first).
type crashBench struct {
	t     *testing.T
	dir   string
	clk   *fakeClock
	m     *Manager
	bootN int
}

func newCrashBench(t *testing.T) *crashBench {
	b := &crashBench{t: t, dir: t.TempDir(), clk: newClock()}
	b.boot()
	b.start() // first start ever: arms the marker
	b.boot()  // the host goes down
	b.start()
	return b
}

func (b *crashBench) boot() {
	b.bootN++
	if err := os.WriteFile(filepath.Join(b.dir, "boot_id"), []byte(fmt.Sprintf("boot-%d\n", b.bootN)), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *crashBench) start() {
	b.m = New("rig", time.Hour, newFakeRunner(), WithUnits(thermalBench()), WithClock(b.clk.now),
		WithThermal(DefaultThermal), WithHealth(health.Thresholds{SuspendAfter: 1, ResumeAfter: 1}),
		WithStateDir(filepath.Join(b.dir, "state")), WithCrashCordon(filepath.Join(b.dir, "boot_id")))
}

func (b *crashBench) probe(name string, err error) {
	b.t.Helper()
	if _, ok := b.m.BeginProbe(name); !ok {
		b.t.Fatalf("probe %s refused", name)
	}
	b.m.EndProbe(context.Background(), name, "usb", err)
}

// cool feeds a reading every 15 s for d.
func (b *crashBench) temps(c float64, d time.Duration) {
	for end := b.clk.now().Add(d); b.clk.now().Before(end); b.clk.advance(15 * time.Second) {
		b.m.ObserveThermal(context.Background(), temp(c))
	}
}

// After 30 min below 75 °C with every DUT passing its self-check, the host releases itself
// and records it; not a moment before.
func TestCrashCordonReleasesItself(t *testing.T) {
	b := newCrashBench(t)
	mt := b.m.Maintenance()
	if !mt.Cordoned || mt.HostWentDown == "" {
		t.Fatalf("after the host went down: %+v", mt)
	}
	b.temps(70, time.Minute)
	b.probe("c6-a", nil)
	b.probe("c5-a", nil)
	b.temps(70, 27*time.Minute) // 28 min below 75: still waiting
	if mt := b.m.Maintenance(); !mt.Cordoned || !strings.HasPrefix(mt.AutoRelease, "waiting:") {
		t.Fatalf("released early: %+v", mt)
	}
	b.temps(80, time.Minute) // a warm spell restarts the 30 min
	b.temps(70, 29*time.Minute)
	if mt := b.m.Maintenance(); !mt.Cordoned {
		t.Fatalf("released before 30 min cool after the warm spell: %+v", mt)
	}
	b.temps(70, 2*time.Minute)
	if mt := b.m.Maintenance(); mt.Cordoned {
		t.Fatalf("not released after 30 min cool + self-check: %+v", mt)
	}
	h := b.m.Health()
	found := false
	for _, ev := range h.Events {
		if ev.Component == "host:maintenance" && ev.To == "released" {
			found = true
		}
	}
	if !found {
		t.Fatalf("release not recorded: %+v", h.Events)
	}
	b.start() // and it stays released across a restart
	if b.m.Maintenance().Cordoned {
		t.Fatal("cordoned again after its own release")
	}
}

// An unreadable temperature or a failed DUT check keeps it in maintenance, and says so.
func TestCrashCordonStaysWhenNotProvenSafe(t *testing.T) {
	b := newCrashBench(t)
	b.probe("c6-a", nil)
	b.probe("c5-a", nil)
	for i := 0; i < 200; i++ { // 50 min of unreadable sensor
		b.m.ObserveThermal(context.Background(), ThermalReading{Err: errors.New("read failed")})
		b.clk.advance(15 * time.Second)
	}
	if mt := b.m.Maintenance(); !mt.Cordoned || !strings.Contains(mt.AutoRelease, "can't be read") {
		t.Fatalf("unreadable temperature: %+v", mt)
	}
	b.probe("c5-a", errors.New("no serial"))
	b.temps(70, 40*time.Minute)
	if mt := b.m.Maintenance(); !mt.Cordoned || !strings.Contains(mt.AutoRelease, "self-check failed: c5-a") {
		t.Fatalf("failed DUT check: %+v", mt)
	}
	b.probe("c5-a", nil) // it recovers: then it goes
	b.temps(70, 15*time.Second)
	if mt := b.m.Maintenance(); mt.Cordoned {
		t.Fatalf("not released once the DUT passed again: %+v", mt)
	}
}

// A second crash within 24 h is released only by hand, however cool and healthy.
func TestCrashCordonSecondCrashIsManual(t *testing.T) {
	b := newCrashBench(t)
	b.probe("c6-a", nil)
	b.probe("c5-a", nil)
	b.temps(70, 31*time.Minute)
	if b.m.Maintenance().Cordoned {
		t.Fatal("first crash did not release itself")
	}
	b.clk.advance(3 * time.Hour)
	b.boot() // down again, 3.5 h later
	b.start()
	b.probe("c6-a", nil)
	b.probe("c5-a", nil)
	b.temps(70, 2*time.Hour)
	mt := b.m.Maintenance()
	if !mt.Cordoned || !strings.Contains(mt.AutoRelease, "by hand") {
		t.Fatalf("second crash in 24 h: %+v", mt)
	}
	b.start() // a daemon restart keeps it manual
	if mt := b.m.Maintenance(); !mt.Cordoned || !strings.Contains(mt.AutoRelease, "by hand") {
		t.Fatalf("after a daemon restart: %+v", mt)
	}
	b.m.Uncordon(context.Background())
	if b.m.Maintenance().Cordoned {
		t.Fatal("manual release failed")
	}
	b.clk.advance(25 * time.Hour) // a crash a day later releases itself again
	b.boot()
	b.start()
	b.probe("c6-a", nil)
	b.probe("c5-a", nil)
	b.temps(70, 31*time.Minute)
	if b.m.Maintenance().Cordoned {
		t.Fatal("a crash 25 h later did not release itself")
	}
}

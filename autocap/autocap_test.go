package autocap

import (
	"strings"
	"testing"
	"time"
)

// sim drives an Advisor with logical time: one sample a minute, cumulative
// counters advanced by the test.
type sim struct {
	t   *testing.T
	a   *Advisor
	now time.Time
	s   Sample
}

func newSim(t *testing.T, cfg Config, units, live int) *sim {
	t.Helper()
	at := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	return &sim{t: t, a: New(cfg), now: at, s: Sample{
		At: at, Units: units, LiveCap: live,
		MemTotal: 2e9, MemAvail: 1e9, MemOK: true, Load1: 0.5, CPUs: 4, LoadOK: true, OverCurrentOK: true,
	}}
}

// run holds `active` units for d, calling each(minute) before every sample so the
// test can bump counters.
func (s *sim) run(active int, d time.Duration, each func(i int, smp *Sample)) {
	for i := 0; i < int(d/time.Minute); i++ {
		s.s.Active = active
		if each != nil {
			each(i, &s.s)
		}
		s.s.At = s.now
		s.a.Observe(s.s)
		s.now = s.now.Add(time.Minute)
	}
}

func (s *sim) sug() Suggestion { return s.a.Suggest() }

func signal(sg Suggestion, name string) SignalReport {
	for _, r := range sg.Signals {
		if r.Name == name {
			return r
		}
	}
	return SignalReport{}
}

// A fresh advisor with no evidence keeps the live cap: lowering needs evidence of
// stress, and there is no evidence that more is safe either.
func TestNoEvidenceKeepsLiveCap(t *testing.T) {
	s := newSim(t, Config{}, 6, 4)
	s.run(0, 10*time.Minute, nil)
	g := s.sug()
	if g.MaxConcurrent != 4 || g.Target != 4 {
		t.Fatalf("want 4/4, got %d/%d: %v", g.MaxConcurrent, g.Target, g.Reasons)
	}
	if g.Mode != ModeAdvisory || !strings.Contains(strings.Join(g.Reasons, "\n"), "nothing is applied") {
		t.Fatalf("must say it is advisory: %+v", g.Reasons)
	}
}

// Healthy time at every level up to the live cap suggests one step past it, and
// the step only lands after the hold-down (hysteresis).
func TestHealthyExploresOneStepWithHysteresis(t *testing.T) {
	s := newSim(t, Config{}, 6, 4)
	s.run(4, 10*time.Minute, nil) // first sample pins the suggestion at the live cap
	if g := s.sug(); g.MaxConcurrent != 4 {
		t.Fatalf("start: %d", g.MaxConcurrent)
	}
	for k := 1; k <= 4; k++ {
		s.run(k, 3*time.Hour, nil)
	}
	g := s.sug()
	if g.Target != 5 {
		t.Fatalf("healthy through 4 active: target should be 5, got %d: %v", g.Target, g.Reasons)
	}
	if g.MaxConcurrent != 5 {
		t.Fatalf("target held for hours: suggestion should have stepped to 5, got %d", g.MaxConcurrent)
	}
	// Run at 5 for less than the hold-down after it becomes healthy: no further step.
	s.run(5, 2*time.Hour+10*time.Minute, nil) // 5 becomes judged (2h) -> target 6
	g = s.sug()
	if g.Target != 6 || g.MaxConcurrent != 5 {
		t.Fatalf("just judged 5 healthy: want target 6, still suggesting 5; got %d/%d", g.Target, g.MaxConcurrent)
	}
	s.run(5, 30*time.Minute, nil)
	if g = s.sug(); g.MaxConcurrent != 6 {
		t.Fatalf("after the hold-down the suggestion steps to 6, got %d", g.MaxConcurrent)
	}
	s.run(6, 4*time.Hour, nil)
	if g = s.sug(); g.Target != 6 || g.MaxConcurrent != 6 {
		t.Fatalf("never past the unit count: %d/%d", g.Target, g.MaxConcurrent)
	}
}

// The rig-1/rig-2 failure of 2026-10-28: a fourth board pushed the USB budget
// over, and the hub logged over-current on every port. Over-current events at 4
// active cap the suggestion at 3, and the reason names the signal.
func TestOverCurrentAtLevelLowersSuggestion(t *testing.T) {
	s := newSim(t, Config{}, 4, 4)
	for k := 1; k <= 3; k++ {
		s.run(k, 3*time.Hour, nil)
	}
	s.run(4, 3*time.Hour, func(i int, smp *Sample) {
		if i%10 == 5 {
			smp.OverCurrent += 4 // every port at once, a few times an hour
		}
	})
	s.run(4, time.Hour, nil) // let several hold-downs pass
	g := s.sug()
	if g.Target != 3 || g.MaxConcurrent != 3 {
		t.Fatalf("want 3/3, got %d/%d: %v", g.Target, g.MaxConcurrent, g.Reasons)
	}
	r := signal(g, SigUSBPower)
	if r.Status != StatusStress || r.Ceiling != 3 {
		t.Fatalf("usb-power: %+v", r)
	}
	if !strings.Contains(g.Reasons[0], "stress first seen at 4 active (usb-power)") {
		t.Fatalf("reason: %v", g.Reasons)
	}
	if g.Levels[3].Stressed[0] != SigUSBPower {
		t.Fatalf("level 4 report: %+v", g.Levels[3])
	}
}

// One over-current burst (the hub bumps every port's count at once) is one
// over-current minute, not N events: a single incident never moves the cap.
func TestSingleOverCurrentBurstIsNotStress(t *testing.T) {
	s := newSim(t, Config{}, 4, 4)
	for k := 1; k <= 4; k++ {
		s.run(k, 3*time.Hour, func(i int, smp *Sample) {
			if k == 4 && i == 30 {
				smp.OverCurrent += 8
			}
		})
	}
	if g := s.sug(); g.Target != 4 || signal(g, SigUSBPower).Status != StatusOK {
		t.Fatalf("one burst: target %d %+v", g.Target, signal(g, SigUSBPower))
	}
}

// The measured holder-lost shape (2026-12-07..21, rigs 1/2/4/5): ~10% of holds end
// by lease expiry at EVERY level (CI cancellations), so it is no reason to lower.
func TestFlatHolderLostIsNotStress(t *testing.T) {
	s := newSim(t, Config{}, 5, 5)
	for k := 1; k <= 5; k++ {
		s.run(k, 4*time.Hour, func(i int, smp *Sample) {
			if i%2 == 0 { // a hold ends every 2 min
				smp.HoldEnds++
				if i%20 == 0 { // one in ten lost
					smp.HoldsLost++
				}
			}
		})
	}
	g := s.sug()
	if g.Target != 5 {
		t.Fatalf("flat 10%% holder-lost must not lower the cap: %d %v", g.Target, g.Reasons)
	}
	if r := signal(g, SigHolderLost); r.Status != StatusOK {
		t.Fatalf("holder-lost: %+v", r)
	}
}

// Holder-lost that climbs with load (here 50% at 5 active vs 10% below) is stress.
func TestRisingHolderLostIsStress(t *testing.T) {
	s := newSim(t, Config{ReportOnly: map[string]bool{}}, 5, 5) // holder-lost deciding
	risingHolderLost(s)
	g := s.sug()
	if g.Target != 4 {
		t.Fatalf("want 4, got %d: %v", g.Target, g.Reasons)
	}
	if r := signal(g, SigHolderLost); r.Status != StatusStress || r.Ceiling != 4 {
		t.Fatalf("holder-lost: %+v", r)
	}
}

func risingHolderLost(s *sim) {
	for k := 1; k <= 5; k++ {
		every := 20 // one in ten holds lost
		if k == 5 {
			every = 4 // one in two
		}
		s.run(k, 4*time.Hour, func(i int, smp *Sample) {
			if i%2 == 0 {
				smp.HoldEnds++
				if i%every == 0 {
					smp.HoldsLost++
				}
			}
		})
	}
	s.run(5, time.Hour, nil)
}

// By default holder-lost is report-only (it tracks CI demand, see
// DefaultReportOnly): the same evidence shows as "watch" and leaves the target.
func TestHolderLostReportOnlyByDefault(t *testing.T) {
	s := newSim(t, Config{}, 5, 5)
	risingHolderLost(s)
	g := s.sug()
	if g.Target != 5 {
		t.Fatalf("report-only must not move the target: %d %v", g.Target, g.Reasons)
	}
	if r := signal(g, SigHolderLost); r.Status != StatusWatch || r.Ceiling != 0 || !strings.Contains(r.Detail, "report-only") {
		t.Fatalf("holder-lost: %+v", r)
	}
	if lv := g.Levels[4]; len(lv.Watch) != 1 || len(lv.Stressed) != 0 {
		t.Fatalf("level 5: %+v", lv)
	}
}

// Boards dropping off the bus while held (brown-outs, bus resets) far above the
// lower levels' rate is stress; the same low rate everywhere is not.
func TestDropoutsRelativeToLowerLevels(t *testing.T) {
	s := newSim(t, Config{}, 6, 6)
	bump := func(every int) func(int, *Sample) {
		return func(i int, smp *Sample) {
			if every > 0 && i%every == 0 {
				smp.Dropouts++
			}
		}
	}
	// Every level resets its boards at the same per-board rate (one per board per
	// 2 h): k boards held, k times the dropouts, and no stress.
	for k := 1; k <= 4; k++ {
		s.run(k, 4*time.Hour, bump(120/k))
	}
	if g := s.sug(); signal(g, SigUSBDropout).Status != StatusOK {
		t.Fatalf("per-board rate flat across levels: %+v", signal(g, SigUSBDropout))
	}
	s.run(5, 4*time.Hour, bump(10)) // six an hour at 5 boards: ~2.4x the per-board rate
	s.run(6, 4*time.Hour, bump(5))
	s.run(6, time.Hour, nil)
	g := s.sug()
	if g.Target != 4 {
		t.Fatalf("want 4, got %d: %v", g.Target, g.Reasons)
	}
	if r := signal(g, SigUSBDropout); r.Status != StatusStress || r.Ceiling != 4 {
		t.Fatalf("usb-dropout: %+v", r)
	}
}

func TestMemoryAndCPUPressure(t *testing.T) {
	s := newSim(t, Config{}, 6, 6)
	for k := 1; k <= 5; k++ {
		s.run(k, 3*time.Hour, nil)
	}
	s.run(6, 3*time.Hour, func(i int, smp *Sample) {
		smp.MemAvail = 1e9
		if i%10 == 0 {
			smp.MemAvail = 1e8 // 5% of 2 GB, 10% of the time
		}
	})
	s.run(5, 3*time.Hour, func(i int, smp *Sample) { smp.MemAvail = 1e9 })
	g := s.sug()
	if g.Target != 5 || signal(g, SigMemory).Status != StatusStress {
		t.Fatalf("memory: target %d %+v", g.Target, signal(g, SigMemory))
	}

	c := newSim(t, Config{}, 6, 6)
	for k := 1; k <= 2; k++ {
		c.run(k, 3*time.Hour, nil)
	}
	c.run(3, 3*time.Hour, func(i int, smp *Sample) { smp.Load1 = 7 }) // 1.75 per CPU on 4
	c.run(3, time.Hour, nil)
	if g := c.sug(); g.Target != 2 || signal(g, SigCPU).Status != StatusStress {
		t.Fatalf("cpu: target %d %+v", g.Target, signal(g, SigCPU))
	}
}

// AP transmit failures: judged against the lower levels' share and only above an
// absolute floor; new or re-associated stations are skipped, not misread.
func TestAirtime(t *testing.T) {
	s := newSim(t, Config{}, 4, 4)
	st := map[string]StationCounters{"a": {}, "b": {}}
	s.s.Stations = st
	feed := func(failPct int64) func(int, *Sample) {
		return func(i int, smp *Sample) {
			n := map[string]StationCounters{}
			for mac, c := range smp.Stations {
				c.TxPackets += 100
				c.TxFailed += failPct
				n[mac] = c
			}
			if i == 30 { // a station re-associates: counters restart
				n["b"] = StationCounters{}
			}
			if i == 31 {
				n["c"] = StationCounters{TxPackets: 1e9, TxFailed: 1e9} // a new station
			}
			smp.Stations = n
		}
	}
	for k := 1; k <= 3; k++ {
		s.run(k, 3*time.Hour, feed(2))
	}
	s.run(4, 3*time.Hour, feed(20))
	s.run(4, time.Hour, nil)
	g := s.sug()
	if g.Target != 3 {
		t.Fatalf("want 3, got %d: %v", g.Target, g.Reasons)
	}
	if r := signal(g, SigAirtime); r.Status != StatusStress {
		t.Fatalf("airtime: %+v", r)
	}
}

// Old stress fades (half-life), and the suggestion climbs back one step per hold.
func TestStressDecaysAndRecovers(t *testing.T) {
	s := newSim(t, Config{}, 4, 4)
	for k := 1; k <= 3; k++ {
		s.run(k, 3*time.Hour, nil)
	}
	s.run(4, 3*time.Hour, func(i int, smp *Sample) {
		if i%10 == 5 {
			smp.OverCurrent += 4
		}
	})
	s.run(3, time.Hour, nil)
	if g := s.sug(); g.MaxConcurrent != 3 {
		t.Fatalf("stressed: %d", g.MaxConcurrent)
	}
	// The fault is fixed: weeks of clean running at 4 wash the events out.
	s.run(4, 14*24*time.Hour, nil)
	g := s.sug()
	if g.Target != 4 || g.MaxConcurrent != 4 {
		t.Fatalf("recovered: %d/%d %v", g.Target, g.MaxConcurrent, g.Reasons)
	}
}

// A gap longer than MaxGap (daemon down) is not attributed, and counters that went
// down (restart / reboot) count from zero instead of wrapping.
func TestGapsAndCounterResets(t *testing.T) {
	s := newSim(t, Config{}, 4, 4)
	s.run(4, 10*time.Minute, nil)
	before := s.a.st.Levels[4].Exposure
	s.now = s.now.Add(6 * time.Hour) // the daemon was down
	s.s.OverCurrent = 0
	s.s.HoldEnds = 0
	s.run(4, time.Minute, nil)
	if got := s.a.st.Levels[4].Exposure; got > before {
		t.Fatalf("gap was attributed: %v -> %v", before, got)
	}
	s.s.OverCurrent, s.s.Dropouts = 1000, 1000
	s.run(4, 2*time.Minute, nil)
	s.s.OverCurrent, s.s.Dropouts = 2, 1 // reboot / restart
	s.run(4, time.Minute, nil)
	l := s.a.st.Levels[4]
	if l.OverCurrent < 1.99 || l.OverCurrent > 2 || l.Dropouts < 999 || l.Dropouts > 1001 {
		t.Fatalf("reset handling: %+v", l)
	}
	// An out-of-order sample is ignored.
	n := s.a.st.Samples
	s.a.Observe(Sample{At: s.now.Add(-time.Hour)})
	if s.a.st.Samples != n {
		t.Fatal("out-of-order sample was taken")
	}
}

// The state survives a restart (the daemon persists it under --state-dir).
func TestPersistRoundTrip(t *testing.T) {
	s := newSim(t, Config{}, 6, 4)
	for k := 1; k <= 4; k++ {
		s.run(k, 3*time.Hour, nil)
	}
	want := s.sug()
	b, err := s.a.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	a2 := New(Config{})
	if err := a2.Restore(b); err != nil {
		t.Fatal(err)
	}
	got := a2.Suggest()
	if got.MaxConcurrent != want.MaxConcurrent || got.Target != want.Target || got.Samples != want.Samples {
		t.Fatalf("restored %+v, want %+v", got, want)
	}
	if err := a2.Restore([]byte(`{"version":9}`)); err == nil {
		t.Fatal("a foreign version must be refused")
	}
}

// Demand: work queued while the cap (not the unit count) held it back.
func TestCapBoundShare(t *testing.T) {
	s := newSim(t, Config{}, 6, 4)
	s.s.Queued = 3
	s.run(4, time.Hour, nil) // at the cap with 2 units free: cap-bound
	s.s.LiveCap = 6
	s.run(6, time.Hour, nil) // at the unit count: not cap-bound
	g := s.sug()
	if g.CapBoundFrac < 0.45 || g.CapBoundFrac > 0.55 {
		t.Fatalf("cap-bound share %v", g.CapBoundFrac)
	}
}

// Same input, same output: no wall clock, no map-order dependence in reports.
func TestDeterministic(t *testing.T) {
	run := func() string {
		s := newSim(t, Config{}, 6, 4)
		for k := 1; k <= 6; k++ {
			s.run(k, 150*time.Minute, func(i int, smp *Sample) {
				if k == 6 && i%10 == 0 {
					smp.OverCurrent++
				}
				smp.HoldEnds++
			})
		}
		g := s.sug()
		return strings.Join(g.Reasons, "|")
	}
	a, b := run(), run()
	if a != b {
		t.Fatalf("not deterministic:\n%s\n%s", a, b)
	}
}

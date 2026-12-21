package autocap

import (
	"bufio"
	"compress/gzip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// replayMeasured feeds 14 days of the real rigs' Grafana series through an advisor
// per rig (testdata/measured-2026-12-07_21.csv.gz, 5-minute steps). The release
// and lease-expiry counters there include queued reservations, so holder-lost
// reads higher than the daemon's own (active-only) counters would.
func replayMeasured(t *testing.T, cfg Config) map[string]Suggestion {
	t.Helper()
	f, err := os.Open("testdata/measured-2026-12-07_21.csv.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	cpus := map[string]int{"rig-1": 4, "rig-2": 4, "rig-4": 6, "rig-5": 6}
	adv := map[string]*Advisor{}
	sc := bufio.NewScanner(gz)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		c := strings.Split(line, ",")
		n := func(i int) float64 { v, _ := strconv.ParseFloat(c[i], 64); return v }
		a := adv[c[0]]
		if a == nil {
			a = New(cfg)
			adv[c[0]] = a
		}
		a.Observe(Sample{
			At: time.Unix(int64(n(1)), 0).UTC(), Active: int(n(2)), Units: int(n(3)), Queued: int(n(4)),
			Load1: n(5), CPUs: cpus[c[0]], LoadOK: true,
			MemAvail: n(6) * (1 << 20), MemTotal: n(7) * (1 << 20), MemOK: n(7) > 0,
			HoldEnds: uint64(n(8)), HoldsLost: uint64(n(9)), LiveCap: int(n(10)), OverCurrentOK: true,
		})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	out := map[string]Suggestion{}
	for rig, a := range adv {
		out[rig] = a.Suggest()
	}
	return out
}

// On the measured fortnight no deciding signal fires on any rig: the suggestion
// ends at the live cap (rig-1 6, rig-2 5, rig-4 6, rig-5 4, each also its unit
// count or less), and holder-lost shows as "watch" where it tracked CI demand.
func TestMeasuredFortnightSuggestsTheLiveCaps(t *testing.T) {
	got := replayMeasured(t, Config{})
	want := map[string]int{"rig-1": 6, "rig-2": 5, "rig-4": 6, "rig-5": 4}
	for rig, w := range want {
		g := got[rig]
		t.Logf("%s: suggested %d target %d live %d units %d; %s", rig, g.MaxConcurrent, g.Target, g.Live, g.Units, strings.Join(g.Reasons, " | "))
		if g.MaxConcurrent != w || g.Target != w {
			t.Errorf("%s: suggested %d target %d, want %d", rig, g.MaxConcurrent, g.Target, w)
		}
		for _, s := range g.Signals {
			if s.Status == StatusStress {
				t.Errorf("%s: %s called stress on measured data: %s", rig, s.Name, s.Detail)
			}
		}
	}
}

// With holder-lost deciding, the same data would have cut every rig: the reason
// it is report-only (see DefaultReportOnly).
func TestMeasuredFortnightHolderLostWouldMisfire(t *testing.T) {
	got := replayMeasured(t, Config{ReportOnly: map[string]bool{}})
	cut := 0
	for rig, g := range got {
		if signal(g, SigHolderLost).Status == StatusStress && g.Target < g.Live {
			cut++
		} else {
			t.Logf("%s: not cut (%d/%d)", rig, g.Target, g.Live)
		}
	}
	if cut < 3 {
		t.Fatalf("expected holder-lost to misfire on most rigs, cut %d", cut)
	}
}

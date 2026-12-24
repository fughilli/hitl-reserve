package health

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

var apT0 = time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)

// Documentation MACs (IANA 00:00:5E:00:53:xx) stand in for DUT base MACs.
const (
	dutA = "00:00:5e:00:53:10"
	dutB = "00:00:5e:00:53:20"
	dutC = "00:00:5e:00:53:30"
	// A P4's C6 and a randomized (locally administered) MAC: stations that kept
	// joining rig-5's AP while it ignored the DUTs.
	p4C6     = "00:00:5e:00:53:f0"
	randomMA = "02:00:00:00:00:99"
)

func newTestAP() *APWatch { return NewAPWatch("ap0", DefaultThresholds) }

func joins(kv ...any) map[string]time.Time {
	m := map[string]time.Time{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1].(time.Time)
	}
	return m
}

// sampleEvery feeds n identical samples 15 s apart starting at *now.
func sampleEvery(w *APWatch, s APSample, now *time.Time, n int) Record {
	var rec Record
	for i := 0; i < n; i++ {
		rec, _ = w.Observe(s, nil, *now)
		*now = now.Add(15 * time.Second)
	}
	return rec
}

func grant3(w *APWatch, at time.Time) {
	w.Granted("r1", at, DUTMACs(dutA))
	w.Granted("r2", at.Add(time.Minute), DUTMACs(dutB))
	w.Granted("r3", at.Add(2*time.Minute), DUTMACs(dutC))
}

func TestDUTMACs(t *testing.T) {
	want := []string{"00:00:5e:00:53:10", "00:00:5e:00:53:11", "00:00:5e:00:53:12", "00:00:5e:00:53:13"}
	if got := DUTMACs("00:00:5E:00:53:10"); !reflect.DeepEqual(got, want) {
		t.Errorf("DUTMACs = %v", got)
	}
	if got := DUTMACs("00:00:5e:00:53:ff"); got[1] != "00:00:5e:00:54:00" {
		t.Errorf("carry: %v", got)
	}
	for _, s := range []string{"", "5CF7179782", randomMA, "R5CT1234ABC"} {
		if got := DUTMACs(s); got != nil {
			t.Errorf("DUTMACs(%q) = %v, want nil", s, got)
		}
	}
}

// The interface itself failing (gone, or no longer an AP) fails every sample;
// SuspendAfter of them in a row mark the AP down.
func TestAPInterfaceFailureGoesDown(t *testing.T) {
	w := newTestAP()
	now := apT0
	bad := APSample{Err: errors.New("interface is in managed mode, not AP")}
	rec := sampleEvery(w, bad, &now, DefaultThresholds.SuspendAfter-1)
	if rec.State != api.HealthSuspect || w.Down() {
		t.Fatalf("after %d failures: %+v", DefaultThresholds.SuspendAfter-1, rec)
	}
	rec = sampleEvery(w, bad, &now, 1)
	if !w.Down() || rec.Reason != "AP ap0: interface is in managed mode, not AP" {
		t.Fatalf("not down after %d failures: %+v", DefaultThresholds.SuspendAfter, rec)
	}
}

// A missing tool is never a failure: no verdict at all.
func TestAPMissingToolIsNoVerdict(t *testing.T) {
	w := newTestAP()
	now := apT0
	grant3(w, now)
	now = now.Add(time.Hour)
	if rec := sampleEvery(w, APSample{NoTool: "iw: executable file not found in $PATH"}, &now, 50); rec.State != "" || rec.Probes != 0 {
		t.Fatalf("missing tool judged: %+v", rec)
	}
}

// Train 1223-302 (rig-5): the AP kept admitting a P4's C6 and randomized MACs,
// and old stations stayed associated, while none of the granted DUTs' MACs got
// in. Only the granted DUTs' MACs meet demand, so the AP goes down.
func TestAPIgnoringTheDUTsGoesDown(t *testing.T) {
	w := newTestAP()
	now := apT0
	grant3(w, now)
	others := func(at time.Time) APSample {
		return APSample{Authorized: 3, Joins: joins(dutA, apT0.Add(-2*time.Hour), p4C6, at.Add(-10*time.Second), randomMA, at.Add(-5*time.Second))}
	}
	// Inside the grace period nothing is judged.
	now = now.Add(2*time.Minute + DefaultAPGrace - time.Second)
	if rec, _ := w.Observe(others(now), nil, now); rec.State != api.HealthOK {
		t.Fatalf("judged inside the grace period: %+v", rec)
	}
	now = now.Add(time.Second)
	var rec Record
	for i := 0; i < DefaultThresholds.SuspendAfter; i++ {
		rec, _ = w.Observe(others(now), nil, now)
		now = now.Add(15 * time.Second)
	}
	if !w.Down() {
		t.Fatalf("AP ignoring every DUT not down: %+v", rec)
	}
	for _, want := range []string{"AP ap0: none of the DUTs of 3 reservations", "3 other stations authorized"} {
		if !strings.Contains(rec.Reason, want) {
			t.Errorf("reason lacks %q: %s", want, rec.Reason)
		}
	}
}

// A healthy AP: each granted DUT joins (on its base MAC or base+N); a DUT that
// joins and later leaves still met its grant.
func TestAPHealthyWhenDUTsJoin(t *testing.T) {
	w := newTestAP()
	now := apT0
	grant3(w, now)
	now = now.Add(3 * time.Minute)
	w.Observe(APSample{Authorized: 3, Joins: joins(dutA, now.Add(-time.Minute), "00:00:5e:00:53:21", now.Add(-30*time.Second), dutC, now.Add(-5*time.Second))}, nil, now)
	now = now.Add(time.Hour / 4)
	if rec := sampleEvery(w, APSample{}, &now, 20); rec.State != api.HealthOK || rec.Failures != 0 {
		t.Fatalf("met grants judged after their DUTs left: %+v", rec)
	}
}

// Fewer than MinDemand unmet reservations, or grants with no known MAC, are no
// verdict.
func TestAPBelowMinDemandIsNoVerdict(t *testing.T) {
	w := newTestAP()
	now := apT0
	w.Granted("serial-only-1", now, DUTMACs(dutA))
	w.Granted("serial-only-2", now, DUTMACs(dutB))
	w.Granted("p4-behind-a-bridge", now, DUTMACs("5CF7179782"))
	w.Granted("p4-behind-a-bridge-2", now, nil)
	now = now.Add(DefaultAPGrace)
	if rec := sampleEvery(w, APSample{}, &now, 40); rec.State != api.HealthOK || rec.Failures != 0 {
		t.Fatalf("judged: %+v", rec)
	}
}

// Demand older than Window no longer counts.
func TestAPOldDemandAgesOut(t *testing.T) {
	w := newTestAP()
	now := apT0
	grant3(w, now)
	now = now.Add(DefaultAPWindow + 3*time.Minute)
	if rec := sampleEvery(w, APSample{}, &now, 10); rec.State != api.HealthOK {
		t.Fatalf("demand older than the window judged: %+v", rec)
	}
}

// A down AP comes back once a DUT (not just any station) joins after the
// failure began, after ResumeAfter passing samples.
func TestAPRecoversWhenADUTJoins(t *testing.T) {
	w := newTestAP()
	now := apT0
	grant3(w, now)
	now = now.Add(2*time.Minute + DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("not down")
	}
	// Other stations joining is not evidence.
	if rec := sampleEvery(w, APSample{Authorized: 2, Joins: joins(p4C6, now, randomMA, now)}, &now, 6); !w.Down() {
		t.Fatalf("down AP released by non-DUT stations: %+v", rec)
	}
	// A retrying DUT gets in (a known unit's MAC, not one of the grants).
	joined := now.Add(-5 * time.Second)
	known := []string{"00:00:5e:00:53:40"}
	s := APSample{Authorized: 1, Joins: joins("00:00:5e:00:53:40", joined)}
	var rec Record
	for i := 0; i < DefaultThresholds.ResumeAfter; i++ {
		if i == DefaultThresholds.ResumeAfter-1 && !w.Down() {
			t.Fatalf("resumed early: %+v", rec)
		}
		rec, _ = w.Observe(s, known, now)
		now = now.Add(15 * time.Second)
	}
	if w.Down() || rec.State != api.HealthOK {
		t.Fatalf("not back after %d passes: %+v", DefaultThresholds.ResumeAfter, rec)
	}
}

// A down AP nobody can re-test lapses after Window with no evidence; fresh
// unmet demand takes it down again.
func TestAPDownLapsesWithoutEvidence(t *testing.T) {
	w := newTestAP()
	w.Window = 20 * time.Minute
	now := apT0
	grant3(w, now)
	now = now.Add(2*time.Minute + DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("not down")
	}
	downAt := now
	var lapsed bool
	var rec Record
	for steps := 0; !lapsed && steps < 400; steps++ {
		rec, lapsed = w.Observe(APSample{}, nil, now)
		now = now.Add(15 * time.Second)
	}
	if !lapsed || w.Down() || rec.State != api.HealthOK {
		t.Fatalf("no lapse: %+v", rec)
	}
	if now.Sub(downAt) < w.Window-w.Grace {
		t.Fatalf("lapsed %s after going down, too early", now.Sub(downAt))
	}
	w.Granted("r4", now, DUTMACs(dutA))
	w.Granted("r5", now, DUTMACs(dutB))
	w.Granted("r6", now, DUTMACs(dutC))
	now = now.Add(DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("still-dead AP not down again after the lapse")
	}
}

// Flap protection is the units' own.
func TestAPFlapping(t *testing.T) {
	w := newTestAP()
	now := apT0
	for i := 0; i < DefaultThresholds.FlapEpisodes; i++ {
		sampleEvery(w, APSample{Err: errors.New("iw dev ap0 info: exit status 237")}, &now, 1)
		if i < DefaultThresholds.FlapEpisodes-1 {
			sampleEvery(w, APSample{Authorized: 1}, &now, 2)
		}
	}
	if !w.Down() || !strings.HasPrefix(w.Record().Reason, "flapping:") {
		t.Fatalf("flapping AP: %+v", w.Record())
	}
}

const apInfo = `Interface ap0
	ifindex 4
	type AP
	channel 11 (2462 MHz), width: 20 MHz, center1: 2462 MHz
`

const apDump = `Station 00:00:5E:00:53:10 (on ap0)
	authorized:	yes
	authenticated:	yes
	associated:	yes
	connected time:	7326 seconds
Station 00:00:5e:00:53:20 (on ap0)
	authorized:	yes
	connected time:	42 seconds
Station 00:00:5e:00:53:30 (on ap0)
	authorized:	no
	authenticated:	yes
	connected time:	3 seconds
`

func TestSampleAP(t *testing.T) {
	now := apT0
	run := func(out map[string]string, err error) func(context.Context, ...string) (string, error) {
		return func(_ context.Context, args ...string) (string, error) {
			if v, ok := out[strings.Join(args, " ")]; ok {
				return v, nil
			}
			if err != nil {
				return "", err
			}
			return "", errors.New("exit status 237")
		}
	}
	s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": apInfo, "dev ap0 station dump": apDump}, nil), now)
	want := joins(dutA, now.Add(-7326*time.Second), dutB, now.Add(-42*time.Second))
	if s.Err != nil || s.Authorized != 2 || !reflect.DeepEqual(s.Joins, want) {
		t.Fatalf("sample = %+v (the unauthorized station must not count)", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": strings.Replace(apInfo, "type AP", "type managed", 1)}, nil), now); s.Err == nil || s.Err.Error() != "interface is in managed mode, not AP" {
		t.Fatalf("managed interface: %+v", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(nil, nil), now); s.Err == nil || !strings.Contains(s.Err.Error(), "iw dev ap0 info") {
		t.Fatalf("missing interface: %+v", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": apInfo}, nil), now); s.Err == nil || !strings.Contains(s.Err.Error(), "station dump") {
		t.Fatalf("dump failing: %+v", s)
	}
	// No iw binary: NoTool, never Err.
	_, notFound := exec.LookPath("/nonexistent/iw")
	if s := SampleAP(context.Background(), "ap0", run(nil, notFound), now); s.Err != nil || s.NoTool == "" {
		t.Fatalf("missing iw: %+v", s)
	}
	_, notFound = exec.LookPath("iw-definitely-not-on-path")
	if s := SampleAP(context.Background(), "ap0", run(nil, notFound), now); s.Err != nil || s.NoTool == "" {
		t.Fatalf("iw not on PATH: %+v", s)
	}
}

package health

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

var apT0 = time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)

func newTestAP() *APWatch {
	w := NewAPWatch("ap0", DefaultThresholds)
	return w
}

// sampleEvery feeds n identical samples 15 s apart starting at *now.
func sampleEvery(w *APWatch, s APSample, now *time.Time, n int) Record {
	var rec Record
	for i := 0; i < n; i++ {
		rec, _ = w.Observe(s, *now)
		*now = now.Add(15 * time.Second)
	}
	return rec
}

// The interface itself failing (gone, or no longer an AP) fails every sample;
// SuspendAfter of them in a row mark the AP down.
func TestAPInterfaceFailureGoesDown(t *testing.T) {
	w := newTestAP()
	now := apT0
	bad := APSample{Err: errors.New("interface is in managed mode, not AP")}
	rec := sampleEvery(w, bad, &now, DefaultThresholds.SuspendAfter-1)
	if rec.State != api.HealthSuspect || w.Down() {
		t.Fatalf("after %d failures: %+v (down=%v)", DefaultThresholds.SuspendAfter-1, rec, w.Down())
	}
	rec = sampleEvery(w, bad, &now, 1)
	if !w.Down() || rec.Reason != "AP ap0: interface is in managed mode, not AP" {
		t.Fatalf("not down after %d failures: %+v", DefaultThresholds.SuspendAfter, rec)
	}
}

// Train 1223-302: idle DUTs stay associated from before, every new DUT is
// refused. Old stations do not meet new demand, so the AP goes down.
func TestAPRefusingNewStationsGoesDown(t *testing.T) {
	w := newTestAP()
	now := apT0
	old := APSample{Authorized: 2, NewestAssoc: apT0.Add(-2 * time.Hour)}
	sampleEvery(w, old, &now, 4)
	for i, id := range []string{"r1", "r2", "r3"} {
		w.Granted(id, now.Add(time.Duration(i)*time.Minute))
	}
	// Inside the grace period nothing is judged.
	now = now.Add(2*time.Minute + DefaultAPGrace - time.Second)
	if rec := sampleEvery(w, old, &now, 1); rec.State != api.HealthOK {
		t.Fatalf("judged inside the grace period: %+v", rec)
	}
	now = now.Add(time.Second)
	rec := sampleEvery(w, old, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatalf("AP refusing every new DUT not down: %+v", rec)
	}
	for _, want := range []string{"AP ap0: no station has joined since 2026-12-23T01:00:00Z", "3 reservations", "2 stations authorized"} {
		if !strings.Contains(rec.Reason, want) {
			t.Errorf("reason lacks %q: %s", want, rec.Reason)
		}
	}
}

// A healthy AP: each grant is followed by a DUT joining.
func TestAPHealthyWhenStationsJoin(t *testing.T) {
	w := newTestAP()
	now := apT0
	for i := 0; i < 6; i++ {
		id := string(rune('a' + i))
		w.Granted(id, now)
		now = now.Add(90 * time.Second)
		// The DUT joined 30 s ago.
		if rec, _ := w.Observe(APSample{Authorized: 1, NewestAssoc: now.Add(-30 * time.Second)}, now); rec.State != api.HealthOK {
			t.Fatalf("grant %d: %+v", i, rec)
		}
		now = now.Add(DefaultAPGrace)
		if rec, _ := w.Observe(APSample{Authorized: 1, NewestAssoc: now.Add(-DefaultAPGrace - 30*time.Second)}, now); rec.State != api.HealthOK {
			t.Fatalf("grant %d after grace: %+v", i, rec)
		}
	}
}

// Fewer than MinDemand unmet reservations (a test that never joins Wi-Fi) is
// no verdict.
func TestAPBelowMinDemandIsNoVerdict(t *testing.T) {
	w := newTestAP()
	now := apT0
	w.Granted("serial-only-1", now)
	w.Granted("serial-only-2", now)
	now = now.Add(DefaultAPGrace)
	if rec := sampleEvery(w, APSample{}, &now, 40); rec.State != api.HealthOK || rec.Failures != 0 {
		t.Fatalf("%d unmet reservations judged: %+v", DefaultAPMinDemand-1, rec)
	}
}

// Demand older than Window no longer counts.
func TestAPOldDemandAgesOut(t *testing.T) {
	w := newTestAP()
	now := apT0
	for _, id := range []string{"r1", "r2", "r3"} {
		w.Granted(id, now)
	}
	now = now.Add(DefaultAPWindow + time.Second)
	if rec := sampleEvery(w, APSample{}, &now, 10); rec.State != api.HealthOK {
		t.Fatalf("demand older than the window judged: %+v", rec)
	}
}

// A down AP comes back once a station joins after the failure began, after
// ResumeAfter passing samples.
func TestAPRecoversWhenAStationJoins(t *testing.T) {
	w := newTestAP()
	now := apT0
	for _, id := range []string{"r1", "r2", "r3"} {
		w.Granted(id, now)
	}
	now = now.Add(DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("not down")
	}
	// Still nothing: no verdict, stays down.
	if rec := sampleEvery(w, APSample{}, &now, 1); !w.Down() {
		t.Fatalf("down AP released without evidence: %+v", rec)
	}
	// A retrying DUT gets in.
	joined := now.Add(-5 * time.Second)
	rec := sampleEvery(w, APSample{Authorized: 1, NewestAssoc: joined}, &now, DefaultThresholds.ResumeAfter-1)
	if !w.Down() || rec.PassStreak != DefaultThresholds.ResumeAfter-1 {
		t.Fatalf("resumed early: %+v", rec)
	}
	rec = sampleEvery(w, APSample{Authorized: 1, NewestAssoc: joined}, &now, 1)
	if w.Down() || rec.State != api.HealthOK {
		t.Fatalf("not back after %d passes: %+v", DefaultThresholds.ResumeAfter, rec)
	}
}

// A down AP nobody can re-test (it serves no AP request, so no demand arrives)
// lapses after Window with no evidence; fresh unmet demand takes it down again.
func TestAPDownLapsesWithoutEvidence(t *testing.T) {
	w := newTestAP()
	w.Window = 20 * time.Minute
	now := apT0
	for _, id := range []string{"r1", "r2", "r3"} {
		w.Granted(id, now)
	}
	now = now.Add(DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("not down")
	}
	var lapsed bool
	var rec Record
	steps := 0
	for !lapsed && steps < 200 {
		rec, lapsed = w.Observe(APSample{}, now)
		now = now.Add(15 * time.Second)
		steps++
	}
	if !lapsed || w.Down() || rec.State != api.HealthOK {
		t.Fatalf("no lapse: %+v", rec)
	}
	// It stayed down for the whole window after its demand aged out.
	if lastFail := apT0.Add(DefaultAPGrace + w.Window - w.Grace); now.Before(lastFail) {
		t.Fatalf("lapsed at %s, too early", now)
	}
	for _, id := range []string{"r4", "r5", "r6"} {
		w.Granted(id, now)
	}
	now = now.Add(DefaultAPGrace)
	sampleEvery(w, APSample{}, &now, DefaultThresholds.SuspendAfter)
	if !w.Down() {
		t.Fatal("still-dead AP not down again after the lapse")
	}
}

// Flap protection is the units' own: separate failing streaks of the interface
// mark the AP down before any streak reaches SuspendAfter.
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
	channel 6 (2437 MHz), width: 20 MHz, center1: 2437 MHz
`

const apDump = `Station 02:00:00:00:00:01 (on ap0)
	authorized:	yes
	authenticated:	yes
	associated:	yes
	connected time:	7326 seconds
Station 02:00:00:00:00:02 (on ap0)
	authorized:	yes
	connected time:	42 seconds
Station 02:00:00:00:00:03 (on ap0)
	authorized:	no
	authenticated:	yes
	connected time:	3 seconds
`

func TestSampleAP(t *testing.T) {
	now := apT0
	var calls []string
	run := func(out map[string]string) func(context.Context, ...string) (string, error) {
		return func(_ context.Context, args ...string) (string, error) {
			k := strings.Join(args, " ")
			calls = append(calls, k)
			if v, ok := out[k]; ok {
				return v, nil
			}
			return "", errors.New("exit status 237")
		}
	}
	s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": apInfo, "dev ap0 station dump": apDump}), now)
	if s.Err != nil || s.Authorized != 2 || !s.NewestAssoc.Equal(now.Add(-42*time.Second)) {
		t.Fatalf("sample = %+v (the unauthorized station must not count)", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": strings.Replace(apInfo, "type AP", "type managed", 1)}), now); s.Err == nil || s.Err.Error() != "interface is in managed mode, not AP" {
		t.Fatalf("managed interface: %+v", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(nil), now); s.Err == nil || !strings.Contains(s.Err.Error(), "iw dev ap0 info") {
		t.Fatalf("missing interface: %+v", s)
	}
	if s := SampleAP(context.Background(), "ap0", run(map[string]string{"dev ap0 info": apInfo}), now); s.Err == nil || !strings.Contains(s.Err.Error(), "station dump") {
		t.Fatalf("dump failing: %+v", s)
	}
	_ = calls
}

package health

import (
	"errors"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

var t0 = time.Date(2026, 12, 22, 6, 44, 0, 0, time.UTC)

// run folds a pass/fail script ("F" fail, "P" pass) into a fresh record, one probe
// per 15 s of logical time, and returns the state after each step.
func run(th Thresholds, script string) ([]string, Record) {
	var rec Record
	var states []string
	for i, c := range script {
		var err error
		if c == 'F' {
			err = errors.New("adb -s X get-state: no devices")
		}
		rec = th.Observe(rec, ProbeADB, err, t0.Add(time.Duration(i)*15*time.Second))
		states = append(states, rec.State)
	}
	return states, rec
}

func TestSuspendAfterKConsecutiveFailures(t *testing.T) {
	th := Thresholds{SuspendAfter: 3, ResumeAfter: 2}
	states, rec := run(th, "FFF")
	want := []string{api.HealthSuspect, api.HealthSuspect, api.HealthSuspended}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("step %d: got %s, want %s (all %v)", i, states[i], want[i], states)
		}
	}
	if !rec.Since.Equal(t0) {
		t.Errorf("since = %v, want the first failure %v", rec.Since, t0)
	}
	if !rec.SuspendedAt.Equal(t0.Add(30 * time.Second)) {
		t.Errorf("suspended_at = %v, want the 3rd failure", rec.SuspendedAt)
	}
	if rec.Grantable() {
		t.Error("a suspended record must not be grantable")
	}
}

// A flapping component (fail, pass, fail, pass, ...) never reaches the streak
// that suspends it, but each failure withholds it until the next pass.
func TestFlapHysteresis(t *testing.T) {
	th := Thresholds{SuspendAfter: 3, ResumeAfter: 2}
	states, rec := run(th, "FPFPFFPF")
	want := []string{api.HealthSuspect, api.HealthOK, api.HealthSuspect, api.HealthOK,
		api.HealthSuspect, api.HealthSuspect, api.HealthOK, api.HealthSuspect}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("step %d: got %s, want %s (all %v)", i, states[i], want[i], states)
		}
	}
	if rec.Failures != 5 || rec.Probes != 8 {
		t.Errorf("counters: %d failures / %d probes, want 5/8", rec.Failures, rec.Probes)
	}
}

// Once suspended it takes ResumeAfter passes IN A ROW to come back; a failure in
// between restarts the count.
func TestResumeNeedsMConsecutivePasses(t *testing.T) {
	th := Thresholds{SuspendAfter: 2, ResumeAfter: 3}
	states, rec := run(th, "FFPPFPPP")
	want := []string{api.HealthSuspect, api.HealthSuspended, api.HealthSuspended, api.HealthSuspended,
		api.HealthSuspended, api.HealthSuspended, api.HealthSuspended, api.HealthOK}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("step %d: got %s, want %s (all %v)", i, states[i], want[i], states)
		}
	}
	if rec.Reason != "" || !rec.SuspendedAt.IsZero() || !rec.Grantable() {
		t.Errorf("resumed record not cleared: %+v", rec)
	}
}

func TestSuspendAfterOne(t *testing.T) {
	states, _ := run(Thresholds{SuspendAfter: 1, ResumeAfter: 1}, "FP")
	if states[0] != api.HealthSuspended || states[1] != api.HealthOK {
		t.Fatalf("K=1/M=1: got %v", states)
	}
}

func TestViewDefaultsToOK(t *testing.T) {
	if v := (Record{}).View(); v.State != api.HealthOK || v.Since != nil {
		t.Fatalf("zero record view = %+v", v)
	}
}

// A component that keeps flapping is suspended by the flap rule: the 3rd separate
// failing streak within the window suspends it, however short each streak is.
// Recovery then still takes ResumeAfter passes in a row, and the old streaks stay
// in the window, so a relapse right after resuming suspends it again at once.
func TestFlapRuleSuspends(t *testing.T) {
	th := Thresholds{SuspendAfter: 8, ResumeAfter: 2, FlapWindow: 20, FlapEpisodes: 3}
	states, rec := run(th, "FPFFPF")
	want := []string{api.HealthSuspect, api.HealthOK, api.HealthSuspect, api.HealthSuspect,
		api.HealthOK, api.HealthSuspended}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("step %d: got %s, want %s (all %v)", i, states[i], want[i], states)
		}
	}
	if want := "flapping: 3 separate failing streaks in the last 20 probes; last: adb -s X get-state: no devices"; rec.Reason != want {
		t.Errorf("reason = %q, want %q", rec.Reason, want)
	}
	states, _ = run(th, "FPFFPFPPF")
	if got := states[len(states)-1]; got != api.HealthSuspended {
		t.Errorf("relapse after resume: %s, want suspended (all %v)", got, states)
	}
}

// One long outage is a single streak: the flap rule never undercuts SuspendAfter
// (a phone rebooting after a release is not suspended), and streaks that have
// slid out of the window no longer count.
func TestFlapRuleCountsStreaksNotFailures(t *testing.T) {
	th := Thresholds{SuspendAfter: 8, ResumeAfter: 2, FlapWindow: 20, FlapEpisodes: 3}
	states, _ := run(th, "FFFFFFFP")
	for i, s := range states[:7] {
		if s != api.HealthSuspect {
			t.Fatalf("step %d of one 7-probe outage: %s, want suspect (all %v)", i, s, states)
		}
	}
	// Two streaks, 20 passes (the window slides past them), then two more: never 3
	// streaks in any 20-probe window.
	script := "FPF" + "PPPPPPPPPPPPPPPPPPPP" + "FPF"
	states, _ = run(th, script)
	for i, s := range states {
		if s == api.HealthSuspended {
			t.Fatalf("step %d: suspended, but no window holds 3 streaks (all %v)", i, states)
		}
	}
}

func TestEpisodes(t *testing.T) {
	for _, c := range []struct {
		h    uint64
		n, w int
	}{
		{0, 20, 0}, {0b1, 20, 1}, {0b111, 20, 1}, {0b10101, 20, 3}, {0b1101, 20, 2},
		{0b10101, 3, 2}, // only the newest 3 probes: 1,0,1
		{0b11, 1, 1}, {^uint64(0), 64, 1}, {0x5555555555555555, 64, 32},
	} {
		if got := episodes(c.h, c.n); got != c.w {
			t.Errorf("episodes(%b, %d) = %d, want %d", c.h, c.n, got, c.w)
		}
	}
}

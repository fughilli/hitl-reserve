// Package health is a host's own judgement of its units: each rig daemon probes
// the components of its idle units (a phone answers adb, a board is on its USB
// port and its tty opens, ...) and suspends a unit whose probe keeps failing, so
// the pool never hands out hardware that is not there.
//
// Suspension never hides a failure. A suspended unit is listed with its reason
// and since-when in /status, /health and /metrics, and a request that only
// suspended units could serve fails at once as rig-down, naming them (see
// engine). It is the host saying "this unit is broken", out loud.
//
// The package has three parts: Tracker (the per-component hysteresis, pure and
// driven by the caller's clock), Prober (the checks, with every OS touchpoint
// injectable) and Monitor (one bounded sweep over the idle components).
package health

import (
	"fmt"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// Thresholds are the hysteresis. A component is suspended after SuspendAfter
// consecutive failed probes, or when it keeps flapping: FlapEpisodes separate
// failing streaks within its last FlapWindow probes. It resumes after ResumeAfter
// consecutive passes. One failure already withholds it (suspect) until a pass, so
// a broken unit is not handed to the next job while the streak builds: the
// thresholds only decide when the host calls it broken (and fails queued requests
// that nothing else can serve as rig-down).
type Thresholds struct {
	SuspendAfter int
	ResumeAfter  int
	// FlapWindow (<= 64) and FlapEpisodes: zero disables the flap rule.
	FlapWindow   int
	FlapEpisodes int
}

// DefaultThresholds come from measured probe noise (2026-12-22, 30 min at 5 s on
// five rigs): 4352 probes of healthy idle components (C6, C5, P4 ttys opened;
// darwin USB-tree boards; an adb phone) failed 0 times, slowest 58 ms, while a
// phone that had really fallen off USB failed 353 of 353. Over the previous
// 2.5 days of journals, an idle unit's USB device vanished once in four rigs.
// So a failed probe is a real signal, and K only has to outlast legitimate
// absences after a release: a USB re-enumeration (under a second) or a phone
// reboot (adb gone for 30-60 s). 8 failures in a row is about 105 s at the
// default 15 s interval. 4 passes in a row (about 45 s) must hold before a
// suspended unit is handed out again. 3 separate failing streaks within 20 probes
// (about 5 min) is a loose cable or a dying board, not noise.
var DefaultThresholds = Thresholds{SuspendAfter: 8, ResumeAfter: 4, FlapWindow: 20, FlapEpisodes: 3}

// Record is one component's health state.
type Record struct {
	State       string    `json:"state"` // api.HealthOK | HealthSuspect | HealthSuspended
	Probe       string    `json:"probe,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Since       time.Time `json:"since"`
	SuspendedAt time.Time `json:"suspended_at,omitempty"`
	FailStreak  int       `json:"fail_streak,omitempty"`
	PassStreak  int       `json:"pass_streak,omitempty"`
	LastProbeAt time.Time `json:"last_probe_at,omitempty"`
	Probes      uint64    `json:"probes,omitempty"`
	Failures    uint64    `json:"failures,omitempty"`
	// History holds the last probes' outcomes, newest in bit 0 (1 = failed).
	History uint64 `json:"history,omitempty"`
}

// episodes counts the separate failing streaks among the last n probes of h.
func episodes(h uint64, n int) int {
	if n <= 0 {
		return 0
	}
	if n < 64 {
		h &= 1<<uint(n) - 1
	}
	c := 0
	for i := 0; i < n && i < 64; i++ {
		// A streak starts at a failed probe whose previous (older) probe passed.
		if h>>uint(i)&1 == 1 && (i+1 >= n || h>>uint(i+1)&1 == 0) {
			c++
		}
	}
	return c
}

// Grantable reports whether a unit with this component may be handed out.
func (r Record) Grantable() bool { return r.State == "" || r.State == api.HealthOK }

// View renders the record for the API.
func (r Record) View() api.UnitHealth {
	v := api.UnitHealth{State: r.State, Probe: r.Probe, Reason: r.Reason,
		FailStreak: r.FailStreak, PassStreak: r.PassStreak}
	if v.State == "" {
		v.State = api.HealthOK
	}
	if !r.Since.IsZero() {
		t := r.Since
		v.Since = &t
	}
	if !r.SuspendedAt.IsZero() {
		t := r.SuspendedAt
		v.SuspendedAt = &t
	}
	if !r.LastProbeAt.IsZero() {
		t := r.LastProbeAt
		v.LastProbeAt = &t
	}
	return v
}

// Observe folds one probe result into rec at now and returns the new record.
// The transitions:
//
//	ok        --fail--> suspect (or suspended when SuspendAfter is 1, or the
//	                    failure starts the FlapEpisodes-th streak in FlapWindow)
//	suspect   --fail--> suspended once FailStreak reaches SuspendAfter
//	suspect   --pass--> ok (it was never suspended: one pass clears it)
//	suspended --pass--> ok once PassStreak reaches ResumeAfter
//	suspended --fail--> suspended (PassStreak resets)
func (th Thresholds) Observe(rec Record, probe string, err error, now time.Time) Record {
	if rec.State == "" {
		rec.State = api.HealthOK
	}
	rec.Probe = probe
	rec.LastProbeAt = now
	rec.Probes++
	rec.History <<= 1
	if err != nil {
		rec.History |= 1
	}
	if err != nil {
		rec.Failures++
		rec.Reason = err.Error()
		rec.PassStreak = 0
		rec.FailStreak++
		switch rec.State {
		case api.HealthOK:
			rec.Since = now // the failing streak starts here
			rec.State = api.HealthSuspect
		}
		if rec.State == api.HealthSuspect {
			if rec.FailStreak >= max(th.SuspendAfter, 1) {
				rec.State = api.HealthSuspended
				rec.SuspendedAt = now
			} else if w := min(th.FlapWindow, 64); th.FlapEpisodes > 0 && w > 0 && episodes(rec.History, w) >= th.FlapEpisodes {
				rec.State = api.HealthSuspended
				rec.SuspendedAt = now
				rec.Reason = fmt.Sprintf("flapping: %d separate failing streaks in the last %d probes; last: %s", episodes(rec.History, w), w, err)
			}
		}
		return rec
	}
	rec.FailStreak = 0
	switch rec.State {
	case api.HealthSuspect:
		rec.State, rec.Since, rec.Reason, rec.PassStreak = api.HealthOK, now, "", 0
	case api.HealthSuspended:
		rec.PassStreak++
		if rec.PassStreak >= max(th.ResumeAfter, 1) {
			rec.State, rec.Since, rec.Reason, rec.PassStreak = api.HealthOK, now, "", 0
			rec.SuspendedAt = time.Time{}
		}
	default:
		if rec.Since.IsZero() {
			rec.Since = now
		}
	}
	return rec
}

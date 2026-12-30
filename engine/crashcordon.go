package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// runningMarker is written under the state dir while the daemon runs (holding the host's
// boot id) and removed on a clean stop (StoppedCleanly). Found at startup with a DIFFERENT
// boot id, it means the host itself went down while the daemon ran: a power cut, a thermal
// poweroff, a kernel panic or watchdog reset. The same boot id is only a daemon restart.
const runningMarker = "running"

// DefaultBootIDPath is the kernel's per-boot random id (Linux).
const DefaultBootIDPath = "/proc/sys/kernel/random/boot_id"

// WithCrashCordon makes a host that went down without a clean stop come back in
// maintenance (cordoned, persisted like a manual cordon): nothing new starts on it. It
// releases itself (crashAutoReleaseLocked) once it has stayed below the thermal resume
// temperature for CrashReleaseCoolFor with every DUT passing its health self-check since it
// came back; an unreadable temperature or a failed check keeps it in maintenance, and says so.
// A second such crash within CrashManualWindow of running time, or a host that was already in maintenance
// when it went down, is released only by hand (POST /maintenance/release). A planned reboot
// stops the daemon first (SIGTERM), so it comes back as it was. Needs a state dir;
// bootIDPath is where the boot id is read ("" = DefaultBootIDPath). None of its decisions
// uses the date: a host without a battery-backed clock can come back years off.
func WithCrashCordon(bootIDPath string) Option {
	return func(m *Manager) {
		if bootIDPath == "" {
			bootIDPath = DefaultBootIDPath
		}
		m.crashBootIDPath = bootIDPath
	}
}

func (m *Manager) runningPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, runningMarker)
}

// checkUncleanBoot runs once from New, after the persisted state is loaded. It reports
// whether the previous run ended with the host going down, and arms the marker for this run.
func (m *Manager) checkUncleanBoot() bool {
	p := m.runningPath()
	if m.crashBootIDPath == "" || p == "" {
		return false
	}
	raw, err := os.ReadFile(m.crashBootIDPath)
	if err != nil {
		log.Printf("maintenance: crash cordon off: boot id unreadable: %v", err)
		return false
	}
	boot := strings.TrimSpace(string(raw))
	unclean := false
	if prev, err := os.ReadFile(p); err == nil {
		was := strings.TrimSpace(string(prev))
		if was != "" && was != boot {
			unclean = true
			log.Printf("maintenance: the host went down while the daemon ran (boot %s, now %s): starting cordoned until released", was, boot)
		} else {
			log.Printf("maintenance: daemon restarted without a clean stop on the same boot: not cordoned")
		}
	}
	if err := os.MkdirAll(m.stateDir, 0o755); err != nil {
		log.Printf("maintenance: mkdir state dir: %v", err)
	}
	m.loadHostClock(boot, unclean)
	if err := os.WriteFile(p, []byte(boot+"\n"), 0o644); err != nil {
		log.Printf("maintenance: write %s: %v", p, err)
	}
	return unclean
}

// StoppedCleanly marks a clean stop (SIGTERM / SIGINT, after the server shut down): the next
// start is not taken for a host that went down.
func (m *Manager) StoppedCleanly() {
	if p := m.runningPath(); p != "" && m.crashBootIDPath != "" {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("maintenance: remove %s: %v", p, err)
		}
	}
}

// CrashReleaseCoolFor is how long a host that came back from going down must stay below the
// thermal resume temperature (with its DUTs passing their self-check) before it releases its
// own maintenance; CrashManualWindow: a second crash within this much running time of the
// host needs a manual release. Running time, not the date, which may be wrong after a crash;
// time spent switched off doesn't count, so this errs on the side of a manual release.
const (
	CrashReleaseCoolFor = 30 * time.Minute
	CrashManualWindow   = 24 * time.Hour
)

const (
	crashFile     = "crash-cordon.json" // the current crash cordon (survives daemon restarts)
	hostClockFile = "host-clock.json"   // running time and the last crash (hostClock)
)

// DefaultUptimePath is the kernel's time since boot (Linux).
const DefaultUptimePath = "/proc/uptime"

// hostClockEvery is how often the running time is saved. A crash loses at most this much,
// which only makes two crashes look closer together.
const hostClockEvery = 5 * time.Minute

// hostClock is the host's running time summed over its boots. It never uses the date.
type hostClock struct {
	BootID string        `json:"boot_id"`
	Before time.Duration `json:"before_ns"` // total of the earlier boots
	Up     time.Duration `json:"up_ns"`     // this boot, as last saved
	// CrashAt is the running time at which the host last came back from going down (nil: never).
	CrashAt *time.Duration `json:"crash_at_ns,omitempty"`

	lost bool // the file was missing or unreadable although the daemon had run before
}

func (c *hostClock) total() time.Duration { return c.Before + c.Up }

func readUptime(path string) (time.Duration, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(raw))
	if len(f) == 0 {
		return 0, fmt.Errorf("%s: empty", path)
	}
	return time.ParseDuration(f[0] + "s")
}

// loadHostClock runs from New: it carries the running time over from the previous boot.
func (m *Manager) loadHostClock(boot string, ranBefore bool) {
	c := &hostClock{}
	raw, err := os.ReadFile(filepath.Join(m.stateDir, hostClockFile))
	if err == nil {
		err = json.Unmarshal(raw, c)
	}
	if err != nil {
		c = &hostClock{lost: ranBefore}
	} else if c.BootID != boot {
		c.Before, c.Up = c.total(), 0
	}
	c.BootID = boot
	m.hostClock = c
	m.tickHostClockLocked(true)
}

// tickHostClockLocked updates the running time and saves it every hostClockEvery.
func (m *Manager) tickHostClockLocked(force bool) {
	c := m.hostClock
	if c == nil {
		return
	}
	up, err := readUptime(m.uptimePath)
	if err != nil {
		log.Printf("maintenance: uptime unreadable: %v", err)
		up = c.Up
	}
	if !force && up-c.Up < hostClockEvery {
		return
	}
	c.Up = up
	raw, _ := json.Marshal(c)
	if err := writeFileAtomic(filepath.Join(m.stateDir, hostClockFile), raw); err != nil {
		log.Printf("maintenance: save running time: %v", err)
	}
}

// crashState is a maintenance window the daemon opened itself after the host went down.
type crashState struct {
	At         time.Time `json:"at"` // for display only: the date may be wrong then
	ManualOnly bool      `json:"manual_only,omitempty"`
	Why        string    `json:"why,omitempty"` // why manual only
	// Components already suspended before the crash: their own health state decides them,
	// they don't hold the host.
	PreSuspended []string `json:"pre_suspended,omitempty"`
	status       string   // what the release waits for (api.Maintenance.AutoRelease)
	kind         string   // waiting | stays | manual: logged on change
}

// openCrashCordonLocked runs from New when the host went down while the daemon ran.
func (m *Manager) openCrashCordonLocked() {
	now := m.now()
	cs := &crashState{At: now}
	if m.cordoned {
		cs.ManualOnly, cs.Why = true, "the host was already in maintenance when it went down"
	}
	if c := m.hostClock; c != nil {
		switch {
		case cs.ManualOnly:
		case c.lost:
			cs.ManualOnly, cs.Why = true, "the record of earlier crashes can't be read"
		case c.CrashAt != nil && c.total()-*c.CrashAt < CrashManualWindow:
			cs.ManualOnly = true
			cs.Why = fmt.Sprintf("second time the host went down within %s of running time (%s since the last one)",
				CrashManualWindow, (c.total() - *c.CrashAt).Truncate(time.Minute))
		}
		at := c.total()
		c.CrashAt = &at
		m.tickHostClockLocked(true)
	}
	for name, rec := range m.healthRecs {
		if rec.State == api.HealthSuspended {
			cs.PreSuspended = append(cs.PreSuspended, name)
		}
	}
	sort.Strings(cs.PreSuspended)
	m.crash = cs
	m.saveCrashLocked()
	if cs.ManualOnly {
		log.Printf("maintenance: released only by hand: %s", cs.Why)
	} else {
		log.Printf("maintenance: releases itself after %s below %.0f °C with every DUT passing its self-check", CrashReleaseCoolFor, m.crashResumeC())
	}
}

func (m *Manager) crashResumeC() float64 {
	if m.thermal != nil {
		return m.thermal.cfg.ResumeC
	}
	return DefaultThermal.ResumeC
}

func (m *Manager) saveCrashLocked() {
	if m.stateDir == "" {
		return
	}
	p := filepath.Join(m.stateDir, crashFile)
	if m.crash == nil {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("maintenance: remove %s: %v", p, err)
		}
		return
	}
	raw, _ := json.Marshal(m.crash)
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		log.Printf("maintenance: write %s: %v", p, err)
	}
}

// loadCrashLocked: a crash cordon still open from before a daemon restart (same boot).
func (m *Manager) loadCrashLocked() {
	if m.stateDir == "" || !m.cordoned {
		return
	}
	raw, err := os.ReadFile(filepath.Join(m.stateDir, crashFile))
	if err != nil {
		return
	}
	var cs crashState
	if json.Unmarshal(raw, &cs) == nil && !cs.At.IsZero() {
		m.crash = &cs
	}
}

// crashAutoReleaseLocked checks, after each temperature reading and each probe, whether a
// crash cordon may lift itself; it lifts it, or says what it waits for.
func (m *Manager) crashAutoReleaseLocked(ctx context.Context) {
	m.tickHostClockLocked(false)
	cs := m.crash
	if cs == nil || !m.cordoned {
		return
	}
	now := m.now()
	kind, status := "waiting", ""
	cool, dut := m.crashCoolLocked(now), ""
	switch {
	case cs.ManualOnly:
		kind, status = "manual", "released only by hand: "+cs.Why
	case cool != "" && strings.HasPrefix(cool, "stays"):
		kind, status = "stays", cool
	default:
		dut = m.crashSelfCheckLocked(cs)
		switch {
		case strings.HasPrefix(dut, "stays"):
			kind, status = "stays", dut
		case cool != "" || dut != "":
			status = strings.TrimSpace("waiting: " + strings.TrimPrefix(cool, "waiting: ") + sepIf(cool, dut) + strings.TrimPrefix(dut, "waiting: "))
		}
	}
	if status == "" { // cool long enough, every DUT checked: release
		reason := fmt.Sprintf("%s below %.0f °C and every DUT passed its self-check since the host came back (went down %s)",
			CrashReleaseCoolFor, m.crashResumeC(), cs.At.UTC().Format(time.RFC3339))
		log.Printf("maintenance: RELEASED ITSELF: %s", reason)
		m.appendHealthEventLocked(api.HealthEvent{Time: now, Component: "host:maintenance", From: "maintenance", To: "released", Reason: reason})
		m.crash = nil
		m.saveCrashLocked()
		m.uncordonLocked(ctx)
		return
	}
	cs.status = status
	if kind != cs.kind {
		cs.kind = kind
		log.Printf("maintenance: crash cordon %s", status)
		if kind != "waiting" {
			m.appendHealthEventLocked(api.HealthEvent{Time: now, Component: "host:maintenance", From: "maintenance", To: kind, Reason: status})
		}
	}
}

func sepIf(a, b string) string {
	if a != "" && b != "" {
		return "; "
	}
	return ""
}

// crashCoolLocked: "" when the host has been below the resume temperature for
// CrashReleaseCoolFor; else "waiting: ..." or "stays: ..." (temperature not known).
func (m *Manager) crashCoolLocked(now time.Time) string {
	g := m.thermal
	if g == nil {
		return "stays: the temperature can't be read (thermal guard off)"
	}
	if g.errText != "" || g.state == "" || g.state == api.ThermalUnreadable {
		e := g.errText
		if e == "" {
			e = "no reading yet"
		}
		return "stays: the temperature can't be read (" + e + ")"
	}
	if g.coolSince.IsZero() {
		return fmt.Sprintf("waiting: %.1f °C, not below %.0f", g.tempC, g.cfg.ResumeC)
	}
	if d := now.Sub(g.coolSince); d < CrashReleaseCoolFor {
		return fmt.Sprintf("waiting: below %.0f °C for %s of %s", g.cfg.ResumeC, d.Truncate(time.Second), CrashReleaseCoolFor)
	}
	return ""
}

// crashSelfCheckLocked: "" when every DUT (not suspended before the crash) has passed a
// health probe since this daemon started (so after the crash) and is ok; "stays: ..." when one failed;
// "waiting: ..." while some are still unchecked.
func (m *Manager) crashSelfCheckLocked(cs *crashState) string {
	if !m.healthOn {
		return "stays: the DUT self-check is off (--health)"
	}
	pre := map[string]bool{}
	for _, n := range cs.PreSuspended {
		pre[n] = true
	}
	seen := map[string]bool{}
	var failed, unchecked []string
	total := 0
	for i := range m.units {
		for _, c := range m.units[i].Components {
			if seen[c.Name] || pre[c.Name] {
				continue
			}
			seen[c.Name] = true
			total++
			rec := m.healthRecs[c.Name]
			switch {
			case !m.probedNow[c.Name]: // (not LastProbeAt: the date may have jumped)
				unchecked = append(unchecked, c.Name)
			case rec.History&1 != 0 || rec.State != api.HealthOK:
				failed = append(failed, c.Name)
			}
		}
	}
	sort.Strings(failed)
	if len(failed) > 0 {
		return "stays: DUT self-check failed: " + strings.Join(failed, ", ")
	}
	if len(unchecked) > 0 {
		return fmt.Sprintf("waiting: DUT self-check %d of %d passed", total-len(unchecked), total)
	}
	return ""
}

func (m *Manager) appendHealthEventLocked(ev api.HealthEvent) {
	m.healthEvents = append(m.healthEvents, ev)
	if len(m.healthEvents) > maxHealthEvents {
		m.healthEvents = m.healthEvents[len(m.healthEvents)-maxHealthEvents:]
	}
}

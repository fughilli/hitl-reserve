package engine

// Host thermal guard. A rig that keeps taking work while it overheats ends in the
// kernel's critical trip: the host powers itself off and stays dark, cutting every
// running reservation, until someone power-cycles it (2026-12-29: a rig went from
// 56 to 90 °C in ten minutes of CI load and was gone). The guard reads the host's
// hottest thermal sensor (ObserveThermal, fed by the daemon every interval) and:
//
//   - at WarnC logs a warning and records a health event ("warm"); work still starts;
//   - at HotC stops starting work ("hot"): queued and new requests wait with
//     Blocked "hot" and keep their place (clients route new work to other hosts and
//     may move waiters there); running reservations, and the flashes inside them,
//     finish normally. A short hot spell fails nothing;
//   - if the host is still hot after RigDownAfter (default 10 min), queued and new
//     requests fail as rig-down (CI retries them elsewhere and counts it as rig
//     trouble, not as a skipped test);
//   - below ResumeC lets work start again (hysteresis, so a rig hovering at the
//     threshold doesn't flap);
//   - when no sensor can be read says so ("unreadable"): shown in /status, /health
//     and /metrics, logged, and never taken for cool or hot.
//
// It is separate from the operator's maintenance cordon: cooling down never lifts
// a cordon, and a cordon never hides heat.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// ThermalConfig are the guard's thresholds in °C, and how long a host may stay
// hot before its waiters fail as rig-down.
type ThermalConfig struct {
	WarnC, HotC, ResumeC float64
	RigDownAfter         time.Duration
}

// DefaultThermal: warn at 80, stop new work at 85, resume below 75; waiters fail
// as rig-down after 10 minutes hot.
var DefaultThermal = ThermalConfig{WarnC: 80, HotC: 85, ResumeC: 75, RigDownAfter: 10 * time.Minute}

// Validate checks ResumeC < HotC and WarnC <= HotC.
func (c ThermalConfig) Validate() error {
	if !(c.ResumeC < c.HotC) || c.WarnC > c.HotC || c.WarnC <= 0 {
		return fmt.Errorf("thermal thresholds need 0 < warn <= hot and resume < hot (warn %.1f, hot %.1f, resume %.1f)", c.WarnC, c.HotC, c.ResumeC)
	}
	if c.RigDownAfter <= 0 {
		return fmt.Errorf("thermal rig-down limit must be positive, got %s", c.RigDownAfter)
	}
	return nil
}

// ThermalReading is one sample: the hottest sensor, or Err when none could be read.
type ThermalReading struct {
	TempC  float64
	Sensor string
	Err    error
}

type thermalGuard struct {
	cfg     ThermalConfig
	state   string
	tempC   float64
	sensor  string
	peakC   float64
	since   time.Time
	read    time.Time
	errText string
	samples uint64
	fails   uint64
	hotN    uint64 // times it went hot
	downN   uint64 // times a hot spell outlasted RigDownAfter
	down    bool   // this hot spell has outlasted RigDownAfter
	// coolSince: since when every reading was below ResumeC (zero: not now, or unreadable).
	coolSince time.Time
}

// WithThermal turns the host thermal guard on with these thresholds.
func WithThermal(cfg ThermalConfig) Option {
	return func(m *Manager) {
		m.thermal = &thermalGuard{cfg: cfg}
	}
}

func (m *Manager) thermalOnLocked() bool { return m.thermal != nil }

// thermalBlocksLocked: the host is too hot to start work (waiters wait).
func (m *Manager) thermalBlocksLocked() bool {
	return m.thermal != nil && m.thermal.state == api.ThermalHot
}

// thermalRigDownLocked: the host has been hot for longer than RigDownAfter, so
// queued and new requests fail as rig-down.
func (m *Manager) thermalRigDownLocked() bool {
	return m.thermalBlocksLocked() && !m.now().Before(m.thermal.since.Add(m.thermal.cfg.RigDownAfter))
}

// describeHotLocked renders why heat makes the host unservable, for a rig-down
// message.
func (m *Manager) describeHotLocked() string {
	g := m.thermal
	return fmt.Sprintf("host too hot to start work: %.1f °C (%s), at or above the %.0f °C limit since %s (over %s); work starts again below %.0f °C",
		g.tempC, g.sensor, g.cfg.HotC, g.since.UTC().Format(time.RFC3339), g.cfg.RigDownAfter, g.cfg.ResumeC)
}

// nextThermalState applies the thresholds with hysteresis.
func nextThermalState(cur string, cfg ThermalConfig, t float64) string {
	switch {
	case t >= cfg.HotC:
		return api.ThermalHot
	case cur == api.ThermalHot && t >= cfg.ResumeC:
		return api.ThermalHot // still cooling: stays hot until below ResumeC
	case t >= cfg.WarnC:
		return api.ThermalWarm
	default:
		return api.ThermalOK
	}
}

// ObserveThermal feeds one reading to the guard. A change of state is logged and
// recorded as a health event; going hot fails every queued request as rig-down,
// cooling down lets the queue start again.
func (m *Manager) ObserveThermal(ctx context.Context, rd ThermalReading) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.thermal
	if g == nil {
		return
	}
	defer m.crashAutoReleaseLocked(ctx) // (before the unlock: deferred later, runs first)
	now := m.now()
	g.samples++
	switch {
	case rd.Err != nil || rd.TempC >= g.cfg.ResumeC:
		g.coolSince = time.Time{}
	case g.coolSince.IsZero():
		g.coolSince = now
	}
	from := g.state
	to := from
	reason := ""
	if rd.Err != nil {
		g.fails++
		g.errText = rd.Err.Error()
		g.tempC, g.sensor = 0, ""
		// Unreadable never counts as cool: a host that was hot stays hot (it can't
		// prove it cooled); otherwise the state says the sensor is unreadable.
		if from != api.ThermalHot {
			to = api.ThermalUnreadable
		}
		reason = "temperature unreadable: " + g.errText
	} else {
		g.errText = ""
		g.tempC, g.sensor, g.read = rd.TempC, rd.Sensor, now
		if rd.TempC > g.peakC {
			g.peakC = rd.TempC
		}
		cur := from
		if cur == api.ThermalUnreadable || cur == "" {
			cur = api.ThermalOK
		}
		to = nextThermalState(cur, g.cfg, rd.TempC)
		reason = fmt.Sprintf("%.1f °C (%s); warn %.0f, hot %.0f, resume below %.0f", rd.TempC, rd.Sensor, g.cfg.WarnC, g.cfg.HotC, g.cfg.ResumeC)
	}
	if from == to {
		if to == api.ThermalHot && !g.down && m.thermalRigDownLocked() {
			g.down = true
			g.downN++
			log.Printf("thermal: host still hot after %s (%s): queued and new requests now fail as rig-down", g.cfg.RigDownAfter, reason)
			m.reconcileLocked(ctx)
		}
		return
	}
	g.down = false
	g.state, g.since = to, now
	if from == "" {
		from = "none"
		if to == api.ThermalOK {
			log.Printf("thermal: %s", reason)
			return // first reading, nothing to report
		}
	}
	ev := api.HealthEvent{Time: now, Component: "host:thermal", From: from, To: to, Reason: reason}
	m.healthEvents = append(m.healthEvents, ev)
	if len(m.healthEvents) > maxHealthEvents {
		m.healthEvents = m.healthEvents[len(m.healthEvents)-maxHealthEvents:]
	}
	switch to {
	case api.ThermalHot:
		g.hotN++
		log.Printf("thermal: HOST HOT (%s): no new work starts; waiters keep their place (Blocked %q) and fail as rig-down only if it is still hot after %s; running reservations finish", reason, api.BlockedHot, g.cfg.RigDownAfter)
	case api.ThermalWarm:
		log.Printf("thermal: WARNING host warm (%s)", reason)
	case api.ThermalUnreadable:
		log.Printf("thermal: WARNING %s; the host's temperature is NOT known", reason)
	default:
		log.Printf("thermal: %s -> %s (%s)", from, to, reason)
	}
	if to != api.ThermalHot && from != api.ThermalHot {
		return // warm / unreadable / ok: shown, nothing to reschedule
	}
	m.syncAvailLocked()
	if from == api.ThermalHot {
		// Cooled down: waiters' progress clocks restart, so the hot spell doesn't
		// read as a stall.
		for _, r := range m.items {
			if r.State == api.StateQueued {
				m.progress[r.ID] = now
			}
		}
	}
	m.reconcileLocked(ctx)
}

// thermalViewLocked is the guard's state for the API; nil when it is off.
func (m *Manager) thermalViewLocked() *api.HostThermal {
	g := m.thermal
	if g == nil {
		return nil
	}
	st := g.state
	if st == "" {
		st = api.ThermalUnreadable
	}
	v := &api.HostThermal{State: st, TempC: g.tempC, Sensor: g.sensor, WarnC: g.cfg.WarnC, HotC: g.cfg.HotC,
		ResumeC: g.cfg.ResumeC, PeakC: g.peakC, Since: g.since, Read: g.read, Error: g.errText}
	if st == api.ThermalHot {
		at := g.since.Add(g.cfg.RigDownAfter)
		v.RigDownAt = &at
	}
	if st == api.ThermalUnreadable && v.Error == "" {
		v.Error = "no reading yet"
	}
	return v
}

// ThermalMetric is the guard's state for /metrics.
type ThermalMetric struct {
	State                string
	TempC, PeakC         float64
	Readable             bool
	Samples, Fails, HotN uint64
	RigDownN             uint64
	WarnC, HotC, ResumeC float64
}

func (m *Manager) thermalMetricLocked() *ThermalMetric {
	g := m.thermal
	if g == nil {
		return nil
	}
	st := g.state
	if st == "" {
		st = api.ThermalUnreadable
	}
	return &ThermalMetric{State: st, TempC: g.tempC, PeakC: g.peakC, Readable: g.errText == "" && !g.read.IsZero(),
		Samples: g.samples, Fails: g.fails, HotN: g.hotN, RigDownN: g.downN, WarnC: g.cfg.WarnC, HotC: g.cfg.HotC, ResumeC: g.cfg.ResumeC}
}

// ReadThermalZones reads every file matching glob (Linux:
// /sys/class/thermal/thermal_zone*/temp, millidegrees) and returns the hottest.
// A zone that can't be read or parsed is skipped; an error only when none could.
// The sensor name is the zone's "type" file next to it when there is one.
func ReadThermalZones(glob string) ThermalReading {
	paths, err := filepath.Glob(glob)
	if err != nil {
		return ThermalReading{Err: err}
	}
	sort.Strings(paths)
	best := ThermalReading{TempC: -1000}
	var errs []string
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		milli, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		c := milli / 1000
		if c < -40 || c > 200 { // a disconnected or bogus sensor
			errs = append(errs, fmt.Sprintf("%s: implausible %.1f °C", p, c))
			continue
		}
		if c > best.TempC {
			name := filepath.Base(filepath.Dir(p))
			if t, err := os.ReadFile(filepath.Join(filepath.Dir(p), "type")); err == nil {
				name = strings.TrimSpace(string(t))
			}
			best = ThermalReading{TempC: c, Sensor: name}
		}
	}
	if best.TempC == -1000 {
		if len(paths) == 0 {
			return ThermalReading{Err: fmt.Errorf("no sensor matches %s", glob)}
		}
		return ThermalReading{Err: fmt.Errorf("no sensor readable: %s", strings.Join(errs, "; "))}
	}
	return best
}

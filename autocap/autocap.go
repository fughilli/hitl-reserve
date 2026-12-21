// Package autocap computes an ADVISORY host concurrency cap from measured rig
// health. The daemon feeds it one Sample a minute; it attributes what happened
// during each interval (busy time, USB over-current events, boards dropping off the
// bus while held, holders lost, AP transmit failures, memory and CPU pressure) to
// the concurrency level the host was running at, and suggests the highest level the
// evidence says the rig handles. Nothing here changes the live cap: the daemon
// shows the suggestion in GET /limits and the metrics, and an operator decides.
//
// The model, in order:
//
//   - Evidence is kept per concurrency level k (active units during the interval),
//     with exponential decay (Config.HalfLife), so a fixed rig recovers its
//     suggestion and a new fault shows within a day or two.
//   - A level is judged only once it has Config.MinExposure of (decayed) busy time.
//   - A judged level is STRESSED when any signal says so:
//     usb-power: minutes with a USB over-current event at k, at an absolute rate;
//     usb-dropout: held boards dropping off the bus per held-unit hour, vs the
//     rate at lower levels (relative only: every reset re-enumerates a board);
//     holder-lost: holds ending by lease expiry, as a share of holds ending at k,
//     vs that share at lower levels (relative only: CI cancellations set a
//     background rate that does not depend on load);
//     airtime: AP tx-failed share at k vs lower levels (and above an absolute floor);
//     memory / cpu: share of time at k with MemAvailable under a floor, or load
//     per CPU over a ceiling.
//   - The target is min(units, lowest stressed level - 1, max(live cap, highest
//     healthy level + 1)): lowering needs positive evidence of stress; raising goes
//     at most one level past what has been seen healthy.
//   - The suggestion follows the target one step at a time, each step only after the
//     target has held for Config.HoldDown (the hysteresis an enforcing mode would use).
//
// Everything is a pure function of the samples (no wall clock, no host reads), so
// it is tested with logical time.
package autocap

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// Mode values for the daemon's --autocap flag and api.SuggestedLimits.Mode.
const (
	ModeOff      = "off"
	ModeAdvisory = "advisory" // computed and shown, never applied
)

// Signal names.
const (
	SigUSBPower   = "usb-power"
	SigUSBDropout = "usb-dropout"
	SigHolderLost = "holder-lost"
	SigAirtime    = "airtime"
	SigMemory     = "memory"
	SigCPU        = "cpu"
)

// Signals lists every signal in report order.
var Signals = []string{SigUSBPower, SigUSBDropout, SigHolderLost, SigAirtime, SigMemory, SigCPU}

// Signal statuses.
const (
	StatusOK     = "ok"
	StatusStress = "stress"
	StatusWatch  = "watch" // a report-only signal over its threshold: shown, does not move the target
	StatusNoData = "no-data"
)

// Config tunes the advisor. Zero fields take the defaults (see Defaults).
type Config struct {
	HalfLife    time.Duration // evidence decay half-life
	MinExposure time.Duration // decayed busy time at a level before it is judged
	HoldDown    time.Duration // how long a new target must hold before the suggestion steps
	MaxGap      time.Duration // a longer gap between samples (daemon down) is not attributed

	MemFloorFrac float64 // MemAvailable/MemTotal under this is memory pressure
	LoadPerCPU   float64 // load1/CPUs over this is CPU saturation
	StressFrac   float64 // a level is stressed when this share of its time is under pressure

	MinEvents        float64 // fewest (decayed) events before an event signal can call stress
	RateRatio        float64 // a relative signal needs the level's rate >= RateRatio x baseline
	MinZ             float64 // ...and the excess to be this many standard errors
	OverCurrentPerHr float64 // over-current intervals (minutes) per busy hour that are stress on their own
	AirtimeMinFail   float64 // tx-failed share under this is never airtime stress
	MinHoldEnds      float64 // fewest holds ended at a level before holder-lost is judged
	MinTxPackets     float64 // fewest AP tx packets at a level before airtime is judged

	Floor int // never suggest below this

	// ReportOnly signals are judged and shown (status "watch") but never move the
	// target. Nil means DefaultReportOnly; an empty non-nil map makes all deciding.
	ReportOnly map[string]bool
}

// DefaultReportOnly: holder-lost is report-only. Replaying 14 days of rig-1/2/4/5
// (2026-12-07..21) it called the busiest level stressed on every rig (12-13% of
// holds lost there vs 5-8% at the quiet levels), but the CI outcomes for the same
// days show no concurrency effect (rig-1 at 5-6 active: 16 test failures where its
// own tests' rate at <= 4 active predicts 11.3; 33 RIG_DOWN attempts of 11.5k, none
// load-related). A lease expires when the CLIENT stops heartbeating, and the busy
// levels are when CI cancels the most superseded runs, so the share tracks demand.
var DefaultReportOnly = map[string]bool{SigHolderLost: true}

// Defaults are the tuned values. Measured on rigs 1/2/4/5 over 2026-12-07..21
// (testdata/, Grafana hitl_* series): load1 p95 <= 2.4 on 4-6 CPUs, MemAvailable
// p1 >= 950 MiB of 2 GB, zero USB over-current since the 2026-10-28 power fix
// (thousands a minute before it), and test-failure rates flat across concurrency
// once adjusted for the test mix. The thresholds sit well clear of that healthy
// floor and well inside the failures seen before.
var Defaults = Config{
	HalfLife:         72 * time.Hour,
	MinExposure:      2 * time.Hour,
	HoldDown:         30 * time.Minute,
	MaxGap:           10 * time.Minute,
	MemFloorFrac:     0.10,
	LoadPerCPU:       1.5,
	StressFrac:       0.05,
	MinEvents:        3,
	RateRatio:        2,
	MinZ:             3,
	OverCurrentPerHr: 1,
	AirtimeMinFail:   0.05,
	MinHoldEnds:      20,
	MinTxPackets:     5000,
	Floor:            1,
}

func (c Config) withDefaults() Config {
	d := Defaults
	pick := func(v, def float64) float64 {
		if v > 0 {
			return v
		}
		return def
	}
	pickD := func(v, def time.Duration) time.Duration {
		if v > 0 {
			return v
		}
		return def
	}
	c.HalfLife = pickD(c.HalfLife, d.HalfLife)
	c.MinExposure = pickD(c.MinExposure, d.MinExposure)
	c.HoldDown = pickD(c.HoldDown, d.HoldDown)
	c.MaxGap = pickD(c.MaxGap, d.MaxGap)
	c.MemFloorFrac = pick(c.MemFloorFrac, d.MemFloorFrac)
	c.LoadPerCPU = pick(c.LoadPerCPU, d.LoadPerCPU)
	c.StressFrac = pick(c.StressFrac, d.StressFrac)
	c.MinEvents = pick(c.MinEvents, d.MinEvents)
	c.RateRatio = pick(c.RateRatio, d.RateRatio)
	c.MinZ = pick(c.MinZ, d.MinZ)
	c.OverCurrentPerHr = pick(c.OverCurrentPerHr, d.OverCurrentPerHr)
	c.AirtimeMinFail = pick(c.AirtimeMinFail, d.AirtimeMinFail)
	c.MinHoldEnds = pick(c.MinHoldEnds, d.MinHoldEnds)
	c.MinTxPackets = pick(c.MinTxPackets, d.MinTxPackets)
	if c.Floor <= 0 {
		c.Floor = d.Floor
	}
	if c.ReportOnly == nil {
		c.ReportOnly = DefaultReportOnly
	}
	return c
}

// StationCounters are one AP station's cumulative transmit counters.
type StationCounters struct {
	TxPackets int64 `json:"tx_packets"`
	TxFailed  int64 `json:"tx_failed"`
}

// Sample is the host's state at one instant. Cumulative counters may reset (a
// daemon restart zeroes the engine's, a reboot the kernel's): a counter that went
// down is read as restarted from zero.
type Sample struct {
	At time.Time

	Active  int // active units right now (what the cap counts)
	Units   int // units the host can serve right now
	Queued  int // reservations waiting
	LiveCap int // the live host cap (0 = unlimited)

	HoldEnds   uint64 // cumulative: active holds that ended (any reason)
	HoldsLost  uint64 // cumulative: active holds that ended by lease expiry
	Dropouts   uint64 // cumulative: held units missing from a discovery scan
	StartFails uint64 // cumulative: environments that failed to start

	OverCurrent   uint64 // cumulative USB over-current events (sum over ports)
	OverCurrentOK bool

	MemTotal, MemAvail float64 // bytes
	MemOK              bool
	Load1              float64
	CPUs               int
	LoadOK             bool

	// Stations are the AP's per-station counters keyed by MAC (nil = no AP).
	Stations map[string]StationCounters
}

// Level is the decayed evidence at one concurrency level.
type Level struct {
	Exposure     float64 `json:"exposure_s"`                // busy seconds at this level
	UnitExposure float64 `json:"unit_exposure_s,omitempty"` // held-unit seconds (Exposure x level)
	OverCurrent  float64 `json:"over_current,omitempty"`    // sample intervals with an over-current event
	Dropouts     float64 `json:"dropouts,omitempty"`        // held units dropping off the bus
	HoldEnds     float64 `json:"hold_ends,omitempty"`       // holds that ended (holds lost + start failures included)
	HoldsLost    float64 `json:"holds_lost,omitempty"`      // holds lost to lease expiry, + start failures
	TxPackets    float64 `json:"tx_packets,omitempty"`      // AP tx packets
	TxFailed     float64 `json:"tx_failed,omitempty"`       // AP tx failures
	MemStress    float64 `json:"mem_stress_s,omitempty"`    // seconds under the memory floor
	LoadStress   float64 `json:"load_stress_s,omitempty"`
	CapBound     float64 `json:"cap_bound_s,omitempty"` // seconds with work queued, held back by the cap (not by units)
}

func (l *Level) scale(f float64) {
	l.Exposure *= f
	l.UnitExposure *= f
	l.OverCurrent *= f
	l.Dropouts *= f
	l.HoldEnds *= f
	l.HoldsLost *= f
	l.TxPackets *= f
	l.TxFailed *= f
	l.MemStress *= f
	l.LoadStress *= f
	l.CapBound *= f
}

func (l *Level) add(o Level) {
	l.Exposure += o.Exposure
	l.UnitExposure += o.UnitExposure
	l.OverCurrent += o.OverCurrent
	l.Dropouts += o.Dropouts
	l.HoldEnds += o.HoldEnds
	l.HoldsLost += o.HoldsLost
	l.TxPackets += o.TxPackets
	l.TxFailed += o.TxFailed
	l.MemStress += o.MemStress
	l.LoadStress += o.LoadStress
	l.CapBound += o.CapBound
}

// State is the advisor's persistent state (JSON, see Advisor.Marshal).
type State struct {
	Version      int            `json:"version"`
	Levels       map[int]*Level `json:"levels"`
	Last         *Sample        `json:"last,omitempty"`
	Suggested    int            `json:"suggested"`
	Pending      int            `json:"pending"`
	PendingSince time.Time      `json:"pending_since"`
	ChangedAt    time.Time      `json:"changed_at"`
	Samples      uint64         `json:"samples"`
}

// Advisor accumulates evidence and produces suggestions. Not safe for concurrent
// use: the daemon drives it from one goroutine.
type Advisor struct {
	cfg Config
	st  State
}

// New returns an empty advisor.
func New(cfg Config) *Advisor {
	return &Advisor{cfg: cfg.withDefaults(), st: State{Version: 1, Levels: map[int]*Level{}}}
}

// Config returns the effective configuration.
func (a *Advisor) Config() Config { return a.cfg }

// Marshal returns the state for persistence.
func (a *Advisor) Marshal() ([]byte, error) { return json.MarshalIndent(a.st, "", " ") }

// Restore loads state written by Marshal. An unreadable or foreign state is an
// error and leaves the advisor empty.
func (a *Advisor) Restore(data []byte) error {
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	if st.Version != 1 {
		return fmt.Errorf("autocap: state version %d, want 1", st.Version)
	}
	if st.Levels == nil {
		st.Levels = map[int]*Level{}
	}
	a.st = st
	return nil
}

func (a *Advisor) level(k int) *Level {
	l := a.st.Levels[k]
	if l == nil {
		l = &Level{}
		a.st.Levels[k] = l
	}
	return l
}

// delta of a cumulative counter that may have reset.
func delta(cur, prev uint64) float64 {
	if cur < prev {
		return float64(cur)
	}
	return float64(cur - prev)
}

func stationDelta(cur, prev map[string]StationCounters) (pkts, failed float64) {
	for mac, c := range cur {
		p, ok := prev[mac]
		if !ok {
			continue // a new station: its history is unknown
		}
		if c.TxPackets < p.TxPackets || c.TxFailed < p.TxFailed {
			continue // the station re-associated; skip one interval
		}
		pkts += float64(c.TxPackets - p.TxPackets)
		failed += float64(c.TxFailed - p.TxFailed)
	}
	return
}

// Observe records a sample. The interval since the previous sample is attributed
// to the level the host ran at during it (the previous sample's Active). Samples
// must not go back in time; an out-of-order sample is ignored.
func (a *Advisor) Observe(s Sample) {
	prev := a.st.Last
	if prev != nil && s.At.Before(prev.At) {
		return
	}
	a.st.Samples++
	if prev != nil {
		dt := s.At.Sub(prev.At)
		if dt > 0 {
			f := math.Exp2(-dt.Seconds() / a.cfg.HalfLife.Seconds())
			for _, l := range a.st.Levels {
				l.scale(f)
			}
		}
		if dt > 0 && dt <= a.cfg.MaxGap {
			sec := dt.Seconds()
			var ev Level
			ev.Exposure = sec
			ev.UnitExposure = sec * float64(prev.Active)
			// Over-current is counted in MINUTES with any event: one hub event bumps
			// every port's count at once, so the raw sum measures port count, not
			// how often it happens.
			if s.OverCurrentOK && prev.OverCurrentOK && delta(s.OverCurrent, prev.OverCurrent) > 0 {
				ev.OverCurrent = 1
			}
			ev.Dropouts = delta(s.Dropouts, prev.Dropouts)
			fails := delta(s.StartFails, prev.StartFails)
			ev.HoldEnds = delta(s.HoldEnds, prev.HoldEnds) + fails
			ev.HoldsLost = delta(s.HoldsLost, prev.HoldsLost) + fails
			if s.Stations != nil && prev.Stations != nil {
				ev.TxPackets, ev.TxFailed = stationDelta(s.Stations, prev.Stations)
			}
			if s.MemOK && s.MemTotal > 0 && s.MemAvail/s.MemTotal < a.cfg.MemFloorFrac {
				ev.MemStress = sec
			}
			if s.LoadOK && s.CPUs > 0 && s.Load1/float64(s.CPUs) > a.cfg.LoadPerCPU {
				ev.LoadStress = sec
			}
			if prev.Queued > 0 && prev.LiveCap > 0 && prev.Active >= prev.LiveCap && prev.Active < prev.Units {
				ev.CapBound = sec
			}
			a.level(prev.Active).add(ev)
		}
	}
	cp := s
	if s.Stations != nil {
		cp.Stations = make(map[string]StationCounters, len(s.Stations))
		for k, v := range s.Stations {
			cp.Stations[k] = v
		}
	}
	a.st.Last = &cp
	a.step(s)
}

// The report types are the wire types (GET /limits "suggested").
type (
	LevelReport  = api.SuggestLevel
	SignalReport = api.SuggestSignal
	Suggestion   = api.SuggestedLimits
)

// verdict for one signal at one level: stressed, and whether it had data.
type judge func(k int, at, base *Level) (stressed, data bool)

func (a *Advisor) judges() map[string]judge {
	c := a.cfg
	hours := func(l *Level) float64 { return l.Exposure / 3600 }
	return map[string]judge{
		SigUSBPower: func(k int, at, _ *Level) (bool, bool) {
			return at.OverCurrent >= c.MinEvents && at.OverCurrent/hours(at) >= c.OverCurrentPerHr, true
		},
		SigUSBDropout: func(k int, at, base *Level) (bool, bool) {
			if at.Dropouts < c.MinEvents {
				return false, true
			}
			// Per held-unit hour, and relative only: a USB-JTAG board re-enumerates on
			// every reset/flash, so the count scales with the units held and the tests'
			// own resets set a baseline that only the lower levels can measure.
			if base == nil || base.Exposure < c.MinExposure.Seconds() || base.UnitExposure <= 0 {
				return false, true
			}
			exp := base.Dropouts / base.UnitExposure * at.UnitExposure
			return poissonExcess(at.Dropouts, exp, c.RateRatio, c.MinZ), true
		},
		SigHolderLost: func(k int, at, base *Level) (bool, bool) {
			if at.HoldEnds < c.MinHoldEnds || base == nil || base.HoldEnds < c.MinHoldEnds {
				return false, false
			}
			return at.HoldsLost >= c.MinEvents &&
				shareExcess(at.HoldsLost, at.HoldEnds, base.HoldsLost/base.HoldEnds, c.RateRatio, c.MinZ), true
		},
		SigAirtime: func(k int, at, base *Level) (bool, bool) {
			if at.TxPackets < c.MinTxPackets {
				return false, false
			}
			p := at.TxFailed / at.TxPackets
			if p < c.AirtimeMinFail || at.TxFailed < c.MinEvents {
				return false, true
			}
			if base == nil || base.TxPackets < c.MinTxPackets {
				return false, true // relative signal: no baseline, no call
			}
			return shareExcess(at.TxFailed, at.TxPackets, base.TxFailed/base.TxPackets, c.RateRatio, c.MinZ), true
		},
		SigMemory: func(k int, at, _ *Level) (bool, bool) {
			return at.MemStress/at.Exposure >= c.StressFrac, true
		},
		SigCPU: func(k int, at, _ *Level) (bool, bool) {
			return at.LoadStress/at.Exposure >= c.StressFrac, true
		},
	}
}

// poissonExcess: n events where exp were expected is a real excess.
func poissonExcess(n, exp, ratio, minZ float64) bool {
	if exp <= 0 {
		return true // events where the baseline had none (n >= MinEvents checked by caller)
	}
	return n >= ratio*exp && (n-exp)/math.Sqrt(math.Max(exp, 1)) >= minZ
}

// shareExcess: k of n against a baseline share p0.
func shareExcess(k, n, p0, ratio, minZ float64) bool {
	p := k / n
	p0f := math.Max(p0, 0.01) // a zero baseline still has some noise
	se := math.Sqrt(p0f * (1 - p0f) / n)
	return p >= ratio*p0f && (p-p0f)/se >= minZ
}

// baseline pools levels 1..k-1.
func (a *Advisor) baseline(k int) *Level {
	var b Level
	any := false
	for j := 1; j < k; j++ {
		if l := a.st.Levels[j]; l != nil {
			b.add(*l)
			any = true
		}
	}
	if !any {
		return nil
	}
	return &b
}

func maxLevel(levels map[int]*Level) int {
	m := 0
	for k := range levels {
		if k > m {
			m = k
		}
	}
	return m
}

// evaluate computes the target and the reports from the current evidence.
func (a *Advisor) evaluate(units, live int) (target int, sigs []SignalReport, lvls []LevelReport, reasons []string, capBound float64) {
	c := a.cfg
	judges := a.judges()
	top := units
	if m := maxLevel(a.st.Levels); m > top {
		top = m
	}
	firstStress := map[string]int{}
	firstWatch := map[string]int{}
	hasData := map[string]bool{}
	stressLevel := 0
	highestOK := 0
	var totalExp, totalCapBound float64
	for k := 1; k <= top; k++ {
		at := a.st.Levels[k]
		if at == nil {
			at = &Level{}
		}
		totalExp += at.Exposure
		totalCapBound += at.CapBound
		lr := LevelReport{Active: k, BusyHours: round(at.Exposure/3600, 2), Judged: at.Exposure >= c.MinExposure.Seconds()}
		if lr.Judged {
			base := a.baseline(k)
			for _, name := range Signals {
				s, d := judges[name](k, at, base)
				if d {
					hasData[name] = true
				}
				switch {
				case s && c.ReportOnly[name]:
					lr.Watch = append(lr.Watch, name)
					if firstWatch[name] == 0 {
						firstWatch[name] = k
					}
				case s:
					lr.Stressed = append(lr.Stressed, name)
					if firstStress[name] == 0 {
						firstStress[name] = k
					}
				}
			}
			if len(lr.Stressed) > 0 && stressLevel == 0 {
				stressLevel = k
			}
			if len(lr.Stressed) == 0 && (stressLevel == 0 || k < stressLevel) {
				highestOK = k
			}
		}
		lvls = append(lvls, lr)
	}
	if totalExp > 0 {
		capBound = totalCapBound / totalExp
	}

	liveEff := live
	if liveEff <= 0 || liveEff > units {
		liveEff = units
	}
	target = units
	why := fmt.Sprintf("units: %d servable", units)
	if stressLevel > 0 && stressLevel-1 < target {
		target = stressLevel - 1
		why = fmt.Sprintf("stress first seen at %d active (%s)", stressLevel, strings.Join(lvls[stressLevel-1].Stressed, ", "))
	}
	explore := highestOK + 1
	if explore < liveEff {
		explore = liveEff
	}
	if explore < target {
		target = explore
		why = fmt.Sprintf("evidence: healthy up to %d active; one step past that", highestOK)
		if explore == liveEff && liveEff > highestOK+1 {
			why = fmt.Sprintf("evidence: healthy up to %d active, too little time above it to raise past the live cap %d", highestOK, liveEff)
		}
	}
	if target < c.Floor {
		target = c.Floor
		why += fmt.Sprintf(" (floor %d)", c.Floor)
	}
	if units <= 0 {
		target = c.Floor
		why = "no units"
	}
	reasons = append(reasons, "target "+fmt.Sprint(target)+": "+why)

	for _, name := range Signals {
		r := SignalReport{Name: name, Status: StatusOK}
		if !hasData[name] {
			r.Status = StatusNoData
		}
		at := firstStress[name]
		if k := firstStress[name]; k > 0 {
			r.Status = StatusStress
			r.Ceiling = k - 1
			if r.Ceiling < c.Floor {
				r.Ceiling = c.Floor
			}
		} else if k := firstWatch[name]; k > 0 {
			r.Status, at = StatusWatch, k
		}
		r.Detail = a.detail(name, at, top)
		if c.ReportOnly[name] {
			r.Detail += " [report-only]"
		}
		sigs = append(sigs, r)
		reasons = append(reasons, name+" "+r.Status+": "+r.Detail)
	}
	reasons = append(reasons, fmt.Sprintf("demand: work queued behind the cap (not units) %.1f%% of busy time", 100*capBound))
	return
}

func round(v float64, d int) float64 {
	p := math.Pow(10, float64(d))
	return math.Round(v*p) / p
}

// detail summarises one signal across levels in a short human line.
func (a *Advisor) detail(name string, stressAt, top int) string {
	var tot Level
	idle := a.st.Levels[0]
	for k := 1; k <= top; k++ {
		if l := a.st.Levels[k]; l != nil {
			tot.add(*l)
		}
	}
	hrs := tot.Exposure / 3600
	where := ""
	if stressAt > 0 {
		l := a.st.Levels[stressAt]
		where = fmt.Sprintf("; at %d active: ", stressAt)
		switch name {
		case SigUSBPower:
			where += fmt.Sprintf("%.1f over-current minutes in %.1f h", l.OverCurrent, l.Exposure/3600)
		case SigUSBDropout:
			where += fmt.Sprintf("%.1f dropouts in %.1f h", l.Dropouts, l.Exposure/3600)
		case SigHolderLost:
			where += fmt.Sprintf("%.0f%% of %.0f holds lost", 100*l.HoldsLost/l.HoldEnds, l.HoldEnds)
		case SigAirtime:
			where += fmt.Sprintf("%.1f%% tx failed", 100*l.TxFailed/l.TxPackets)
		case SigMemory:
			where += fmt.Sprintf("%.0f%% of time under %.0f%% MemAvailable", 100*l.MemStress/l.Exposure, 100*a.cfg.MemFloorFrac)
		case SigCPU:
			where += fmt.Sprintf("%.0f%% of time over load %.1f/CPU", 100*l.LoadStress/l.Exposure, a.cfg.LoadPerCPU)
		}
	}
	switch name {
	case SigUSBPower:
		s := fmt.Sprintf("%.1f minutes with USB over-current in %.1f busy h", tot.OverCurrent, hrs)
		if idle != nil && idle.OverCurrent >= a.cfg.MinEvents {
			s += fmt.Sprintf(" (+%.1f while idle: a power fault, not load)", idle.OverCurrent)
		}
		return s + where
	case SigUSBDropout:
		return fmt.Sprintf("%.1f held boards dropped off the bus in %.1f busy h", tot.Dropouts, hrs) + where
	case SigHolderLost:
		if tot.HoldEnds == 0 {
			return "no holds ended yet" + where
		}
		return fmt.Sprintf("%.1f%% of %.0f holds lost to lease expiry or failed start (compared level by level)", 100*tot.HoldsLost/tot.HoldEnds, tot.HoldEnds) + where
	case SigAirtime:
		if tot.TxPackets == 0 {
			return "no AP station counters" + where
		}
		return fmt.Sprintf("%.2f%% of %.0f AP tx packets failed", 100*tot.TxFailed/tot.TxPackets, tot.TxPackets) + where
	case SigMemory:
		return fmt.Sprintf("%.1f%% of busy time under %.0f%% MemAvailable", pct(tot.MemStress, tot.Exposure), 100*a.cfg.MemFloorFrac) + where
	case SigCPU:
		return fmt.Sprintf("%.1f%% of busy time over load %.1f per CPU", pct(tot.LoadStress, tot.Exposure), a.cfg.LoadPerCPU) + where
	}
	return ""
}

func pct(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return 100 * a / b
}

// step applies hysteresis after a sample: the suggestion moves one level toward the
// target once the target has held for HoldDown. The first sample sets it directly.
func (a *Advisor) step(s Sample) {
	target, _, _, _, _ := a.evaluate(s.Units, s.LiveCap)
	if a.st.Samples == 1 || a.st.Suggested == 0 {
		a.st.Suggested, a.st.Pending, a.st.PendingSince, a.st.ChangedAt = target, target, s.At, s.At
		return
	}
	if target == a.st.Suggested {
		a.st.Pending, a.st.PendingSince = target, s.At
		return
	}
	if target != a.st.Pending {
		a.st.Pending, a.st.PendingSince = target, s.At
		return
	}
	if s.At.Sub(a.st.PendingSince) >= a.cfg.HoldDown {
		if target > a.st.Suggested {
			a.st.Suggested++
		} else {
			a.st.Suggested--
		}
		a.st.ChangedAt = s.At
		a.st.PendingSince = s.At // the next step needs another hold
	}
}

// Suggest reports the current suggestion. It does not change state.
func (a *Advisor) Suggest() Suggestion {
	s := Suggestion{Mode: ModeAdvisory, Samples: a.st.Samples}
	if a.st.Last == nil {
		s.Reasons = []string{"no samples yet"}
		return s
	}
	last := a.st.Last
	target, sigs, lvls, reasons, capBound := a.evaluate(last.Units, last.LiveCap)
	s.MaxConcurrent, s.Target = a.st.Suggested, target
	s.Live, s.Units = last.LiveCap, last.Units
	s.ComputedAt, s.ChangedAt = last.At, a.st.ChangedAt
	s.Signals, s.Levels, s.CapBoundFrac = sigs, lvls, round(capBound, 4)
	if s.MaxConcurrent != target {
		reasons = append([]string{fmt.Sprintf("suggested %d, stepping toward %d once it holds %s (hysteresis)",
			s.MaxConcurrent, target, a.cfg.HoldDown)}, reasons...)
	}
	live := "unlimited"
	if last.LiveCap > 0 {
		live = fmt.Sprint(last.LiveCap)
	}
	reasons = append(reasons, fmt.Sprintf("advisory: live cap stays %s; nothing is applied", live))
	s.Reasons = reasons
	return s
}

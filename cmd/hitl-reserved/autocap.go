package main

// The concurrency advisor (package autocap) in the daemon: once a minute it reads
// the engine's counters, the host (memory, load, USB over-current) and the AP's
// stations, feeds the advisor, and publishes the suggestion in GET /limits,
// /status and /metrics. Advisory only: nothing here calls SetLimits.

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/autocap"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/metrics"
	"github.com/fughilli/hitl-reserve/wifi"
)

const autocapStateFile = "autocap.json"

// autocapDriver owns the advisor. tick is the whole step, so tests drive it with
// logical time and fake host readings.
type autocapDriver struct {
	adv       *autocap.Advisor
	mgr       *engine.Manager
	statePath string
	readHost  func() metrics.HostStats
	stations  func(context.Context) (map[string]autocap.StationCounters, bool)
	saveEvery int
	ticks     int
}

func newAutocapDriver(mgr *engine.Manager, stateDir string, st *wifi.Stations) *autocapDriver {
	d := &autocapDriver{
		adv:       autocap.New(autocap.Config{}),
		mgr:       mgr,
		readHost:  metrics.ReadHost,
		saveEvery: 10,
	}
	if stateDir != "" {
		d.statePath = filepath.Join(stateDir, autocapStateFile)
	}
	if st != nil {
		d.stations = func(ctx context.Context) (map[string]autocap.StationCounters, bool) {
			all, err := st.All(ctx)
			if err != nil {
				return nil, false
			}
			out := map[string]autocap.StationCounters{}
			for _, s := range all {
				if s.TxPackets == nil {
					continue
				}
				c := autocap.StationCounters{TxPackets: *s.TxPackets}
				if s.TxFailed != nil {
					c.TxFailed = *s.TxFailed
				}
				out[s.MAC] = c
			}
			return out, true
		}
	}
	d.load()
	return d
}

func (d *autocapDriver) load() {
	if d.statePath == "" {
		return
	}
	b, err := os.ReadFile(d.statePath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("autocap: read %s: %v", d.statePath, err)
		}
		return
	}
	if err := d.adv.Restore(b); err != nil {
		log.Printf("autocap: %s unreadable, starting fresh: %v", d.statePath, err)
		return
	}
	s := d.adv.Suggest()
	log.Printf("autocap: restored %d samples from %s (suggested %d)", s.Samples, d.statePath, s.MaxConcurrent)
}

func (d *autocapDriver) save() {
	if d.statePath == "" {
		return
	}
	b, err := d.adv.Marshal()
	if err == nil {
		tmp := d.statePath + ".tmp"
		if err = os.WriteFile(tmp, b, 0o644); err == nil {
			err = os.Rename(tmp, d.statePath)
		}
	}
	if err != nil {
		log.Printf("autocap: persist %s: %v", d.statePath, err)
	}
}

// sample reads everything the advisor needs at now.
func (d *autocapDriver) sample(ctx context.Context, now time.Time) autocap.Sample {
	snap := d.mgr.Metrics()
	lim := snap.Limits
	units := 0
	for _, n := range lim.Usage.UnitsByClass {
		units += n
	}
	s := autocap.Sample{
		At:         now,
		Active:     lim.Usage.ActiveUnits,
		Units:      units,
		Queued:     lim.Usage.Queued,
		LiveCap:    lim.MaxConcurrent,
		HoldEnds:   snap.HoldEnds,
		HoldsLost:  snap.HoldsLost,
		Dropouts:   snap.BusyDropouts,
		StartFails: snap.StartFailures,
	}
	h := d.readHost()
	s.OverCurrent, s.OverCurrentOK = h.USBOverCurrent, h.USBOverCurrentOK
	s.MemTotal, s.MemAvail, s.MemOK = h.MemTotalBytes, h.MemAvailableBytes, h.MemOK
	s.Load1, s.CPUs, s.LoadOK = h.Load1, h.CPUs, h.Load1OK
	if d.stations != nil {
		if st, ok := d.stations(ctx); ok {
			s.Stations = st
		}
	}
	return s
}

// tick takes one sample and publishes the suggestion. It never touches the live
// limits.
func (d *autocapDriver) tick(ctx context.Context, now time.Time) api.SuggestedLimits {
	d.adv.Observe(d.sample(ctx, now))
	sg := d.adv.Suggest()
	d.mgr.SetSuggestedLimits(&sg)
	d.ticks++
	if d.saveEvery > 0 && d.ticks%d.saveEvery == 0 {
		d.save()
	}
	return sg
}

// run ticks every interval until ctx ends, then persists.
func (d *autocapDriver) run(ctx context.Context, every time.Duration) {
	last := -1
	step := func() {
		sg := d.tick(ctx, time.Now())
		if sg.MaxConcurrent != last {
			log.Printf("autocap: advisory cap %d (target %d, live %d): %s", sg.MaxConcurrent, sg.Target, sg.Live, firstReason(sg))
			last = sg.MaxConcurrent
		}
	}
	step()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			d.save()
			return
		case <-t.C:
			step()
		}
	}
}

func firstReason(s api.SuggestedLimits) string {
	if len(s.Reasons) == 0 {
		return ""
	}
	return s.Reasons[0]
}

// writeSuggestedMetrics exports the suggestion next to hitl_limit_max_concurrent.
func writeSuggestedMetrics(mw *metrics.Writer, snap engine.MetricsSnapshot, host metrics.HostStats, l func(...metrics.Label) []metrics.Label) {
	mw.Counter("hitl_hold_ends_total", "Active holds that ended (any reason) since start.", float64(snap.HoldEnds), l()...)
	mw.Counter("hitl_holds_lost_total", "Active holds that ended by lease expiry (holder lost) since start.", float64(snap.HoldsLost), l()...)
	mw.Counter("hitl_busy_dropouts_total", "Held units that dropped out of a discovery scan (board reset / off the bus) since start.", float64(snap.BusyDropouts), l()...)
	if host.USBOverCurrentOK {
		mw.Counter("hitl_usb_overcurrent_total", "USB over-current events summed over all ports since boot (sysfs over_current_count).", float64(host.USBOverCurrent), l()...)
	}
	sg := snap.Limits.Suggested
	if sg == nil {
		return
	}
	mode := metrics.Label{Name: "mode", Value: sg.Mode}
	mw.Gauge("hitl_limit_suggested_max_concurrent", "Automatic host cap suggested from rig health (advisory: shown, never applied), after hysteresis.", float64(sg.MaxConcurrent), l(mode)...)
	mw.Gauge("hitl_limit_suggested_target", "Where the rig-health evidence points right now (the suggestion steps toward it).", float64(sg.Target), l(mode)...)
	mw.Gauge("hitl_limit_suggest_cap_bound_ratio", "Share of decayed busy time with work queued that the live cap (not the unit count) held back.", sg.CapBoundFrac, l()...)
	for _, s := range sg.Signals {
		v := 0.0
		if s.Status == autocap.StatusStress {
			v = 1
		}
		lab := l(metrics.Label{Name: "signal", Value: s.Name}, metrics.Label{Name: "status", Value: s.Status})
		mw.Gauge("hitl_limit_suggest_signal_stress", "1 if this health signal calls some concurrency level stressed (label status: ok/stress/watch/no-data; watch = a report-only signal over its threshold, value 0).", v, lab...)
		mw.Gauge("hitl_limit_suggest_signal_ceiling", "Highest concurrency level this signal allows (0 = no limit).", float64(s.Ceiling), lab...)
	}
	for _, lv := range sg.Levels {
		mw.Gauge("hitl_limit_suggest_level_busy_hours", "Decayed hours the host spent at each concurrency level (the advisor's evidence).", lv.BusyHours,
			l(metrics.Label{Name: "active", Value: strconv.Itoa(lv.Active)})...)
	}
}

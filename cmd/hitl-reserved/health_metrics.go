package main

import (
	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/metrics"
)

// writeHealthMetrics renders the unit health series (package health): per unit,
// a suspended gauge and a one-hot state gauge (with the failing component and the
// probe that failed), the state's start time, and the host's probe counters. A
// dashboard alerts on hitl_unit_suspended == 1, and every suspension stays visible
// as a series rather than a unit quietly leaving the pool.
func writeHealthMetrics(mw *metrics.Writer, snap engine.MetricsSnapshot, l func(...metrics.Label) []metrics.Label) {
	hc := snap.HealthCounters
	on := 0.0
	if hc.Enabled {
		on = 1
	}
	mw.Gauge("hitl_health_enabled", "1 if this host probes its units' health.", on, l()...)
	writeThermalMetrics(mw, snap.Thermal, l)
	if !hc.Enabled {
		return
	}
	unitL := func(u engine.UnitHealthMetric, extra ...metrics.Label) []metrics.Label {
		return l(append([]metrics.Label{{Name: "unit", Value: u.Unit}, {Name: "unit_type", Value: u.Type}}, extra...)...)
	}
	for _, u := range snap.Health {
		v := 0.0
		if u.State == api.HealthSuspended {
			v = 1
		}
		mw.Gauge("hitl_unit_suspended", "1 if the host's health checks have suspended this unit (never granted; requests only it can serve fail as rig-down).", v,
			unitL(u, metrics.Label{Name: "component", Value: u.Component}, metrics.Label{Name: "probe", Value: u.Probe})...)
	}
	for _, u := range snap.Health {
		for _, st := range []string{api.HealthOK, api.HealthSuspect, api.HealthSuspended} {
			v := 0.0
			if u.State == st {
				v = 1
			}
			mw.Gauge("hitl_unit_health", "One-hot unit health state (ok, suspect = last probe failed, suspended).", v,
				unitL(u, metrics.Label{Name: "state", Value: st})...)
		}
	}
	for _, u := range snap.Health {
		if u.Since.IsZero() {
			continue
		}
		mw.Gauge("hitl_unit_health_since_seconds", "Unix time the unit's current health state began (for suspended: the first failure of the streak).",
			float64(u.Since.Unix()), unitL(u, metrics.Label{Name: "state", Value: u.State})...)
	}
	mw.Counter("hitl_health_probes_total", "Component health probes run.", float64(hc.Probes), l()...)
	mw.Counter("hitl_health_probe_failures_total", "Component health probes that failed.", float64(hc.ProbeFailures), l()...)
	mw.Counter("hitl_health_suspensions_total", "Times a component was suspended.", float64(hc.Suspensions), l()...)
	mw.Counter("hitl_health_resumes_total", "Times a suspended component came back.", float64(hc.Resumes), l()...)
	if ap := snap.AP; ap != nil {
		apL := func(extra ...metrics.Label) []metrics.Label {
			return l(append([]metrics.Label{{Name: "iface", Value: ap.Iface}}, extra...)...)
		}
		down := 0.0
		if ap.State == api.HealthSuspended {
			down = 1
		}
		mw.Gauge("hitl_ap_down", "1 if the host's provisioning AP is down by its health check (units needing it are rig-down; none is suspended).", down, apL()...)
		for _, st := range []string{api.HealthOK, api.HealthSuspect, api.HealthSuspended} {
			v := 0.0
			if ap.State == st {
				v = 1
			}
			mw.Gauge("hitl_ap_health", "One-hot provisioning-AP health state (ok, suspect = last sample failed, suspended = down).", v, apL(metrics.Label{Name: "state", Value: st})...)
		}
		if !ap.Since.IsZero() {
			mw.Gauge("hitl_ap_health_since_seconds", "Unix time the AP's current health state began.", float64(ap.Since.Unix()), apL(metrics.Label{Name: "state", Value: ap.State})...)
		}
		mw.Counter("hitl_ap_samples_total", "Provisioning-AP health samples taken.", float64(ap.Samples), apL()...)
		mw.Counter("hitl_ap_sample_failures_total", "Provisioning-AP health samples that failed.", float64(ap.Failures), apL()...)
		mw.Counter("hitl_ap_downs_total", "Times the provisioning AP went down.", float64(ap.DownCount), apL()...)
	}
	mw.Counter("hitl_health_rigdown_failures_total", "Reservations failed as rig-down because only down units (suspended, or needing a down AP) could serve them.", float64(hc.RigDownFailures), l()...)
	mw.Counter("hitl_board_mismatch_failures_total", "Reservations failed as rig-down because a granted board's tty belonged to another board (a re-enumeration moved the name, or it already had at start).", float64(hc.BoardMismatches), l()...)
}

// writeThermalMetrics exports the host temperature guard (nothing when it is off).
func writeThermalMetrics(mw *metrics.Writer, t *engine.ThermalMetric, l func(...metrics.Label) []metrics.Label) {
	if t == nil {
		return
	}
	readable := 0.0
	if t.Readable {
		readable = 1
		mw.Gauge("hitl_host_temp_celsius", "Hottest host thermal sensor at the last reading.", t.TempC, l()...)
	}
	mw.Gauge("hitl_host_temp_readable", "1 if the host's temperature could be read at the last sample; 0 means it is NOT known.", readable, l()...)
	mw.Gauge("hitl_host_temp_peak_celsius", "Hottest reading since the daemon started.", t.PeakC, l()...)
	for _, st := range []string{api.ThermalOK, api.ThermalWarm, api.ThermalHot, api.ThermalUnreadable} {
		v := 0.0
		if t.State == st {
			v = 1
		}
		mw.Gauge("hitl_host_thermal", "One-hot host thermal state (ok; warm = at the warn threshold; hot = no new work starts, requests wait (rig-down after the limit); unreadable = temperature unknown).", v, l(metrics.Label{Name: "state", Value: st})...)
	}
	mw.Gauge("hitl_host_temp_warn_celsius", "Thermal guard: warn threshold.", t.WarnC, l()...)
	mw.Gauge("hitl_host_temp_hot_celsius", "Thermal guard: no new work at or above this.", t.HotC, l()...)
	mw.Gauge("hitl_host_temp_resume_celsius", "Thermal guard: work starts again below this.", t.ResumeC, l()...)
	mw.Counter("hitl_host_thermal_samples_total", "Host temperature samples taken.", float64(t.Samples), l()...)
	mw.Counter("hitl_host_thermal_read_failures_total", "Host temperature samples that could not be read.", float64(t.Fails), l()...)
	mw.Counter("hitl_host_thermal_hot_total", "Times the host went hot (stopped starting work).", float64(t.HotN), l()...)
	mw.Counter("hitl_host_thermal_rigdown_total", "Times a hot spell outlasted the limit, so queued and new requests failed as rig-down.", float64(t.RigDownN), l()...)
}

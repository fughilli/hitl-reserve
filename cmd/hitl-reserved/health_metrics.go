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
	mw.Counter("hitl_health_rigdown_failures_total", "Reservations failed as rig-down because only suspended units could serve them.", float64(hc.RigDownFailures), l()...)
}

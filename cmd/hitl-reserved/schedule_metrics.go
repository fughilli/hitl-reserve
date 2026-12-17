package main

import (
	"io"
	"strconv"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/metrics"
)

// writeScheduleMetrics is GET /metrics/schedule: the plan as Prometheus series, for
// the live schedule view. Scraped every few seconds by the rig's own Alloy and
// pushed to Grafana Cloud, so the view depends on no other host. Small on purpose
// (tens of series per rig) so it can be scraped far more often than /metrics.
//
//   - hitl_schedule_event{unit,seq,state,kind} = epoch seconds at which `unit`
//     starts showing `state` (one series per change point; see
//     engine.ScheduleEvents). The panel partitions an instant query by unit.
//   - hitl_schedule_generated_seconds = when this plan was computed (the daemon's
//     clock): a liveness signal that also shows clock skew.
//   - hitl_schedule_planner{mode} = 1.
//
// With the planner off only running holds are exported.
func writeScheduleMetrics(w io.Writer, s api.Schedule) {
	mw := metrics.NewWriter(w)
	base := []metrics.Label{{Name: "host", Value: s.Host}}
	mw.Gauge("hitl_schedule_generated_seconds", "When this daemon computed the exported plan (Unix seconds, daemon clock).",
		float64(s.GeneratedAt.UnixMilli())/1000, base...)
	mw.Gauge("hitl_schedule_planner", "Planner mode of the exported plan (1 on the active mode's series).", 1,
		append(append([]metrics.Label(nil), base...), metrics.Label{Name: "mode", Value: s.Mode})...)
	planned := s.Mode != engine.PlannerOff
	for _, e := range engine.ScheduleEvents(s, planned, engine.ScheduleHorizon, engine.ScheduleMaxPerUnit) {
		mw.Gauge("hitl_schedule_event", "Unix seconds at which unit starts showing state in the plan (one series per change point; state=free is idle).",
			float64(e.At.UnixMilli())/1000,
			append(append([]metrics.Label(nil), base...),
				metrics.Label{Name: "unit", Value: e.Unit},
				metrics.Label{Name: "seq", Value: strconv.Itoa(e.Seq)},
				metrics.Label{Name: "state", Value: e.State},
				metrics.Label{Name: "kind", Value: e.Kind})...)
	}
}

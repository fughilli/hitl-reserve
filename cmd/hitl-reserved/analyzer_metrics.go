package main

import (
	"io"
	"sort"

	"github.com/fughilli/hitl-reserve/metrics"
	"github.com/fughilli/hitl-reserve/shared"
	"github.com/fughilli/hitl-reserve/shared/analyzer"
)

// captureStatser is a shared broker that counts its captures by outcome (the
// logic analyzer: shared/analyzer/abort.go).
type captureStatser interface {
	Name() string
	Stats() analyzer.CaptureStats
}

// writeAnalyzerMetrics emits each analyzer's capture counters: acquisitions by
// result (ok / aborted / no_trigger / error) and the second acquisitions after an
// abort by result (ok / aborted / error). An abort is never retried without
// showing up here, per rig.
func writeAnalyzerMetrics(w io.Writer, host, workspace string, reg *shared.Registry) {
	mw := metrics.NewWriter(w)
	for _, b := range reg.List() {
		cs, ok := b.(captureStatser)
		if !ok || !b.Present() {
			continue
		}
		st := cs.Stats()
		l := func(result string) []metrics.Label {
			return []metrics.Label{{Name: "host", Value: host}, {Name: "workspace", Value: workspace},
				{Name: "resource", Value: cs.Name()}, {Name: "result", Value: result}}
		}
		// Always emit the main results, so a dashboard sees zeros rather than gaps.
		for _, r := range []string{"ok", "aborted", "no_trigger", "error"} {
			if _, seen := st.Acquisitions[r]; !seen {
				st.Acquisitions[r] = 0
			}
		}
		for _, r := range []string{"ok", "aborted"} {
			if _, seen := st.Reacquired[r]; !seen {
				st.Reacquired[r] = 0
			}
		}
		for _, r := range sortedKeys(st.Acquisitions) {
			mw.Counter("hitl_analyzer_acquisitions_total",
				"Triggered logic-analyzer acquisitions by result: ok, aborted (sigrok exited 0 with no samples), no_trigger (the line never moved before the deadline), error.",
				float64(st.Acquisitions[r]), l(r)...)
		}
		for _, r := range sortedKeys(st.Reacquired) {
			mw.Counter("hitl_analyzer_reacquired_total",
				"Second acquisitions the analyzer broker ran after an aborted one, by result.",
				float64(st.Reacquired[r]), l(r)...)
		}
	}
}

func sortedKeys(m map[string]uint64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

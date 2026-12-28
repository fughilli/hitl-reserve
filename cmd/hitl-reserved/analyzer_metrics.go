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

// writeAnalyzerMetrics emits each analyzer's counters, per op (capture, timing):
// acquisitions by result (ok / aborted / no_trigger / error) and the second
// acquisitions after an abort by result (ok / aborted / error). An abort is never
// retried without showing up here, per rig.
func writeAnalyzerMetrics(w io.Writer, host, workspace string, reg *shared.Registry) {
	type sample struct {
		v      float64
		labels []metrics.Label
	}
	var acqS, reacqS []sample // each family's samples together (text format)
	for _, b := range reg.List() {
		cs, ok := b.(captureStatser)
		if !ok || !b.Present() {
			continue
		}
		st := cs.Stats()
		for _, op := range []struct {
			name       string
			acq, reacq map[string]uint64
			results    []string
		}{
			{"capture", st.Acquisitions, st.Reacquired, []string{"ok", "aborted", "no_trigger", "error"}},
			{"timing", st.TimingAcquisitions, st.TimingReacquired, []string{"ok", "aborted", "error"}},
		} {
			l := func(result string) []metrics.Label {
				return []metrics.Label{{Name: "host", Value: host}, {Name: "workspace", Value: workspace},
					{Name: "resource", Value: cs.Name()}, {Name: "op", Value: op.name}, {Name: "result", Value: result}}
			}
			acq, reacq := map[string]uint64{}, map[string]uint64{}
			for k, v := range op.acq {
				acq[k] = v
			}
			for k, v := range op.reacq {
				reacq[k] = v
			}
			// Always emit the main results, so a dashboard sees zeros rather than gaps.
			for _, r := range op.results {
				if _, seen := acq[r]; !seen {
					acq[r] = 0
				}
			}
			for _, r := range []string{"ok", "aborted", "ok_after_reset", "aborted_after_reset"} {
				if _, seen := reacq[r]; !seen {
					reacq[r] = 0
				}
			}
			for _, r := range sortedKeys(acq) {
				acqS = append(acqS, sample{float64(acq[r]), l(r)})
			}
			for _, r := range sortedKeys(reacq) {
				reacqS = append(reacqS, sample{float64(reacq[r]), l(r)})
			}
		}
	}
	mw := metrics.NewWriter(w)
	for _, x := range acqS {
		mw.Counter("hitl_analyzer_acquisitions_total",
			"Logic-analyzer acquisitions by op (capture: triggered; timing: streamed) and result: ok, aborted (sigrok exited 0 with no samples), no_trigger (capture: the line never moved before the deadline), error.",
			x.v, x.labels...)
	}
	for _, x := range reacqS {
		mw.Counter("hitl_analyzer_reacquired_total",
			"Second acquisitions the analyzer broker ran after an aborted one, by op and result (ok, aborted, error; _after_reset when the analyzer was reset before it).",
			x.v, x.labels...)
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

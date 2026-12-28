package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/fughilli/hitl-reserve/shared"
	"github.com/fughilli/hitl-reserve/shared/analyzer"
)

// Every rig with an analyzer exports its acquisition counters, zeros included, so
// aborts (and the broker's second acquisitions) are visible per rig.
func TestAnalyzerMetricsExported(t *testing.T) {
	reg := shared.NewRegistry()
	reg.Register(analyzer.New(analyzer.Config{Driver: "fx2lafw"}))
	reg.Register(analyzer.New(analyzer.Config{Name: "dormant"})) // no driver: not present
	var buf bytes.Buffer
	writeAnalyzerMetrics(&buf, "hitl-rig-2", "splanc", reg)
	out := buf.String()
	for _, want := range []string{
		`hitl_analyzer_acquisitions_total{host="hitl-rig-2",op="capture",resource="logic-analyzer",result="aborted",workspace="splanc"} 0`,
		`hitl_analyzer_acquisitions_total{host="hitl-rig-2",op="capture",resource="logic-analyzer",result="ok",workspace="splanc"} 0`,
		`hitl_analyzer_reacquired_total{host="hitl-rig-2",op="capture",resource="logic-analyzer",result="aborted",workspace="splanc"} 0`,
		`hitl_analyzer_acquisitions_total{host="hitl-rig-2",op="timing",resource="logic-analyzer",result="aborted",workspace="splanc"} 0`,
		`hitl_analyzer_reacquired_total{host="hitl-rig-2",op="timing",resource="logic-analyzer",result="ok",workspace="splanc"} 0`,
		"# TYPE hitl_analyzer_acquisitions_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "# TYPE hitl_analyzer_acquisitions_total") != 1 || strings.Count(out, "# TYPE hitl_analyzer_reacquired_total") != 1 {
		t.Errorf("each family's header once, its samples together:\n%s", out)
	}
	if strings.Contains(out, `resource="dormant"`) {
		t.Errorf("a dormant analyzer should export nothing:\n%s", out)
	}
}

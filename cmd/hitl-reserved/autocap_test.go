package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/autocap"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/identity"
	"github.com/fughilli/hitl-reserve/metrics"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/shared"
)

// The driver end to end with logical time and fake host readings: USB
// over-current while 2 units are held makes the advisor suggest 1, GET /limits
// and /metrics show it, and the live cap, admission and limits.json never change.
func TestAutocapDriverIsAdvisoryOnly(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	mgr := engine.New("rig", time.Hour, noopRunner{}, engine.WithStateDir(dir), engine.WithMaxConcurrent(2), engine.WithWorkspace("ws"),
		engine.WithUnits([]runner.Unit{{Name: "a", Type: "esp32c6"}, {Name: "b", Type: "esp32c6"}, {Name: "c", Type: "esp32c6"}}))
	srv := httptest.NewServer(routes(ctx, mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "tok", nil))
	defer srv.Close()

	var oc uint64
	host := func() metrics.HostStats {
		return metrics.HostStats{MemOK: true, MemTotalBytes: 2e9, MemAvailableBytes: 1e9, Load1OK: true, Load1: 0.4, CPUs: 4,
			USBOverCurrentOK: true, USBOverCurrent: oc}
	}
	d := newAutocapDriver(mgr, dir, nil)
	d.readHost = host
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	tick := func(n int, each func(i int)) {
		for i := 0; i < n; i++ {
			if each != nil {
				each(i)
			}
			d.tick(ctx, now)
			now = now.Add(time.Minute)
		}
	}

	reserveHTTP(t, srv.URL, "x", "")
	tick(3*60, nil) // 3 h at 1 active
	reserveHTTP(t, srv.URL, "y", "")
	q := reserveHTTP(t, srv.URL, "z", "") // queued behind the live cap of 2
	if q.State != api.StateQueued {
		t.Fatalf("z should queue at the live cap: %s", q.State)
	}
	tick(3*60, func(i int) {
		if i%10 == 5 {
			oc += 4 // the hub reports over-current on every port
		}
	})
	tick(60, nil)

	_, l := doReq(t, "GET", srv.URL+"/limits", "", "")
	sg := l.Suggested
	if sg == nil {
		t.Fatal("GET /limits has no suggestion")
	}
	if sg.Mode != autocap.ModeAdvisory || sg.MaxConcurrent != 1 || sg.Target != 1 {
		t.Fatalf("suggestion: %+v", sg)
	}
	if l.MaxConcurrent != 2 || l.Source != api.LimitsSourceFlags {
		t.Fatalf("the live cap must not move: %d (%s)", l.MaxConcurrent, l.Source)
	}
	if _, err := os.Stat(filepath.Join(dir, "limits.json")); !os.IsNotExist(err) {
		t.Fatalf("an advisory must not write limits.json: %v", err)
	}
	if r, _ := mgr.Get(q.ID); r.State != api.StateQueued {
		t.Fatal("admission must not change")
	}

	var buf bytes.Buffer
	writeMetrics(&buf, mgr.Metrics(), host())
	out := buf.String()
	for _, want := range []string{
		`hitl_limit_suggested_max_concurrent{host="rig",mode="advisory",workspace="ws"} 1`,
		`hitl_limit_max_concurrent{host="rig",workspace="ws"} 2`,
		`hitl_limit_suggest_signal_stress{host="rig",signal="usb-power",status="stress",workspace="ws"} 1`,
		`hitl_limit_suggest_signal_ceiling{host="rig",signal="usb-power",status="stress",workspace="ws"} 1`,
		`hitl_usb_overcurrent_total{host="rig",workspace="ws"} 72`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %s", want)
		}
	}

	// The evidence persists, and a restarted daemon picks it up.
	d.save()
	d2 := newAutocapDriver(mgr, dir, nil)
	if s := d2.adv.Suggest(); s.MaxConcurrent != 1 || s.Samples != d.adv.Suggest().Samples {
		t.Fatalf("restored: %+v", s)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/identity"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/shared"
)

type deadPhone struct{}

func (deadPhone) Probe(_ context.Context, c runner.Component) (string, error) {
	if c.Name == "moto-b" {
		return health.ProbeADB, errors.New("adb -s B get-state: no devices/emulators found")
	}
	return health.ProbeADB, nil
}

// /status, /health, /metrics and the reserve response all say a unit is
// suspended, why and since when; the class it alone serves fails as rig-down.
func TestHealthSurfaces(t *testing.T) {
	units := []runner.Unit{
		{Name: "android-a", Type: "android-phone", Components: []runner.Component{{Name: "moto-a"}}},
		{Name: "android-b", Type: "android-phone-b", Components: []runner.Component{{Name: "moto-b"}}},
	}
	mgr := engine.New("bench", time.Minute, noopRunner{}, engine.WithUnits(units),
		engine.WithHealth(health.Thresholds{SuspendAfter: 2, ResumeAfter: 2}))
	mon := &health.Monitor{Target: mgr, Checker: deadPhone{}}
	mon.Sweep(context.Background())
	mon.Sweep(context.Background())
	srv := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil))
	t.Cleanup(srv.Close)

	var st api.Status
	getJSON(t, srv.URL+"/status", &st)
	if strings.Join(st.SuspendedUnits, ",") != "android-b" {
		t.Fatalf("/status suspended_units = %v", st.SuspendedUnits)
	}
	var rep api.HealthReport
	getJSON(t, srv.URL+"/health", &rep)
	if !rep.Enabled || rep.SuspendAfter != 2 || rep.Components["moto-b"].State != api.HealthSuspended ||
		rep.Components["moto-b"].Since == nil || len(rep.Events) != 2 {
		t.Fatalf("/health = %+v", rep)
	}

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`hitl_unit_suspended{component="moto-b",host="bench",probe="adb",unit="android-b",unit_type="android-phone-b",workspace=""} 1`,
		`hitl_unit_suspended{component="",host="bench",probe="adb",unit="android-a",unit_type="android-phone",workspace=""} 0`,
		`hitl_unit_health{host="bench",state="suspended",unit="android-b",unit_type="android-phone-b",workspace=""} 1`,
		`hitl_health_suspensions_total{host="bench",workspace=""} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}

	b, _ := json.Marshal(api.ReserveRequest{Owner: "ci", SSHPublicKey: "ssh-ed25519 AAAA", UnitType: "android-phone-b"})
	resp, err = http.Post(srv.URL+"/reserve", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var r api.Reservation
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	if r.State != api.StateReleased || !strings.Contains(r.Message, "rig-down: ") || !strings.Contains(r.Message, "android-b (moto-b: adb") {
		t.Fatalf("reserve on an all-suspended class: %+v", r)
	}
	var again api.Reservation
	getJSON(t, srv.URL+"/reservation/"+r.ID, &again)
	if again.State != api.StateReleased || again.Message != r.Message {
		t.Fatalf("GET after rig-down: %+v", again)
	}
}

// A down AP shows in /status, /health and /metrics, with no unit suspended.
func TestAPHealthSurfaces(t *testing.T) {
	units := []runner.Unit{
		{Name: "c6-a", Type: "esp32c6", Capabilities: []string{"wss-app"}, Components: []runner.Component{{Name: "c6-a"}}},
	}
	th := health.Thresholds{SuspendAfter: 2, ResumeAfter: 2}
	mgr := engine.New("rig", time.Minute, noopRunner{}, engine.WithUnits(units), engine.WithHealth(th),
		engine.WithAPHealth(health.NewAPWatch("ap0", th), ""))
	for i := 0; i < 2; i++ {
		mgr.ObserveAP(context.Background(), health.APSample{Err: errors.New("interface is in managed mode, not AP")})
	}
	srv := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil))
	t.Cleanup(srv.Close)

	var st api.Status
	getJSON(t, srv.URL+"/status", &st)
	if st.AP == nil || st.AP.State != api.HealthSuspended || len(st.SuspendedUnits) != 0 {
		t.Fatalf("/status ap = %+v suspended_units = %v", st.AP, st.SuspendedUnits)
	}
	var rep api.HealthReport
	getJSON(t, srv.URL+"/health", &rep)
	if rep.AP == nil || rep.AP.Reason != "AP ap0: interface is in managed mode, not AP" {
		t.Fatalf("/health ap = %+v", rep.AP)
	}
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`hitl_ap_down{host="rig",iface="ap0",workspace=""} 1`,
		`hitl_ap_health{host="rig",iface="ap0",state="suspended",workspace=""} 1`,
		`hitl_ap_downs_total{host="rig",iface="ap0",workspace=""} 1`,
		`hitl_ap_sample_failures_total{host="rig",iface="ap0",workspace=""} 2`,
		`hitl_unit_suspended{component="",host="rig",probe="",unit="c6-a",unit_type="esp32c6",workspace=""} 0`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

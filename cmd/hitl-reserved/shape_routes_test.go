package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/identity"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/shared"
)

func postReserve(t *testing.T, base string, req api.ReserveRequest) (int, api.Reservation, string) {
	t.Helper()
	body, _ := json.Marshal(req)
	resp, err := http.Post(base+"/reserve", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	var r api.Reservation
	_ = json.Unmarshal(raw, &r)
	return resp.StatusCode, r, string(raw)
}

func TestShapedReserveOverHTTP(t *testing.T) {
	units := []runner.Unit{
		{Name: "c6-a", Type: "esp32c6"}, {Name: "c6-b", Type: "esp32c6"}, {Name: "c6-c", Type: "esp32c6"},
	}
	mgr := engine.New("rig", time.Hour, noopRunner{}, engine.WithUnits(units))
	srv := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil))
	defer srv.Close()

	shape := func(n int) *api.Shape {
		return &api.Shape{Members: []api.ShapeMember{{UnitType: "esp32c6", Count: n}}, Colocation: &api.Colocation{Within: "rf"}}
	}
	code, r, raw := postReserve(t, srv.URL, api.ReserveRequest{Owner: "mesh", SSHPublicKey: "ssh-ed25519 AAAA t", Shape: shape(3)})
	if code != http.StatusAccepted || r.State != api.StateActive || len(r.Units) != 3 || len(r.Endpoints) != 3 {
		t.Fatalf("3-gang: code=%d %s", code, raw)
	}
	code, _, raw = postReserve(t, srv.URL, api.ReserveRequest{Owner: "mesh", SSHPublicKey: "ssh-ed25519 AAAA t", Shape: shape(4)})
	if code != http.StatusBadRequest || !strings.Contains(raw, "no set of 4 units") {
		t.Fatalf("an impossible shape must be a 400, got %d %s", code, raw)
	}
	// /status shows the gang on all three units.
	var st api.Status
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&st)
	for _, u := range st.Units {
		if u.Active == nil || u.Active.ID != r.ID {
			t.Fatalf("unit %s not held by the gang: %+v", u.Name, u.Active)
		}
	}
	// The per-reservation page lists every unit.
	page, err := http.Get(srv.URL + "/reservation/" + r.ID + "/status.html")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	if page.StatusCode != http.StatusOK || !strings.Contains(string(html), "granted together") {
		t.Fatalf("status page does not list the gang's units (%d)", page.StatusCode)
	}
}

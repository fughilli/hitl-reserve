package main

import (
	"context"
	"encoding/json"
	"errors"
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

// A client that hung up before POST /reserve answered never learns the id, so its
// booking must not stay; the same request from a live client does.
func TestReserveFromAClientThatHungUp(t *testing.T) {
	for _, gone := range []bool{false, true} {
		mgr := engine.New("h", time.Minute, noopRunner{}, engine.WithUnits([]runner.Unit{{Name: "u0"}}))
		h := routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil)
		ctx, hangUp := context.WithCancel(context.Background())
		if gone {
			hangUp()
		}
		r := httptest.NewRequest("POST", "/reserve", strings.NewReader(`{"owner":"a","ssh_public_key":"ssh-ed25519 AAAA t"}`))
		h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
		hangUp()
		if booked := mgr.Status().Units[0].Active != nil; booked == gone {
			t.Errorf("client gone %v: unit booked %v", gone, booked)
		}
	}
}

type failingRunner struct{ noopRunner }

func (failingRunner) Start(context.Context, string, string, string, runner.Unit) (*api.Endpoint, error) {
	return nil, &runner.StartError{Reason: "port in use", Err: errors.New("run -e KEY=secret: port in use")}
}

// Clients poll GET /reservation/{id}: they end with the message of a released booking,
// but take a 404 for a restarted daemon and book again. So a failed start answers with
// 200, "released" and the reason.
func TestFailedStartIsReadable(t *testing.T) {
	mgr := engine.New("h", time.Minute, failingRunner{}, engine.WithUnits([]runner.Unit{{Name: "u0"}}), engine.WithAsyncStart())
	h := routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil)
	call := func(method, path, body string) (int, api.Reservation, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var v api.Reservation
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v, w.Body.String()
	}
	_, booked, _ := call("POST", "/reserve", `{"owner":"a","ssh_public_key":"ssh-ed25519 AAAA t"}`)
	mgr.Close() // the start has ended
	code, v, raw := call("GET", "/reservation/"+booked.ID, "")
	if code != 200 || v.State != api.StateReleased || v.Message != "failed to start environment on h unit u0: port in use" {
		t.Errorf("GET answers %d %s", code, raw)
	}
	if strings.Contains(raw, "secret") {
		t.Errorf("the reply has the runner's own error: %s", raw)
	}
}

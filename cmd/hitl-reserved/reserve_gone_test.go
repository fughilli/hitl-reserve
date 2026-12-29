package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

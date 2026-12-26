package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// bindingRunner is a fakeRunner that binds environments to boards: Start refuses a
// unit in startMismatch; CheckBoards reports the mismatch scripted per unit.
type bindingRunner struct {
	*fakeRunner
	mu            sync.Mutex
	units         map[string]string // env id -> unit
	moved         map[string]*runner.BoardMismatchError
	startMismatch map[string]*runner.BoardMismatchError
	checked       int
}

func newBindingRunner() *bindingRunner {
	return &bindingRunner{fakeRunner: newFakeRunner(), units: map[string]string{},
		moved: map[string]*runner.BoardMismatchError{}, startMismatch: map[string]*runner.BoardMismatchError{}}
}

func (b *bindingRunner) Start(ctx context.Context, id, o, k string, u runner.Unit) (*api.Endpoint, error) {
	b.mu.Lock()
	mm := b.startMismatch[u.Name]
	b.units[id] = u.Name
	b.mu.Unlock()
	if mm != nil {
		return nil, mm
	}
	return b.fakeRunner.Start(ctx, id, o, k, u)
}

func (b *bindingRunner) CheckBoards(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checked++
	if mm := b.moved[b.units[id]]; mm != nil {
		delete(b.moved, b.units[id]) // the runner cuts and forgets the environment
		return mm
	}
	return nil
}

// The engine half of the rig-2 replay (runner.TestReplayRig2HubGlitch is the
// sysfs half): once c6-11f914's tty re-enumerates as c6-10ffcc, tls_badmac's
// reservation is failed as rig-down naming both serials, ble_rename's is untouched,
// and the next waiter for c6-10ffcc (ota_gate) starts.
func TestBoardMismatchFailsReservationRigDown(t *testing.T) {
	br := newBindingRunner()
	m := New("hitl-rig-2", time.Hour, br, WithUnits([]runner.Unit{{Name: "c6-11f914"}, {Name: "c6-10ffcc"}}))
	ctx := context.Background()

	tlsReq := req("tls_badmac")
	tlsReq.Unit = "c6-11f914"
	bleReq := req("ble_rename")
	bleReq.Unit = "c6-10ffcc"
	otaReq := req("ota_gate")
	otaReq.Unit = "c6-10ffcc"
	tls := m.Reserve(ctx, tlsReq)
	ble := m.Reserve(ctx, bleReq)
	ota := m.Reserve(ctx, otaReq)
	if tls.State != api.StateActive || ble.State != api.StateActive || ota.State != api.StateQueued {
		t.Fatalf("setup: tls=%s ble=%s ota=%s", tls.State, ble.State, ota.State)
	}
	m.CheckBoards(ctx)
	if v, _ := m.Get(tls.ID); v.State != api.StateActive {
		t.Fatalf("no mismatch yet, tls = %s", v.State)
	}

	br.mu.Lock()
	br.moved["c6-11f914"] = &runner.BoardMismatchError{Unit: "c6-11f914", Component: "dut", Node: "/dev/ttyACM2",
		Port: "3-2.3", Want: "02:00:00:11:F9:14", Got: "02:00:00:10:FF:CC"}
	br.mu.Unlock()
	m.CheckBoards(ctx)

	v, err := m.Get(tls.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) ||
		!strings.Contains(v.Message, "02:00:00:11:F9:14") || !strings.Contains(v.Message, "02:00:00:10:FF:CC") {
		t.Fatalf("tls_badmac = %s %q, want released rig-down naming both serials", v.State, v.Message)
	}
	if !br.stopped[tls.ID] {
		t.Fatalf("tls_badmac's environment not stopped")
	}
	if v, _ := m.Get(ble.ID); v.State != api.StateActive {
		t.Fatalf("ble_rename = %s, want untouched", v.State)
	}
	if got := m.Health(); got.Host == "" {
		t.Fatal("health report")
	}
	if _, hc := m.healthMetricsLocked(); hc.BoardMismatches != 1 {
		t.Fatalf("board mismatch counter = %d", hc.BoardMismatches)
	}
	// ota_gate still waits for ble_rename's board (its own, not tls_badmac's).
	if err := m.Release(ctx, ble.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Get(ota.ID); v.State != api.StateActive || v.Unit != "c6-10ffcc" {
		t.Fatalf("ota_gate = %s on %s", v.State, v.Unit)
	}
}

// A board that already differs at Start fails the reservation as rig-down too,
// and GET explains it.
func TestBoardMismatchAtStartIsRigDown(t *testing.T) {
	br := newBindingRunner()
	br.startMismatch["c6-11f914"] = &runner.BoardMismatchError{Unit: "c6-11f914", Component: "dut", Node: "/dev/ttyACM2",
		Want: "02:00:00:11:F9:14", Got: "02:00:00:10:FF:CC", AtStart: true}
	m := New("hitl-rig-2", time.Hour, br, WithUnits([]runner.Unit{{Name: "c6-11f914"}}))
	r := req("tls_badmac")
	r.Unit = "c6-11f914"
	v := m.Reserve(context.Background(), r)
	if v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) || !strings.Contains(v.Message, "02:00:00:10:FF:CC") {
		t.Fatalf("reserve = %s %q", v.State, v.Message)
	}
	if g, err := m.Get(v.ID); err != nil || g.Message != v.Message {
		t.Fatalf("get = %+v, %v", g, err)
	}
}

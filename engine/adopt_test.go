package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// adoptRunner is a fakeRunner whose environments outlive the manager (a podman
// container in its own scope): it shares a "host" of live environments across
// manager instances and implements runner.Adopter.
type adoptRunner struct {
	*fakeRunner
	live      map[string]string // env id -> unit, survives "restarts"
	adopted   []string
	cleanedUp []string
	stopNow   func() // when set, Adopt is cut off by the daemon being stopped
}

func newAdoptRunner(live map[string]string) *adoptRunner {
	return &adoptRunner{fakeRunner: newFakeRunner(), live: live}
}

func (a *adoptRunner) Start(ctx context.Context, id, o, k string, u runner.Unit) (*api.Endpoint, error) {
	ep, err := a.fakeRunner.Start(ctx, id, o, k, u)
	if err == nil {
		a.live[id] = u.Name
	}
	return ep, err
}

func (a *adoptRunner) Stop(ctx context.Context, id string) error {
	delete(a.live, id)
	return a.fakeRunner.Stop(ctx, id)
}

func (a *adoptRunner) Adopt(ctx context.Context, id string, u runner.Unit) error {
	if a.stopNow != nil {
		a.stopNow()
		return ctx.Err()
	}
	if a.live[id] != u.Name {
		return errors.New("gone")
	}
	a.adopted = append(a.adopted, id)
	return nil
}

func (a *adoptRunner) CleanupExcept(_ context.Context, keep map[string]bool) error {
	for id := range a.live {
		if !keep[id] {
			a.cleanedUp = append(a.cleanedUp, id)
			delete(a.live, id)
		}
	}
	return nil
}

// A daemon restart with work running and queued: the running reservations are
// re-adopted (same id, unit, endpoint; their environments untouched), the queue
// comes back in order, and polling clients keep their ids and positions.
func TestRestartWithQueueReadoptsActives(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	units := []runner.Unit{{Name: "u0", Type: "esp32c6"}, {Name: "u1", Type: "esp32c6"}}
	live := map[string]string{}
	opts := []Option{WithUnits(units), WithMaxConcurrent(2), WithStateDir(dir)}
	m := New("h", time.Minute, newAdoptRunner(live), opts...)
	a := m.Reserve(ctx, req("a"))
	b := m.Reserve(ctx, req("b"))
	q1 := m.Reserve(ctx, req("q1"))
	q2 := m.Reserve(ctx, req("q2"))
	if a.State != api.StateActive || b.State != api.StateActive || q1.State != api.StateQueued {
		t.Fatalf("setup %s %s %s", a.State, b.State, q1.State)
	}
	q2pos := mustGet(t, m, q2.ID).Position
	// A stale container nobody holds (a release that raced the restart).
	live["deadbeef"] = "u0-ghost"

	// Restart: the old manager is simply abandoned (the process died), the
	// environments live on.
	ar := newAdoptRunner(live)
	m2 := New("h", time.Minute, ar, opts...)
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*api.Reservation{a, b} {
		g := mustGet(t, m2, r.ID)
		if g.State != api.StateActive || g.Unit != r.Unit || g.Endpoint == nil || g.Endpoint.Port != r.Endpoint.Port {
			t.Fatalf("active %s not re-adopted as it was: %+v (was %+v)", r.Owner, g, r)
		}
		if g.ExpiresAt == nil || g.ExpiresAt.Before(time.Now().Add(30*time.Second)) {
			t.Fatalf("re-adopted lease must restart at a full lease: %v", g.ExpiresAt)
		}
	}
	if len(ar.adopted) != 2 || len(ar.fakeRunner.stopped) != 0 {
		t.Fatalf("adopted=%v stopped=%v", ar.adopted, ar.fakeRunner.stopped)
	}
	if len(ar.cleanedUp) != 1 || ar.cleanedUp[0] != "deadbeef" {
		t.Fatalf("only the unheld environment is cleaned up: %v", ar.cleanedUp)
	}
	// The queue is intact: both waiters still queued (units are busy), same order.
	g1, g2 := mustGet(t, m2, q1.ID), mustGet(t, m2, q2.ID)
	if g1.State != api.StateQueued || g2.State != api.StateQueued || g2.Position != q2pos || g1.Position >= g2.Position {
		t.Fatalf("queue order lost: q1=%+v q2=%+v (q2 was %d)", g1, g2, q2pos)
	}
	if err := m2.Heartbeat(a.ID); err != nil {
		t.Fatalf("a re-adopted holder's heartbeat must work: %v", err)
	}
	// The next release hands the unit to the head of the restored queue.
	_ = m2.Release(ctx, a.ID, "done")
	if mustGet(t, m2, q1.ID).State != api.StateActive {
		t.Fatal("q1 should take the freed unit")
	}
	if m2.Metrics().Adopted != 2 {
		t.Fatalf("adopted counter: %d", m2.Metrics().Adopted)
	}
}

// An active whose environment died with the old daemon is released on Recover,
// and its unit goes to the queue.
func TestRestartDropsDeadActive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	live := map[string]string{}
	opts := []Option{WithUnits([]runner.Unit{{Name: "u0"}}), WithStateDir(dir)}
	m := New("h", time.Minute, newAdoptRunner(live), opts...)
	a := m.Reserve(ctx, req("a"))
	q := m.Reserve(ctx, req("q"))
	delete(live, a.ID) // the environment did not survive

	m2 := New("h", time.Minute, newAdoptRunner(live), opts...)
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Get(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a dead active must be released: %v", err)
	}
	if mustGet(t, m2, q.ID).State != api.StateActive {
		t.Fatal("its unit must go to the waiter")
	}
	if m2.Metrics().AdoptDropped != 1 {
		t.Fatal("drop counter")
	}
}

// A daemon stopped while it takes its environments back (two restarts in quick
// succession) must not remove them: the next one re-adopts them all.
func TestStopDuringAdoptLeavesEnvironments(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	live := map[string]string{}
	units := []runner.Unit{{Name: "u0"}, {Name: "u1"}, {Name: "u2"}}
	opts := []Option{WithUnits(units), WithMaxConcurrent(2), WithStateDir(dir)}
	m := New("h", time.Minute, newAdoptRunner(live), opts...)
	a := m.Reserve(ctx, req("a"))
	b := m.Reserve(ctx, req("b"))
	q := m.Reserve(ctx, req("q"))

	cctx, stop := context.WithCancel(ctx)
	cut := newAdoptRunner(live)
	cut.stopNow = stop
	m2 := New("h", time.Minute, cut, opts...)
	if err := m2.Recover(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recover = %v, want context.Canceled", err)
	}
	if len(live) != 2 || len(cut.started) != 0 || len(cut.stopped) != 0 || len(cut.cleanedUp) != 0 {
		t.Fatalf("an interrupted start must touch nothing: live %v started %v stopped %v cleaned %v",
			live, cut.started, cut.stopped, cut.cleanedUp)
	}

	m3 := New("h", time.Minute, newAdoptRunner(live), opts...)
	if err := m3.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*api.Reservation{a, b} {
		if mustGet(t, m3, r.ID).State != api.StateActive {
			t.Fatalf("%s must be active again", r.Owner)
		}
	}
	if mustGet(t, m3, q.ID).State != api.StateQueued || m3.Metrics().AdoptDropped != 0 {
		t.Fatal("the waiter must still wait and nothing be dropped")
	}
}

// Re-adopted actives count against the caps before discovery re-lists their
// units: a unit absent from the startup unit set is still busy for admission.
func TestAdoptedUnitCountsBeforeDiscovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	live := map[string]string{}
	all := []runner.Unit{{Name: "d0", Type: "esp32c6"}, {Name: "d1", Type: "esp32c6"}}
	m := New("h", time.Minute, newAdoptRunner(live), WithUnits(all), WithStateDir(dir),
		WithMaxConcurrentPerClass(map[string]int{"esp32c6": 1}))
	a := m.Reserve(ctx, typed("a", "esp32c6"))
	if a.State != api.StateActive {
		t.Fatal("setup")
	}
	// Restart with only d1 listed so far (d0 is a discovered board not yet re-seen).
	other := "d1"
	if a.Unit == "d1" {
		other = "d0"
	}
	m2 := New("h", time.Minute, newAdoptRunner(live), WithUnits([]runner.Unit{{Name: other, Type: "esp32c6"}}),
		WithStateDir(dir), WithMaxConcurrentPerClass(map[string]int{"esp32c6": 1}))
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	b := m2.Reserve(ctx, typed("b", "esp32c6"))
	if b.State != api.StateQueued {
		t.Fatalf("the class cap must count the re-adopted unit: b is %s", b.State)
	}
	if l := m2.Limits(); l.Usage.ActiveByClass["esp32c6"] != 1 {
		t.Fatalf("usage: %+v", l.Usage)
	}
}

func mustGet(t *testing.T, m *Manager, id string) *api.Reservation {
	t.Helper()
	r, err := m.Get(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return r
}

// specRunner records the unit spec each Adopt saw.
type specRunner struct {
	*adoptRunner
	specs map[string][]runner.Unit
}

func (s *specRunner) Adopt(ctx context.Context, id string, u runner.Unit) error {
	s.specs[id] = append(s.specs[id], u)
	return s.adoptRunner.Adopt(ctx, id, u)
}

// The first deploy of this daemon reads a queue.json written by the previous one,
// whose actives carry no unit specs. They must still be re-adopted (not dropped and
// torn down), and the full spec reaches the runner once discovery lists the unit.
func TestLegacyActivesWithoutSpecsAreAdopted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	legacy := `{"version":1,"items":[
 {"reservation":{"id":"old1","owner":"ci","state":"active","unit":"c6-disc","unit_type":"esp32c6","created_at":"2026-12-21T07:00:00Z","started_at":"2026-12-21T07:01:00Z","endpoint":{"host":"h","port":2222,"user":"agent"}},
  "ssh_public_key":"k","members":[{"type":"esp32c6"}]},
 {"reservation":{"id":"q1","owner":"w","state":"queued","created_at":"2026-12-21T07:02:00Z"},"ssh_public_key":"k","members":[{"type":"esp32c6"}]}]}`
	if err := writeFileAtomic(dir+"/"+queueFile, []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	live := map[string]string{"old1": "c6-disc"}
	sr := &specRunner{adoptRunner: newAdoptRunner(live), specs: map[string][]runner.Unit{}}
	// Discovered boards aren't listed yet at startup.
	m := New("h", time.Minute, sr, WithStateDir(dir), WithMaxConcurrentPerClass(map[string]int{"esp32c6": 1}))
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	g := mustGet(t, m, "old1")
	if g.State != api.StateActive || g.Unit != "c6-disc" || g.Endpoint == nil || g.Endpoint.Port != 2222 {
		t.Fatalf("legacy active not adopted: %+v", g)
	}
	if _, ok := live["old1"]; !ok || len(sr.cleanedUp) != 0 {
		t.Fatalf("its container must survive: live=%v cleaned=%v", live, sr.cleanedUp)
	}
	if len(sr.specs["old1"]) != 1 || len(sr.specs["old1"][0].Components) != 0 {
		t.Fatalf("first adopt is by name only: %+v", sr.specs["old1"])
	}
	// Discovery lists the board with its devices: the runner gets the full spec once.
	full := runner.Unit{Name: "c6-disc", Type: "esp32c6", Components: []runner.Component{{Name: "c6-disc", Devices: []string{"/dev/ttyACM0"}}}}
	m.SyncUnits(ctx, []runner.Unit{full, {Name: "c6-other", Type: "esp32c6"}})
	if n := len(sr.specs["old1"]); n != 2 || len(sr.specs["old1"][1].Components) != 1 {
		t.Fatalf("full-spec resume: %+v", sr.specs["old1"])
	}
	m.SyncUnits(ctx, []runner.Unit{full, {Name: "c6-other", Type: "esp32c6"}})
	if len(sr.specs["old1"]) != 2 {
		t.Fatal("resume happens once")
	}
	// The class cap counts the adopted unit: the waiter stays queued on the free board.
	if mustGet(t, m, "q1").State != api.StateQueued {
		t.Fatal("esp32c6 cap 1 is held by the adopted legacy active")
	}
}

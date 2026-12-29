package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// slowRunner's Start and Stop announce themselves and then wait to be let go.
type slowRunner struct {
	*fakeRunner
	entered, proceed chan struct{}
}

func newSlowRunner() *slowRunner {
	return &slowRunner{newFakeRunner(), make(chan struct{}), make(chan struct{})}
}

func (s *slowRunner) wait() {
	s.entered <- struct{}{}
	<-s.proceed
}

func (s *slowRunner) Start(ctx context.Context, id, o, k string, u runner.Unit) (*api.Endpoint, error) {
	s.wait()
	return s.fakeRunner.Start(ctx, id, o, k, u)
}

func (s *slowRunner) Stop(ctx context.Context, id string) error {
	s.wait()
	return s.fakeRunner.Stop(ctx, id)
}

func (s *slowRunner) running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.started)
}

// soon fails the test if call is blocked (the timeout is reached only then).
func soon[T any](t *testing.T, what string, call func() T) T {
	t.Helper()
	got := make(chan T, 1)
	go func() { got <- call() }()
	select {
	case v := <-got:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s is blocked", what)
		panic("unreachable")
	}
}

func asyncManager(s runner.Runner, units int, opts ...Option) *Manager {
	var us []runner.Unit
	for i := 0; i < units; i++ {
		us = append(us, runner.Unit{Name: "u" + string(rune('0'+i)), Type: "esp32c6"})
	}
	return New("h", time.Minute, s, append([]Option{WithUnits(us), WithAsyncStart()}, opts...)...)
}

// settled waits for the background starts (not Close: the manager goes on).
func settled(m *Manager) { m.starts.Wait() }

// A booking is answered while its environment is still coming up, its unit is taken,
// and every other request is served meanwhile; the same while one is torn down.
func TestRequestsAreServedDuringStartAndStop(t *testing.T) {
	ctx := context.Background()
	s := newSlowRunner()
	m := asyncManager(s, 1)
	a := soon(t, "Reserve", func() *api.Reservation { return m.Reserve(ctx, req("a")) })
	<-s.entered
	if a.State != api.StateQueued || a.Message != startingMessage || a.Position != 1 || a.Unit != "" || a.Endpoint != nil {
		t.Fatalf("a booking coming up must look queued: %+v", a)
	}
	b := soon(t, "a second Reserve", func() *api.Reservation { return m.Reserve(ctx, req("b")) })
	st := soon(t, "Status", m.Status)
	if h := st.Units[0].Active; h == nil || h.ID != a.ID || st.QueueLength != 1 {
		t.Fatalf("the unit must be taken by a and only b wait: %+v, queue %d", h, st.QueueLength)
	}
	if err := soon(t, "Heartbeat", func() error { return m.Heartbeat(a.ID) }); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ActiveUnit(a.ID); !errors.Is(err, ErrNotActive) || len(m.ActiveEnvs()) != 0 {
		t.Fatalf("not active before its environment runs: %v", err)
	}
	s.proceed <- struct{}{}
	settled(m)
	if v := mustGet(t, m, a.ID); v.State != api.StateActive || v.Endpoint == nil || v.Unit != "u0" || v.Message != "" {
		t.Fatalf("a must be active now: %+v", v)
	}

	released := make(chan error, 1)
	go func() { released <- m.Release(ctx, a.ID, "test") }()
	<-s.entered
	st = soon(t, "Status during a stop", m.Status)
	if st.Units[0].Active == nil || mustGet(t, m, b.ID).State != api.StateQueued {
		t.Fatal("the unit is not free before the tear-down is done")
	}
	if _, err := m.Get(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a is released: %v", err)
	}
	s.proceed <- struct{}{}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	<-s.entered // b's turn
	s.proceed <- struct{}{}
	settled(m)
	if mustGet(t, m, b.ID).State != api.StateActive {
		t.Fatal("b must follow")
	}
}

// A client that gives up during a slow start (it releases, or it is just gone and its
// lease lapses) must leave no environment running and no unit taken.
func TestClientGoneDuringStartLeavesNothingBooked(t *testing.T) {
	for _, how := range []string{"release", "lease"} {
		t.Run(how, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			s := newSlowRunner()
			m := asyncManager(s, 4, WithStateDir(dir))
			clock := time.Now()
			m.now = func() time.Time { return clock }
			r := req("a")
			r.Shape = &api.Shape{Members: []api.ShapeMember{{Count: 4, UnitType: "esp32c6"}}}
			a := m.Reserve(ctx, r)
			<-s.entered // the first of four
			if how == "release" {
				if err := soon(t, "Release", func() error { return m.Release(ctx, a.ID, "test") }); err != nil {
					t.Fatal(err)
				}
			} else {
				m.mu.Lock()
				clock = clock.Add(2 * time.Minute)
				m.mu.Unlock()
				soon(t, "ReapExpired", func() bool { m.ReapExpired(ctx); m.ReapExpired(ctx); return true })
			}
			if _, err := m.Get(a.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a must be gone for clients: %v", err)
			}
			if m.Status().Units[0].Active == nil {
				t.Fatal("its units are not free while the start is under way")
			}
			for i := 0; i < 7; i++ { // three more starts, four stops
				s.proceed <- struct{}{}
				<-s.entered
			}
			s.proceed <- struct{}{}
			settled(m)
			if n := s.running(); n != 0 {
				t.Fatalf("%d environments left running for nobody", n)
			}
			for _, u := range m.Status().Units {
				if u.Active != nil {
					t.Fatalf("%s is still booked", u.Name)
				}
			}
			mt := m.Metrics()
			if mt.Activations != 0 || mt.Releases != 1 {
				t.Fatalf("activations %d releases %d, want 0 and 1", mt.Activations, mt.Releases)
			}
		})
	}
}

// A failed start frees the unit for the next waiter, and its booking stays readable as
// ended, with a reason that has nothing of the runner's own error in it.
func TestFailedBackgroundStartPromotesNext(t *testing.T) {
	ctx := context.Background()
	f := newFakeRunner()
	f.failUnit = "u0"
	m := asyncManager(f, 1)
	a := m.Reserve(ctx, req("a"))
	settled(m)
	v := mustGet(t, m, a.ID)
	if v.State != api.StateReleased || v.Unit != "" || v.Endpoint != nil ||
		v.Message != "failed to start environment on h unit u0: see the daemon's log" {
		t.Fatalf("after a failed start: %+v", v)
	}
	if err := m.Release(ctx, a.ID, "test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nothing is left to release: %v", err)
	}
	f.mu.Lock()
	f.failUnit = ""
	f.mu.Unlock()
	b := m.Reserve(ctx, req("b"))
	settled(m)
	if mustGet(t, m, b.ID).State != api.StateActive {
		t.Fatal("b must get the unit")
	}
}

// Stopping the daemon: Close waits for the start under way, so the next daemon takes
// that environment over; one killed in between leaves the booking as a waiter.
func TestRestartDuringStart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := newSlowRunner()
	m := asyncManager(s, 1, WithStateDir(dir))
	a := m.Reserve(ctx, req("a"))
	<-s.entered
	killed := asyncManager(newFakeRunner(), 1, WithStateDir(dir)) // reads the file as it is now
	if v := mustGet(t, killed, a.ID); v.State != api.StateQueued || v.Unit != "" {
		t.Fatalf("on disk a must still be a waiter: %+v", v)
	}
	s.proceed <- struct{}{}
	soon(t, "Close", func() bool { m.Close(); return true })
	m2 := New("h", time.Minute, newAdoptRunner(map[string]string{a.ID: "u0"}),
		WithUnits([]runner.Unit{{Name: "u0", Type: "esp32c6"}}), WithStateDir(dir))
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if mustGet(t, m2, a.ID).State != api.StateActive {
		t.Fatal("a must be taken over")
	}
}

// The host hook hears "first active" once an environment runs and "all idle" once the
// last one is gone, and a drain waits for a start under way.
func TestHookAndDrainWithBackgroundStarts(t *testing.T) {
	ctx := context.Background()
	h := &hookRec{}
	s := newSlowRunner()
	m := asyncManager(s, 1, WithHook(h))
	a := m.Reserve(ctx, req("a"))
	<-s.entered
	if h.first != 0 || m.Cordon().Drained {
		t.Fatalf("still starting: first %d", h.first)
	}
	if err := m.Release(ctx, a.ID, "test"); err != nil {
		t.Fatal(err)
	}
	s.proceed <- struct{}{}
	<-s.entered
	s.proceed <- struct{}{}
	settled(m)
	if !m.Maintenance().Drained || h.first != 0 || h.idle != 0 {
		t.Fatalf("drained without ever being active: %+v first %d idle %d", m.Maintenance(), h.first, h.idle)
	}
	m.Uncordon(ctx)
	b := m.Reserve(ctx, req("b"))
	<-s.entered
	s.proceed <- struct{}{}
	settled(m)
	go func() { <-s.entered; s.proceed <- struct{}{} }()
	if err := m.Release(ctx, b.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if h.first != 1 || h.idle != 1 {
		t.Fatalf("first %d idle %d, want 1 and 1", h.first, h.idle)
	}
}

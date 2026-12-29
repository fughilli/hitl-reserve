package engine

import (
	"context"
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

// Status answers while an environment starts or stops, with the state from before.
func TestStatusDoesNotWaitForStartOrStop(t *testing.T) {
	ctx := context.Background()
	s := &slowRunner{newFakeRunner(), make(chan struct{}), make(chan struct{})}
	m := New("h", time.Minute, s, WithUnits([]runner.Unit{{Name: "u0"}}))
	status := func(when string) api.Status {
		t.Helper()
		got := make(chan api.Status, 1)
		go func() { got <- m.Status() }()
		select {
		case st := <-got:
			return st
		case <-time.After(10 * time.Second): // only reached when Status is blocked
			t.Fatalf("Status waits %s", when)
			panic("unreachable")
		}
	}

	done := make(chan *api.Reservation, 1)
	go func() { done <- m.Reserve(ctx, req("a")) }()
	<-s.entered
	if st := status("for a start"); st.Units[0].Active != nil || st.QueueLength != 1 {
		t.Fatalf("during the start: active %v, queue %d; want none and 1", st.Units[0].Active, st.QueueLength)
	}
	s.proceed <- struct{}{}
	a := <-done
	if st := status("after the start"); st.Units[0].Active == nil || st.Units[0].Active.ID != a.ID {
		t.Fatal("after the start the unit must show its holder")
	}

	released := make(chan error, 1)
	go func() { released <- m.Release(ctx, a.ID, "test") }()
	<-s.entered
	if st := status("for a stop"); st.Units[0].Active == nil {
		t.Fatal("during the stop the unit is still held")
	}
	s.proceed <- struct{}{}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if st := status("after the stop"); st.Units[0].Active != nil {
		t.Fatal("after the stop the unit is free")
	}
}

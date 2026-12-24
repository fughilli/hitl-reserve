package health

import (
	"context"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

// Target is what the Monitor probes for: the engine. The engine owns the health
// records (so placement and the records change under one lock); the Monitor only
// runs the checks, outside that lock.
type Target interface {
	// ProbeCandidates lists the components to probe now: those of idle units only
	// (a component held by an active reservation is never touched), the ones a
	// release left awaiting a check first.
	ProbeCandidates() []string
	// BeginProbe claims a component for one probe: ok=false when it was reserved
	// since ProbeCandidates (it is then skipped). While claimed no unit using it is
	// granted, so a probe can never overlap a reservation.
	BeginProbe(name string) (runner.Component, bool)
	// EndProbe records the result and releases the claim. kind is the check that
	// ran ("" = nothing about it is probeable).
	EndProbe(ctx context.Context, name, kind string, err error)
}

// Checker is the probing half (Prober in production, a fake in tests).
type Checker interface {
	Probe(ctx context.Context, c runner.Component) (string, error)
}

// Monitor sweeps a Target's idle components with a Checker.
type Monitor struct {
	Target  Target
	Checker Checker
	// Timeout bounds each probe (default 5 s).
	Timeout time.Duration
}

// Sweep probes every candidate once, one at a time, each within Timeout. It is
// the whole loop body, so tests drive it directly (no goroutines, no sleeps).
func (m *Monitor) Sweep(ctx context.Context) int {
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	n := 0
	for _, name := range m.Target.ProbeCandidates() {
		if ctx.Err() != nil {
			return n
		}
		c, ok := m.Target.BeginProbe(name)
		if !ok {
			continue
		}
		t := timeout
		if tf, ok := m.Checker.(interface {
			TimeoutFor(runner.Component) time.Duration
		}); ok {
			if d := tf.TimeoutFor(c); d > 0 {
				t = d
			}
		}
		pctx, cancel := context.WithTimeout(ctx, t)
		kind, err := m.Checker.Probe(pctx, c)
		cancel()
		m.Target.EndProbe(ctx, name, kind, err)
		n++
	}
	return n
}

// Run sweeps every interval, and at once whenever kick fires (a release asks for
// its units to be checked before they are handed out again). The caller runs the
// first Sweep itself (before serving).
func (m *Monitor) Run(ctx context.Context, every time.Duration, kick <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}
		m.Sweep(ctx)
	}
}

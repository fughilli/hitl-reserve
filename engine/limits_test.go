package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

func intp(n int) *int { return &n }

func states(t *testing.T, m *Manager, ids ...string) (active, queued int) {
	t.Helper()
	for _, id := range ids {
		r, err := m.Get(id)
		if err != nil {
			continue
		}
		switch r.State {
		case api.StateActive:
			active++
		case api.StateQueued:
			queued++
		}
	}
	return
}

func fourUnits() []runner.Unit {
	return []runner.Unit{{Name: "u0"}, {Name: "u1"}, {Name: "u2"}, {Name: "u3"}}
}

// Raising the host cap admits queued work at once, with no release needed.
func TestScaleUpAdmitsQueuedImmediately(t *testing.T) {
	ctx := context.Background()
	m := New("h", time.Minute, newFakeRunner(), WithUnits(fourUnits()), WithMaxConcurrent(1))
	var ids []string
	for _, o := range []string{"a", "b", "c", "d"} {
		ids = append(ids, m.Reserve(ctx, req(o)).ID)
	}
	if a, q := states(t, m, ids...); a != 1 || q != 3 {
		t.Fatalf("cap 1: want 1 active 3 queued, got %d/%d", a, q)
	}
	l, err := m.SetLimits(ctx, api.LimitsRequest{MaxConcurrent: intp(3), Reason: "test"}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if a, q := states(t, m, ids...); a != 3 || q != 1 {
		t.Fatalf("after scale-up to 3: want 3 active 1 queued, got %d/%d", a, q)
	}
	if l.MaxConcurrent != 3 || l.Source != api.LimitsSourceAdmin || l.SetBy != "tester" || l.Usage.ActiveUnits != 3 || l.Usage.Queued != 1 {
		t.Fatalf("limits view: %+v", l)
	}
	if st := m.Status(); st.MaxConcurrent != 3 || st.Limits == nil || st.Limits.MaxConcurrent != 3 {
		t.Fatalf("status must carry the live cap: %+v", st.Limits)
	}
}

// Lowering the cap never stops a running reservation; admission resumes only once
// usage is under the new cap.
func TestScaleDownWhileRunning(t *testing.T) {
	ctx := context.Background()
	fr := newFakeRunner()
	m := New("h", time.Minute, fr, WithUnits(fourUnits()), WithMaxConcurrent(3))
	a := m.Reserve(ctx, req("a"))
	b := m.Reserve(ctx, req("b"))
	c := m.Reserve(ctx, req("c"))
	d := m.Reserve(ctx, req("d"))
	if n, q := states(t, m, a.ID, b.ID, c.ID, d.ID); n != 3 || q != 1 {
		t.Fatalf("setup: %d/%d", n, q)
	}
	if _, err := m.SetLimits(ctx, api.LimitsRequest{MaxConcurrent: intp(1)}, "t"); err != nil {
		t.Fatal(err)
	}
	if len(fr.stopped) != 0 {
		t.Fatalf("scale-down must not stop running environments: %v", fr.stopped)
	}
	if n, _ := states(t, m, a.ID, b.ID, c.ID); n != 3 {
		t.Fatalf("all three running reservations must keep running, got %d", n)
	}
	// Two releases bring usage to 1 = the cap: d still waits.
	_ = m.Release(ctx, a.ID, "done")
	_ = m.Release(ctx, b.ID, "done")
	if r, _ := m.Get(d.ID); r.State != api.StateQueued {
		t.Fatalf("at the new cap d must wait, got %s", r.State)
	}
	_ = m.Release(ctx, c.ID, "done")
	if r, _ := m.Get(d.ID); r.State != api.StateActive {
		t.Fatalf("under the new cap d must start, got %s", r.State)
	}
}

// Per-class caps can be added, raised and removed live without idling another
// class, and replace=true swaps the whole map.
func TestPerClassLimitsLive(t *testing.T) {
	ctx := context.Background()
	units := []runner.Unit{
		{Name: "c0", Type: "esp32c6"}, {Name: "c1", Type: "esp32c6"}, {Name: "c2", Type: "esp32c6"},
		{Name: "p0", Type: "esp32p4-c6"}, {Name: "p1", Type: "esp32p4-c6"},
	}
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units), WithMaxConcurrent(4),
		WithMaxConcurrentPerClass(map[string]int{"esp32c6": 1}))
	var c6, p4 []string
	for _, o := range []string{"c-a", "c-b", "c-c"} {
		c6 = append(c6, m.Reserve(ctx, typed(o, "esp32c6")).ID)
	}
	for _, o := range []string{"p-a", "p-b"} {
		p4 = append(p4, m.Reserve(ctx, typed(o, "esp32p4-c6")).ID)
	}
	if a, _ := states(t, m, c6...); a != 1 {
		t.Fatalf("esp32c6 cap 1: %d active", a)
	}
	if a, _ := states(t, m, p4...); a != 2 {
		t.Fatalf("p4 uncapped: %d active", a)
	}
	// Cap the P4 class at 1 (no effect on the running two), raise C6 to 3: the
	// host cap of 4 now binds (2 P4 + 2 C6).
	l, err := m.SetLimits(ctx, api.LimitsRequest{PerClass: map[string]int{"esp32c6": 3, "esp32p4-c6": 1}}, "t")
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := states(t, m, c6...); a != 2 {
		t.Fatalf("host cap 4 with 2 P4 running: want 2 C6 active, got %d", a)
	}
	if l.Usage.ActiveByClass["esp32c6"] != 2 || l.Usage.ActiveByClass["esp32p4-c6"] != 2 || l.PerClass["esp32p4-c6"] != 1 {
		t.Fatalf("usage/limits: %+v", l)
	}
	if _, err := m.SetLimits(ctx, api.LimitsRequest{MaxConcurrent: intp(6)}, "t"); err != nil {
		t.Fatal(err)
	}
	if a, _ := states(t, m, c6...); a != 3 {
		t.Fatalf("host cap 6: want all 3 C6 active, got %d", a)
	}
	// 0 removes a class cap; replace swaps the map wholesale.
	l, _ = m.SetLimits(ctx, api.LimitsRequest{PerClass: map[string]int{"esp32p4-c6": 0}}, "t")
	if _, ok := l.PerClass["esp32p4-c6"]; ok || l.PerClass["esp32c6"] != 3 {
		t.Fatalf("0 must remove only that class: %v", l.PerClass)
	}
	l, _ = m.SetLimits(ctx, api.LimitsRequest{PerClass: map[string]int{"led-mapper-pi": 2}, Replace: true}, "t")
	if len(l.PerClass) != 1 || l.PerClass["led-mapper-pi"] != 2 {
		t.Fatalf("replace: %v", l.PerClass)
	}
	if _, err := m.SetLimits(ctx, api.LimitsRequest{MaxConcurrent: intp(-1)}, "t"); err == nil {
		t.Fatal("negative cap must be rejected")
	}
	if _, err := m.SetLimits(ctx, api.LimitsRequest{PerClass: map[string]int{"x": -2}}, "t"); err == nil {
		t.Fatal("negative class cap must be rejected")
	}
}

// Operator limits survive a restart and win over the flags; reset returns to the
// flags and removes the file.
func TestLimitsPersistAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	flags := []Option{WithUnits(fourUnits()), WithMaxConcurrent(2),
		WithMaxConcurrentPerClass(map[string]int{"esp32c6": 2}), WithStateDir(dir)}
	m := New("h", time.Minute, newFakeRunner(), flags...)
	if l := m.Limits(); l.Source != api.LimitsSourceFlags || l.MaxConcurrent != 2 {
		t.Fatalf("fresh: %+v", l)
	}
	if _, err := m.SetLimits(ctx, api.LimitsRequest{MaxConcurrent: intp(4), PerClass: map[string]int{"esp32p4-c6": 2}, Reason: "rig-4 P4s"}, "op"); err != nil {
		t.Fatal(err)
	}
	var pl persistedLimits
	b, err := os.ReadFile(filepath.Join(dir, limitsFile))
	if err != nil || json.Unmarshal(b, &pl) != nil || pl.MaxConcurrent != 4 || pl.PerClass["esp32p4-c6"] != 2 {
		t.Fatalf("limits.json: %s %v", b, err)
	}

	m2 := New("h", time.Minute, newFakeRunner(), flags...)
	l := m2.Limits()
	if l.MaxConcurrent != 4 || l.PerClass["esp32c6"] != 2 || l.PerClass["esp32p4-c6"] != 2 || l.Source != api.LimitsSourceAdmin || l.Reason != "rig-4 P4s" {
		t.Fatalf("restart must keep the operator limits: %+v", l)
	}
	if l.Defaults.MaxConcurrent != 2 || len(l.Defaults.PerClass) != 1 {
		t.Fatalf("defaults must be the flags: %+v", l.Defaults)
	}
	l = m2.ResetLimits(ctx, "op")
	if l.MaxConcurrent != 2 || l.Source != api.LimitsSourceFlags || len(l.PerClass) != 1 {
		t.Fatalf("reset: %+v", l)
	}
	if _, err := os.Stat(filepath.Join(dir, limitsFile)); !os.IsNotExist(err) {
		t.Fatalf("reset must remove limits.json: %v", err)
	}
	if m3 := New("h", time.Minute, newFakeRunner(), flags...); m3.Limits().MaxConcurrent != 2 {
		t.Fatal("after reset a restart uses the flags")
	}
}

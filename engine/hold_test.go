package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
)

func pinned(owner, unit string) api.ReserveRequest {
	return api.ReserveRequest{Owner: owner, SSHPublicKey: "k", Unit: unit}
}

// A hold withholds the unit even with health checks off, and a class request
// goes to the other unit of the class.
func TestHoldWithholdsWithoutHealth(t *testing.T) {
	ctx := context.Background()
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithClock(newClock().now))
	h, err := m.PlaceHold(ctx, "c6-blue", "radio drops ACKs", "op")
	if err != nil || h.Unit != "c6-blue" || h.Reason != "radio drops ACKs" || h.SetBy != "op" || h.SetAt.IsZero() {
		t.Fatalf("place: %+v %v", h, err)
	}
	st := m.Status()
	if strings.Join(st.HeldUnits, ",") != "android-a,c6-blue" {
		t.Fatalf("held units %v, want c6-blue and android-a (shares c6-blue)", st.HeldUnits)
	}
	if st.FreeUnits != 3 {
		t.Fatalf("free units %d, want 3", st.FreeUnits)
	}
	if u := unitStatus(m, "android-a").Hold; u == nil || u.Unit != "c6-blue" {
		t.Fatalf("android-a hold %+v, want via c6-blue", u)
	}
	if u := unitStatus(m, "c6-yellow").Hold; u != nil {
		t.Fatalf("c6-yellow held: %+v", u)
	}
	for i := 0; i < 2; i++ {
		r := m.Reserve(ctx, typed("ci", "esp32c6"))
		if i == 0 && (r.State != api.StateActive || r.Unit != "c6-yellow") {
			t.Fatalf("class request must avoid the held unit: %+v", r)
		}
		if i == 1 && r.State != api.StateQueued {
			t.Fatalf("second request must wait for c6-yellow, not take c6-blue: %+v", r)
		}
	}
}

// Probes never remove a hold: a held unit whose probes all pass stays held.
func TestHoldSurvivesPassingProbes(t *testing.T) {
	m, _, mon, clk := newHealthBench(t, health.Thresholds{SuspendAfter: 2, ResumeAfter: 1})
	ctx := context.Background()
	if _, err := m.PlaceHold(ctx, "c6-yellow", "bad strap", "op"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		mon.Sweep(ctx)
		clk.advance(15 * time.Second)
	}
	us := unitStatus(m, "c6-yellow")
	if us.Health == nil || us.Health.State != api.HealthOK || us.Hold == nil {
		t.Fatalf("after passing probes: health %+v hold %+v", us.Health, us.Hold)
	}
	if r := m.Reserve(ctx, pinned("ci", "c6-yellow")); r.State == api.StateActive {
		t.Fatalf("held unit granted after passing probes: %+v", r)
	}
}

// A request only held units can serve fails at once as rig-down naming the hold;
// one that a free unit can serve later just waits.
func TestHoldRigDown(t *testing.T) {
	ctx := context.Background()
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithClock(newClock().now))
	if _, err := m.PlaceHold(ctx, "c6-yellow", "acks fail 30%", "op"); err != nil {
		t.Fatal(err)
	}
	r := m.Reserve(ctx, pinned("ci", "c6-yellow"))
	if r.State != api.StateReleased || r.Blocked != api.BlockedSuspended {
		t.Fatalf("pinned request on a held unit: %+v", r)
	}
	for _, want := range []string{ReasonRigDown, "c6-yellow (held by operator", "acks fail 30%", `"op"`} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("rig-down message lacks %q: %s", want, r.Message)
		}
	}
	// android-b shares c6-yellow: also down, the message says via which unit.
	if v := m.Reserve(ctx, pinned("ci", "android-b")); !strings.Contains(v.Message, "android-b (held by operator via c6-yellow") {
		t.Fatalf("android-b: %+v", v)
	}
	// A waiter queued before the hold fails when the hold lands.
	a := m.Reserve(ctx, pinned("ci", "c6-blue"))
	w := m.Reserve(ctx, pinned("ci2", "c6-blue"))
	if a.State != api.StateActive || w.State != api.StateQueued {
		t.Fatalf("setup: %+v %+v", a, w)
	}
	if _, err := m.PlaceHold(ctx, "c6-blue", "swap pending", "op"); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Get(w.ID); v.State != api.StateReleased || !strings.HasPrefix(v.Message, ReasonRigDown) {
		t.Fatalf("queued waiter after the hold: %+v", v)
	}
	// The running reservation is untouched.
	if v, _ := m.Get(a.ID); v.State != api.StateActive {
		t.Fatalf("hold revoked an active reservation: %+v", v)
	}
}

// Removing a hold admits a waiter at once; a held active unit is withheld once
// released.
func TestHoldRemoveAdmits(t *testing.T) {
	ctx := context.Background()
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithClock(newClock().now))
	a := m.Reserve(ctx, typed("ci", "esp32c6"))
	if _, err := m.PlaceHold(ctx, a.Unit, "flaky", "op"); err != nil {
		t.Fatal(err)
	}
	b := m.Reserve(ctx, typed("ci", "esp32c6")) // takes the other C6
	c := m.Reserve(ctx, typed("ci", "esp32c6"))
	if b.State != api.StateActive || c.State != api.StateQueued {
		t.Fatalf("setup: %+v %+v", b, c)
	}
	if err := m.Release(ctx, a.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Get(c.ID); v.State != api.StateQueued {
		t.Fatalf("waiter granted the held unit on release: %+v", v)
	}
	h, err := m.RemoveHold(ctx, a.Unit, "op")
	if err != nil || h.Reason != "flaky" {
		t.Fatalf("remove: %+v %v", h, err)
	}
	if v, _ := m.Get(c.ID); v.State != api.StateActive || v.Unit != a.Unit {
		t.Fatalf("waiter not admitted after removing the hold: %+v", v)
	}
	if len(m.Status().HeldUnits) != 0 {
		t.Fatal("still held")
	}
}

// Holds persist across a restart; removing the last one removes the file.
func TestHoldPersists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mk := func() *Manager {
		return New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithStateDir(dir), WithClock(newClock().now))
	}
	m := mk()
	if _, err := m.PlaceHold(ctx, "c6-yellow", "acks fail", "op"); err != nil {
		t.Fatal(err)
	}
	m2 := mk()
	hs := m2.Holds()
	if len(hs) != 1 || hs[0].Unit != "c6-yellow" || hs[0].Reason != "acks fail" || hs[0].SetBy != "op" {
		t.Fatalf("restored holds %+v", hs)
	}
	if r := m2.Reserve(ctx, pinned("ci", "c6-yellow")); r.State == api.StateActive {
		t.Fatal("restored hold not applied")
	}
	if _, err := m2.RemoveHold(ctx, "c6-yellow", "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, holdsFile)); !os.IsNotExist(err) {
		t.Fatalf("holds file left after the last hold: %v", err)
	}
	if hs := mk().Holds(); len(hs) != 0 {
		t.Fatalf("holds after removal and restart: %+v", hs)
	}
}

// A hold that cannot be persisted is refused, not applied in memory only.
func TestHoldRefusedWhenNotPersisted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()), WithStateDir(filepath.Join(blocker, "state")))
	if _, err := m.PlaceHold(ctx, "c6-yellow", "x", "op"); err == nil {
		t.Fatal("hold applied though it could not be persisted")
	}
	if len(m.Holds()) != 0 || len(m.Status().HeldUnits) != 0 {
		t.Fatal("unpersisted hold applied")
	}
}

func TestHoldValidation(t *testing.T) {
	ctx := context.Background()
	m := New("bench", time.Hour, newFakeRunner(), WithUnits(bench()))
	if _, err := m.PlaceHold(ctx, "c6-blue", "  ", "op"); !errors.Is(err, ErrBadHold) {
		t.Fatalf("empty reason: %v", err)
	}
	if _, err := m.PlaceHold(ctx, "nope", "x", "op"); !errors.Is(err, ErrUnknownUnit) {
		t.Fatalf("unknown unit: %v", err)
	}
	if _, err := m.RemoveHold(ctx, "c6-blue", "op"); !errors.Is(err, ErrNoHold) {
		t.Fatalf("remove missing: %v", err)
	}
	// Re-holding replaces the reason.
	m.PlaceHold(ctx, "c6-blue", "first", "op")
	m.PlaceHold(ctx, "c6-blue", "second", "op2")
	if hs := m.Holds(); len(hs) != 1 || hs[0].Reason != "second" || hs[0].SetBy != "op2" {
		t.Fatalf("re-hold: %+v", hs)
	}
}

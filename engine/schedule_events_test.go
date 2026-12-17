package engine

import (
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

func TestScheduleEvents(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	m := func(d time.Duration) time.Time { return now.Add(d) }
	s := api.Schedule{GeneratedAt: now, Units: []api.ScheduleUnit{{Name: "u0"}, {Name: "u1"}, {Name: "u2"}}, Slots: []api.ScheduleSlot{
		{ID: "a", Owner: "x", Shape: "esp32c6", Units: []string{"u0"}, Start: m(-5 * time.Minute), End: m(10 * time.Minute), Running: true},
		{ID: "g", Owner: "mesh", Shape: "2×esp32c6", Units: []string{"u0", "u1"}, Start: m(10 * time.Minute), End: m(20 * time.Minute), Binding: true},
		{ID: "far", Owner: "y", Shape: "esp32c6", Units: []string{"u2"}, Start: m(3 * time.Hour), End: m(4 * time.Hour)},
	}}
	type ev struct {
		unit, state, kind string
		at                time.Duration
	}
	flat := func(evs []ScheduleEvent) (out []ev) {
		for i, e := range evs {
			if i > 0 && evs[i-1].Unit == e.Unit && evs[i-1].Seq+1 != e.Seq {
				t.Fatalf("seq not consecutive: %+v", evs)
			}
			out = append(out, ev{e.Unit, e.State, e.Kind, e.At.Sub(now)})
		}
		return out
	}
	got := flat(ScheduleEvents(s, true, 2*time.Hour, 16))
	want := []ev{
		{"u0", "esp32c6 x #a", "running", -5 * time.Minute},
		{"u0", "2×esp32c6 mesh #g (planned, binding)", "planned", 10 * time.Minute}, // back to back: no free gap
		{"u0", "free", "free", 20 * time.Minute},
		{"u1", "free", "free", 0},
		{"u1", "2×esp32c6 mesh #g (planned, binding)", "planned", 10 * time.Minute},
		{"u1", "free", "free", 20 * time.Minute},
		{"u2", "free", "free", 0}, // the 3 h slot is past the 2 h horizon
	}
	if len(got) != len(want) {
		t.Fatalf("events:\n got %v\nwant %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d: got %+v want %+v", i, got[i], want[i])
		}
	}
	// Planner off: running holds only.
	off := flat(ScheduleEvents(s, false, 2*time.Hour, 16))
	if len(off) != 4 || off[1] != (ev{"u0", "free", "free", 10 * time.Minute}) {
		t.Fatalf("planner off: %v", off)
	}
	// Per-unit cap.
	if n := len(ScheduleEvents(s, true, 2*time.Hour, 2)); n != 2+2+1 {
		t.Fatalf("capped at 2 per unit: %d events", n)
	}
}

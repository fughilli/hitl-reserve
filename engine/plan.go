package engine

// The spatiotemporal planner (docs/design/colocated-scheduling.md §5-6, phase 3).
//
// The plan is a time line per unit: running reservations occupy [start, expected
// end); every queued reservation, in scheduling order, gets the earliest slot
// [t, t+estimate) where a satisfying unit set (members, caps, pins, colocation) is
// free in the plan, and that slot is written into the plan so later reservations
// plan around it (conservative backfill: a later reservation starts early only in
// a hole that moves no earlier reservation's slot). Two refinements:
//
//   - scarce-first: reservations that NEED a scarce capability are planned before
//     the rest, and the rest pay up to ScarcePenalty of later start to leave a
//     scarce unit free when a queued reservation needs that capability;
//   - reserve-after: a reservation gets a BINDING future slot only once it has
//     waited ReserveAfter; younger ones start greedily in any hole that touches no
//     binding slot, and get a non-binding slot (their ETA) for display.
//
// Modes (WithPlanner): PlannerOff computes nothing; PlannerShadow computes and
// exports the plan (Schedule, Quote, metrics) while placement stays greedy;
// PlannerOn places by the plan. Nothing is ever preempted in any mode.

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// Planner modes.
const (
	PlannerOff    = "off"
	PlannerShadow = "shadow"
	PlannerOn     = "on"
)

// Planner defaults (chosen by the tools/schedsim replay of the 2026-12-16 splanc
// journals).
const (
	DefaultReserveAfter  = 30 * time.Minute
	DefaultScarcePenalty = 5 * time.Minute
	estimateWindow       = 20 // completed holds per estimate key
	estimateQuantile     = 75 // percentile of them used as the estimate
	minEstimate          = time.Minute
)

// PlannerConfig tunes the planner.
type PlannerConfig struct {
	Mode          string        // PlannerOff | PlannerShadow | PlannerOn
	ReserveAfter  time.Duration // wait before a reservation's slot is binding (0 = at once)
	ScarcePenalty time.Duration // later start a non-scarce job accepts to spare a scarce unit
	ScarceAlways  bool          // charge the penalty for any scarce unit, not only when queued work needs it
	HoldNoBoards  bool          // pre-2026-12-26 rule: a waited gang reserves only its slot, not its boards as they free (tests/schedsim contrast)
}

// WithPlanner sets the planner mode and tuning (default: off).
func WithPlanner(c PlannerConfig) Option {
	return func(m *Manager) {
		switch c.Mode {
		case PlannerShadow, PlannerOn:
		default:
			c.Mode = PlannerOff
		}
		m.planCfg = c
	}
}

// PlannerMode returns the configured mode.
func (m *Manager) PlannerMode() string { return m.planCfg.Mode }

// plannedSlot is one reservation's place in the plan.
type plannedSlot struct {
	r          *api.Reservation
	units      []int // unit indices, member order (nil = no slot)
	start, end time.Time
	binding    bool // a reserved slot (others are ETAs)
	backfilled bool // starts before a reservation ahead of it in queue order
	running    bool
}

// --- estimates ---------------------------------------------------------------

// estimator keeps the last completed holds per key.
type estimator struct {
	byKey map[string][]time.Duration
}

func newEstimator() estimator { return estimator{byKey: map[string][]time.Duration{}} }

func (e *estimator) add(key string, d time.Duration) {
	if key == "" || d <= 0 {
		return
	}
	xs := append(e.byKey[key], d)
	if len(xs) > estimateWindow {
		xs = xs[len(xs)-estimateWindow:]
	}
	e.byKey[key] = xs
}

func (e *estimator) get(key string) (time.Duration, bool) {
	xs := e.byKey[key]
	if len(xs) == 0 {
		return 0, false
	}
	s := append([]time.Duration(nil), xs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	k := float64(len(s)-1) * estimateQuantile / 100
	f := int(math.Floor(k))
	c := f + 1
	if c >= len(s) {
		c = len(s) - 1
	}
	d := s[f] + time.Duration(float64(s[c]-s[f])*(k-float64(f)))
	if d < minEstimate {
		d = minEstimate
	}
	return d, true
}

// estimateKeys are the history keys of a reservation, most specific first: its
// estimate_key, its owner (without an "@host" suffix) and size, its shape.
func (m *Manager) estimateKeys(r *api.Reservation) []string {
	var keys []string
	if k := m.estKey[r.ID]; k != "" {
		keys = append(keys, "k:"+k)
	}
	owner := r.Owner
	if i := strings.IndexByte(owner, '@'); i >= 0 {
		owner = owner[:i]
	}
	mbs := m.members[r.ID]
	shape := describeShape(mbs, m.within[r.ID])
	if owner != "" {
		keys = append(keys, "o:"+owner+"|"+shape)
	}
	return append(keys, "s:"+shape)
}

// estimateLocked is a reservation's expected hold: p75 of its most specific key's
// recent holds, else the client's expected_seconds, else the unit type's mean hold.
func (m *Manager) estimateLocked(r *api.Reservation) time.Duration {
	for _, k := range m.estimateKeys(r) {
		if d, ok := m.est.get(k); ok {
			return d
		}
	}
	if s := m.expected[r.ID]; s > 0 {
		return time.Duration(s) * time.Second
	}
	t := r.UnitType
	if t == "" && len(m.members[r.ID]) > 0 {
		t = m.members[r.ID][0].typ
	}
	if d := m.holdEstimateLocked(t); d > minEstimate {
		return d
	}
	return minEstimate
}

// recordEstimateLocked folds a finished hold into every key of the reservation.
func (m *Manager) recordEstimateLocked(r *api.Reservation, d time.Duration) {
	for _, k := range m.estimateKeys(r) {
		m.est.add(k, d)
	}
}

// expectedEndLocked is when a running reservation is expected to end: start +
// estimate, or, once it has overrun that, now + max(1 min, 25% of the estimate).
func (m *Manager) expectedEndLocked(r *api.Reservation, now time.Time) time.Time {
	est := m.estimateLocked(r)
	if r.StartedAt == nil {
		return now.Add(est)
	}
	end := r.StartedAt.Add(est)
	if !end.After(now) {
		ext := est / 4
		if ext < time.Minute {
			ext = time.Minute
		}
		end = now.Add(ext)
	}
	return end
}

// --- the plan ---------------------------------------------------------------

type interval struct{ a, b time.Time }

func overlapsAny(iv []interval, a, b time.Time) bool {
	for _, x := range iv {
		if x.a.Before(b) && a.Before(x.b) {
			return true
		}
	}
	return false
}

// sharesComponent[i] lists the units that share a component with unit i (itself
// excluded): holding i blocks them (see heldComponentsLocked).
func (m *Manager) componentNeighbours() [][]int {
	byComp := map[string][]int{}
	for i := range m.units {
		for _, c := range m.units[i].Components {
			byComp[c.Name] = append(byComp[c.Name], i)
		}
	}
	out := make([][]int, len(m.units))
	for i := range m.units {
		seen := map[int]bool{i: true}
		for _, c := range m.units[i].Components {
			for _, j := range byComp[c.Name] {
				if !seen[j] {
					seen[j] = true
					out[i] = append(out[i], j)
				}
			}
		}
	}
	return out
}

// planLocked computes the plan: running reservations first, then every queued
// reservation in planning order. If extra is non-nil it is planned LAST, as a
// quote (never binding on anything else).
func (m *Manager) planLocked(extra *api.Reservation) []plannedSlot {
	return m.planAtLocked(m.now(), extra)
}

// planAtLocked is planLocked at a given instant. A caller that compares slot times
// to "now" must plan at the SAME instant it compares against: with a wall clock,
// two reads differ, and a slot planned to start "now" would look a few ns late.
func (m *Manager) planAtLocked(now time.Time, extra *api.Reservation) []plannedSlot {
	nb := m.componentNeighbours()
	busy := make([][]interval, len(m.units))
	idx := map[string]int{}
	for i := range m.units {
		idx[m.units[i].Name] = i
	}
	occupy := func(i int, a, b time.Time) {
		busy[i] = append(busy[i], interval{a, b})
		for _, j := range nb[i] {
			busy[j] = append(busy[j], interval{a, b})
		}
	}
	var out []plannedSlot
	activeByClass := map[string]int{}
	activeUnits := 0
	for _, r := range m.items {
		if r.State != api.StateActive {
			continue
		}
		end := m.expectedEndLocked(r, now)
		ps := plannedSlot{r: r, end: end, binding: true, running: true}
		if r.StartedAt != nil {
			ps.start = *r.StartedAt
		}
		for _, name := range unitsOf(r) {
			if i, ok := idx[name]; ok {
				occupy(i, now, end)
				ps.units = append(ps.units, i)
				activeByClass[m.units[i].Type]++
				activeUnits++
			}
		}
		out = append(out, ps)
	}

	scarce := map[string]bool{}
	for _, c := range m.scarceCapsLocked() {
		scarce[c] = true
	}
	queue := m.queuedOrderLocked()
	needsScarce := func(r *api.Reservation) bool {
		for _, mb := range m.members[r.ID] {
			for _, c := range mb.caps {
				if scarce[c] {
					return true
				}
			}
		}
		return false
	}
	// scarce-first: reservations needing a scarce capability plan first (each group
	// keeps its own order); scarceWanted is what queued work needs.
	var first, rest []*api.Reservation
	scarceWanted := map[string]bool{}
	for _, r := range queue {
		if needsScarce(r) {
			first = append(first, r)
			for _, mb := range m.members[r.ID] {
				for _, c := range mb.caps {
					if scarce[c] {
						scarceWanted[c] = true
					}
				}
			}
		} else {
			rest = append(rest, r)
		}
	}
	order := append(first, rest...)
	if extra != nil {
		order = append(order, extra)
	}

	// A unit the health checks withhold (failing, or awaiting its post-release
	// check) is no place to plan anything.
	var all []int
	for i := range m.units {
		if !m.unitWithheldLocked(&m.units[i]) {
			all = append(all, i)
		}
	}
	for _, r := range order {
		mbs := m.members[r.ID]
		if len(mbs) == 0 {
			continue
		}
		est := m.estimateLocked(r)
		isQuote := extra != nil && r == extra
		binding := isQuote || m.planCfg.ReserveAfter <= 0 || now.Sub(r.CreatedAt) >= m.planCfg.ReserveAfter
		expired := r.ExpiresAt != nil && now.After(*r.ExpiresAt)

		// What this reservation would waste: scarce caps beyond its own needs.
		var spare map[string]bool
		if m.planCfg.ScarcePenalty > 0 {
			spare = map[string]bool{}
			own := map[string]bool{}
			for _, mb := range mbs {
				for _, c := range mb.caps {
					own[c] = true
				}
			}
			for c := range scarce {
				if !own[c] && (m.planCfg.ScarceAlways || scarceWanted[c]) {
					spare[c] = true
				}
			}
		}

		times := []time.Time{now}
		seen := map[int64]bool{now.UnixNano(): true}
		for i := range m.units {
			for _, iv := range busy[i] {
				if iv.b.After(now) && !seen[iv.b.UnixNano()] {
					seen[iv.b.UnixNano()] = true
					times = append(times, iv.b)
				}
			}
		}
		sort.Slice(times, func(a, b int) bool { return times[a].Before(times[b]) })

		var best *assignment
		var bestT time.Time
		bestScore := math.Inf(1)
		for _, t := range times {
			if float64(t.Sub(now)) >= bestScore {
				break
			}
			if t.After(now) && expired {
				break
			}
			var free []int
			for _, i := range all {
				if !overlapsAny(busy[i], t, t.Add(est)) {
					free = append(free, i)
				}
			}
			if len(free) < len(mbs) {
				continue
			}
			var room map[string]int
			if !t.After(now) {
				if m.maxConcurrent > 0 && activeUnits+len(mbs) > m.maxConcurrent {
					continue
				}
				room = map[string]int{}
				for c, n := range m.classCap {
					room[c] = n - activeByClass[c]
				}
			}
			a := m.assignScarce(mbs, m.within[r.ID], free, room, spare)
			if a == nil {
				continue
			}
			score := float64(t.Sub(now)) + float64(m.planCfg.ScarcePenalty)*float64(a.scarce)
			if score < bestScore {
				best, bestT, bestScore = a, t, score
			}
		}
		ps := plannedSlot{r: r, binding: binding}
		if best != nil {
			ps.units, ps.start, ps.end = best.units, bestT, bestT.Add(est)
			startsNow := !bestT.After(now)
			// A non-binding reservation only takes a slot that starts now; otherwise
			// its slot is an ETA and does not block anyone.
			if (binding || startsNow) && !isQuote {
				// A gang that has waited past ReserveAfter holds its boards from now,
				// as each one frees up, instead of only from its slot's start: with
				// the slot after the last running hold's EXPECTED end, every freed
				// board used to look like a hole a short job could fill, and each of
				// those that overran pushed the slot back (rig-2, 2026-12-26: two
				// 3-board gangs waited 104 min while 59 younger singles started on
				// their boards).
				from := ps.start
				if !m.planCfg.HoldNoBoards && holdsBoards(r, len(mbs), now, m.planCfg.ReserveAfter) {
					from = now
				}
				for _, i := range best.units {
					occupy(i, from, ps.end)
				}
				if startsNow {
					for _, i := range best.units {
						activeByClass[m.units[i].Type]++
					}
					activeUnits += len(best.units)
				}
			}
			if startsNow {
				ps.binding = true
			}
		}
		out = append(out, ps)
	}
	// backfilled: starts before some reservation ahead of it in queue order.
	startOf := map[string]time.Time{}
	for _, ps := range out {
		if !ps.running && ps.units != nil {
			startOf[ps.r.ID] = ps.start
		}
	}
	latest := time.Time{}
	for _, r := range queue {
		s, ok := startOf[r.ID]
		if !ok {
			continue
		}
		for k := range out {
			if out[k].r == r && !out[k].running {
				out[k].backfilled = !latest.IsZero() && s.Before(latest)
			}
		}
		if s.After(latest) {
			latest = s
		}
	}
	return out
}

// holdsBoards: a queued gang (more than one member) that has waited ReserveAfter
// keeps each board of its slot from the moment it is free. ReserveAfter 0 (slots
// binding at once) keeps plain conservative backfill.
func holdsBoards(r *api.Reservation, members int, now time.Time, after time.Duration) bool {
	return members > 1 && after > 0 && now.Sub(r.CreatedAt) >= after
}

// assignScarce is assign() preferring units that waste no capability in spare:
// it returns the assignment with the fewest spare-scarce units, ties by best fit.
func (m *Manager) assignScarce(mbs []member, within string, cands []int, room map[string]int, spare map[string]bool) *assignment {
	if len(spare) == 0 {
		return m.assign(mbs, within, cands, room)
	}
	wasteful := func(i int) bool {
		for _, c := range m.units[i].Capabilities {
			if spare[c] {
				return true
			}
		}
		return false
	}
	var lean []int
	for _, i := range cands {
		if !wasteful(i) {
			lean = append(lean, i)
		}
	}
	if a := m.assign(mbs, within, lean, room); a != nil {
		return a
	}
	a := m.assign(mbs, within, cands, room)
	if a == nil {
		return nil
	}
	for _, i := range a.units {
		if wasteful(i) {
			a.scarce++
		}
	}
	return a
}

// nextPlannedLocked is placement in PlannerOn mode: the first reservation (in
// planning order) whose slot starts now, with its units.
func (m *Manager) nextPlannedLocked() ([]int, *api.Reservation) {
	now := m.now()
	for _, ps := range m.planAtLocked(now, nil) {
		if ps.running || ps.units == nil || ps.start.After(now) {
			continue
		}
		if ps.r.ExpiresAt != nil && now.After(*ps.r.ExpiresAt) {
			continue
		}
		return ps.units, ps.r
	}
	return nil, nil
}

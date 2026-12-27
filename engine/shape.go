package engine

// Shaped (multi-unit) reservations: a request for several units at once,
// optionally inside one colocation domain, granted all-or-nothing
// (docs/design/colocated-scheduling.md, phase 2).
//
// Every reservation is stored as a list of MEMBERS (a single-unit request is one
// member built from ReserveRequest.Unit/UnitType/RequireCaps), so placement,
// holding, release and status share one code path. Member 0's spec is also kept
// in want/typ/caps, which the capacity and ETA code key on.

import (
	"errors"
	"fmt"
	"sort"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// member is one unit slot of a reservation.
type member struct {
	want string   // pinned unit name ("" = any)
	typ  string   // pinned unit type ("" = any)
	caps []string // required capabilities
}

// ErrBadShape is returned (wrapped) for a malformed or unsatisfiable shape.
var ErrBadShape = errors.New("bad shape")

// membersOf expands a request into its members and colocation constraint.
func membersOf(req api.ReserveRequest) ([]member, string, error) {
	if req.Shape == nil {
		return []member{{want: req.Unit, typ: req.UnitType, caps: append([]string(nil), req.RequireCaps...)}}, "", nil
	}
	if req.Unit != "" || req.UnitType != "" || len(req.RequireCaps) > 0 {
		return nil, "", fmt.Errorf("%w: unit, unit_type and require_caps go inside shape.members", ErrBadShape)
	}
	if len(req.Shape.Members) == 0 {
		return nil, "", fmt.Errorf("%w: shape has no members", ErrBadShape)
	}
	var out []member
	for _, sm := range req.Shape.Members {
		if sm.Count < 0 {
			return nil, "", fmt.Errorf("%w: negative count", ErrBadShape)
		}
		n := sm.Count
		if n == 0 {
			n = 1
		}
		if sm.Unit != "" && n > 1 {
			return nil, "", fmt.Errorf("%w: unit %q pinned with count %d", ErrBadShape, sm.Unit, n)
		}
		for i := 0; i < n; i++ {
			out = append(out, member{want: sm.Unit, typ: sm.UnitType, caps: append([]string(nil), sm.RequireCaps...)})
		}
	}
	within := ""
	if c := req.Shape.Colocation; c != nil && c.Within != "any" {
		within = c.Within
	}
	return out, within, nil
}

// memberServes reports whether unit may host member mb (the single-unit rules:
// type pin, capability superset, name pin; a pin-only unit only by name or type).
func memberServes(unit *runner.Unit, mb member) bool {
	if mb.typ != "" && unit.Type != mb.typ {
		return false
	}
	if len(mb.caps) > 0 && !hasCaps(unit.Capabilities, mb.caps) {
		return false
	}
	switch {
	case mb.want == unit.Name:
		return true
	case mb.want != "":
		return false
	case mb.typ != "":
		return true
	default:
		return !unit.PinOnly
	}
}

// unitsOf lists the units an active reservation holds (member order).
func unitsOf(r *api.Reservation) []string {
	if len(r.Units) > 0 {
		return r.Units
	}
	if r.Unit != "" {
		return []string{r.Unit}
	}
	return nil
}

// envID is the runner environment id of member i: the reservation id for member
// 0 (so single-unit environments keep their names), "<id>-<i>" for the rest.
func envID(id string, i int) string {
	if i == 0 {
		return id
	}
	return fmt.Sprintf("%s-%d", id, i)
}

// colocationGroups partitions candidate unit indices into the groups a shape may
// draw all of its units from. within "" = one group of everything; a domain NAME =
// the units in that domain; a domain KIND = one group per domain of that kind. A
// kind no unit's domains carry falls back to the whole host (a host is one
// colocation scope when no registry says otherwise).
func (m *Manager) colocationGroups(within string, idx []int) [][]int {
	if within == "" {
		return [][]int{idx}
	}
	if _, isName := m.domains[within]; isName {
		var g []int
		for _, i := range idx {
			for _, d := range m.domains.Closure(m.units[i].Domains) {
				if d == within {
					g = append(g, i)
					break
				}
			}
		}
		return [][]int{g}
	}
	byDomain := map[string][]int{}
	for _, i := range idx {
		for _, d := range m.domains.OfKind(m.units[i].Domains, within) {
			byDomain[d] = append(byDomain[d], i)
		}
	}
	if len(byDomain) == 0 {
		if m.anyDomainOfKind(within) {
			return nil // the kind exists, these units just aren't in one
		}
		return [][]int{idx}
	}
	names := make([]string, 0, len(byDomain))
	for d := range byDomain {
		names = append(names, d)
	}
	sort.Strings(names)
	out := make([][]int, 0, len(names))
	for _, d := range names {
		out = append(out, byDomain[d])
	}
	return out
}

func (m *Manager) anyDomainOfKind(kind string) bool {
	for _, d := range m.domains {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

// assignment is a member -> unit index mapping and its best-fit score.
type assignment struct {
	units  []int // per member
	score  int   // total capabilities beyond what each member requires
	scarce int   // units holding a scarce capability the request doesn't need (plan.go)
}

// assign finds the best assignment of members onto distinct units drawn from one
// colocation group of cands (unit indices), honoring per-class room (classRoom[t]
// = how many more units of type t may become active; absent = unlimited). Within a
// group it is a depth-first search over members (most constrained first), trying
// each member's candidates in best-fit order, so the first complete assignment is
// a good one; across groups the lowest score wins (ties: group order).
func (m *Manager) assign(mbs []member, within string, cands []int, classRoom map[string]int) *assignment {
	var best *assignment
	for _, g := range m.colocationGroups(within, cands) {
		if len(g) < len(mbs) {
			continue
		}
		if a := m.assignInGroup(mbs, g, classRoom); a != nil && (best == nil || a.score < best.score) {
			best = a
		}
	}
	return best
}

func (m *Manager) assignInGroup(mbs []member, group []int, classRoom map[string]int) *assignment {
	type opt struct{ unit, extra int }
	opts := make([][]opt, len(mbs))
	for k, mb := range mbs {
		for _, i := range group {
			if memberServes(&m.units[i], mb) {
				opts[k] = append(opts[k], opt{i, extraCaps(m.units[i].Capabilities, mb.caps)})
			}
		}
		if len(opts[k]) == 0 {
			return nil
		}
		sort.SliceStable(opts[k], func(a, b int) bool { return opts[k][a].extra < opts[k][b].extra })
	}
	order := make([]int, len(mbs))
	for k := range order {
		order[k] = k
	}
	sort.SliceStable(order, func(a, b int) bool { return len(opts[order[a]]) < len(opts[order[b]]) })

	used := map[int]bool{}
	room := map[string]int{}
	for t, n := range classRoom {
		room[t] = n
	}
	chosen := make([]int, len(mbs))
	score := 0
	steps := 0
	var dfs func(depth int) bool
	dfs = func(depth int) bool {
		if depth == len(order) {
			return true
		}
		if steps++; steps > 100000 {
			return false // pathological catalog; treat as unsatisfiable this pass
		}
		k := order[depth]
		for _, o := range opts[k] {
			if used[o.unit] {
				continue
			}
			t := m.units[o.unit].Type
			if n, capped := room[t]; capped && n <= 0 {
				continue
			}
			used[o.unit] = true
			if _, capped := room[t]; capped {
				room[t]--
			}
			chosen[k], score = o.unit, score+o.extra
			if dfs(depth + 1) {
				return true
			}
			used[o.unit] = false
			if _, capped := room[t]; capped {
				room[t]++
			}
			score -= o.extra
		}
		return false
	}
	if !dfs(0) {
		return nil
	}
	return &assignment{units: chosen, score: score}
}

// Feasible reports, without queuing anything, whether req could EVER be granted on
// this host (all units free, caps ignored except the host concurrency cap): its
// shape is well-formed, every pinned unit exists, and some colocation group holds a
// satisfying set. A nil error does not mean it can start now.
func (m *Manager) Feasible(req api.ReserveRequest) error {
	mbs, within, err := membersOf(req)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.feasibleLocked(mbs, within)
}

// feasibleLocked: could some set of this host's units (busy or not) ever serve
// these members? nil, or an ErrBadShape error saying why not.
func (m *Manager) feasibleLocked(mbs []member, within string) error {
	if len(mbs) > 1 && m.sharesSessionByKey() {
		return fmt.Errorf("%w: this host cannot grant %d units in one reservation: it tells sessions "+
			"apart by ssh key, so every member would get the first unit's board; "+
			"reserve each unit separately, with its own key", ErrBadShape, len(mbs))
	}
	if m.maxConcurrent > 0 && len(mbs) > m.maxConcurrent {
		return fmt.Errorf("%w: %d units exceeds the host's --max-concurrent %d", ErrBadShape, len(mbs), m.maxConcurrent)
	}
	all := make([]int, len(m.units))
	for i := range all {
		all[i] = i
	}
	room := map[string]int{}
	for t, c := range m.classCap {
		room[t] = c
	}
	if m.assign(mbs, within, all, room) == nil {
		return fmt.Errorf("%w: no set of %d units on this host satisfies it%s", ErrBadShape, len(mbs), withinNote(within))
	}
	return nil
}

func withinNote(within string) string {
	if within == "" {
		return ""
	}
	return fmt.Sprintf(" within %q", within)
}

// ActiveUnits returns copies of every unit an ACTIVE reservation holds, in member
// order. ErrNotFound / ErrNotActive as ActiveUnit.
func (m *Manager) ActiveUnits(id string) ([]runner.Unit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.findLocked(id)
	if r == nil {
		return nil, ErrNotFound
	}
	if r.State != api.StateActive {
		return nil, ErrNotActive
	}
	var out []runner.Unit
	for _, name := range unitsOf(r) {
		found := false
		for _, u := range m.units {
			if u.Name == name {
				out = append(out, u)
				found = true
				break
			}
		}
		if !found {
			out = append(out, runner.Unit{Name: name})
		}
	}
	return out, nil
}

// describeShape renders members + colocation for logs, e.g.
// "3x[type=esp32c6] within=rf".
func describeShape(mbs []member, within string) string {
	type key struct{ want, typ, caps string }
	var order []key
	count := map[key]int{}
	for _, mb := range mbs {
		k := key{mb.want, mb.typ, fmt.Sprint(mb.caps)}
		if count[k] == 0 {
			order = append(order, k)
		}
		count[k]++
	}
	out := ""
	for i, k := range order {
		if i > 0 {
			out += "+"
		}
		spec := ""
		if k.want != "" {
			spec += "unit=" + k.want
		}
		if k.typ != "" {
			if spec != "" {
				spec += ","
			}
			spec += "type=" + k.typ
		}
		if k.caps != "[]" {
			if spec != "" {
				spec += ","
			}
			spec += "caps=" + k.caps
		}
		out += fmt.Sprintf("%dx[%s]", count[k], spec)
	}
	if within != "" {
		out += " within=" + within
	}
	return out
}

// featuresLocked is Status.Features: what request features this daemon serves. A
// host that refuses multi-unit shapes does not list "shape", so clients reserve its
// units one by one.
func (m *Manager) featuresLocked() []string {
	var out []string
	if !m.sharesSessionByKey() {
		out = append(out, "shape")
	}
	if m.planCfg.Mode != PlannerOff {
		out = append(out, "quote")
	}
	return out
}

// sharesSessionByKey: see runner.SessionSharer.
func (m *Manager) sharesSessionByKey() bool {
	s, ok := m.run.(runner.SessionSharer)
	return ok && s.SharesSessionByKey()
}

// shapeUnservableLocked reports whether a queued SHAPED reservation can no longer
// be granted by any unit set on this host, busy or not: some unit still serves each
// member, but not enough of them together (a colocation group lost a board to
// hot-unplug, or the queue was restored over a changed catalog). Its view is then
// Blocked=no-unit, like a single request whose units all left, so the client gives
// up instead of waiting out its stall timeout. A plain request is covered by its
// candidate set alone (hot-plug hosts deliberately queue it until a unit appears).
func (m *Manager) shapeUnservableLocked(id string) bool {
	mbs := m.members[id]
	if len(mbs) < 2 && m.within[id] == "" {
		return false
	}
	return m.feasibleLocked(mbs, m.within[id]) != nil
}

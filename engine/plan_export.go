package engine

// Planner exports: Schedule (GET /schedule), ScheduleFrame (the Gantt panel's
// wide frame), Quote (POST /quote), and slip tracking (hitl_plan_slip_seconds).

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

const quoteID = "\x00quote"

func (m *Manager) slotsLocked(plan []plannedSlot, now time.Time) []api.ScheduleSlot {
	var out []api.ScheduleSlot
	for _, ps := range plan {
		r := ps.r
		s := api.ScheduleSlot{
			ID: r.ID, Owner: r.Owner, Priority: r.Priority,
			Shape:           describeShape(m.members[r.ID], m.within[r.ID]),
			EstimateKey:     m.estKey[r.ID],
			EstimateSeconds: m.estimateLocked(r).Seconds(),
			Running:         ps.running, Binding: ps.binding, Backfilled: ps.backfilled,
		}
		if ps.units != nil {
			s.Start, s.End = ps.start, ps.end
			for _, i := range ps.units {
				s.Units = append(s.Units, m.units[i].Name)
			}
		}
		if !ps.running {
			s.WaitedSeconds = now.Sub(r.CreatedAt).Seconds()
		}
		out = append(out, s)
	}
	return out
}

// Schedule returns the current plan (computed in every mode, so it can be
// inspected before the planner is switched on).
func (m *Manager) Schedule() api.Schedule {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	sch := api.Schedule{Host: m.host, Mode: m.planCfg.Mode, GeneratedAt: now,
		ReserveAfter: m.planCfg.ReserveAfter.Seconds()}
	for _, u := range m.units {
		sch.Units = append(sch.Units, api.ScheduleUnit{Name: u.Name, Type: u.Type, Domains: append([]string(nil), u.Domains...)})
	}
	sch.Slots = m.slotsLocked(m.planAtLocked(now, nil), now)
	return sch
}

// ScheduleFrame renders a schedule as the wide frame Grafana's state-timeline
// panel draws as a Gantt chart (tools/schedsim/grafana_gantt.py): one row per
// change point, a "time" column (RFC 3339) and one column per unit whose value is
// the label of what holds it ("" = free). Labels: "<shape> <owner> #<id>", with a
// "(planned)" suffix for queued slots (and "binding"/"backfilled" flags), so a
// gang's units carry one label and read as one block.
func ScheduleFrame(s api.Schedule, prefix map[string]string) []map[string]any {
	label := func(sl api.ScheduleSlot) string {
		l := sl.Shape + " " + sl.Owner + " #" + sl.ID
		if !sl.Running {
			l += " (planned"
			if sl.Binding {
				l += ", binding"
			}
			if sl.Backfilled {
				l += ", backfilled"
			}
			l += ")"
		}
		return l
	}
	col := func(u string) string {
		if p := prefix[u]; p != "" {
			return p + " · " + u
		}
		return u
	}
	ts := map[time.Time]bool{s.GeneratedAt: true}
	for _, sl := range s.Slots {
		if len(sl.Units) == 0 {
			continue
		}
		for _, t := range []time.Time{sl.Start, sl.End} {
			if t.After(s.GeneratedAt) {
				ts[t] = true
			}
		}
	}
	var times []time.Time
	for t := range ts {
		times = append(times, t)
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	var rows []map[string]any
	for _, t := range times {
		row := map[string]any{"time": t.UTC().Format(time.RFC3339)}
		for _, u := range s.Units {
			row[col(u.Name)] = nil
		}
		for _, sl := range s.Slots {
			if len(sl.Units) == 0 || t.Before(sl.Start) && !sl.Running || !t.Before(sl.End) {
				continue
			}
			for _, u := range sl.Units {
				row[col(u)] = label(sl)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// Quote plans req as if it were queued now (behind everything already queued,
// binding) and returns its slot, without queuing it.
func (m *Manager) Quote(req api.ReserveRequest) api.Quote {
	q := api.Quote{Host: m.host}
	if err := m.Feasible(req); err != nil {
		q.Reason = err.Error()
		return q
	}
	mbs, within, err := membersOf(req)
	if err != nil {
		q.Reason = err.Error()
		return q
	}
	q.Feasible = true
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	class, _ := api.NormalizePriority(req.Priority)
	r := &api.Reservation{ID: quoteID, Owner: req.Owner, State: api.StateQueued, CreatedAt: now,
		Priority: class, UnitType: mbs[0].typ}
	m.members[quoteID] = mbs
	if within != "" {
		m.within[quoteID] = within
	}
	if req.EstimateKey != "" {
		m.estKey[quoteID] = req.EstimateKey
	}
	if req.Shape != nil && req.Shape.ExpectedSeconds > 0 {
		m.expected[quoteID] = req.Shape.ExpectedSeconds
	}
	defer func() {
		delete(m.members, quoteID)
		delete(m.within, quoteID)
		delete(m.estKey, quoteID)
		delete(m.expected, quoteID)
	}()
	q.EstimateSeconds = m.estimateLocked(r).Seconds()
	for _, ps := range m.planAtLocked(now, r) {
		if ps.r != r || ps.units == nil {
			continue
		}
		st := ps.start
		secs := st.Sub(now).Seconds()
		q.Start, q.StartSeconds = &st, &secs
		for _, i := range ps.units {
			q.Units = append(q.Units, m.units[i].Name)
		}
	}
	return q
}

// notePlanLocked records each queued reservation's first planned start (for
// hitl_plan_slip_seconds); called whenever the queue changes, in shadow/on mode.
func (m *Manager) notePlanLocked() {
	if m.planCfg.Mode == PlannerOff {
		return
	}
	for _, ps := range m.planLocked(nil) {
		if ps.running || ps.units == nil {
			continue
		}
		if _, ok := m.firstPlanned[ps.r.ID]; !ok {
			m.firstPlanned[ps.r.ID] = ps.start
		}
	}
}

// noteStartLocked folds a grant's slip (actual start minus first planned start)
// into the slip counters.
func (m *Manager) noteStartLocked(id string, at time.Time) {
	fp, ok := m.firstPlanned[id]
	if !ok {
		return
	}
	delete(m.firstPlanned, id)
	d := at.Sub(fp).Seconds()
	m.slip.Count++
	m.slip.Sum += d
	if d < 0 {
		m.slip.Early++
	}
}

// SlipStats is the plan-slip accounting exported as hitl_plan_slip_seconds.
type SlipStats struct {
	Count uint64
	Sum   float64 // seconds; positive = later than first planned
	Early uint64  // grants that started before their first planned start
}

// Replan re-runs placement (planner on): slots move with time, not only on
// queue events. A no-op in other modes.
func (m *Manager) Replan(ctx context.Context) {
	if m.planCfg.Mode != PlannerOn {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileLocked(ctx)
}

// ScheduleEvent is one change point of one unit's row in the schedule view: from
// At on, the unit shows State ("" = free) until its next event.
type ScheduleEvent struct {
	Unit  string
	Seq   int
	State string
	Kind  string // "running", "planned" or "free"
	At    time.Time
}

// Defaults for ScheduleEvents (GET /metrics/schedule).
const (
	ScheduleHorizon      = 2 * time.Hour
	ScheduleMaxPerUnit   = 16
	scheduleFreeState    = "free"
	scheduleKindRunning  = "running"
	scheduleKindPlanned  = "planned"
	scheduleKindFreeSlot = "free"
)

// ScheduleEvents flattens a schedule into per-unit change points, the long form a
// Prometheus instant query returns and the Gantt panel partitions by unit (see
// tools/schedsim/grafana_gantt.py for the wide-frame twin, ScheduleFrame). Every
// unit gets at least one event (free, or its running holder from its start), then
// one per planned slot start and per slot end, up to `horizon` past GeneratedAt and
// at most maxPerUnit events per unit. With planned=false only running holds are
// exported (the planner is off: its slots are not what will happen). Labels match
// ScheduleFrame's ("<shape> <owner> #<id>", "(planned[, binding][, backfilled])").
func ScheduleEvents(s api.Schedule, planned bool, horizon time.Duration, maxPerUnit int) []ScheduleEvent {
	type span struct {
		a, b  time.Time
		label string
		kind  string
	}
	label := func(sl api.ScheduleSlot) string {
		l := strings.ReplaceAll(sl.Shape, "[]", "[any]") + " " + sl.Owner + " #" + sl.ID
		if !sl.Running {
			l += " (planned"
			if sl.Binding {
				l += ", binding"
			}
			if sl.Backfilled {
				l += ", backfilled"
			}
			l += ")"
		}
		return l
	}
	end := s.GeneratedAt.Add(horizon)
	byUnit := map[string][]span{}
	for _, sl := range s.Slots {
		if len(sl.Units) == 0 || (!sl.Running && !planned) || !sl.Start.Before(end) {
			continue
		}
		kind := scheduleKindPlanned
		if sl.Running {
			kind = scheduleKindRunning
		}
		for _, u := range sl.Units {
			byUnit[u] = append(byUnit[u], span{sl.Start, sl.End, label(sl), kind})
		}
	}
	var out []ScheduleEvent
	for _, u := range s.Units {
		spans := byUnit[u.Name]
		sort.Slice(spans, func(i, j int) bool { return spans[i].a.Before(spans[j].a) })
		var evs []ScheduleEvent
		add := func(at time.Time, state, kind string) {
			if n := len(evs); n > 0 && evs[n-1].State == state {
				return
			}
			if n := len(evs); n > 0 && !at.After(evs[n-1].At) {
				evs[n-1].State, evs[n-1].Kind = state, kind // same instant: the later wins
				return
			}
			evs = append(evs, ScheduleEvent{Unit: u.Name, State: state, Kind: kind, At: at})
		}
		if len(spans) == 0 || spans[0].a.After(s.GeneratedAt) {
			add(s.GeneratedAt, scheduleFreeState, scheduleKindFreeSlot)
		}
		for i, sp := range spans {
			add(sp.a, sp.label, sp.kind)
			if i+1 < len(spans) && !spans[i+1].a.After(sp.b) {
				continue // the next slot starts as this one ends: no free gap
			}
			if sp.b.Before(end) {
				add(sp.b, scheduleFreeState, scheduleKindFreeSlot)
			}
		}
		if maxPerUnit > 0 && len(evs) > maxPerUnit {
			evs = evs[:maxPerUnit]
		}
		for i := range evs {
			evs[i].Seq = i
		}
		out = append(out, evs...)
	}
	return out
}

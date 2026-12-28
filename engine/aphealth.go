package engine

// The provisioning AP's health (health.APWatch): a rig-level check. A down AP
// suspends no unit; it makes every unit that needs the AP unservable, so a
// request only such units could serve fails at once as rig-down, the AP named as
// the reason. The AP's state shows in /status (Status.AP), GET /health and
// /metrics.

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/health"
	"github.com/fughilli/hitl-reserve/runner"
)

// DefaultAPCapability marks the units that need the provisioning AP.
const DefaultAPCapability = "wss-app"

// WithAPHealth turns on the AP check: w judges the AP from the samples the
// daemon passes to ObserveAP; a unit with capability needCap (default
// DefaultAPCapability) needs the AP. It only acts with WithHealth.
func WithAPHealth(w *health.APWatch, needCap string) Option {
	return func(m *Manager) {
		if needCap == "" {
			needCap = DefaultAPCapability
		}
		m.ap, m.apCap = w, needCap
		w.Alive = m.apGrantAliveLocked
	}
}

// apClientSilentAfter: a granted reservation with no heartbeat for this long is
// not AP demand (clients heartbeat every few seconds; see health.APWatch.Alive).
const apClientSilentAfter = 60 * time.Second

// apGrantAliveLocked reports whether grant id still stands for a live client:
// false only for an active reservation whose last heartbeat is older than
// apClientSilentAfter. A reservation its holder released (it tried and gave
// up) still counts; one released by lease expiry was withdrawn (Release).
func (m *Manager) apGrantAliveLocked(id string) bool {
	r := m.findLocked(id)
	if r == nil || r.State != api.StateActive || r.ExpiresAt == nil || m.lease <= 0 {
		return true
	}
	last := r.ExpiresAt.Add(-m.lease)
	return m.now().Sub(last) <= apClientSilentAfter
}

// apOnLocked reports whether the AP check runs.
func (m *Manager) apOnLocked() bool { return m.healthOn && m.ap != nil }

// unitNeedsAPLocked reports whether u needs the provisioning AP.
func (m *Manager) unitNeedsAPLocked(u *runner.Unit) bool {
	for _, c := range u.Capabilities {
		if c == m.apCap {
			return true
		}
	}
	return false
}

// apBlocksLocked reports whether u is unservable because the AP is down.
func (m *Manager) apBlocksLocked(u *runner.Unit) bool {
	return m.apOnLocked() && m.ap.Down() && m.unitNeedsAPLocked(u)
}

// noteAPGrantLocked records demand on the AP: reservation r was granted units.
// Only CI's grants are demand. A CI test on an AP unit nearly always joins the
// AP; a dev reservation may do anything with its boards, and one person's bench
// work joining boards to another network read a healthy AP as down (rig-1
// 2026-12-28 08:54Z: four dev grants of two boards; the rig's units stayed
// unservable for 46 minutes and two CI runs failed). A dev DUT that does join
// still counts as evidence that the AP works (knownAPMACsLocked).
func (m *Manager) noteAPGrantLocked(r *api.Reservation, units []*runner.Unit, now time.Time) {
	if !m.apOnLocked() || r.Priority == api.PriorityDev {
		return
	}
	var macs []string
	for _, u := range units {
		if m.unitNeedsAPLocked(u) {
			macs = append(macs, unitMACs(u)...)
		}
	}
	m.ap.Granted(r.ID, now, macs)
}

// unitMACs are the Wi-Fi MACs u's boards join with (health.DUTMACs of each
// component's attached-board serial, else its pinned serial).
func unitMACs(u *runner.Unit) []string {
	var out []string
	for _, c := range u.Components {
		serial := c.MatchSerial
		if b, ok := BoardProbe(c); ok && b.Serial != "" {
			serial = b.Serial
		}
		out = append(out, health.DUTMACs(serial)...)
	}
	return out
}

// knownAPMACsLocked are the MACs of every unit that needs the AP.
func (m *Manager) knownAPMACsLocked() []string {
	var out []string
	for i := range m.units {
		if m.unitNeedsAPLocked(&m.units[i]) {
			out = append(out, unitMACs(&m.units[i])...)
		}
	}
	return out
}

// apUnitsLocked names the units that need the AP.
func (m *Manager) apUnitsLocked() []string {
	var out []string
	for i := range m.units {
		if m.unitNeedsAPLocked(&m.units[i]) {
			out = append(out, m.units[i].Name)
		}
	}
	return out
}

// ObserveAP folds one AP sample in: log and record a state change, and
// reconcile (requests only AP units could serve fail as rig-down while it is
// down).
func (m *Manager) ObserveAP(ctx context.Context, s health.APSample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.apOnLocked() {
		return
	}
	now := m.now()
	old := m.ap.Record()
	if s.NoTool != "" {
		if !m.apNoToolWarned {
			m.apNoToolWarned = true
			log.Printf("health: AP %s is NOT checked: %s", m.ap.Iface, s.NoTool)
		}
		return
	}
	rec, lapsed := m.ap.Observe(s, m.knownAPMACsLocked(), now)
	m.cAPSamples++
	if s.Err != nil || rec.FailStreak > old.FailStreak {
		m.cAPFails++
	}
	from, to := old.State, rec.State
	if from == "" {
		from = api.HealthOK
	}
	if from == to {
		return
	}
	reason := rec.Reason
	if lapsed {
		reason = fmt.Sprintf("lapsed: no evidence either way for %s (nothing new joined, no demand left); the next grants re-test the AP", m.ap.Window)
	}
	ev := api.HealthEvent{Time: now, Component: m.apComponentLocked(), Units: m.apUnitsLocked(), From: from, To: to, Reason: reason}
	m.healthEvents = append(m.healthEvents, ev)
	if len(m.healthEvents) > maxHealthEvents {
		m.healthEvents = m.healthEvents[len(m.healthEvents)-maxHealthEvents:]
	}
	switch {
	case to == api.HealthSuspended:
		m.cAPDowns++
		log.Printf("health: AP DOWN iface=%s after %d failed samples (failing since %s): %s; units needing it are rig-down: %v",
			m.ap.Iface, rec.FailStreak, rec.Since.UTC().Format(time.RFC3339), rec.Reason, ev.Units)
	default:
		log.Printf("health: AP %s -> %s iface=%s: %s", from, to, m.ap.Iface, reason)
	}
	m.reconcileLocked(ctx)
}

// apComponentLocked is the AP's name in health events: "ap:IFACE".
func (m *Manager) apComponentLocked() string { return "ap:" + m.ap.Iface }

// apViewLocked is the AP's health for the API; nil when the check is off.
func (m *Manager) apViewLocked() *api.UnitHealth {
	if !m.apOnLocked() {
		return nil
	}
	v := m.ap.Record().View()
	v.Component = m.ap.Iface
	v.Probe = health.ProbeAP
	return &v
}

// describeAPDownLocked renders why the AP makes u unservable, for a rig-down
// message.
func (m *Manager) describeAPDownLocked(u *runner.Unit) string {
	rec := m.ap.Record()
	return fmt.Sprintf("%s (needs the host's Wi-Fi AP %s, which is down: %s; failing since %s, down since %s)",
		u.Name, m.ap.Iface, rec.Reason, rec.Since.UTC().Format(time.RFC3339), rec.SuspendedAt.UTC().Format(time.RFC3339))
}

// APMetric is the AP's health for /metrics.
type APMetric struct {
	Iface, State                 string
	Since                        time.Time
	Samples, Failures, DownCount uint64
}

func (m *Manager) apMetricLocked() *APMetric {
	if !m.apOnLocked() {
		return nil
	}
	v := m.ap.Record().View()
	am := &APMetric{Iface: m.ap.Iface, State: v.State, Samples: m.cAPSamples, Failures: m.cAPFails, DownCount: m.cAPDowns}
	if v.Since != nil {
		am.Since = *v.Since
	}
	return am
}

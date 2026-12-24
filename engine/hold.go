package engine

// Operator holds: an operator takes a unit out of service by hand
// (PUT /admin/holds/{unit}, with a reason). Health suspension cannot do this. It
// is the probes' verdict and clears itself after a few passing probes, but a board
// can pass every probe (its USB port enumerates, its tty opens) and still be bad:
// a radio that drops most of its ACKs, or a flaky strap. A hold is the operator
// saying so.
//
// A hold:
//   - withholds the unit, and every unit that shares a component with it, from
//     every grant, whether or not health checks are on;
//   - is never cleared by a probe: only DELETE /admin/holds/{unit} removes it;
//   - persists in <state-dir>/holds.json, so a restart or redeploy keeps it;
//   - never touches a running reservation: a held unit that is active stays with
//     its holder and is withheld once released;
//   - never hides the failure: the unit shows its Hold in /status (and
//     Status.HeldUnits), and a queued request that only held or otherwise down
//     units could serve fails at once as rig-down, naming the hold and its reason.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

const holdsFile = "holds.json"

// ErrUnknownUnit is returned for a hold on a unit the host does not have.
var ErrUnknownUnit = errors.New("unknown unit")

// ErrBadHold is returned for a malformed hold (no reason).
var ErrBadHold = errors.New("invalid hold")

// ErrNoHold is returned when removing a hold that does not exist.
var ErrNoHold = errors.New("no hold on unit")

type persistedHolds struct {
	Version int                     `json:"version"`
	Holds   map[string]api.UnitHold `json:"holds"`
}

func (m *Manager) holdsPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, holdsFile)
}

// saveHoldsLocked writes the holds to disk. Unlike health records a hold is not
// re-learned by a probe, so a failed write is an error for the caller.
func (m *Manager) saveHoldsLocked(holds map[string]api.UnitHold) error {
	p := m.holdsPath()
	if p == "" {
		return nil
	}
	if len(holds) == 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(persistedHolds{Version: 1, Holds: holds}, "", " ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, b)
}

// loadHolds restores persisted holds (called from New). A hold on a unit the host
// does not have right now is kept: discovery may bring the unit back.
func (m *Manager) loadHolds() {
	p := m.holdsPath()
	if p == "" {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("hold: read %s: %v", p, err)
		}
		return
	}
	var ph persistedHolds
	if err := json.Unmarshal(b, &ph); err != nil {
		log.Printf("hold: ignoring unreadable %s: %v", p, err)
		return
	}
	for name, h := range ph.Holds {
		h.Unit = name
		m.holds[name] = h
		log.Printf("hold: restored hold unit=%s (set %s by %q): %s", name, h.SetAt.UTC().Format(time.RFC3339), h.SetBy, h.Reason)
	}
}

// holdForLocked returns the hold that withholds u: its own, else the first (by
// name) held unit it shares a component with. nil when none applies.
func (m *Manager) holdForLocked(u *runner.Unit) *api.UnitHold {
	if len(m.holds) == 0 {
		return nil
	}
	if h, ok := m.holds[u.Name]; ok {
		return &h
	}
	mine := map[string]bool{}
	for _, c := range u.Components {
		mine[c.Name] = true
	}
	if len(mine) == 0 {
		return nil
	}
	names := make([]string, 0, len(m.holds))
	for n := range m.holds {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for i := range m.units {
			if m.units[i].Name != n {
				continue
			}
			for _, c := range m.units[i].Components {
				if mine[c.Name] {
					h := m.holds[n]
					return &h
				}
			}
		}
	}
	return nil
}

func (m *Manager) unitHeldLocked(u *runner.Unit) bool { return m.holdForLocked(u) != nil }

func (m *Manager) heldUnitsLocked() []string {
	var out []string
	for i := range m.units {
		if m.unitHeldLocked(&m.units[i]) {
			out = append(out, m.units[i].Name)
		}
	}
	sort.Strings(out)
	return out
}

func describeHold(unit string, h *api.UnitHold) string {
	via := ""
	if h.Unit != unit {
		via = " via " + h.Unit
	}
	return fmt.Sprintf("%s (held by operator%s since %s, by %q: %s)", unit, via,
		h.SetAt.UTC().Format(time.RFC3339), h.SetBy, h.Reason)
}

// Holds lists the holds, sorted by unit.
func (m *Manager) Holds() []api.UnitHold {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.UnitHold, 0, len(m.holds))
	for _, h := range m.holds {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Unit < out[j].Unit })
	return out
}

// PlaceHold holds unit with reason (replacing an existing hold's reason). It is
// persisted before it applies; queued requests only held or down units could
// serve then fail as rig-down.
func (m *Manager) PlaceHold(ctx context.Context, unit, reason, by string) (api.UnitHold, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return api.UnitHold{}, fmt.Errorf("%w: a reason is required", ErrBadHold)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	known := false
	for i := range m.units {
		known = known || m.units[i].Name == unit
	}
	if !known {
		return api.UnitHold{}, fmt.Errorf("%w %q on %s", ErrUnknownUnit, unit, m.host)
	}
	h := api.UnitHold{Unit: unit, Reason: reason, SetBy: by, SetAt: m.now()}
	next := map[string]api.UnitHold{unit: h}
	for k, v := range m.holds {
		if k != unit {
			next[k] = v
		}
	}
	if err := m.saveHoldsLocked(next); err != nil {
		return api.UnitHold{}, fmt.Errorf("persist hold: %w", err)
	}
	m.holds = next
	log.Printf("hold: HELD unit=%s by %q: %s", unit, by, reason)
	m.reconcileLocked(ctx)
	return h, nil
}

// RemoveHold removes unit's hold; the unit is grantable again at once (subject
// to its health) and waiters it can serve are admitted.
func (m *Manager) RemoveHold(ctx context.Context, unit, by string) (api.UnitHold, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.holds[unit]
	if !ok {
		return api.UnitHold{}, fmt.Errorf("%w %q", ErrNoHold, unit)
	}
	next := map[string]api.UnitHold{}
	for k, v := range m.holds {
		if k != unit {
			next[k] = v
		}
	}
	if err := m.saveHoldsLocked(next); err != nil {
		return api.UnitHold{}, fmt.Errorf("persist hold removal: %w", err)
	}
	m.holds = next
	log.Printf("hold: RELEASED unit=%s by %q (held since %s: %s)", unit, by, h.SetAt.UTC().Format(time.RFC3339), h.Reason)
	m.reconcileLocked(ctx)
	return h, nil
}

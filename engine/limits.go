package engine

// Runtime concurrency limits. The host-wide cap (--max-concurrent) and the
// per-class caps (--max-concurrent-class) are only the INITIAL defaults: an
// operator changes them live with SetLimits (PUT /admin/limits), and the change
// applies at once. Raising a cap reconciles immediately, so queued work that now
// fits starts without waiting for a release. Lowering one never touches a running
// reservation: admission stops until usage falls back under the new cap.
//
// A change is written to <state-dir>/limits.json and wins over the flags on the
// next start, so a restart or redeploy keeps the operator's numbers. ResetLimits
// (DELETE /admin/limits) drops the file and returns to the flag defaults.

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
)

const limitsFile = "limits.json"

// ErrBadLimits is returned for a malformed limits change.
var ErrBadLimits = errors.New("invalid limits")

type persistedLimits struct {
	Version       int            `json:"version"`
	MaxConcurrent int            `json:"max_concurrent"`
	PerClass      map[string]int `json:"per_class,omitempty"`
	SetAt         time.Time      `json:"set_at"`
	SetBy         string         `json:"set_by,omitempty"`
	Reason        string         `json:"reason,omitempty"`
}

func (m *Manager) limitsPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, limitsFile)
}

func copyCaps(in map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range in {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}

func describeCaps(host int, perClass map[string]int) string {
	keys := make([]string, 0, len(perClass))
	for k := range perClass {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{fmt.Sprintf("host=%d", host)}
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, perClass[k]))
	}
	return strings.Join(parts, " ")
}

// loadLimits remembers the flag values as the defaults, then applies a persisted
// operator override if one exists (called from New).
func (m *Manager) loadLimits() {
	m.defaultMax = m.maxConcurrent
	m.defaultClassCap = copyCaps(m.classCap)
	m.limitsSource = api.LimitsSourceFlags
	p := m.limitsPath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("limits: read %s: %v", p, err)
		}
		return
	}
	var pl persistedLimits
	if err := json.Unmarshal(data, &pl); err != nil || pl.MaxConcurrent < 0 {
		log.Printf("limits: %s is unreadable, using the flag defaults: %v", p, err)
		return
	}
	m.maxConcurrent = pl.MaxConcurrent
	m.classCap = copyCaps(pl.PerClass)
	m.limitsSource = api.LimitsSourceAdmin
	setAt := pl.SetAt
	m.limitsSetAt, m.limitsSetBy, m.limitsReason = &setAt, pl.SetBy, pl.Reason
	log.Printf("limits: restored operator limits from %s (%s, set %s by %q); flag defaults were %s",
		p, describeCaps(m.maxConcurrent, m.classCap), pl.SetAt.Format(time.RFC3339), pl.SetBy,
		describeCaps(m.defaultMax, m.defaultClassCap))
}

// SetLimits replaces the live limits. A nil MaxConcurrent keeps the current host
// cap; per_class entries are merged: N > 0 sets a class cap, 0 removes it (that
// class is then bounded only by the host cap). With Replace set, per_class
// replaces the whole map instead. Returns the new view.
func (m *Manager) SetLimits(ctx context.Context, req api.LimitsRequest, by string) (api.Limits, error) {
	if req.MaxConcurrent != nil && *req.MaxConcurrent < 0 {
		return api.Limits{}, fmt.Errorf("%w: max_concurrent must be >= 0 (0 = unlimited)", ErrBadLimits)
	}
	for k, v := range req.PerClass {
		if strings.TrimSpace(k) == "" {
			return api.Limits{}, fmt.Errorf("%w: empty class name", ErrBadLimits)
		}
		if v < 0 {
			return api.Limits{}, fmt.Errorf("%w: per_class %s must be >= 0 (0 = remove the cap)", ErrBadLimits, k)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	oldMax, oldCaps := m.maxConcurrent, copyCaps(m.classCap)
	newMax := m.maxConcurrent
	if req.MaxConcurrent != nil {
		newMax = *req.MaxConcurrent
	}
	newCaps := copyCaps(m.classCap)
	if req.Replace {
		newCaps = map[string]int{}
	}
	for k, v := range req.PerClass {
		if v == 0 {
			delete(newCaps, k)
		} else {
			newCaps[k] = v
		}
	}
	now := m.now()
	m.maxConcurrent, m.classCap = newMax, newCaps
	m.limitsSource = api.LimitsSourceAdmin
	m.limitsSetAt, m.limitsSetBy, m.limitsReason = &now, by, req.Reason
	if p := m.limitsPath(); p != "" {
		data, err := json.MarshalIndent(persistedLimits{Version: 1, MaxConcurrent: newMax, PerClass: newCaps,
			SetAt: now, SetBy: by, Reason: req.Reason}, "", " ")
		if err == nil {
			err = writeFileAtomic(p, data)
		}
		if err != nil {
			log.Printf("limits: persist %s: %v (the change applies but will not survive a restart)", p, err)
		}
	}
	m.logLimitChangeLocked(oldMax, oldCaps, by, req.Reason)
	m.afterLimitChangeLocked(ctx)
	return m.limitsLocked(), nil
}

// ResetLimits drops the operator override and returns to the flag defaults.
func (m *Manager) ResetLimits(ctx context.Context, by string) api.Limits {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldMax, oldCaps := m.maxConcurrent, copyCaps(m.classCap)
	m.maxConcurrent, m.classCap = m.defaultMax, copyCaps(m.defaultClassCap)
	m.limitsSource = api.LimitsSourceFlags
	m.limitsSetAt, m.limitsSetBy, m.limitsReason = nil, "", ""
	if p := m.limitsPath(); p != "" {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("limits: remove %s: %v", p, err)
		}
	}
	m.logLimitChangeLocked(oldMax, oldCaps, by, "reset to flag defaults")
	m.afterLimitChangeLocked(ctx)
	return m.limitsLocked()
}

func (m *Manager) logLimitChangeLocked(oldMax int, oldCaps map[string]int, by, reason string) {
	u := m.limitsLocked().Usage
	log.Printf("limits: %s -> %s by %q reason=%q (active units %d, per class %v, queued %d)",
		describeCaps(oldMax, oldCaps), describeCaps(m.maxConcurrent, m.classCap), by, reason,
		u.ActiveUnits, u.ActiveByClass, u.Queued)
}

// afterLimitChangeLocked starts whatever now fits. A lowered cap needs nothing:
// running reservations keep their units and admission waits until usage is under
// the new cap.
func (m *Manager) afterLimitChangeLocked(ctx context.Context) {
	now := m.now()
	for _, r := range m.items {
		if r.State == api.StateQueued {
			m.progress[r.ID] = now // the queue's shape changed; don't read it as a stall
		}
	}
	m.reconcileLocked(ctx)
}

// Limits returns the live limits and their usage.
func (m *Manager) Limits() api.Limits {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limitsLocked()
}

func (m *Manager) limitsLocked() api.Limits {
	l := api.Limits{
		MaxConcurrent: m.maxConcurrent,
		PerClass:      copyCaps(m.classCap),
		Source:        m.limitsSource,
		SetBy:         m.limitsSetBy,
		Reason:        m.limitsReason,
		Defaults:      &api.LimitsDefaults{MaxConcurrent: m.defaultMax, PerClass: copyCaps(m.defaultClassCap)},
	}
	if m.limitsSetAt != nil {
		t := *m.limitsSetAt
		l.SetAt = &t
	}
	if m.suggested != nil {
		sg := *m.suggested
		l.Suggested = &sg
	}
	u := api.LimitsUsage{ActiveByClass: map[string]int{}, QueuedByClass: map[string]int{}}
	typeOf := map[string]string{}
	for _, un := range m.units {
		typeOf[un.Name] = un.Type
	}
	for _, r := range m.items {
		switch r.State {
		case api.StateActive:
			u.ActiveReservations++
			names := unitsOf(r)
			for i, name := range names {
				t := typeOf[name]
				if t == "" { // a unit discovery has not re-listed yet (e.g. just adopted)
					if i < len(r.UnitTypes) {
						t = r.UnitTypes[i]
					} else {
						t = r.UnitType
					}
				}
				u.ActiveUnits++
				u.ActiveByClass[t]++
			}
		case api.StateQueued:
			u.Queued++
			t := m.typ[r.ID]
			if t == "" {
				t = "any"
			}
			u.QueuedByClass[t]++
		}
	}
	u.UnitsByClass = map[string]int{}
	for _, un := range m.units {
		u.UnitsByClass[un.Type]++
	}
	l.Usage = u
	return l
}

// SetSuggestedLimits publishes the concurrency advisor's latest suggestion (package
// autocap) in Limits and Status. It is display only: the live limits, admission
// and limits.json are untouched. nil clears it.
func (m *Manager) SetSuggestedLimits(s *api.SuggestedLimits) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == nil {
		m.suggested = nil
		return
	}
	cp := *s
	m.suggested = &cp
}

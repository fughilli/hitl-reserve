package engine

// Queue persistence: the queue AND the active reservations are written through to
// <state-dir>/queue.json on every change, so a daemon restart (a deploy) neither
// drops a waiter nor kills a running job. On start, queued reservations come back
// with their ids, positions and members; their lease restarts at one full lease so
// live clients have time to heartbeat again. Active reservations come back too,
// with the unit specs they started on: Recover asks the runner (runner.Adopter)
// whether each environment is still running, re-adopts the live ones (same id,
// endpoint and units; fresh lease) and tears down only the environments nobody
// holds any more. A runner that cannot adopt falls back to the old behaviour: tear
// everything down and drop the actives (their clients see 404 and re-queue).

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

const queueFile = "queue.json"

type persistedMember struct {
	Want string   `json:"want,omitempty"`
	Type string   `json:"type,omitempty"`
	Caps []string `json:"caps,omitempty"`
}

type persistedItem struct {
	Reservation api.Reservation   `json:"reservation"`
	Key         string            `json:"ssh_public_key"`
	Members     []persistedMember `json:"members"`
	Within      string            `json:"within,omitempty"`
	EstimateKey string            `json:"estimate_key,omitempty"`
	Expected    int               `json:"expected_seconds,omitempty"`
	// UnitSpecs are the units an ACTIVE reservation holds (member order), so it can
	// be re-adopted after a restart before discovery has re-listed them.
	UnitSpecs []runner.Unit `json:"unit_specs,omitempty"`
}

type persistedQueue struct {
	Version int             `json:"version"`
	SavedAt time.Time       `json:"saved_at"`
	Items   []persistedItem `json:"items"`
}

func (m *Manager) queuePath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, queueFile)
}

// persistLocked writes the queue file if it changed (atomic rename + fsync).
func (m *Manager) persistLocked() {
	p := m.queuePath()
	if p == "" {
		return
	}
	q := persistedQueue{Version: 1}
	for _, r := range m.items {
		if m.visibleLocked(r.ID) == nil {
			continue // released: the next daemon removes what is left of it
		}
		it := persistedItem{Reservation: *r, Key: m.keys[r.ID], Within: m.within[r.ID],
			EstimateKey: m.estKey[r.ID], Expected: m.expected[r.ID]}
		it.Reservation.Scratchpad = append([]api.Note(nil), r.Scratchpad...)
		for _, mb := range m.members[r.ID] {
			it.Members = append(it.Members, persistedMember{Want: mb.want, Type: mb.typ, Caps: mb.caps})
		}
		if m.starting[r.ID] != nil { // not up yet: a daemon killed now leaves a waiter
			it.Reservation.State = api.StateQueued
			ungrant(&it.Reservation)
		} else if r.State == api.StateActive {
			it.UnitSpecs = m.unitSpecsLocked(r)
		}
		q.Items = append(q.Items, it)
	}
	body, err := json.Marshal(q.Items)
	if err != nil {
		log.Printf("persist: marshal: %v", err)
		return
	}
	if bytes.Equal(body, m.lastPersisted) {
		return
	}
	q.SavedAt = m.now()
	data, err := json.MarshalIndent(q, "", " ")
	if err != nil {
		log.Printf("persist: marshal: %v", err)
		return
	}
	if err := writeFileAtomic(p, data); err != nil {
		log.Printf("persist: write %s: %v", p, err)
		return
	}
	m.lastPersisted = body
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".queue-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// loadQueue restores a persisted queue (called from New, before any reserve).
func (m *Manager) loadQueue() {
	p := m.queuePath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("persist: read %s: %v", p, err)
		}
		return
	}
	var q persistedQueue
	if err := json.Unmarshal(data, &q); err != nil {
		log.Printf("persist: %s is unreadable, starting with an empty queue: %v", p, err)
		return
	}
	now := m.now()
	restored, dropped := 0, 0
	for _, it := range q.Items {
		r := it.Reservation
		switch r.State {
		case api.StateQueued:
		case api.StateActive:
			if len(unitsOf(&r)) == 0 {
				dropped++
				continue
			}
			if len(it.UnitSpecs) != len(unitsOf(&r)) {
				// Written by a daemon that predates unit specs (the first deploy of
				// this one): adopt by name/type now; SyncUnits completes the spec
				// once discovery lists the unit (partialSpec).
				it.UnitSpecs = m.unitSpecsLocked(&r)
				for i, spec := range it.UnitSpecs {
					if len(spec.Components) == 0 {
						m.partialSpec[envID(r.ID, i)] = spec.Name
					}
				}
				log.Printf("persist: id=%s owner=%q active on %v from an older daemon (no unit specs); adopting by name",
					r.ID, r.Owner, unitsOf(&r))
			}
		default:
			continue
		}
		if len(it.Members) == 0 {
			continue
		}
		exp := now.Add(m.lease)
		r.ExpiresAt = &exp
		r.Position = 0
		r.EtaSeconds = nil
		if r.State == api.StateActive {
			m.adopting[r.ID] = it.UnitSpecs
		}
		rp := &r
		m.items = append(m.items, rp)
		m.keys[r.ID] = it.Key
		var mbs []member
		for _, pm := range it.Members {
			mbs = append(mbs, member{want: pm.Want, typ: pm.Type, caps: pm.Caps})
		}
		m.members[r.ID] = mbs
		if it.Within != "" {
			m.within[r.ID] = it.Within
		}
		if it.EstimateKey != "" {
			m.estKey[r.ID] = it.EstimateKey
		}
		if it.Expected > 0 {
			m.expected[r.ID] = it.Expected
		}
		if mbs[0].want != "" {
			m.want[r.ID] = mbs[0].want
		}
		if mbs[0].typ != "" {
			m.typ[r.ID] = mbs[0].typ
		}
		if len(mbs[0].caps) > 0 {
			m.caps[r.ID] = mbs[0].caps
		}
		m.progress[r.ID] = now
		m.capOnReserveLocked(rp)
		restored++
	}
	log.Printf("persist: restored %d queued and %d active (to re-adopt) reservation(s) from %s (dropped %d)",
		restored-len(m.adopting), len(m.adopting), p, dropped)
}

// unitSpecsLocked returns the specs of the units an active reservation holds, in
// member order (a unit missing from the live set falls back to name + type).
func (m *Manager) unitSpecsLocked(r *api.Reservation) []runner.Unit {
	names := unitsOf(r)
	out := make([]runner.Unit, 0, len(names))
	for i, name := range names {
		u := runner.Unit{Name: name, Type: r.UnitType}
		if i < len(r.UnitTypes) {
			u.Type = r.UnitTypes[i]
		}
		if spec, ok := m.adopting[r.ID]; ok && i < len(spec) {
			u = spec[i]
		}
		for _, cur := range m.units {
			if cur.Name == name {
				u = cur
				break
			}
		}
		out = append(out, u)
	}
	return out
}

// adoptOrCleanup reconciles the runner's live environments with the restored
// reservations (called once from Recover, before anything new starts). With an
// Adopter runner it keeps every restored active whose environments all still run,
// drops the rest, and removes only environments no reservation holds. Otherwise it
// clears everything (the pre-adoption behaviour). If ctx ends meanwhile (the daemon
// is stopped again right after its start) it returns ctx's error and removes nothing.
func (m *Manager) adoptOrCleanup(ctx context.Context) error {
	m.mu.Lock()
	pending := m.adopting
	m.adopting = map[string][]runner.Unit{}
	m.mu.Unlock()

	ad, ok := m.run.(runner.Adopter)
	if !ok {
		m.mu.Lock()
		for id := range pending {
			if r := m.findLocked(id); r != nil {
				log.Printf("adopt: id=%s owner=%q on %v: runner cannot re-adopt; dropping it", id, r.Owner, unitsOf(r))
				m.capOnHoldEndLocked(r, OutcomeExpired)
				m.removeLocked(id)
				m.cAdoptDropped++
			}
		}
		m.persistLocked()
		m.mu.Unlock()
		return m.run.Cleanup(ctx)
	}

	keep := map[string]bool{}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		specs := pending[id]
		alive := true
		var why error
		for i, u := range specs {
			if err := ad.Adopt(ctx, envID(id, i), u); err != nil {
				alive, why = false, err
				break
			}
		}
		if !alive && ctx.Err() != nil {
			// Being stopped ourselves is no proof that the environment is gone: leave it,
			// the reservation and the state file for the next daemon to take over.
			log.Printf("adopt: interrupted at id=%s (%v); leaving every environment as it is", id, why)
			return ctx.Err()
		}
		m.mu.Lock()
		r := m.findLocked(id)
		if r == nil {
			m.mu.Unlock()
			continue
		}
		if alive {
			for i := range specs {
				keep[envID(id, i)] = true
			}
			m.cAdopted++
			age := time.Duration(0)
			if r.StartedAt != nil {
				age = m.now().Sub(*r.StartedAt).Round(time.Second)
			}
			log.Printf("adopt: id=%s owner=%q class=%s units=%v re-adopted (active %s; lease renewed)",
				id, r.Owner, r.Priority, unitsOf(r), age)
		} else {
			log.Printf("adopt: id=%s owner=%q units=%v NOT re-adopted: %v; releasing it", id, r.Owner, unitsOf(r), why)
			for i := range specs {
				_ = m.run.Stop(ctx, envID(id, i))
				delete(m.partialSpec, envID(id, i))
			}
			m.capOnHoldEndLocked(r, OutcomeExpired)
			m.removeLocked(id)
			m.cAdoptDropped++
		}
		m.mu.Unlock()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	m.persistLocked()
	if len(keep) > 0 {
		m.hookFirstActive(ctx) // the host is in use again (idempotent hook)
	}
	m.mu.Unlock()
	return ad.CleanupExcept(ctx, keep)
}

// resumePartialLocked re-adopts, with the full spec, any environment that was
// adopted by name only (a reservation persisted by an older daemon) once its unit
// is listed (SyncUnits), so runner-side helpers that need the unit's devices (the
// podman raw-USB refresher) resume.
func (m *Manager) resumePartialLocked(ctx context.Context) {
	if len(m.partialSpec) == 0 {
		return
	}
	ad, ok := m.run.(runner.Adopter)
	if !ok {
		return
	}
	byName := map[string]runner.Unit{}
	for _, u := range m.units {
		byName[u.Name] = u
	}
	for env, name := range m.partialSpec {
		u, ok := byName[name]
		if !ok || len(u.Components) == 0 {
			continue
		}
		if err := ad.Adopt(ctx, env, u); err != nil {
			log.Printf("adopt: %s on %s: full-spec resume failed: %v", env, name, err)
		} else {
			log.Printf("adopt: %s on %s: resumed with the full unit spec", env, name)
		}
		delete(m.partialSpec, env)
	}
}

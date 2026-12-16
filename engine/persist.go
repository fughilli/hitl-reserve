package engine

// Queue persistence: the queue (and which reservations were active) is written
// through to <state-dir>/queue.json on every change, so a daemon restart (a
// deploy) no longer drops every waiter. On start, queued reservations come back
// with their ids, positions and members; their lease restarts at one full lease
// so live clients have time to heartbeat again. Active reservations do NOT come
// back: Recover tears down every stale environment, so their holders' sessions are
// gone; they are logged and dropped, and their clients see 404 and re-queue.

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/fughilli/hitl-reserve/api"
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
		it := persistedItem{Reservation: *r, Key: m.keys[r.ID], Within: m.within[r.ID],
			EstimateKey: m.estKey[r.ID], Expected: m.expected[r.ID]}
		it.Reservation.Scratchpad = append([]api.Note(nil), r.Scratchpad...)
		for _, mb := range m.members[r.ID] {
			it.Members = append(it.Members, persistedMember{Want: mb.want, Type: mb.typ, Caps: mb.caps})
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
		if r.State != api.StateQueued {
			dropped++
			log.Printf("persist: id=%s owner=%q was active on %v before the restart; its environment is gone, dropping it",
				r.ID, r.Owner, unitsOf(&r))
			continue
		}
		if len(it.Members) == 0 {
			continue
		}
		exp := now.Add(m.lease)
		r.ExpiresAt = &exp
		r.Position = 0
		r.EtaSeconds = nil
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
	log.Printf("persist: restored %d queued reservation(s) from %s (dropped %d that were active)", restored, p, dropped)
}

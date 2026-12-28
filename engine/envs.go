package engine

import (
	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// EnvInfo names one running environment of an active reservation.
type EnvInfo struct {
	ID          string // runner environment id
	Reservation string
	Owner       string
	Unit        string
}

// ActiveEnvs lists the environments of every active reservation: one per unit held.
func (m *Manager) ActiveEnvs() []EnvInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []EnvInfo
	for _, r := range m.items {
		if r.State != api.StateActive {
			continue
		}
		for i, u := range unitsOf(r) {
			out = append(out, EnvInfo{ID: envID(r.ID, i), Reservation: r.ID, Owner: r.Owner, Unit: u})
		}
	}
	return out
}

// AllUnits returns a copy of the unit list, held and idle.
func (m *Manager) AllUnits() []runner.Unit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]runner.Unit(nil), m.units...)
}

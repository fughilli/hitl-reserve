package engine

// Colocation domains and capability scarcity (docs/design/colocated-scheduling.md).
// This file only records and reports them; placement does not use them yet.

import (
	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/topology"
)

// DefaultScarceMaxUnits: a capability held by at most this many of a host's units
// is scarce (today the logic analyzer taps, the Pi FPGA, the phones).
const DefaultScarceMaxUnits = 3

// WithDomains sets the colocation-domain registry and the domains of every unit
// that declares none (discovered and seeded units included). Names may contain
// {host}; they are expanded to the manager's host name.
func WithDomains(tree map[string]api.DomainInfo, defaults []string) Option {
	return func(m *Manager) {
		m.domains = topology.Tree(tree)
		m.defaultDomains = append([]string(nil), defaults...)
	}
}

// WithScarceCaps overrides derived scarcity (true = always scarce, false = never)
// and, if maxUnits > 0, the "held by at most maxUnits units" threshold.
func WithScarceCaps(overrides map[string]bool, maxUnits int) Option {
	return func(m *Manager) {
		m.scarceOverrides = overrides
		if maxUnits > 0 {
			m.scarceMax = maxUnits
		}
	}
}

// expandDomains resolves {host} in the registry and the defaults (called once in New).
func (m *Manager) expandDomains() {
	m.domains = m.domains.Expand(m.host)
	m.defaultDomains = topology.ExpandNames(m.defaultDomains, m.host)
}

// normalizeUnit gives a unit with no declared domains the host defaults and
// expands {host} in its own.
func (m *Manager) normalizeUnit(u *runner.Unit) {
	if len(u.Domains) == 0 {
		u.Domains = append([]string(nil), m.defaultDomains...)
	} else {
		u.Domains = topology.ExpandNames(u.Domains, m.host)
	}
	if len(u.Domains) == 0 {
		u.Domains = nil
	}
}

func (m *Manager) domainsCopy() map[string]api.DomainInfo {
	if len(m.domains) == 0 {
		return nil
	}
	out := make(map[string]api.DomainInfo, len(m.domains))
	for k, v := range m.domains {
		out[k] = v
	}
	return out
}

// scarceCapsLocked is the host's scarce capability set over its current units.
func (m *Manager) scarceCapsLocked() []string {
	caps := make([][]string, 0, len(m.units))
	for _, u := range m.units {
		caps = append(caps, u.Capabilities)
	}
	out := topology.ScarceCaps(caps, m.scarceMax, m.scarceOverrides)
	if len(out) == 0 {
		return nil
	}
	return out
}

// ScarceCaps returns the host's scarce capabilities (see WithScarceCaps).
func (m *Manager) ScarceCaps() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scarceCapsLocked()
}

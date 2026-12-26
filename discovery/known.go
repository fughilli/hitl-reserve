package discovery

// Known boards: the USB ports the catalog names for this host (Config.PortNames,
// Key "port"). A board on such a port is part of the bench, so losing it must be
// seen, not quietly turned into less capacity (rig-2, 2026-12-26: c6-11f914 fell
// off the bus mid-reservation, discovery dropped the unit 90 s later, and the rig
// ran a board short for 1.5 h with no alert).
//
//   - A known board that disappears stays in the unit set, with its last spec. The
//     health checks then find its device missing and suspend it like any failing
//     board, so it shows in GET /health (suspended_units, "failing since"), in the
//     CI verdict's suspended-units section, and as rig-down for a request only it
//     could serve. A known port with no board since the daemon started gets a
//     placeholder unit, so a restart doesn't hide it either.
//   - An Espressif board left on a known port in the "addressed but not
//     configured" state (the kernel logs "can't set config #1, error -71" after a
//     glitch during a reset, and does not retry) is configured again through
//     sysfs, at most reconfigMax times per episode, reconfigEvery apart, each
//     attempt logged. Only ports in the catalog, only Espressif's vendor id: no
//     other USB device is ever touched.

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	espressifVID  = "303a"
	reconfigMax   = 3
	reconfigEvery = 20 * time.Second
	// placeholderDevice names the device of a known port that has had no board
	// since the daemon started. The path never exists, so the health probe reports
	// "device .../hitl-missing-port-<port> missing".
	placeholderDevice = "hitl-missing-port-"
)

// usbSysfsDir is sysfs's USB device directory; a package var so tests can fake it.
var usbSysfsDir = "/sys/bus/usb/devices"

// knownPorts returns this host's catalog ports: port id -> unit name (nil unless
// Key is "port").
func (c *Config) knownPorts() map[string]string {
	if c.Key != "port" {
		return nil
	}
	return c.PortNames[c.Host]
}

// knownNames returns unit name -> port id for this host's catalog ports.
func (c *Config) knownNames() map[string]string {
	out := map[string]string{}
	for port, name := range c.knownPorts() {
		out[name] = port
	}
	return out
}

// Missing is one known board that is not on the bus.
type Missing struct {
	Unit  string    `json:"unit"`
	Port  string    `json:"port"`
	Since time.Time `json:"since"` // last seen, or the daemon's start if never seen
}

// Missing returns the known boards that are not on the bus now, by unit name.
func (m *Monitor) Missing() []Missing {
	out := make([]Missing, 0, len(m.missingSince))
	known := m.cfg.knownNames()
	for name, since := range m.missingSince {
		out = append(out, Missing{Unit: name, Port: known[name], Since: since})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Unit < out[j].Unit })
	return out
}

// keepKnown handles a board absent past retention: a known board stays in the set
// (returns true) and is recorded as missing since it was last seen.
func (m *Monitor) keepKnown(name string, lastSeen time.Time) bool {
	port, ok := m.cfg.knownNames()[name]
	if !ok {
		return false
	}
	if _, already := m.missingSince[name]; !already {
		m.missingSince[name] = lastSeen
		log.Printf("discover: known board %s (catalog port %s) missing since %s; kept as a unit so the health checks report it",
			name, port, lastSeen.UTC().Format(time.RFC3339))
	}
	return true
}

// present notes a known board seen again: it is no longer missing, and its port's
// reconfigure budget is restored.
func (m *Monitor) present(name string, now time.Time) {
	since, ok := m.missingSince[name]
	if !ok {
		return
	}
	delete(m.missingSince, name)
	port := m.cfg.knownNames()[name]
	delete(m.reconfig, port)
	log.Printf("discover: known board %s (catalog port %s) back after %s missing",
		name, port, now.Sub(since).Round(time.Second))
}

// placeholders adds a unit for each known port that has had no board since the
// daemon started (once the retention window has passed), so a board that was
// already gone at startup is reported like one that left later.
func (m *Monitor) placeholders(now time.Time, used map[int]bool) {
	if now.Sub(m.started) <= time.Duration(m.cfg.RetentionSeconds)*time.Second {
		return
	}
	for port, name := range m.cfg.knownPorts() {
		if _, ok := m.last[name]; ok {
			continue
		}
		p := m.allocPort(used)
		if p == 0 {
			log.Printf("discover: known board %s (catalog port %s) missing, but all %d unit ports are in use", name, port, m.cfg.Max)
			continue
		}
		used[p] = true
		dev := filepath.Join(byPathDir, placeholderDevice+port)
		m.last[name] = m.build(name, p, board{
			name: name, typ: m.cfg.Type,
			devices: []string{dev + ":/dev/ttyACM0"},
			env:     map[string]string{"HITL_TTY": "/dev/ttyACM0"},
		})
		m.seen[name] = m.started
		m.keepKnown(name, m.started)
	}
}

// reconfigure configures again an Espressif board left unconfigured on a known
// port whose unit is missing (bounded and logged; see the file comment).
func (m *Monitor) reconfigure(now time.Time) {
	for port, name := range m.cfg.knownPorts() {
		if _, missing := m.missingSince[name]; !missing {
			continue
		}
		dir := filepath.Join(usbSysfsDir, port)
		vid, err := os.ReadFile(filepath.Join(dir, "idVendor"))
		if err != nil || strings.TrimSpace(string(vid)) != espressifVID {
			continue // nothing on the port, or not an Espressif board: never touched
		}
		cfgPath := filepath.Join(dir, "bConfigurationValue")
		cur, err := os.ReadFile(cfgPath)
		if err != nil || strings.TrimSpace(string(cur)) != "" {
			continue // configured (its tty is coming or has another problem)
		}
		st := m.reconfig[port]
		if st.attempts >= reconfigMax {
			if !st.gaveUp {
				st.gaveUp = true
				m.reconfig[port] = st
				log.Printf("discover: %s (catalog port %s): Espressif board still unconfigured after %d attempts; leaving it (health keeps it suspended)",
					name, port, reconfigMax)
			}
			continue
		}
		if !st.last.IsZero() && now.Sub(st.last) < reconfigEvery {
			continue
		}
		st.attempts++
		st.last = now
		m.reconfig[port] = st
		werr := os.WriteFile(cfgPath, []byte("1"), 0o644)
		res := "ok"
		if werr != nil {
			res = fmt.Sprintf("failed: %v", werr)
		}
		log.Printf("discover: %s (catalog port %s): Espressif board on the bus but unconfigured; set configuration 1 (attempt %d/%d): %s",
			name, port, st.attempts, reconfigMax, res)
	}
}

type reconfigState struct {
	attempts int
	last     time.Time
	gaveUp   bool
}

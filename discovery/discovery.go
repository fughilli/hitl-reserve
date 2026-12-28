// Package discovery layers runtime-detected components on top of the declarative
// catalog: it enumerates USB boards attached to the host by their stable
// /dev/serial/by-id/* symlinks and synthesizes one reservable unit per board, with
// a stable serial-derived name, its tty pinned to /dev/ttyACM0, and sticky sshd
// ports. Discovery is live — a Monitor polls and reconciles the unit set through
// engine.Manager.SyncUnits, so boards hot-plugged/removed after boot come and go
// without a daemon restart.
//
// It is optional and additive: a fully static bench needs none of it, and a mixed
// bench declares its fixed/composite/network units in the catalog while letting
// discovery fill in interchangeable single-board units.
package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

// Config configures runtime discovery (parsed from the catalog's `discovery`):
// USB auto-detection (Glob) and/or a seeded-units file (SeededFile). Either or both
// may be set; the monitor merges what they find and reconciles it live.
type Config struct {
	Enabled          bool   `json:"enabled"`
	Glob             string `json:"glob,omitempty"`              // USB by-id glob; empty = no USB scan
	Type             string `json:"type,omitempty"`              // resource type assigned to each discovered board
	NamePrefix       string `json:"name_prefix,omitempty"`       // unit/component name prefix (default "usb-")
	SSHPortBase      int    `json:"ssh_port_base,omitempty"`     // default 2300
	Max              int    `json:"max,omitempty"`               // max concurrent discovered USB units (default 8)
	IntervalSeconds  int    `json:"interval_seconds,omitempty"`  // rescan cadence (default 3)
	RetentionSeconds int    `json:"retention_seconds,omitempty"` // absence before "unplugged" (default 30)

	// SeededFile is an optional path to a JSON file of units seeded at runtime (see
	// SeededUnit) — the general way to attach a unit the host can't auto-discover,
	// e.g. a network-reachable device. The monitor reads it every poll and merges
	// those units with the USB-discovered set, so an operator adds/removes one by
	// editing (or dropping) the file, no redeploy. Empty disables it.
	SeededFile string `json:"seeded_file,omitempty"`
	// SeededPortBase is where seeded units' sticky sshd ports start (default
	// SSHPortBase+Max — a dedicated range above the USB pool so a hot-plugged board
	// can never collide with a seeded unit). SeededMax bounds them (default 8).
	SeededPortBase int `json:"seeded_ssh_port_base,omitempty"`
	SeededMax      int `json:"seeded_max,omitempty"`

	// ChipOverrides pins the resource type + name prefix for specific boards that
	// USB discovery cannot tell apart. Some Espressif chips (e.g. the ESP32-C3 and
	// ESP32-C6) enumerate over the identical native USB-JTAG PID (303a:1001), so the
	// glob-based Type/NamePrefix would mislabel one as the other. Key each entry by
	// the board's USB serial (an ESP32's is its MAC); matching is case-insensitive
	// and ignores separators, so "AC:27:6E:7F:18:60" and "ac276e7f1860" both match.
	// A matched board takes the override's Type (→ its resource-type caps) and
	// NamePrefix in place of the discovery defaults; unmatched boards are unchanged.
	ChipOverrides map[string]ChipOverride `json:"chip_overrides,omitempty"`

	// Key selects a discovered board's identity: "serial" (default) names the unit
	// after the board's USB serial and maps its by-id link, so a swapped board is a
	// new unit; "port" maps the board's /dev/serial/by-path link (its physical USB
	// port) and, where PortNames names that port, keeps the unit name on the PORT,
	// so a board swapped on it inherits the unit (and whatever is wired to the
	// port, e.g. an analyzer tap). HITL_ADAPTER_SERIAL is the attached board's live
	// serial either way; ChipOverrides still key on serial.
	Key string `json:"key,omitempty"`
	// PortNames maps host -> USB port id (sysfs, e.g. "1-1.2") -> unit name, for
	// Key "port". One catalog serves several hosts, hence the host level. A board
	// on an unlisted port keeps its serial-derived name.
	PortNames map[string]map[string]string `json:"port_names,omitempty"`
	// Host is this daemon's host name (set by the daemon, not the catalog): selects
	// the PortNames entry.
	Host string `json:"-"`
}

// byPathDir is the udev by-path directory; a package var so tests can fake it.
var byPathDir = "/dev/serial/by-path"

// usbPortOf is runner.USBPort, a package var so tests can stand in sysfs.
var usbPortOf = runner.USBPort

// byPathFor returns the /dev/serial/by-path link that resolves to tty (preferring
// the classic "-usb-" form over "-usbv2-"), or "".
func byPathFor(tty string) string {
	links, _ := filepath.Glob(filepath.Join(byPathDir, "*"))
	sort.Strings(links)
	best := ""
	for _, l := range links {
		r, err := filepath.EvalSymlinks(l)
		if err != nil || r != tty {
			continue
		}
		if best == "" || (strings.Contains(best, "-usbv2-") && !strings.Contains(l, "-usbv2-")) {
			best = l
		}
	}
	return best
}

// ChipOverride pins one board's resource type and/or name prefix, overriding the
// discovery defaults for a board USB enumeration cannot disambiguate. Either field
// may be empty, in which case the discovery default (Config.Type / Config.NamePrefix)
// is kept for that field.
type ChipOverride struct {
	Type       string `json:"type,omitempty"`        // -> resource type (caps); empty keeps Config.Type
	NamePrefix string `json:"name_prefix,omitempty"` // unit/component name prefix; empty keeps Config.NamePrefix
}

// normalizeSerial lowercases a board serial and drops every non-alphanumeric rune
// (colons, dashes) so an override key matches regardless of separator/case.
func normalizeSerial(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		}
	}
	return b.String()
}

// chipFor resolves a board's serial to its effective (type, namePrefix): the
// matching chip override's non-empty fields, falling back to the discovery defaults.
// ok reports whether an override matched (for logging).
func (c *Config) chipFor(serial string) (typ, namePrefix string, ok bool) {
	typ, namePrefix = c.Type, c.NamePrefix
	if serial == "" || len(c.ChipOverrides) == 0 {
		return typ, namePrefix, false
	}
	key := normalizeSerial(serial)
	for k, ov := range c.ChipOverrides {
		if normalizeSerial(k) != key {
			continue
		}
		if ov.Type != "" {
			typ = ov.Type
		}
		if ov.NamePrefix != "" {
			namePrefix = ov.NamePrefix
		}
		return typ, namePrefix, true
	}
	return typ, namePrefix, false
}

// ParseConfig parses a raw discovery config, filling defaults. A nil raw or one
// with enabled=false yields (nil, nil) — discovery off.
func ParseConfig(raw *json.RawMessage) (*Config, error) {
	if raw == nil {
		return nil, nil
	}
	var c Config
	if err := json.Unmarshal(*raw, &c); err != nil {
		return nil, fmt.Errorf("parse discovery config: %w", err)
	}
	if !c.Enabled {
		return nil, nil
	}
	// Glob is NOT defaulted: empty means "no USB scan" (a seeded-only host). Set it
	// explicitly to auto-discover USB boards.
	if c.NamePrefix == "" {
		c.NamePrefix = "usb-"
	}
	switch c.Key {
	case "", "serial", "port":
	default:
		return nil, fmt.Errorf("discovery key %q: want \"serial\" or \"port\"", c.Key)
	}
	if c.SSHPortBase == 0 {
		c.SSHPortBase = 2300
	}
	if c.Max == 0 {
		c.Max = 8
	}
	if c.IntervalSeconds == 0 {
		c.IntervalSeconds = 3
	}
	if c.RetentionSeconds == 0 {
		c.RetentionSeconds = 30
	}
	if c.SeededPortBase == 0 {
		c.SeededPortBase = c.SSHPortBase + c.Max // dedicated range above the USB pool
	}
	if c.SeededMax == 0 {
		c.SeededMax = 8
	}
	return &c, nil
}

// SeededComponent is one component of a seeded unit.
type SeededComponent struct {
	Name         string            `json:"name"`
	Type         string            `json:"type,omitempty"`
	Kind         string            `json:"kind,omitempty"` // default "network"
	Devices      []string          `json:"devices,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Address      string            `json:"address,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	StationMACs  []string          `json:"station_macs,omitempty"` // runner.Component.StationMACs
}

// SeededUnit is one entry in the seeded-units file. For the common single-component
// case, set the unit-level Type/Kind/Address/Devices/Env directly and leave
// Components empty (one component is synthesized from them); for a composite, list
// Components. Capabilities are the union of each component's resource-type caps
// (looked up via the monitor's typeCaps), explicit component/unit Capabilities, and
// the enrich hook (e.g. shared-resource taps).
type SeededUnit struct {
	Name         string            `json:"name"`
	Type         string            `json:"type,omitempty"`
	Kind         string            `json:"kind,omitempty"`     // default "network"
	PinOnly      *bool             `json:"pin_only,omitempty"` // default true (seeded units are usually scarce/network)
	SSHPort      int               `json:"ssh_port,omitempty"` // 0 = sticky-assign from SeededPortBase
	Address      string            `json:"address,omitempty"`
	Devices      []string          `json:"devices,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	StationMACs  []string          `json:"station_macs,omitempty"` // Wi-Fi MACs of a board whose USB serial is not its MAC
	Components   []SeededComponent `json:"components,omitempty"`
}

// Syncer is the subset of engine.Manager a Monitor drives.
type Syncer interface {
	SyncUnits(ctx context.Context, units []runner.Unit) (added, removed []string)
}

// Monitor discovers USB units and remembers each board across scans: its sshd port
// is sticky (so a board keeps its port — and its live reservation — even when a
// different board is unplugged), and a board is only treated as gone once it has
// been absent for the whole retention window (tolerating boards that re-enumerate
// on reset). Driven from a single goroutine; not safe for concurrent use.
type Monitor struct {
	cfg      Config
	typeCaps func(string) []string  // resource-type capability lookup (from the catalog)
	enrich   func(*runner.Unit)     // optional post-processing (e.g. union shared-resource caps)
	now      func() time.Time       // injectable for tests
	last     map[string]runner.Unit // USB: stable name -> last-known unit (sticky port/spec)
	seen     map[string]time.Time   // USB: stable name -> last time present
	// Seeded units: sticky port by name, and the last cleanly-parsed set (reused if
	// a later read is malformed, so a bad edit never disturbs the USB units).
	seededLast     map[string]runner.Unit
	seededLastGood []runner.Unit
	// Known boards (known.go): when the monitor started, which known boards are
	// missing (since when), and each known port's reconfigure attempts.
	started      time.Time
	missingSince map[string]time.Time
	reconfig     map[string]reconfigState
}

// NewMonitor builds a Monitor. typeCaps supplies a discovered board's capabilities
// from its resource type; enrich (may be nil) post-processes each unit (e.g. to
// union in shared-resource tap capabilities).
func NewMonitor(cfg Config, typeCaps func(string) []string, enrich func(*runner.Unit)) *Monitor {
	if typeCaps == nil {
		typeCaps = func(string) []string { return nil }
	}
	return &Monitor{
		cfg: cfg, typeCaps: typeCaps, enrich: enrich, now: time.Now,
		last: map[string]runner.Unit{}, seen: map[string]time.Time{},
		seededLast:   map[string]runner.Unit{},
		missingSince: map[string]time.Time{}, reconfig: map[string]reconfigState{},
	}
}

// Scan returns the current unit set: USB-discovered boards (if a glob is set) plus
// any runtime-seeded units (if a seeded file is set), each with sticky ports. A USB
// glob error is returned. A malformed seeded file is NOT fatal — the last good
// seeded set is reused so a bad edit never disturbs the USB units.
func (m *Monitor) Scan() ([]runner.Unit, error) {
	usb, err := m.scanUSB()
	if err != nil {
		return nil, err
	}
	seeded, serr := m.readSeeded()
	if serr != nil {
		log.Printf("discover: seeded units: %v; keeping %d cached", serr, len(m.seededLastGood))
		seeded = m.seededLastGood
	} else {
		m.seededLastGood = seeded
	}
	out := append(append(make([]runner.Unit, 0, len(usb)+len(seeded)), usb...), seeded...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// scanUSB globs the host and returns the retained USB unit set with sticky ports.
// Empty glob (no USB scan configured) yields no units.
func (m *Monitor) scanUSB() ([]runner.Unit, error) {
	if m.cfg.Glob == "" {
		return nil, nil
	}
	matches, err := filepath.Glob(m.cfg.Glob)
	if err != nil {
		return nil, fmt.Errorf("discover glob %q: %w", m.cfg.Glob, err)
	}
	boards := boardsFromByID(matches, m.cfg)
	now := m.now()
	if m.started.IsZero() {
		m.started = now
	}

	used := map[int]bool{}
	for _, u := range m.last {
		used[u.SSHPort] = true
	}
	present := map[string]bool{}
	for _, b := range boards {
		present[b.name] = true
		m.seen[b.name] = now
		m.present(b.name, now)
		if prev, ok := m.last[b.name]; ok {
			// Known board: keep its sticky port + device spec, but re-derive caps
			// (an enrich source like a channel-map may have changed since first sight).
			m.last[b.name] = m.build(prev.Name, prev.SSHPort, b)
			continue
		}
		port := m.allocPort(used)
		if port == 0 {
			log.Printf("discover: %s attached but all %d unit ports are in use; ignoring", b.name, m.cfg.Max)
			continue
		}
		used[port] = true
		m.last[b.name] = m.build(b.name, port, b)
	}
	// Absent boards: drop only those gone for the whole retention window.
	retention := time.Duration(m.cfg.RetentionSeconds) * time.Second
	for name := range m.last {
		if present[name] {
			continue
		}
		if now.Sub(m.seen[name]) > retention {
			if m.keepKnown(name, m.seen[name]) {
				continue // a known board: kept, so its loss is reported (known.go)
			}
			delete(m.last, name)
			delete(m.seen, name)
		}
	}
	m.placeholders(now, used)
	m.reconfigure(now)

	out := make([]runner.Unit, 0, len(m.last))
	for _, u := range m.last {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// build assembles a unit for one discovered board. The board's type (b.typ) is the
// discovery default unless a chip override pinned it to another resource type.
func (m *Monitor) build(name string, port int, b board) runner.Unit {
	typ := b.typ
	if typ == "" {
		typ = m.cfg.Type
	}
	comp := runner.Component{
		Name:         name,
		Type:         typ,
		Kind:         "usb",
		Capabilities: m.typeCaps(typ),
		Devices:      b.devices,
		Env:          b.env,
	}
	u := runner.Unit{
		Name:         name,
		Type:         typ,
		Kind:         "usb",
		Capabilities: append([]string(nil), comp.Capabilities...),
		Components:   []runner.Component{comp},
		SSHPort:      port,
	}
	if m.enrich != nil {
		m.enrich(&u)
	}
	return u
}

func (m *Monitor) allocPort(used map[int]bool) int {
	for i := 0; i < m.cfg.Max; i++ {
		if p := m.cfg.SSHPortBase + i; !used[p] {
			return p
		}
	}
	return 0
}

// readSeeded parses the seeded-units file into units with sticky ports from the
// dedicated seeded range. An unset file yields no units; a missing file is not an
// error (it just means nothing seeded, and forgets any prior seeds). A parse or
// validation error is returned WITHOUT mutating state, so the caller keeps the last
// good set. Runs on the monitor's single goroutine, so seededLast needs no lock.
func (m *Monitor) readSeeded() ([]runner.Unit, error) {
	if m.cfg.SeededFile == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(m.cfg.SeededFile)
	if err != nil {
		if os.IsNotExist(err) {
			m.seededLast = map[string]runner.Unit{}
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", m.cfg.SeededFile, err)
	}
	var specs []SeededUnit
	if err := json.Unmarshal(raw, &specs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", m.cfg.SeededFile, err)
	}
	used := map[int]bool{}
	for _, u := range m.seededLast {
		used[u.SSHPort] = true
	}
	names := map[string]bool{}
	next := map[string]runner.Unit{}
	out := make([]runner.Unit, 0, len(specs))
	for i, s := range specs {
		if s.Name == "" {
			return nil, fmt.Errorf("seeded unit #%d: name is required", i+1)
		}
		if names[s.Name] {
			return nil, fmt.Errorf("seeded unit %q: duplicate name", s.Name)
		}
		names[s.Name] = true
		// Sticky port: reuse the unit's prior port, else allocate from the range.
		port := s.SSHPort
		if port == 0 {
			if prev, ok := m.seededLast[s.Name]; ok {
				port = prev.SSHPort
			} else if port = m.allocSeededPort(used); port == 0 {
				log.Printf("discover: seeded unit %s but all %d seeded ports are in use; ignoring", s.Name, m.cfg.SeededMax)
				continue
			}
		}
		used[port] = true
		u := m.buildSeeded(s, port)
		next[s.Name] = u
		out = append(out, u)
	}
	m.seededLast = next
	return out, nil
}

// buildSeeded assembles a runner.Unit from a SeededUnit. With no explicit
// Components it synthesizes one from the unit-level fields (the common
// single-component case).
func (m *Monitor) buildSeeded(s SeededUnit, port int) runner.Unit {
	kind := s.Kind
	if kind == "" {
		kind = "network"
	}
	pinOnly := true // seeded units are usually scarce/network — default to pin-only
	if s.PinOnly != nil {
		pinOnly = *s.PinOnly
	}
	comps := s.Components
	if len(comps) == 0 {
		comps = []SeededComponent{{
			Name: s.Name, Type: s.Type, Kind: kind,
			Devices: s.Devices, Env: s.Env, Address: s.Address, StationMACs: s.StationMACs,
		}}
	}
	capSet := map[string]bool{}
	network := 0
	var rc []runner.Component
	for _, c := range comps {
		ck := c.Kind
		if ck == "" {
			ck = kind
		}
		caps := append([]string(nil), m.typeCaps(c.Type)...)
		caps = append(caps, c.Capabilities...)
		for _, cap := range caps {
			capSet[cap] = true
		}
		if ck == "network" {
			network++
		}
		rc = append(rc, runner.Component{
			Name: c.Name, Type: c.Type, Kind: ck, Capabilities: caps,
			Devices: c.Devices, Env: c.Env, Address: c.Address, StationMACs: c.StationMACs,
		})
	}
	for _, cap := range s.Capabilities {
		capSet[cap] = true
	}
	caps := make([]string, 0, len(capSet))
	for c := range capSet {
		caps = append(caps, c)
	}
	sort.Strings(caps)
	uKind := "usb"
	switch {
	case len(rc) > 1:
		uKind = "composite"
	case network == len(rc) && len(rc) > 0:
		uKind = "network"
	}
	u := runner.Unit{
		Name: s.Name, Type: s.Type, Kind: uKind, PinOnly: pinOnly,
		Capabilities: caps, Components: rc, SSHPort: port,
	}
	if m.enrich != nil {
		m.enrich(&u)
	}
	return u
}

func (m *Monitor) allocSeededPort(used map[int]bool) int {
	for i := 0; i < m.cfg.SeededMax; i++ {
		if p := m.cfg.SeededPortBase + i; !used[p] {
			return p
		}
	}
	return 0
}

// Run polls the glob every interval and reconciles the syncer's unit set.
func (m *Monitor) Run(ctx context.Context, s Syncer) {
	t := time.NewTicker(time.Duration(m.cfg.IntervalSeconds) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			units, err := m.Scan()
			if err != nil {
				log.Printf("discover: %v", err)
				continue
			}
			added, removed := s.SyncUnits(ctx, units)
			for _, n := range added {
				log.Printf("discover: unit %s attached", n)
			}
			for _, n := range removed {
				log.Printf("discover: unit %s removed", n)
			}
		}
	}
}

// board is one physical board discovered on the host, identified by a stable name
// derived from its USB serial so it keeps that identity across re-enumeration. typ
// is the resource type it should carry (the discovery default, or a chip override's).
type board struct {
	name    string
	typ     string
	serial  string
	devices []string
	env     map[string]string
}

// boardsFromByID turns /dev/serial/by-id paths into boards. It keeps only each
// board's primary CDC-ACM interface (…-if00, or names with no -if token), dedupes
// by resolved tty and derived name, and pins each tty to /dev/ttyACM0. A board whose
// serial matches a chip override takes that override's type + name prefix (so an
// otherwise-indistinguishable chip like the ESP32-C3 is labeled correctly).
func boardsFromByID(paths []string, cfg Config) []board {
	seenTTY, seenName := map[string]bool{}, map[string]bool{}
	var out []board
	for _, path := range paths {
		base := filepath.Base(path)
		if i := strings.Index(base, "-if"); i >= 0 && !strings.HasPrefix(base[i:], "-if00") {
			continue
		}
		target := path
		if r, err := filepath.EvalSymlinks(path); err == nil {
			target = r
		}
		if seenTTY[target] {
			continue
		}
		serial := espSerialFromByID(base)
		typ, prefix, _ := cfg.chipFor(serial)
		name := nameFromByID(base, prefix)
		dev := path
		if cfg.Key == "port" {
			if bp := byPathFor(target); bp != "" {
				dev = bp
			}
			if port, err := usbPortOf(target); err == nil {
				if pn := cfg.PortNames[cfg.Host][port]; pn != "" {
					name = pn
				}
			}
		}
		if seenName[name] {
			continue
		}
		seenTTY[target], seenName[name] = true, true
		// HITL_TTY names the board's tty in the environment. It is written as the
		// catalog path; the podman runner rewrites it to the host kernel name the
		// tty is exposed under (runner/ttyname.go), with /dev/ttyACM0 a symlink.
		b := board{name: name, typ: typ, serial: serial, devices: []string{dev + ":/dev/ttyACM0"},
			env: map[string]string{"HITL_TTY": "/dev/ttyACM0"}}
		if serial != "" {
			b.env["HITL_ADAPTER_SERIAL"] = serial
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// nameFromByID derives a stable, shell-safe unit name from a by-id name: the
// board's USB serial (an ESP32-C6's is its MAC), trimmed to a short suffix, behind
// the configured prefix — so the name follows the physical board across hot-plug.
func nameFromByID(base, prefix string) string {
	id := espSerialFromByID(base)
	if id == "" {
		id = strings.TrimPrefix(base, "usb-")
		if i := strings.Index(id, "-if"); i >= 0 {
			id = id[:i]
		}
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			b.WriteByte(byte(r))
		}
	}
	s := strings.ToLower(b.String())
	if len(s) > 6 {
		s = s[len(s)-6:]
	}
	return prefix + s
}

// espSerialFromByID pulls the USB serial out of an ESP32-C6 built-in USB-JTAG
// by-id name; a debugger matches that value via `adapter serial`. Empty for other
// adapters.
func espSerialFromByID(base string) string {
	const prefix = "usb-Espressif_USB_JTAG_serial_debug_unit_"
	if !strings.HasPrefix(base, prefix) {
		return ""
	}
	s := strings.TrimPrefix(base, prefix)
	if i := strings.Index(s, "-if"); i >= 0 {
		s = s[:i]
	}
	return s
}

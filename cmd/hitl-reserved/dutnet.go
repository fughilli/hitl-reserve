package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fughilli/hitl-reserve/dutnet"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/metrics"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/wifi"
)

type dutNetConfig struct {
	Mode, Unknown, NFT, StateDir string
	Bridge                       string   // --dut-net-bridge
	HostNet                      bool     // --net-host
	BoardMACs                    []string // --board-mac SERIAL=MAC
}

// parseBoardMACs reads --board-mac entries into USB serial -> station MACs. A bad one
// is logged and left out: its board's address is then unknown, which the filter also
// logs. It must not keep a rig from serving.
func parseBoardMACs(entries []string) map[string][]string {
	out := map[string][]string{}
	for _, e := range entries {
		serial, mac, _ := strings.Cut(e, "=")
		macs := dutnet.StationMACs(mac)
		if serial = strings.TrimSpace(serial); serial == "" || macs == nil {
			log.Printf("dutnet: ERROR: --board-mac %q ignored (want SERIAL=MAC)", e)
			continue
		}
		out[serial] = append(out[serial], macs...)
	}
	return out
}

// newDutGuard builds the container-to-board filter (package dutnet), nil when it is
// off or cannot work on this host. Only a bad flag value is an error: a host that
// cannot filter still serves reservations, and says so.
func newDutGuard(cfg dutNetConfig, mgr *engine.Manager, run runner.Runner, st *wifi.Stations) (*dutnet.Guard, error) {
	switch cfg.Mode {
	case dutnet.ModeOff:
		log.Printf("dutnet: off")
		return nil, nil
	case dutnet.ModeObserve, dutnet.ModeEnforce:
	default:
		return nil, fmt.Errorf("unknown --dut-net-filter %q (want off|observe|enforce)", cfg.Mode)
	}
	if cfg.Unknown != dutnet.UnknownAllow && cfg.Unknown != dutnet.UnknownDeny {
		return nil, fmt.Errorf("unknown --dut-net-unknown %q (want allow|deny)", cfg.Unknown)
	}
	ipr, ok := run.(envIPer)
	why := ""
	switch {
	case !ok:
		why = "this runner gives reservations no container of their own"
	case cfg.HostNet:
		why = "containers share the host's network (--net-host)"
	case st == nil:
		why = "no --wifi-iface"
	}
	if why != "" {
		log.Printf("dutnet: ERROR: --dut-net-filter=%s cannot work here (%s): reservations are NOT isolated", cfg.Mode, why)
		return nil, nil
	}
	if err := st.PersistClaims(filepath.Join(cfg.StateDir, "wifi-claims.json")); err != nil {
		log.Printf("dutnet: ERROR: earlier station claims not loaded: %v", err)
	}
	nft := func(ctx context.Context, stdin string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, cfg.NFT, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	g := dutnet.New(st.Iface(), cfg.Mode, cfg.Unknown, dutHost{mgr, ipr, st, parseBoardMACs(cfg.BoardMACs)}, nft)
	g.Bridge = cfg.Bridge
	return g, nil
}

type envIPer interface {
	EnvIP(ctx context.Context, id string) (string, error)
}

// dutHost is the daemon as package dutnet sees it.
type dutHost struct {
	mgr *engine.Manager
	envIPer
	st        *wifi.Stations
	boardMACs map[string][]string // USB serial -> station MACs
}

func (h dutHost) Envs() []dutnet.Env {
	var out []dutnet.Env
	for _, e := range h.mgr.ActiveEnvs() {
		out = append(out, dutnet.Env{ID: e.ID, Reservation: e.Reservation, Owner: e.Owner, Unit: e.Unit})
	}
	return out
}

func (h dutHost) Boards() []dutnet.Board { return dutBoards(h.mgr.AllUnits(), h.boardMACs) }

// macless remembers which boards were logged as having no known MAC (units are
// re-read twice a second).
var macless sync.Map

// dutBoards identifies each unit's boards by the USB serial of the board attached
// right now, else (mid-reset, unplugged) the one discovery last read there: the serial
// is the MAC itself, or bySerial (--board-mac) gives the MAC. So the MAC follows the
// board, not the unit or the USB port, and two swapped boards keep their own. Network
// units add their address.
func dutBoards(units []runner.Unit, bySerial map[string][]string) []dutnet.Board {
	var out []dutnet.Board
	for _, u := range units {
		b := dutnet.Board{Unit: u.Name}
		for _, c := range u.Components {
			serial := c.Env["HITL_ADAPTER_SERIAL"]
			if id, ok := engine.BoardProbe(c); ok && id.Serial != "" {
				serial = id.Serial
			}
			macs := bySerial[serial]
			if macs == nil {
				macs = dutnet.StationMACs(serial)
			}
			if macs == nil && serial != "" && c.Kind != "network" {
				if _, told := macless.LoadOrStore(u.Name+" "+serial, true); !told {
					log.Printf("dutnet: unit %s: board %s has no known Wi-Fi MAC, so its address counts as unknown; add --board-mac %s=MAC", u.Name, serial, serial)
				}
			}
			b.MACs = append(b.MACs, macs...)
			if c.Address != "" {
				b.Addrs = append(b.Addrs, c.Address)
			}
		}
		out = append(out, b)
	}
	return out
}

func (h dutHost) Stations() []dutnet.Station {
	var out []dutnet.Station
	for _, l := range h.st.Table() {
		out = append(out, dutnet.Station{IP: l.IP, MAC: l.MAC, Hostname: l.Hostname})
	}
	return out
}

func (h dutHost) Claims() map[string]string { return h.st.Claims() }

func (h dutHost) Note(reservation, text string) {
	if _, err := h.mgr.AppendNote(reservation, "hitl-reserved", text); err != nil {
		log.Printf("dutnet: note on %s: %v", reservation, err)
	}
}

// writeDutNetMetrics exports the filter's state; nothing when it does not run here.
func writeDutNetMetrics(w io.Writer, host, workspace string, g *dutnet.Guard) {
	if g == nil {
		return
	}
	s := g.Stats()
	l := []metrics.Label{{Name: "host", Value: host}, {Name: "workspace", Value: workspace},
		{Name: "mode", Value: s.Mode}, {Name: "unknown", Value: s.Unknown}}
	up := 0.0
	if s.Up {
		up = 1
	}
	mw := metrics.NewWriter(w)
	mw.Gauge("hitl_dutnet_up", "1 if the container-to-board filter's rules are current; 0 = reservations are not isolated.", up, l...)
	mw.Counter("hitl_dutnet_failures_total", "Filter updates that failed.", float64(s.Failures), l...)
	mw.Counter("hitl_dutnet_refused_total", "Container/board pairs refused (mode observe: that enforce would refuse).", float64(s.Refused), l...)
	mw.Counter("hitl_dutnet_unknown_total", "Container/station pairs where no unit or claim owns the station.", float64(s.Strange), l...)
	mw.Counter("hitl_dutnet_early_total", "Container/station pairs held back because the container had only just started (mode observe: that enforce would hold back).", float64(s.Early), l...)
}

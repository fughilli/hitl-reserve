// Package dutnet keeps each reservation's container on its own boards: on a rig
// whose boards join one provisioning access point, a container may not reach a
// board another reservation holds (or an idle one).
//
// Every board on a rig shares the AP's subnet, and a bridged container can open TCP
// to all of it. A splanc player hands a session that has been quiet for 30 s to any
// newcomer, so one stray probe from a neighbour ends another test's session and
// looks like the board's fault (fughilli/splanc#1437).
//
// How a station is tied to a board (plan.go), first match wins:
//
//  1. its MAC: an Espressif board's USB serial IS its factory Wi-Fi MAC, and the
//     firmware also uses that MAC with the locally-administered bit set; a board
//     whose serial is not its MAC (a P4 behind a USB bridge chip) has it listed by
//     serial (--board-mac);
//  2. a network unit's address, as an IP or as the DHCP host name in the lease;
//  3. a claim by the reservation (POST /reservation/{id}/wifi).
//
// A station none of these names is UNKNOWN (e.g. firmware on a per-boot random MAC).
// Unknown is its own case, allowed or refused by policy, and logged either way.
//
// A container on the bridge that no reservation is known for yet has only just been
// started, or was started as the daemon stopped. It is held back from the boards until
// the daemon has read it, usually within a second of the reservation's start.
//
// The rules (render.go) live in one nftables table of our own and fail open: they
// only bind containers listed in a set (and hold back others on a bridge listed in
// another) whose entries expire unless the daemon keeps renewing them, so a dead daemon, a failed update or a rollback to a daemon without
// this package leaves traffic flowing, never a board cut off for good.
package dutnet

import (
	"net"
	"sort"
	"strings"
)

// Env is one running environment (one container; a gang reservation has several).
type Env struct {
	ID          string // environment id
	Reservation string
	Owner       string
	Unit        string
	IP          string // the container's bridge address
}

// Board is what identifies one unit on the AP.
type Board struct {
	Unit  string
	MACs  []string // station MACs, as StationMACs returns them
	Addrs []string // network components' addresses: IPs or host names
}

// Station is one address on the AP.
type Station struct {
	IP, MAC, Hostname string
}

// Pair is a container address and a station address.
type Pair struct{ Src, Dst string }

// Plan is what the rules enforce.
type Plan struct {
	Guarded []string // container addresses the rules bind
	Own     []Pair   // reachable: the reservation's own boards
	Taken   []Pair   // refused: a board, or a claimed station, that is not the reservation's
	Bridge  string   // hold back containers on this bridge that are not in Guarded; "" = don't
}

// Owner says whose station an address is.
type Owner struct {
	Units       []string // the unit(s) the station's MAC or address names
	Reservation string   // the claiming reservation, for a station no unit names
}

// Known reports whether anything names the station.
func (o Owner) Known() bool { return len(o.Units) > 0 || o.Reservation != "" }

// StationMACs returns the Wi-Fi station addresses of a board with this factory MAC:
// the MAC itself and the same one locally administered, which splanc's netstack
// falls back to when the AP still holds a stale association for the first
// (firmware/player_app/join_guard.h alternate_mac). nil when s is not a MAC
// (a USB bridge chip's serial number).
func StationMACs(s string) []string {
	hw, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || len(hw) != 6 || hw[0]&1 != 0 {
		return nil
	}
	alt := append(net.HardwareAddr(nil), hw...)
	alt[0] |= 2
	if alt.String() == hw.String() {
		return []string{hw.String()}
	}
	return []string{hw.String(), alt.String()}
}

// Owners names each station's owner, keyed by station address. claims maps a
// station address to the reservation that claimed it.
func Owners(boards []Board, stations []Station, claims map[string]string) map[string]Owner {
	byMAC, byAddr := map[string][]string{}, map[string][]string{}
	for _, b := range boards {
		for _, m := range b.MACs {
			byMAC[strings.ToLower(m)] = append(byMAC[strings.ToLower(m)], b.Unit)
		}
		for _, a := range b.Addrs {
			if k := addrKey(a); k != "" {
				byAddr[k] = append(byAddr[k], b.Unit)
			}
		}
	}
	out := map[string]Owner{}
	for _, s := range stations {
		if net.ParseIP(s.IP).To4() == nil {
			continue // not a rule-able address (the AP subnet is IPv4-only)
		}
		o := Owner{Units: byMAC[strings.ToLower(s.MAC)]}
		if len(o.Units) == 0 {
			o.Units = byAddr[s.IP]
		}
		if len(o.Units) == 0 && s.Hostname != "" {
			o.Units = byAddr[addrKey(s.Hostname)]
		}
		if len(o.Units) == 0 {
			o.Reservation = claims[s.IP]
		}
		out[s.IP] = o
	}
	return out
}

// addrKey normalizes a component address for lookup: an IP as itself, a host name
// lower-cased without its domain ("dut-pi-2.local" and the lease's
// "dut-pi-2" are the same host). A :port is dropped.
func addrKey(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	if h, _, err := net.SplitHostPort(a); err == nil {
		a = h
	}
	if ip := net.ParseIP(a); ip != nil {
		return ip.String()
	}
	return strings.SplitN(a, ".", 2)[0]
}

// Make decides, for every environment and every owned station, whether it is the
// reservation's own. All environments of one reservation share its boards. Unknown
// stations appear in neither list.
func Make(envs []Env, owners map[string]Owner) Plan {
	holds := map[string]map[string]bool{} // reservation -> units
	for _, e := range envs {
		if holds[e.Reservation] == nil {
			holds[e.Reservation] = map[string]bool{}
		}
		holds[e.Reservation][e.Unit] = true
	}
	var p Plan
	for _, e := range envs {
		if net.ParseIP(e.IP).To4() == nil {
			continue
		}
		p.Guarded = append(p.Guarded, e.IP)
		for ip, o := range owners {
			if !o.Known() {
				continue
			}
			mine := o.Reservation == e.Reservation
			for _, u := range o.Units {
				mine = mine || holds[e.Reservation][u]
			}
			if mine {
				p.Own = append(p.Own, Pair{e.IP, ip})
			} else {
				p.Taken = append(p.Taken, Pair{e.IP, ip})
			}
		}
	}
	sort.Strings(p.Guarded)
	sortPairs(p.Own)
	sortPairs(p.Taken)
	return p
}

func sortPairs(ps []Pair) {
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].Src != ps[j].Src {
			return ps[i].Src < ps[j].Src
		}
		return ps[i].Dst < ps[j].Dst
	})
}

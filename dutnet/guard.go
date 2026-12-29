package dutnet

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// Timing of the loops. A lease is read within leaseEvery of dnsmasq writing it
// (which it does before it answers the board).
const (
	leaseEvery  = 250 * time.Millisecond
	hostEvery   = 500 * time.Millisecond
	reportEvery = 5 * time.Second
	nagEvery    = time.Minute // repeat an unresolved error this often

	// addrGrace is how long an environment may have no readable address before
	// containers the daemon does not know are no longer held back: it would be one of them.
	addrGrace = 30 * time.Second
)

// DefaultBridge is podman's default container bridge.
const DefaultBridge = "podman0"

// Host is what the guard reads from the daemon.
type Host interface {
	// Envs lists the running environments (IP unset) and Boards every unit, held or
	// idle. They may block for as long as an environment takes to start.
	Envs() []Env
	Boards() []Board
	// EnvIP returns an environment's address on the container bridge.
	EnvIP(ctx context.Context, envID string) (string, error)
	// Stations lists the AP's stations, and Claims the claimed ones.
	Stations() []Station
	Claims() map[string]string
	// Note tells a reservation's holder something (its scratchpad).
	Note(reservation, text string)
}

// NFT runs nft with args, feeding it stdin, and returns its output.
type NFT func(ctx context.Context, stdin string, args ...string) (string, error)

// Stats are the guard's counters.
type Stats struct {
	Mode, Unknown string
	// Up: the rules in the kernel are current (the last update went through).
	Up       bool
	Failures int // updates that failed
	Refused  int // container/station pairs refused (observe: that would have been)
	Strange  int // container/station pairs that involved an unknown station
	Early    int // container/station pairs held back: the container was not known yet
}

// Guard keeps the rules in step with the reservations and the AP's stations.
type Guard struct {
	Iface, Mode, Unknown string
	// Bridge is the container bridge whose not yet known containers are held back
	// from the boards; "" holds nobody back.
	Bridge string
	Host   Host
	NFT    NFT
	now    func() time.Time

	mu      sync.Mutex
	envs    []Env // with IPs
	boards  []Board
	owners  map[string]Owner
	ready   bool                 // envs and boards have been read once
	lost    map[string]time.Time // env id -> since when it has no readable address
	stats   Stats
	applied *Plan // what the kernel has; nil = (re)create the table
	renewed time.Time
	nagged  map[string]time.Time
	seen    map[string]map[Pair]bool // set name -> pairs already reported
}

// New returns a Guard for the AP interface iface.
func New(iface, mode, unknown string, h Host, nft NFT) *Guard {
	return &Guard{Iface: iface, Bridge: DefaultBridge, Mode: mode, Unknown: unknown, Host: h, NFT: nft, now: time.Now,
		nagged: map[string]time.Time{}, seen: map[string]map[Pair]bool{},
		stats: Stats{Mode: mode, Unknown: unknown}}
}

// Stats returns a snapshot of the counters.
func (g *Guard) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stats
}

// Run keeps the rules current until ctx ends. It leaves them in place: they carry
// the isolation across a daemon restart and expire by themselves (Expiry).
//
// The daemon's side is read on its own goroutine because it can block for a minute
// while an environment starts; board addresses must keep being followed meanwhile.
func (g *Guard) Run(ctx context.Context) {
	go every(ctx, hostEvery, func() { g.ReadHost(ctx) })
	go every(ctx, reportEvery, func() { g.Report(ctx) })
	every(ctx, leaseEvery, func() { g.Sync(ctx) })
}

func every(ctx context.Context, d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		f()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReadHost refreshes the environments, their addresses and the boards.
func (g *Guard) ReadHost(ctx context.Context) {
	envs, boards := g.Host.Envs(), g.Host.Boards()
	g.mu.Lock()
	ip := map[string]string{}
	for _, e := range g.envs {
		ip[e.ID] = e.IP
	}
	g.mu.Unlock()
	out, lost := envs[:0:0], map[string]time.Time{}
	for _, e := range envs {
		if e.IP = ip[e.ID]; e.IP == "" {
			a, err := g.Host.EnvIP(ctx, e.ID)
			if err != nil || a == "" {
				lost[e.ID] = g.now()
				g.nag("env "+e.ID, "ERROR: no address for the container of reservation %s (%s, unit %s): the boards are held back from it for %s, then it is NOT isolated and its traffic is allowed: %v",
					e.Reservation, e.Owner, e.Unit, addrGrace, err)
				continue
			}
			e.IP = a
		}
		out = append(out, e)
	}
	g.mu.Lock()
	for id := range lost {
		if since, ok := g.lost[id]; ok {
			lost[id] = since
		}
	}
	g.envs, g.boards, g.lost, g.ready = out, boards, lost, true
	g.mu.Unlock()
}

// Sync reads the stations and updates the rules when anything changed, or when they
// are due for renewal.
func (g *Guard) Sync(ctx context.Context) {
	stations, claims := g.Host.Stations(), g.Host.Claims()
	g.mu.Lock()
	if !g.ready {
		g.mu.Unlock()
		return // an earlier daemon's rules stay until we know better
	}
	active := map[string]bool{}
	for _, e := range g.envs {
		active[e.Reservation] = true
	}
	for ip, res := range claims {
		if !active[res] {
			delete(claims, ip) // a claim ends with its reservation
		}
	}
	owners := Owners(g.boards, stations, claims)
	plan := Make(g.envs, owners)
	plan.Bridge = g.Bridge
	for _, since := range g.lost {
		if g.now().Sub(since) >= addrGrace {
			plan.Bridge = ""
		}
	}
	g.owners = owners
	first := g.applied == nil
	due := first || !reflect.DeepEqual(*g.applied, plan) || g.now().Sub(g.renewed) >= Expiry/4
	g.mu.Unlock()
	if !due {
		return
	}
	script := Update(plan)
	if first {
		g.Report(ctx) // what was turned away while no daemon ran; the table is recreated next
		script = Ruleset(g.Iface, g.Mode, g.Unknown, plan)
	}
	out, err := g.NFT(ctx, script, "-f", "-")
	if ctx.Err() != nil {
		return
	}
	g.mu.Lock()
	wasUp := g.stats.Up
	g.stats.Up = err == nil
	if err != nil {
		g.stats.Failures++
		g.applied = nil // recreate the table: it may be gone
	} else {
		g.applied, g.renewed = &plan, g.now()
		delete(g.nagged, "apply")
	}
	g.mu.Unlock()
	if err != nil {
		g.nag("apply", "ERROR: rules not updated; within %s reservations are NOT isolated and all their traffic is allowed: %v: %s",
			Expiry, err, strings.TrimSpace(out))
	} else if !wasUp {
		log.Printf("dutnet: rules in place on %s (mode %s, unknown stations: %s): %d containers, %d stations",
			g.Iface, g.Mode, g.Unknown, len(plan.Guarded), len(owners))
	}
}

// Report logs each container/station pair the rules refused, held back, or that
// involved an unknown station, once per expiry of the kernel's record (10 min), and tells the
// reservation's holder about a refusal.
func (g *Guard) Report(ctx context.Context) {
	for _, set := range []string{"refused", "unknown", "early"} {
		out, err := g.NFT(ctx, "", "-j", "list", "set", "ip", Table, set)
		if err != nil {
			continue // no table (yet); Sync reports a table it cannot make
		}
		pairs, err := parseSet(out)
		if err != nil {
			g.nag("report", "ERROR: cannot read what was refused: %v", err)
			continue
		}
		g.mu.Lock()
		if !g.ready {
			g.mu.Unlock()
			return
		}
		old, cur := g.seen[set], map[Pair]bool{}
		var fresh []Pair
		for _, p := range pairs {
			cur[p] = true
			if !old[p] {
				fresh = append(fresh, p)
			}
		}
		g.seen[set] = cur
		switch set {
		case "refused":
			g.stats.Refused += len(fresh)
		case "unknown":
			g.stats.Strange += len(fresh)
		case "early":
			g.stats.Early += len(fresh)
		}
		type line struct{ res, text string }
		var lines []line
		for _, p := range fresh {
			res, text := g.describeLocked(set, p)
			lines = append(lines, line{res, text})
		}
		g.mu.Unlock()
		for _, l := range lines {
			log.Printf("dutnet: %s", l.text)
			if l.res != "" && set != "early" && (set == "refused" || g.Unknown == UnknownDeny) && g.Mode == ModeEnforce {
				g.Host.Note(l.res, l.text)
			}
		}
	}
}

// describeLocked words one report. It returns the reservation it concerns, "" when
// the container is gone.
func (g *Guard) describeLocked(set string, p Pair) (reservation, text string) {
	who := "a container that has since ended (" + p.Src + ")"
	for _, e := range g.envs {
		if e.IP == p.Src {
			reservation = e.Reservation
			who = fmt.Sprintf("reservation %s (%s, unit %s)", e.Reservation, e.Owner, e.Unit)
		}
	}
	if set == "early" {
		verdict := "held back"
		if g.Mode == ModeObserve {
			verdict = "would hold back"
		}
		if reservation == "" {
			who = "a container no reservation is known for (" + p.Src + ")"
		}
		return reservation, fmt.Sprintf("%s %s -> %s: the container had only just started", verdict, who, p.Dst)
	}
	if set == "unknown" {
		verdict := "allowed"
		if g.Unknown == UnknownDeny {
			verdict = "BLOCKED"
			if g.Mode == ModeObserve {
				verdict = "would be blocked"
			}
		}
		return reservation, fmt.Sprintf("%s %s -> %s: no unit is known to have that address. If it is the reservation's own board (e.g. on a random MAC), claim it: POST /reservation/ID/wifi {\"ip\": %q}; for a board whose USB serial is not its MAC, add --board-mac SERIAL=MAC",
			verdict, who, p.Dst, p.Dst)
	}
	verdict := "REFUSED"
	if g.Mode == ModeObserve {
		verdict = "would refuse"
	}
	o := g.owners[p.Dst]
	whose := "no longer known"
	switch {
	case len(o.Units) > 0:
		whose = "board " + strings.Join(o.Units, "/")
		held := map[string]bool{}
		for _, e := range g.envs {
			for _, u := range o.Units {
				if e.Unit == u {
					held[fmt.Sprintf("held by reservation %s (%s)", e.Reservation, e.Owner)] = true
				}
			}
		}
		if len(held) == 0 {
			whose += ", which nobody holds"
		} else {
			var hs []string
			for h := range held {
				hs = append(hs, h)
			}
			sort.Strings(hs)
			whose += ", " + strings.Join(hs, ", ")
		}
	case o.Reservation != "":
		whose = "a station claimed by reservation " + o.Reservation
	}
	return reservation, fmt.Sprintf("%s %s -> %s: that address is %s. A reservation reaches only its own boards", verdict, who, p.Dst, whose)
}

// nag logs an error when it starts and then every nagEvery while it lasts.
func (g *Guard) nag(key, format string, args ...any) {
	g.mu.Lock()
	last, ok := g.nagged[key]
	if ok && g.now().Sub(last) < nagEvery {
		g.mu.Unlock()
		return
	}
	g.nagged[key] = g.now()
	g.mu.Unlock()
	log.Printf("dutnet: "+format, args...)
}

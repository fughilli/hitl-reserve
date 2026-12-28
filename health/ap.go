package health

// The provisioning AP's health: a rig-level check, not a unit's.
//
// Train 1223-302 lost all 19 of one rig's reservations because the rig's AP
// stopped admitting its DUTs: every board was on USB and passed its probe, but
// none could join Wi-Fi. Other stations still joined meanwhile (a P4's C6 and
// randomized, locally administered MACs), so "did anything join" is not the
// question; "did the DUTs we handed out join" is. No unit is broken in that
// state, so no unit is suspended; the rig is. While the AP is down, a request
// that only units needing the AP could serve fails at once as rig-down (see
// engine), and the AP's state shows in /status, /health and /metrics.
//
// Two signals, both passive (nothing is sent to a DUT or to the air):
//
//   - the interface: `iw dev IFACE info` must succeed and say "type AP". A
//     missing interface or one no longer in AP mode fails. A missing iw binary
//     is not a failure: the AP is then not judged at all (logged once).
//   - demand without supply: every CI grant of a unit that needs the AP is
//     demand (dev grants are not: see engine.noteAPGrantLocked),
//     keyed by the granted DUTs' own MACs (an ESP32's USB serial is its base
//     MAC; its Wi-Fi MACs are base+0..3). A grant is met once one of those MACs
//     shows as an authorized station that joined after the grant (`iw dev IFACE
//     station dump`: authorized "yes", "connected time" seconds ago). Grants
//     with no known MAC (a board behind a USB bridge) are not counted, and any
//     known DUT joining after a grant also meets it (the AP admitted DUTs). When
//     MinDemand grants at least Grace old (flash, boot and join take minutes)
//     are all unmet, the sample fails.
//
// Samples go through the same Thresholds as unit probes (SuspendAfter failing
// samples in a row, or the flap rule, mark the AP down; ResumeAfter passes bring
// it back), so one odd sample changes nothing. When the failure is unmet demand,
// only a known DUT MAC joining after the failure began passes a sample (an
// interface failure passes on the next clean read). Since the rig serves no
// AP-dependent request while down, no new demand arrives to re-test it, so a
// down AP with no evidence either way for Window is released ("lapsed"): the
// next grants re-test it, and a still-dead AP goes down again.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/wifi"
)

// ProbeAP is the AP check's probe kind (api.UnitHealth.Probe).
const ProbeAP = "ap"

// AP check defaults. A HITL test flashes the DUT and provisions it in its first
// minute or two; four minutes of grace keeps a slow flash from counting as
// unmet. Three unmet reservations is well past chance (on the fleet nearly every
// test on an AP unit joins the AP) and well short of the 19 a dead AP cost.
const (
	DefaultAPWindow    = 30 * time.Minute
	DefaultAPGrace     = 4 * time.Minute
	DefaultAPMinDemand = 3
)

// joinSlack absorbs the 1 s resolution of "connected time".
const joinSlack = 2 * time.Second

// APSample is one look at the AP.
type APSample struct {
	// NoTool: the AP could not be read because a tool is missing (no verdict;
	// never a failure).
	NoTool string
	// Err: the interface could not be read, or is not an AP.
	Err error
	// Authorized is the number of authorized stations.
	Authorized int
	// Joins maps each authorized station's MAC (lower case, colons) to when it
	// associated.
	Joins map[string]time.Time
}

type apGrant struct {
	at   time.Time
	macs []string
	met  bool
}

// APWatch folds samples and grants into the AP's health record. It is not safe
// for concurrent use: the engine calls it under its lock, with its clock.
type APWatch struct {
	Iface string
	Th    Thresholds
	// Window bounds how far back grants count, and how long a failing AP with
	// no evidence stays down before it lapses.
	Window time.Duration
	// Grace is how long after its grant a reservation's DUT has to join.
	Grace time.Duration
	// MinDemand unmet reservations fail a sample.
	MinDemand int
	// Alive, when set, says whether grant id's client is still there (its
	// reservation heartbeats). An unmet grant whose client went silent is not
	// demand: a cancelled CI job leaves its granted DUTs unprovisioned, and
	// counting those read a healthy AP as down (rig-2 12-26 21:12Z and 12-27
	// 02:17Z, rig-5 12-27 02:22Z). nil counts every grant.
	Alive func(id string) bool

	rec Record
	// demandFail: the last failed sample was unmet demand (not the interface),
	// so only a known DUT joining clears it.
	demandFail bool
	grants     map[string]*apGrant // reservation id -> grant
}

// NewAPWatch returns a watch with the defaults.
func NewAPWatch(iface string, th Thresholds) *APWatch {
	return &APWatch{Iface: iface, Th: th, Window: DefaultAPWindow, Grace: DefaultAPGrace, MinDemand: DefaultAPMinDemand}
}

// Record is the AP's current record.
func (w *APWatch) Record() Record { return w.rec }

// Down reports whether the AP is down (its record suspended).
func (w *APWatch) Down() bool { return w.rec.State == api.HealthSuspended }

// Withdraw drops reservation id's grant: its client went away (the lease
// expired), so its DUTs not joining says nothing about the AP. A grant already
// met stays met (it is dropped too; it no longer matters).
func (w *APWatch) Withdraw(id string) {
	delete(w.grants, id)
}

// Granted notes demand: reservation id was granted, at t, units needing the AP
// whose DUTs join with these MACs (see DUTMACs). No MACs = not counted.
func (w *APWatch) Granted(id string, t time.Time, macs []string) {
	if len(macs) == 0 {
		return
	}
	if w.grants == nil {
		w.grants = map[string]*apGrant{}
	}
	if _, ok := w.grants[id]; !ok {
		w.grants[id] = &apGrant{at: t, macs: macs}
	}
}

// DUTMACs returns the Wi-Fi MACs a board with this USB serial joins with: an
// ESP32's USB-Serial-JTAG serial is its base MAC, and its station, softAP and
// other interface MACs are base+0..3. nil when the serial is not a universally
// administered MAC (a bridge chip's serial, a phone).
func DUTMACs(serial string) []string {
	hw, err := net.ParseMAC(strings.TrimSpace(serial))
	if err != nil || len(hw) != 6 || hw[0]&0x02 != 0 {
		return nil
	}
	var base uint64
	for _, b := range hw {
		base = base<<8 | uint64(b)
	}
	out := make([]string, 0, 4)
	for i := uint64(0); i < 4; i++ {
		v := base + i
		out = append(out, fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x",
			byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v)))
	}
	return out
}

func joinedAfter(joins map[string]time.Time, macs []string, t time.Time) bool {
	for _, m := range macs {
		if at, ok := joins[m]; ok && at.After(t.Add(-joinSlack)) {
			return true
		}
	}
	return false
}

// scan prunes old grants, marks the ones s meets, and returns the unmet ones
// past Grace (oldest first). A grant is met by its own DUT joining after it, or
// by any known DUT joining after it (the AP admitted a DUT since, so it is not
// why that one stayed out).
func (w *APWatch) scan(s APSample, known []string, now time.Time) []*apGrant {
	var newestDUT time.Time
	for _, m := range w.evidenceMACs(known) {
		if at, ok := s.Joins[m]; ok && at.After(newestDUT) {
			newestDUT = at
		}
	}
	var out []*apGrant
	for id, g := range w.grants {
		if now.Sub(g.at) > w.Window {
			delete(w.grants, id)
			continue
		}
		if !g.met && (newestDUT.After(g.at.Add(-joinSlack)) || joinedAfter(s.Joins, g.macs, g.at)) {
			g.met = true
		}
		if !g.met && now.Sub(g.at) >= w.Grace && (w.Alive == nil || w.Alive(id)) {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out
}

// Observe folds one sample in at now. known are the MACs of every DUT that
// needs the AP (any of them joining after a demand failure began is evidence
// the AP admits DUTs again). lapsed is true when this call released a failing
// AP for lack of evidence (see the package comment).
func (w *APWatch) Observe(s APSample, known []string, now time.Time) (rec Record, lapsed bool) {
	if s.NoTool != "" {
		return w.rec, false
	}
	if s.Err != nil {
		w.scan(APSample{}, nil, now) // prune
		w.demandFail = false
		w.rec = w.Th.Observe(w.rec, ProbeAP, fmt.Errorf("AP %s: %v", w.Iface, s.Err), now)
		return w.rec, false
	}
	unmet := w.scan(s, known, now)
	failing := w.rec.State == api.HealthSuspect || w.rec.State == api.HealthSuspended
	switch {
	case len(unmet) >= max(w.MinDemand, 1):
		err := fmt.Errorf("AP %s: none of the DUTs of %d reservations of units that need the AP has joined (granted %s or more ago, the first %s ago); %d other stations authorized",
			w.Iface, len(unmet), w.Grace, now.Sub(unmet[0].at).Round(time.Second), s.Authorized)
		w.demandFail = true
		w.rec = w.Th.Observe(w.rec, ProbeAP, err, now)
	case !failing || !w.demandFail:
		// Healthy, or the failure was the interface and it reads fine now.
		w.rec = w.Th.Observe(w.rec, ProbeAP, nil, now)
	case joinedAfter(s.Joins, w.evidenceMACs(known), w.rec.Since):
		// A DUT joined after the failure began: the AP admits DUTs again.
		w.rec = w.Th.Observe(w.rec, ProbeAP, nil, now)
	case now.Sub(w.rec.LastProbeAt) >= w.Window:
		w.rec = Record{State: api.HealthOK, Probe: ProbeAP, Since: now, LastProbeAt: now,
			Probes: w.rec.Probes, Failures: w.rec.Failures}
		w.demandFail = false
		return w.rec, true
	}
	return w.rec, false
}

// evidenceMACs is known plus the MACs of every grant still in the window.
func (w *APWatch) evidenceMACs(known []string) []string {
	out := append([]string(nil), known...)
	for _, g := range w.grants {
		out = append(out, g.macs...)
	}
	return out
}

// SampleAP reads the AP through run (which runs `iw ARGS...` and returns its
// stdout): the interface's type, then its authorized stations. A missing iw
// binary yields NoTool, never Err.
func SampleAP(ctx context.Context, iface string, run func(ctx context.Context, args ...string) (string, error), now time.Time) APSample {
	info, err := run(ctx, "dev", iface, "info")
	if err != nil {
		if missingTool(err) {
			return APSample{NoTool: fmt.Sprintf("iw: %v", err)}
		}
		return APSample{Err: fmt.Errorf("iw dev %s info: %v", iface, err)}
	}
	if typ := apType(info); typ != "AP" {
		if typ == "" {
			typ = "unknown"
		}
		return APSample{Err: fmt.Errorf("interface is in %s mode, not AP", typ)}
	}
	dump, err := run(ctx, "dev", iface, "station", "dump")
	if err != nil {
		if missingTool(err) {
			return APSample{NoTool: fmt.Sprintf("iw: %v", err)}
		}
		return APSample{Err: fmt.Errorf("iw dev %s station dump: %v", iface, err)}
	}
	s := APSample{Joins: map[string]time.Time{}}
	for _, st := range wifi.ParseStationDump(dump) {
		if st.Raw["authorized"] != "yes" {
			continue
		}
		s.Authorized++
		if st.ConnectedSecs != nil {
			s.Joins[strings.ToLower(st.MAC)] = now.Add(-time.Duration(*st.ConnectedSecs) * time.Second)
		}
	}
	return s
}

// missingTool reports whether err means the tool itself could not be run.
func missingTool(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission)
}

// apType is the "type" line of `iw dev IFACE info`.
func apType(info string) string {
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "type "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

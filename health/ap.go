package health

// The provisioning AP's health: a rig-level check, not a unit's.
//
// Train 1223-302 lost all 19 of one rig's reservations because the rig's AP had
// stopped authenticating DUTs: every board was on USB and passed its probe, but
// none could join Wi-Fi. No unit is broken in that state, so no unit is
// suspended; the rig is. While the AP is down, a request that only units needing
// the AP could serve fails at once as rig-down (see engine), and the AP's state
// shows in /status, /health and /metrics.
//
// Two signals, both passive (nothing is sent to a DUT or to the air):
//
//   - the interface: `iw dev IFACE info` must succeed and say "type AP". A
//     missing interface or one no longer in AP mode fails at once.
//   - demand without supply: the AP has nothing to say while no DUT tries to
//     join, so a verdict needs demand. Every grant of a unit that needs the AP
//     (the engine passes them in) is demand; an authorized station that
//     associated after a grant (from `iw dev IFACE station dump`: authorized
//     "yes", joined "connected time" seconds ago) meets it. When MinDemand
//     reservations granted at least Grace ago (flash, boot and join take
//     minutes) are all still unmet, the sample fails. A station that stays
//     associated from before does not meet demand, so an AP that keeps old
//     stations but refuses new ones is still caught.
//
// Samples go through the same Thresholds as unit probes (SuspendAfter failing
// samples in a row, or the flap rule, mark the AP down; ResumeAfter passes bring
// it back), so one odd sample changes nothing. A sample with no verdict (no
// unmet demand, nothing new associated) leaves an AP failing on demand as it
// is: a station associating after the failure began is what passes it (an
// interface failure passes on the next clean read). Since the rig serves no
// AP-dependent request while down, no new demand arrives to re-test it, so a
// down AP with no evidence either way for Window is released ("lapsed"): the
// next grants re-test it, and a still-dead AP goes down again.

import (
	"context"
	"fmt"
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

// APSample is one look at the AP.
type APSample struct {
	// Err: the interface could not be read, or is not an AP.
	Err error
	// Authorized is the number of authorized stations.
	Authorized int
	// NewestAssoc is when the most recently joined authorized station associated
	// (zero when none is authorized).
	NewestAssoc time.Time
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

	rec       Record
	lastAssoc time.Time
	// demandFail: the last failed sample was unmet demand (not the interface),
	// so only a station joining clears it.
	demandFail bool
	grants     map[string]time.Time // reservation id -> grant time
}

// NewAPWatch returns a watch with the defaults.
func NewAPWatch(iface string, th Thresholds) *APWatch {
	return &APWatch{Iface: iface, Th: th, Window: DefaultAPWindow, Grace: DefaultAPGrace, MinDemand: DefaultAPMinDemand}
}

// Record is the AP's current record.
func (w *APWatch) Record() Record { return w.rec }

// Down reports whether the AP is down (its record suspended).
func (w *APWatch) Down() bool { return w.rec.State == api.HealthSuspended }

// Granted notes demand: reservation id was granted a unit that needs the AP at t.
func (w *APWatch) Granted(id string, t time.Time) {
	if w.grants == nil {
		w.grants = map[string]time.Time{}
	}
	if _, ok := w.grants[id]; !ok {
		w.grants[id] = t
	}
}

// unmet returns the grant times (oldest first) that are past Grace and that no
// association has met.
func (w *APWatch) unmet(now time.Time) []time.Time {
	var out []time.Time
	for id, t := range w.grants {
		if now.Sub(t) > w.Window {
			delete(w.grants, id)
			continue
		}
		if t.After(w.lastAssoc) && now.Sub(t) >= w.Grace {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// Observe folds one sample in at now. lapsed is true when this call released a
// failing AP for lack of evidence (see the package comment).
func (w *APWatch) Observe(s APSample, now time.Time) (rec Record, lapsed bool) {
	if s.Err != nil {
		w.unmet(now) // prune
		w.demandFail = false
		w.rec = w.Th.Observe(w.rec, ProbeAP, fmt.Errorf("AP %s: %v", w.Iface, s.Err), now)
		return w.rec, false
	}
	if s.NewestAssoc.After(w.lastAssoc) {
		w.lastAssoc = s.NewestAssoc
	}
	unmet := w.unmet(now)
	failing := w.rec.State == api.HealthSuspect || w.rec.State == api.HealthSuspended
	switch {
	case len(unmet) >= max(w.MinDemand, 1):
		since := "this daemon started"
		if !w.lastAssoc.IsZero() {
			since = w.lastAssoc.UTC().Format(time.RFC3339)
		}
		err := fmt.Errorf("AP %s: no station has joined since %s, although %d reservations of units that need the AP were granted %s or more ago (the first %s ago); %d stations authorized",
			w.Iface, since, len(unmet), w.Grace, now.Sub(unmet[0]).Round(time.Second), s.Authorized)
		w.demandFail = true
		w.rec = w.Th.Observe(w.rec, ProbeAP, err, now)
	case !failing || !w.demandFail:
		// Healthy, or the failure was the interface and it reads fine now.
		w.rec = w.Th.Observe(w.rec, ProbeAP, nil, now)
	case w.lastAssoc.After(w.rec.Since):
		// A station joined after the failure began: the AP authenticates again.
		w.rec = w.Th.Observe(w.rec, ProbeAP, nil, now)
	case now.Sub(w.rec.LastProbeAt) >= w.Window:
		w.rec = Record{State: api.HealthOK, Probe: ProbeAP, Since: now, LastProbeAt: now,
			Probes: w.rec.Probes, Failures: w.rec.Failures}
		return w.rec, true
	}
	return w.rec, false
}

// SampleAP reads the AP through run (which runs `iw ARGS...` and returns its
// stdout): the interface's type, then its authorized stations.
func SampleAP(ctx context.Context, iface string, run func(ctx context.Context, args ...string) (string, error), now time.Time) APSample {
	info, err := run(ctx, "dev", iface, "info")
	if err != nil {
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
		return APSample{Err: fmt.Errorf("iw dev %s station dump: %v", iface, err)}
	}
	var s APSample
	for _, st := range wifi.ParseStationDump(dump) {
		if st.Raw["authorized"] != "yes" {
			continue
		}
		s.Authorized++
		if st.ConnectedSecs == nil {
			continue
		}
		if at := now.Add(-time.Duration(*st.ConnectedSecs) * time.Second); at.After(s.NewestAssoc) {
			s.NewestAssoc = at
		}
	}
	return s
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

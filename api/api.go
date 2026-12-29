// Package api defines the wire types shared by the reservation daemon
// (hitl-reserved) and the client CLI (hitl). It is deliberately dependency-free
// (stdlib only) so any project can import it to talk to a reservation host.
//
// # Model
//
// A reservation HOST (one machine running hitl-reserved) offers one or more
// reservable UNITS. A unit is the atomic thing a client reserves; it is composed
// of one or more COMPONENTS — individual pieces of hardware wired to the host:
//
//   - a single USB-attached board (e.g. an ESP32-C6 dev board) is a unit with one
//     USB component;
//   - a network-attached device (e.g. a Raspberry Pi player reached over the LAN)
//     is a unit with one network component;
//   - a bundle of physically-connected hardware (e.g. an ESP32-C6 wired to a
//     HackRF One SDR) is a unit with several components, reserved together.
//
// Each unit advertises CAPABILITIES (the union of its components' capabilities
// plus any it gains from bound shared resources). Clients target a unit three
// ways: by name (pin to one exact unit), by unit type (any free unit of a type),
// or by required capabilities (any free unit whose capabilities are a superset).
//
// SHARED RESOURCES are host-level instruments multiplexed across units rather
// than exclusively held — e.g. one logic analyzer whose channels tap several
// units' signals, brokered so concurrent reservations serialize on the single
// device. A unit binds slices of a shared resource; the daemon advertises the
// binding as capabilities and brokers access over a generic endpoint.
package api

import (
	"encoding/json"
	"strings"
	"time"
)

// State is the lifecycle of a reservation.
type State string

const (
	// StateQueued: waiting behind others; not yet allocated a unit.
	StateQueued State = "queued"
	// StateActive: holds a unit; the runner has brought its environment up.
	StateActive State = "active"
	// StateReleased: released by the holder or expired; terminal.
	StateReleased State = "released"
)

// ReserveRequest enqueues a new reservation. The three targeting fields are
// checked most-specific first: Unit (an exact unit), then UnitType (any unit of a
// type), then RequireCaps (any unit whose capabilities are a superset). They
// combine: e.g. UnitType+RequireCaps means "a unit of this type that also has
// these capabilities".
type ReserveRequest struct {
	// Owner is a free-form identifier for logs/status (e.g. an agent or issue id).
	Owner string `json:"owner"`
	// OwnerEmail is the verified identity of the human behind the reservation (e.g.
	// an SSO/directory email). Unlike the free-form Owner label it is meant to be an
	// attributable identity. Optional: when empty a deployment may best-effort resolve
	// it (e.g. from the client's tailnet identity) on the daemon side.
	OwnerEmail string `json:"owner_email,omitempty"`
	// Actor records whether the reservation was made by a person at a keyboard
	// ("human") or by an automated agent acting on that person's behalf ("agent") —
	// both carry the same OwnerEmail, so this is the only thing distinguishing them.
	// Empty is treated as "human".
	Actor string `json:"actor,omitempty"`
	// IdentitySource is populated by the daemon, never trusted from the client: it
	// records how OwnerEmail was established — "tailscale" (verified from the caller's
	// tailnet identity), "asserted" (taken from the request without independent proof,
	// e.g. an agent on tagged infrastructure), or "" (none). Any client-supplied value
	// is overwritten.
	IdentitySource string `json:"identity_source,omitempty"`
	// SSHPublicKey is the OpenSSH public key authorized on the unit's environment
	// while this reservation is active (e.g. "ssh-ed25519 AAAA… agent").
	SSHPublicKey string `json:"ssh_public_key"`
	// Unit pins the reservation to a specific unit by name (see UnitStatus.Name).
	// Empty means "any matching unit". An explicit name may target a pin-only unit.
	Unit string `json:"unit,omitempty"`
	// UnitType pins the reservation to any free unit of this type (see
	// UnitStatus.Type). Like Unit (and unlike RequireCaps) it is an explicit
	// hardware target, so it may land on a pin-only unit.
	UnitType string `json:"unit_type,omitempty"`
	// RequireCaps restricts the reservation to a unit whose advertised Capabilities
	// are a superset of these. On its own it means "any free unit with these
	// capabilities"; it selects among best-fitting units (fewest extra
	// capabilities) but never a pin-only unit — reaching one needs Unit or UnitType.
	RequireCaps []string `json:"require_caps,omitempty"`
	// Priority is the reservation's scheduling class (see PriorityMergeQueue,
	// PriorityPRCI, PriorityDev). Empty or unknown means PriorityDev, so a client
	// that predates priorities (or a human at a keyboard) lands in the dev class. A
	// daemon that predates priorities ignores the field and stays plain FIFO.
	Priority string `json:"priority,omitempty"`
	// Shape, if set, asks for several units at once (see Shape); Unit, UnitType and
	// RequireCaps must then be empty. Nil means one unit chosen by the fields above.
	// A daemon that predates shapes ignores it and grants ONE unit, so a shaped
	// client checks Reservation.Units on activation.
	Shape *Shape `json:"shape,omitempty"`
	// EstimateKey names the work for duration estimates (e.g. the test target),
	// so holds of the same test inform each other. Optional.
	EstimateKey string `json:"estimate_key,omitempty"`
}

// Shape is a multi-unit request: every member is granted at once, or none is
// (no partial holds). See docs/design/colocated-scheduling.md.
type Shape struct {
	// Members are the unit specs, each repeated Count times (Count 0 = 1). The
	// daemon assigns distinct units to all of them.
	Members []ShapeMember `json:"members"`
	// Colocation, if set, requires every assigned unit to share one colocation
	// domain (see Status.Domains).
	Colocation *Colocation `json:"colocation,omitempty"`
	// ExpectedSeconds is the client's estimate of the hold, used until the daemon
	// has history for the EstimateKey. Optional.
	ExpectedSeconds int `json:"expected_seconds,omitempty"`
}

// ShapeMember is one member spec of a Shape, with the same meaning as the single
// unit fields of ReserveRequest.
type ShapeMember struct {
	Unit        string   `json:"unit,omitempty"`
	UnitType    string   `json:"unit_type,omitempty"`
	RequireCaps []string `json:"require_caps,omitempty"`
	Count       int      `json:"count,omitempty"`
}

// Colocation constrains where a shape's units may come from.
type Colocation struct {
	// Within is a domain KIND (e.g. "rf": all units share one domain of kind rf)
	// or a domain NAME (all units are in that domain). "" or "any" = no constraint.
	Within string `json:"within"`
}

// Size is the number of units a shape asks for (each member's Count, min 1).
func (s *Shape) Size() int {
	if s == nil {
		return 1
	}
	n := 0
	for _, m := range s.Members {
		if m.Count > 1 {
			n += m.Count
		} else {
			n++
		}
	}
	return n
}

// Scheduling classes, highest first. Classes only reorder the QUEUE: an active
// reservation is not preempted, whatever arrives behind it (the one exception is
// the daemon's opt-in --dev-hold-limit for dev holds). Lower classes AGE:
// a reservation of class C is ordered as though it had arrived AgingOffset(C)
// later than it did, so a higher class can overtake it only by arriving within
// that window — after it, the older reservation is ahead of every newcomer and
// cannot starve.
const (
	// PriorityMergeQueue: merge-critical CI — merge-queue (merge_group) runs and the
	// post-merge run on main. Nothing ages ahead of it.
	PriorityMergeQueue = "merge-queue"
	// PriorityPRCI: ordinary PR CI (and periodic CI runs).
	PriorityPRCI = "pr-ci"
	// PriorityDev: interactive / agent development reservations (the default).
	PriorityDev = "dev"
)

// PriorityClasses lists the scheduling classes, highest first.
var PriorityClasses = []string{PriorityMergeQueue, PriorityPRCI, PriorityDev}

// NormalizePriority maps a client-supplied class (or a common alias) to its
// canonical name. Empty or unrecognized values map to PriorityDev; ok reports
// whether the input was recognized (an empty input counts as recognized).
func NormalizePriority(s string) (class string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "merge-queue", "merge_queue", "mergequeue", "merge_group", "merge-group", "mq", "main", "post-merge":
		return PriorityMergeQueue, true
	case "pr-ci", "pr_ci", "prci", "ci", "pr", "pull_request", "periodic":
		return PriorityPRCI, true
	case "dev", "agent", "human", "":
		return PriorityDev, true
	default:
		return PriorityDev, false
	}
}

// Queue-blocking reasons reported in Reservation.Blocked.
const (
	// BlockedCordoned: the host is in maintenance mode; nothing activates until it is
	// uncordoned. Waiting here makes no progress.
	BlockedCordoned = "cordoned"
	// BlockedNoUnit: no unit on the host can ever serve this request (e.g. the pinned
	// unit or every unit of the requested type has been unplugged).
	BlockedNoUnit = "no-unit"
	// BlockedSuspended: every unit that could serve this request is down by the
	// host's own health checks: suspended (see UnitHealth), or needing the host's
	// provisioning AP while it is down (Status.AP). The daemon fails such a
	// reservation at once (state released, Message "rig-down: ..." naming the
	// units, their reasons and since when) rather than letting it wait.
	BlockedSuspended = "suspended"
	// BlockedHot: the host is too hot to start work (Status.Thermal). The
	// reservation keeps its place and may move to another host; if the host stays
	// hot past its limit (Status.Thermal.RigDownAt) it fails as rig-down.
	BlockedHot = "hot"
)

// Unit health states (see UnitHealth). Only HealthOK units are granted.
const (
	// HealthOK: the last probe passed (or the unit has nothing to probe).
	HealthOK = "ok"
	// HealthSuspect: the unit's last probe failed, fewer than the host's
	// suspend threshold in a row. Not granted, but not yet suspended: one passing
	// probe returns it to service.
	HealthSuspect = "suspect"
	// HealthSuspended: the unit failed its probe the host's suspend threshold of
	// times in a row. Never granted; a request only it could serve fails as
	// rig-down. It returns to service after the resume threshold of passes in a row.
	HealthSuspended = "suspended"
)

// UnitHealth is what a host's own probes last concluded about a unit (or one of
// its components). A unit's health is its worst component's.
type UnitHealth struct {
	State string `json:"state"` // HealthOK | HealthSuspect | HealthSuspended
	// Component is the failing component (a unit's health only).
	Component string `json:"component,omitempty"`
	// Probe is the check that ran: "adb", "usb", "usb-location", "ios",
	// "network", or "" when nothing about the component can be probed.
	Probe string `json:"probe,omitempty"`
	// Reason is the last failing probe's error ("" when ok).
	Reason string `json:"reason,omitempty"`
	// Since is when the current state began: the first failure of a failing
	// streak (suspect, suspended), or the recovery (ok).
	Since *time.Time `json:"since,omitempty"`
	// SuspendedAt is when the failing streak reached the suspend threshold.
	SuspendedAt *time.Time `json:"suspended_at,omitempty"`
	// FailStreak / PassStreak are the consecutive failures / passes so far.
	FailStreak int `json:"fail_streak,omitempty"`
	PassStreak int `json:"pass_streak,omitempty"`
	// LastProbeAt is when the component was last probed (nil = never: the unit
	// has been held since the daemon started, or nothing is probeable).
	LastProbeAt *time.Time `json:"last_probe_at,omitempty"`
}

// HealthEvent is one health state change (GET /health keeps the recent ones).
type HealthEvent struct {
	Time      time.Time `json:"time"`
	Component string    `json:"component"`
	Units     []string  `json:"units,omitempty"` // the units the component belongs to
	From      string    `json:"from"`
	To        string    `json:"to"`
	Reason    string    `json:"reason,omitempty"`
}

// HealthReport is GET /health: the host's probe configuration, every probed
// component's health, and the recent state changes (newest last).
type HealthReport struct {
	Host           string                `json:"host"`
	Enabled        bool                  `json:"enabled"`
	SuspendAfter   int                   `json:"suspend_after"` // consecutive failures to suspend
	ResumeAfter    int                   `json:"resume_after"`  // consecutive passes to resume
	Components     map[string]UnitHealth `json:"components"`
	SuspendedUnits []string              `json:"suspended_units,omitempty"`
	// AP is the provisioning AP's health (see Status.AP); its state changes are
	// in Events as component "ap:IFACE".
	AP *UnitHealth `json:"ap,omitempty"`
	// Thermal is the host's temperature guard (see Status.Thermal); its state
	// changes are in Events as component "host:thermal".
	Thermal *HostThermal  `json:"thermal,omitempty"`
	Events  []HealthEvent `json:"events,omitempty"`
}

// Host thermal states (HostThermal.State).
const (
	// ThermalOK: below WarnC.
	ThermalOK = "ok"
	// ThermalWarm: at or above WarnC (a warning; work still starts).
	ThermalWarm = "warm"
	// ThermalHot: reached HotC; nothing starts until the host is below ResumeC.
	// Waiters keep their place (Blocked "hot", free to move to another host); only
	// a host still hot after its limit fails them as rig-down.
	ThermalHot = "hot"
	// ThermalUnreadable: no temperature sensor could be read. Shown, never taken
	// for cool or hot: work still starts, but nobody should trust the host's
	// temperature until it reads again.
	ThermalUnreadable = "unreadable"
)

// HostThermal is the host's temperature guard: the hottest of its thermal
// sensors against the warn / hot / resume thresholds.
type HostThermal struct {
	State   string  `json:"state"`
	TempC   float64 `json:"temp_c,omitempty"` // last reading (hottest sensor); 0 while unreadable
	Sensor  string  `json:"sensor,omitempty"` // which sensor that was
	WarnC   float64 `json:"warn_c"`
	HotC    float64 `json:"hot_c"`
	ResumeC float64 `json:"resume_c"`
	PeakC   float64 `json:"peak_c,omitempty"` // hottest reading since the daemon started
	// RigDownAt is when a host that stays hot starts failing queued and new
	// requests as rig-down (set only while hot).
	RigDownAt *time.Time `json:"rig_down_at,omitempty"`
	Since     time.Time  `json:"since"`           // when State last changed
	Read      time.Time  `json:"read,omitempty"`  // last successful reading
	Error     string     `json:"error,omitempty"` // why the last reading failed
}

// Endpoint is where the holder connects once active. The reservation flow is
// transport-agnostic: the client reads Host/Port/User out of the response and
// never assumes a fixed port, so distinct units publishing distinct ports need no
// client changes.
type Endpoint struct {
	Host string `json:"host"` // reach the host (e.g. its tailnet name)
	Port int    `json:"port"` // published sshd port for this unit's environment
	User string `json:"user"` // login user inside the environment
}

// Note is one timestamped entry in a reservation's scratchpad — a free-form line
// an agent or user appends to record what it is doing while it holds the unit.
type Note struct {
	Time   time.Time `json:"time"`
	Author string    `json:"author,omitempty"`
	Text   string    `json:"text"`
}

// Reservation is the full server-side view of one reservation.
type Reservation struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	// OwnerEmail is the verified identity of the human behind the reservation (see
	// ReserveRequest.OwnerEmail). Empty when none was supplied or resolved.
	OwnerEmail string `json:"owner_email,omitempty"`
	// Actor is "human" or "agent" (see ReserveRequest.Actor). Empty is treated as
	// "human".
	Actor string `json:"actor,omitempty"`
	// IdentitySource records how OwnerEmail was established: "tailscale" (verified),
	// "asserted" (client-supplied, unverified), or "" (none). See
	// ReserveRequest.IdentitySource.
	IdentitySource string `json:"identity_source,omitempty"`
	State          State  `json:"state"`
	// Position is 0 once active. While queued it is 1 + the number of queued
	// reservations ahead of this one (in scheduling order) that compete for at least
	// one of the same units, so 1 means "next in line for my units".
	Position int `json:"position"`
	// Priority is the effective scheduling class (see PriorityMergeQueue …). Always
	// set by a priority-aware daemon, so its presence tells a client the daemon also
	// reports the queue-progress fields below.
	Priority string `json:"priority,omitempty"`
	// EtaSeconds estimates, while queued, how long until this reservation activates:
	// a list-scheduling simulation over the competing units' remaining hold times and
	// the waiters ahead, using each unit type's recent mean hold. Nil when active or
	// when no estimate is possible (see Blocked). An estimate only — a higher class
	// arriving later can still move ahead (within its aging window).
	EtaSeconds *int `json:"eta_seconds,omitempty"`
	// ProgressAt is the last time the queue made progress for this waiter: its
	// Position dropped, or one of the units it can use was freed / attached. Starts
	// at CreatedAt. Never advances while the host is cordoned.
	ProgressAt *time.Time `json:"progress_at,omitempty"`
	// SinceProgressSeconds is now − ProgressAt by the DAEMON's clock (so a client
	// with a skewed clock can still judge a stall). 0 when active.
	SinceProgressSeconds int `json:"since_progress_seconds,omitempty"`
	// Blocked names why a queued reservation cannot currently progress at all
	// (BlockedCordoned, BlockedNoUnit), or "" when it is simply waiting its turn.
	Blocked   string     `json:"blocked,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"` // lease deadline
	Endpoint  *Endpoint  `json:"endpoint,omitempty"`   // set once active
	// Unit is the unit this reservation landed on (set once active).
	Unit string `json:"unit,omitempty"`
	// UnitType mirrors the landed unit's type (informational).
	UnitType string `json:"unit_type,omitempty"`
	// Units, Endpoints and UnitTypes list every unit of a shaped reservation, in
	// member order (members expanded by Count), once active. Unit, Endpoint and
	// UnitType above are member 0. Omitted for a single-unit reservation.
	Units     []string   `json:"units,omitempty"`
	Endpoints []Endpoint `json:"endpoints,omitempty"`
	UnitTypes []string   `json:"unit_types,omitempty"`
	// Size is the number of units the reservation asks for (omitted when 1).
	Size int `json:"size,omitempty"`
	// Message carries human-readable context (e.g. why released).
	Message string `json:"message,omitempty"`
	// Scratchpad is an ordered log of notes (oldest first) the holder appends to
	// describe its activity on the unit.
	Scratchpad []Note `json:"scratchpad,omitempty"`
	// Annotations are free-form key→value pairs a deployment attaches to a
	// reservation (e.g. a URL to an external view). Keys are deployment-defined; the
	// daemon stores and surfaces them without interpreting any particular key.
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ComponentStatus is one component's slice of a unit's status.
type ComponentStatus struct {
	Name         string   `json:"name"`
	Type         string   `json:"type,omitempty"`
	Kind         string   `json:"kind,omitempty"`         // "usb" | "network" | ...
	Capabilities []string `json:"capabilities,omitempty"` // from the resource type + extras
	// Board identity, read live from sysfs at the time of the query (USB components
	// whose device resolves to an attached board): DevicePath is the catalog's host
	// device path, Port the physical USB port id (e.g. "8-1"), Serial the attached
	// board's USB serial. MatchSerial / SerialPinned: the component only accepts the
	// board with that serial (a reservation fails if another one is attached).
	DevicePath   string `json:"device_path,omitempty"`
	Port         string `json:"port,omitempty"`
	Serial       string `json:"serial,omitempty"`
	MatchSerial  string `json:"match_serial,omitempty"`
	SerialPinned bool   `json:"serial_pinned,omitempty"`
	// Health is this component's probe state (nil when health checks are off or
	// it has never been probed).
	Health *UnitHealth `json:"health,omitempty"`
}

// UnitStatus is one reservable unit's slice of a host's Status.
type UnitStatus struct {
	Name         string            `json:"name"`
	Type         string            `json:"type,omitempty"`
	Kind         string            `json:"kind,omitempty"`         // "usb" | "network" | "composite"
	PinOnly      bool              `json:"pin_only,omitempty"`     // reachable only by an explicit Unit/UnitType target
	Capabilities []string          `json:"capabilities,omitempty"` // union (components + shared-resource bindings)
	Components   []ComponentStatus `json:"components,omitempty"`
	// SerialPinned is true when any component pins a board serial (MatchSerial).
	SerialPinned bool         `json:"serial_pinned,omitempty"`
	Active       *Reservation `json:"active"` // this unit's holder, or null if free
	// BlockedBy names the active unit holding a component this unit shares (so this
	// unit can't start until it releases); empty when the unit is free or active.
	BlockedBy string `json:"blocked_by,omitempty"`
	// Domains are the colocation domains the unit belongs to, its declared ones plus
	// every ancestor (see Status.Domains), sorted. Omitted by a daemon without a
	// domain registry.
	Domains []string `json:"domains,omitempty"`
	// Health is the unit's health (its worst component's); nil when the host runs
	// no health checks. A unit whose Health.State is not HealthOK is never granted.
	Health *UnitHealth `json:"health,omitempty"`
}

// DomainInfo describes one colocation domain: a named set of units that share a
// physical environment (a rig's access point, a conducted RF matrix, a rack). A
// multi-unit reservation can require all of its units to share one domain of a
// kind (see docs/design/colocated-scheduling.md).
type DomainInfo struct {
	// Kind is the domain's class, matched by a colocation constraint: e.g. "rf"
	// (one radio environment), "rf-conducted", "rack", "site".
	Kind string `json:"kind"`
	// Parent is the enclosing domain ("" for a root). A unit in a domain is also in
	// every ancestor.
	Parent string `json:"parent,omitempty"`
	// Owner is the host that plans multi-unit reservations spanning this domain when
	// its units live on several hosts ("" = the lexically first member host).
	Owner string `json:"owner,omitempty"`
	// Comment is a free-form note.
	Comment string `json:"comment,omitempty"`
	// Paths is free-form metadata a holder may read (attenuation ranges, antenna
	// wiring). The scheduler never interprets it.
	Paths json.RawMessage `json:"paths,omitempty"`
}

// SharedResourceInfo advertises a host-level shared resource (an instrument
// multiplexed across units, not exclusively reserved) so clients can select a
// host by the resources it offers. Attributes is broker-defined free-form JSON
// (e.g. a logic analyzer reports its driver, protocols, and mapped channels).
type SharedResourceInfo struct {
	Name       string         `json:"name"`
	Kind       string         `json:"kind"`    // e.g. "logic-analyzer"
	Present    bool           `json:"present"` // true when the instrument is live
	Attributes map[string]any `json:"attributes,omitempty"`
}

// ProvisioningNetwork advertises a network a client can onboard a device-under-test
// onto without any out-of-band credentials — e.g. a host that runs a WiFi access
// point which DUTs are provisioned onto (over BLE/Improv or similar) so the host
// can then reach them. Advertised in Status; nil when the host runs none. The
// credential is returned deliberately: the reservation transport (a trusted
// network) is the security boundary, so a holder needs the PSK to drive
// provisioning, the same posture as the reservation SSH key.
type ProvisioningNetwork struct {
	SSID string `json:"ssid"`
	PSK  string `json:"psk,omitempty"`
}

// Status is the daemon's overall view of a host.
type Status struct {
	Host         string               `json:"host"`                   // host name
	Workspace    string               `json:"workspace,omitempty"`    // logical fleet/repo grouping (observability)
	Units        []UnitStatus         `json:"units"`                  // every reservable unit and its holder
	Shared       []SharedResourceInfo `json:"shared,omitempty"`       // host-level shared resources
	Provisioning *ProvisioningNetwork `json:"provisioning,omitempty"` // onboarding network the host advertises, if any
	LeaseSeconds int                  `json:"lease_seconds"`          // heartbeat lease window
	FreeUnits    int                  `json:"free_units"`             // units immediately available (healthy, unheld)
	// SuspendedUnits names the units the host's health checks have suspended
	// (each unit's Health says why and since when). Never granted.
	SuspendedUnits []string `json:"suspended_units,omitempty"`
	// AP is the host's provisioning Wi-Fi AP's health (Component = its
	// interface, Probe "ap"); nil when the host does not check it. State
	// HealthSuspended means the AP is down: no unit is suspended, but a request
	// only units needing the AP could serve fails as rig-down.
	AP *UnitHealth `json:"ap,omitempty"`
	// Thermal is the host's own temperature guard; nil when it is off. State
	// ThermalHot means the host is too hot to start work: requests wait (Blocked
	// "hot") until it has cooled below ResumeC, and fail as rig-down only if it stays
	// hot past RigDownAt. Running reservations finish.
	Thermal     *HostThermal `json:"thermal,omitempty"`
	QueueLength int          `json:"queue_length"` // waiters not yet assigned a unit
	// MaxConcurrent is the host-wide cap on concurrently-active reservations (0 =
	// unlimited); MaxConcurrentPerClass the per-unit-class (unit type) caps layered
	// under it. Informational, so a client can tell "queued behind a cap" from
	// "queued behind busy units".
	MaxConcurrent         int            `json:"max_concurrent,omitempty"`
	MaxConcurrentPerClass map[string]int `json:"max_concurrent_per_class,omitempty"`
	// Limits is the full live-limits view (values, where they came from, the flag
	// defaults and live usage). MaxConcurrent/MaxConcurrentPerClass mirror it for
	// older clients. Omitted by a daemon that predates runtime limits.
	Limits *Limits `json:"limits,omitempty"`
	// QueueByClass counts queued reservations per scheduling class (every class is
	// present, possibly 0). PriorityAgingSeconds is each class's aging offset. Both
	// are omitted by a daemon that predates priorities.
	QueueByClass         map[string]int `json:"queue_by_class,omitempty"`
	PriorityAgingSeconds map[string]int `json:"priority_aging_seconds,omitempty"`
	// Cordoned is true when the host is in maintenance mode: no queued reservation
	// will activate until it is uncordoned (existing active ones keep running).
	Cordoned bool `json:"cordoned,omitempty"`
	// Draining is true while cordoned with active reservations still running (i.e.
	// cordoned but not yet fully drained). Once drained it is false.
	Draining bool `json:"draining,omitempty"`
	// Domains is the colocation-domain registry this host knows (name -> info),
	// fleet-wide, so a client can tell which units on which hosts share a domain.
	Domains map[string]DomainInfo `json:"domains,omitempty"`
	// ScarceCaps are the capabilities this host treats as scarce: held by few
	// units (default at most 3), or forced by the catalog. A scheduler keeps
	// scarce units free for work that needs them.
	ScarceCaps []string `json:"scarce_caps,omitempty"`
	// Features lists the request features this daemon understands, so a client can
	// tell before reserving (an older daemon ignores unknown request fields and would
	// grant a plain reservation): "shape" (shaped multi-unit requests), "quote"
	// (POST /quote and GET /schedule, planner not off).
	Features []string `json:"features,omitempty"`
}

// Maintenance is the cordon/drain state returned by the maintenance endpoints.
type Maintenance struct {
	Cordoned bool `json:"cordoned"` // host is in maintenance mode
	Active   int  `json:"active"`   // reservations still active (draining)
	Queued   int  `json:"queued"`   // reservations waiting (held, not activating while cordoned)
	Drained  bool `json:"drained"`  // cordoned && active == 0
	// Set when the daemon opened this window itself because the host went down while it ran
	// (--crash-cordon): when, and what its self-release waits for (or why it won't).
	HostWentDown string `json:"host_went_down,omitempty"`
	AutoRelease  string `json:"auto_release,omitempty"`
}

// ClassQueue is one scheduling class's slice of a QueueSummary.
type ClassQueue struct {
	Class             string `json:"class"`
	Queued            int    `json:"queued"`
	OldestWaitSeconds int    `json:"oldest_wait_seconds"` // 0 when nothing is queued
	AgingSeconds      int    `json:"aging_seconds"`       // ordered as if it arrived this much later
}

// TypeQueue is one unit type's slice of a QueueSummary: what a NEW reservation of
// that type would face right now.
type TypeQueue struct {
	Type  string `json:"type"`
	Units int    `json:"units"`
	Free  int    `json:"free"`
	// Queued counts queued reservations that could land on a unit of this type.
	Queued int `json:"queued"`
	// HoldEstimateSeconds is the recent mean time a reservation holds a unit of this
	// type (the ETA model's input).
	HoldEstimateSeconds int `json:"hold_estimate_seconds"`
	// EtaNewSeconds estimates, per scheduling class, how long a reservation of that
	// class for this type would wait if enqueued now. Omitted while cordoned.
	EtaNewSeconds map[string]int `json:"eta_new_seconds,omitempty"`
	// RetryAfterSeconds is the back-off hint for a DEV reservation: 0 means go ahead
	// and reserve; otherwise check again after this long instead of enqueueing (see
	// the README's back-off convention).
	RetryAfterSeconds int `json:"retry_after_seconds"`
}

// QueueSummary is GET /queue: a cheap, reservation-free view of the host's queue
// (depth per class, ETA per unit type) for clients deciding whether to enqueue.
type QueueSummary struct {
	Host        string       `json:"host"`
	Workspace   string       `json:"workspace,omitempty"`
	Time        time.Time    `json:"time"`
	Cordoned    bool         `json:"cordoned,omitempty"`
	QueueLength int          `json:"queue_length"`
	Classes     []ClassQueue `json:"classes"`
	Types       []TypeQueue  `json:"types"`
}

// Error is the JSON error envelope for non-2xx responses.
type Error struct {
	Error string `json:"error"`
}

// --- planner exports (GET /schedule, POST /quote) ------------------------------

// ScheduleSlot is one reservation in the plan: running (holding its units now) or
// queued with a planned slot. Units lists the units in member order (empty when the
// planner found no slot, e.g. a lapsed waiter).
type ScheduleSlot struct {
	ID          string    `json:"id"`
	Owner       string    `json:"owner"`
	Priority    string    `json:"priority,omitempty"`
	Shape       string    `json:"shape"`
	EstimateKey string    `json:"estimate_key,omitempty"`
	Units       []string  `json:"units,omitempty"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	// EstimateSeconds is the hold the plan assumes (p75 of the key's recent holds,
	// else the client's expected_seconds, else the unit type's mean hold).
	EstimateSeconds float64 `json:"estimate_seconds"`
	Running         bool    `json:"running"`
	// Binding: the slot is reserved (others plan around it). A queued request's slot
	// becomes binding once it has waited reserve_after; younger ones' slots are ETAs.
	Binding bool `json:"binding"`
	// Backfilled: starts before a request ahead of it in queue order, in a hole that
	// delays nobody's binding slot.
	Backfilled bool `json:"backfilled"`
	// WaitedSeconds is how long a queued request has waited so far.
	WaitedSeconds float64 `json:"waited_seconds,omitempty"`
}

// ScheduleUnit is one unit row of the schedule, with its colocation domains.
type ScheduleUnit struct {
	Name    string   `json:"name"`
	Type    string   `json:"type,omitempty"`
	Domains []string `json:"domains,omitempty"`
}

// Schedule is GET /schedule: the planner's current plan for this host. Slots are
// running reservations first, then queued ones in planning order.
type Schedule struct {
	Host         string         `json:"host"`
	Mode         string         `json:"mode"`
	GeneratedAt  time.Time      `json:"generated_at"`
	ReserveAfter float64        `json:"reserve_after_seconds"`
	Units        []ScheduleUnit `json:"units"`
	Slots        []ScheduleSlot `json:"slots"`
}

// Quote is POST /quote: when the planner would start a request (a ReserveRequest
// body) if it were queued now, without queuing it. Feasible=false (with Reason) means
// this host could never satisfy it.
type Quote struct {
	Host            string     `json:"host"`
	Feasible        bool       `json:"feasible"`
	Reason          string     `json:"reason,omitempty"`
	Start           *time.Time `json:"start,omitempty"`
	StartSeconds    *float64   `json:"start_seconds,omitempty"`
	Units           []string   `json:"units,omitempty"`
	EstimateSeconds float64    `json:"estimate_seconds,omitempty"`
}

// Limit sources (Limits.Source).
const (
	LimitsSourceFlags = "flags" // the daemon's --max-concurrent* flags
	LimitsSourceAdmin = "admin" // set at runtime via PUT /admin/limits (persisted)
)

// LimitsRequest is the body of PUT /admin/limits. A nil MaxConcurrent keeps the
// host cap (0 = unlimited). PerClass entries merge into the live caps: N > 0 sets
// a class cap, 0 removes it; with Replace, PerClass replaces the whole map.
type LimitsRequest struct {
	MaxConcurrent *int           `json:"max_concurrent,omitempty"`
	PerClass      map[string]int `json:"per_class,omitempty"`
	Replace       bool           `json:"replace,omitempty"`
	Reason        string         `json:"reason,omitempty"`
}

// Limits is the live concurrency-limit view (GET /limits, /status.limits).
type Limits struct {
	MaxConcurrent int             `json:"max_concurrent"`
	PerClass      map[string]int  `json:"per_class"`
	Source        string          `json:"source"`
	SetAt         *time.Time      `json:"set_at,omitempty"`
	SetBy         string          `json:"set_by,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	Defaults      *LimitsDefaults `json:"defaults,omitempty"`
	Usage         LimitsUsage     `json:"usage"`
	// Suggested is the automatic cap computed from rig health (advisory: shown,
	// never applied). Omitted when the daemon runs with --autocap=off or has no
	// sample yet.
	Suggested *SuggestedLimits `json:"suggested,omitempty"`
}

// LimitsDefaults are the flag values (what DELETE /admin/limits returns to).
type LimitsDefaults struct {
	MaxConcurrent int            `json:"max_concurrent"`
	PerClass      map[string]int `json:"per_class"`
}

// LimitsUsage is what the limits are measured against right now.
type LimitsUsage struct {
	ActiveUnits        int            `json:"active_units"`
	ActiveReservations int            `json:"active_reservations"`
	ActiveByClass      map[string]int `json:"active_by_class"`
	UnitsByClass       map[string]int `json:"units_by_class"`
	Queued             int            `json:"queued"`
	// QueuedByClass counts waiters by requested unit type ("any" = no type pinned).
	QueuedByClass map[string]int `json:"queued_by_class"`
}

// SuggestedLimits is the automatic cap the daemon computes from measured rig health
// (GET /limits "suggested", package autocap). In Mode "advisory" it is only shown:
// the live cap (Limits.MaxConcurrent) never changes because of it.
type SuggestedLimits struct {
	Mode          string `json:"mode"`           // "advisory"
	MaxConcurrent int    `json:"max_concurrent"` // the suggested host cap, after hysteresis
	Target        int    `json:"target"`         // where the evidence points right now
	Live          int    `json:"live"`           // the live cap it was computed against (0 = unlimited)
	Units         int    `json:"units"`          // units the host could serve
	// ComputedAt is the last sample's time; ChangedAt when MaxConcurrent last moved.
	ComputedAt time.Time `json:"computed_at"`
	ChangedAt  time.Time `json:"changed_at,omitempty"`
	// Reasons explain the number, one line each: the deciding reason first, then
	// every signal's verdict.
	Reasons []string        `json:"reasons"`
	Signals []SuggestSignal `json:"signals"`
	Levels  []SuggestLevel  `json:"levels"`
	// CapBoundFrac is the share of (decayed) busy time with work queued that the cap,
	// not the unit count, held back.
	CapBoundFrac float64 `json:"cap_bound_frac"`
	Samples      uint64  `json:"samples"`
}

// SuggestSignal is one health signal's verdict across concurrency levels.
type SuggestSignal struct {
	Name    string `json:"name"`              // usb-power, usb-dropout, holder-lost, airtime, memory, cpu
	Status  string `json:"status"`            // ok | stress | watch (report-only, over threshold) | no-data
	Ceiling int    `json:"ceiling,omitempty"` // the highest level this signal allows (0 = no limit)
	Detail  string `json:"detail"`
}

// SuggestLevel is the evidence at one concurrency level (active units).
type SuggestLevel struct {
	Active    int      `json:"active"`
	BusyHours float64  `json:"busy_hours"`         // decayed time spent at this level
	Judged    bool     `json:"judged"`             // enough time to judge it
	Stressed  []string `json:"stressed,omitempty"` // deciding signals over threshold here
	Watch     []string `json:"watch,omitempty"`    // report-only signals over threshold here
}

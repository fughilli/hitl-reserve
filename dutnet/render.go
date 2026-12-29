package dutnet

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Table is the nftables table (family ip) the rules live in; nothing else uses it.
const Table = "hitl_dutnet"

// Modes and unknown-station policies.
const (
	ModeOff     = "off"
	ModeObserve = "observe" // log what would be refused, refuse nothing
	ModeEnforce = "enforce"

	UnknownAllow = "allow"
	UnknownDeny  = "deny"
)

// Expiry is how long the rules bind a container after the last renewal. Longer than
// a daemon restart in a redeploy (35-75 s on the rigs), so a restart leaves the
// isolation up; short enough that a daemon that stays down frees everything soon.
var Expiry = 2 * time.Minute // a var for the tests

// Ruleset renders the whole table, replacing any earlier one, as one nft
// transaction. The sets "refused", "unknown" and "early" record who was turned away,
// reached a station nobody owns, or tried a station before the daemon knew the
// container, for the daemon to log.
//
// A refused connection is answered (ICMP administratively prohibited), so it fails
// at once with "No route to host" instead of a long timeout. An unknown one under
// UnknownDeny is dropped: a board that got its address a moment ago is unknown until
// the next lease read, and the retried SYN then gets through. The same goes for a
// container the daemon has not read yet.
func Ruleset(iface, mode, unknown string, p Plan) string {
	refuse, stranger, early := "reject with icmp admin-prohibited", "accept", "drop"
	if unknown == UnknownDeny {
		stranger = "drop"
	}
	if mode == ModeObserve {
		refuse, stranger, early = "accept", "accept", "accept"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "add table ip %[1]s\ndelete table ip %[1]s\n", Table)
	fmt.Fprintf(&b, `table ip %[1]s {
	set guarded { type ipv4_addr; flags timeout; }
	set bridges { type ifname; flags timeout; }
	set own { type ipv4_addr . ipv4_addr; }
	set taken { type ipv4_addr . ipv4_addr; }
	set refused { type ipv4_addr . ipv4_addr; size 4096; flags dynamic,timeout; timeout 10m; }
	set unknown { type ipv4_addr . ipv4_addr; size 4096; flags dynamic,timeout; timeout 10m; }
	set early { type ipv4_addr . ipv4_addr; size 4096; flags dynamic,timeout; timeout 10m; }
	chain forward {
		type filter hook forward priority filter - 10; policy accept;
		oifname %[2]q ip saddr @guarded goto boards
		oifname %[2]q iifname @bridges goto hold
	}
	chain hold {
		update @early { ip saddr . ip daddr }
		%[5]s
	}
	chain boards {
		ip saddr . ip daddr @own accept
		ip saddr . ip daddr @taken goto refuse
		update @unknown { ip saddr . ip daddr }
		%[3]s
	}
	chain refuse {
		update @refused { ip saddr . ip daddr }
		%[4]s
	}
}
`, Table, iface, stranger, refuse, early)
	b.WriteString(elements(p))
	return b.String()
}

// Update renders a transaction that swaps the sets' contents in an existing table.
func Update(p Plan) string {
	var b strings.Builder
	for _, s := range []string{"guarded", "bridges", "own", "taken"} {
		fmt.Fprintf(&b, "flush set ip %s %s\n", Table, s)
	}
	b.WriteString(elements(p))
	return b.String()
}

func elements(p Plan) string {
	var b strings.Builder
	add := func(set string, elems []string) {
		if len(elems) > 0 {
			fmt.Fprintf(&b, "add element ip %s %s { %s }\n", Table, set, strings.Join(elems, ", "))
		}
	}
	guarded := make([]string, len(p.Guarded))
	for i, ip := range p.Guarded {
		guarded[i] = fmt.Sprintf("%s timeout %ds", ip, int(Expiry.Seconds()))
	}
	pairs := func(ps []Pair) []string {
		out := make([]string, len(ps))
		for i, q := range ps {
			out[i] = q.Src + " . " + q.Dst
		}
		return out
	}
	add("guarded", guarded)
	if p.Bridge != "" {
		// A little less than guarded: when the daemon stays away, the containers it knew
		// must not be held back for a moment as the two expire.
		add("bridges", []string{fmt.Sprintf("%q timeout %ds", p.Bridge, int(Expiry.Seconds())-5)})
	}
	add("own", pairs(p.Own))
	add("taken", pairs(p.Taken))
	return b.String()
}

// parseSet reads the pairs in `nft -j list set ip hitl_dutnet NAME`.
func parseSet(out string) ([]Pair, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("nft set listing: %w", err)
	}
	type concat struct {
		Concat []string `json:"concat"`
	}
	var ps []Pair
	for _, n := range doc.Nftables {
		if n.Set == nil {
			continue
		}
		for _, raw := range n.Set.Elem {
			// With a timeout the value is wrapped: {"elem": {"val": {"concat": [..]}, ..}}.
			var w struct {
				Elem struct {
					Val concat `json:"val"`
				} `json:"elem"`
				concat
			}
			if err := json.Unmarshal(raw, &w); err != nil {
				return nil, fmt.Errorf("nft set element %s: %w", raw, err)
			}
			c := w.Concat
			if len(c) == 0 {
				c = w.Elem.Val.Concat
			}
			if len(c) != 2 {
				return nil, fmt.Errorf("nft set element %s: want an address pair", raw)
			}
			ps = append(ps, Pair{c[0], c[1]})
		}
	}
	return ps, nil
}

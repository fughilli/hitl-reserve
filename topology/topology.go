// Package topology is the colocation-domain registry: which units share a
// physical environment (a rig's access point, a conducted RF matrix, a rack, a
// site). Domains form a forest through Parent; a unit in a domain is in every
// ancestor too. A multi-unit reservation can require all of its units to share
// one domain of a kind (docs/design/colocated-scheduling.md).
//
// Domain names, parents and default domains may contain the placeholder {host},
// expanded to the daemon's host name, so one fleet-wide catalog can declare
// "ap:{host}" once and every rig gets its own AP domain.
package topology

import (
	"fmt"
	"sort"
	"strings"

	"github.com/fughilli/hitl-reserve/api"
)

// HostPlaceholder is replaced by the host name in domain names and parents.
const HostPlaceholder = "{host}"

// Tree maps a domain name to its description.
type Tree map[string]api.DomainInfo

// Expand returns a copy of t with {host} replaced by host in every name, parent
// and owner.
func (t Tree) Expand(host string) Tree {
	out := Tree{}
	for name, d := range t {
		d.Parent = ExpandName(d.Parent, host)
		d.Owner = ExpandName(d.Owner, host)
		out[ExpandName(name, host)] = d
	}
	return out
}

// ExpandName replaces {host} in s with host.
func ExpandName(s, host string) string {
	return strings.ReplaceAll(s, HostPlaceholder, host)
}

// ExpandNames applies ExpandName to each of names.
func ExpandNames(names []string, host string) []string {
	if names == nil {
		return nil
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = ExpandName(n, host)
	}
	return out
}

// Validate checks that every domain has a kind, every parent exists, and the
// parent links have no cycle.
func (t Tree) Validate() error {
	names := make([]string, 0, len(t))
	for n := range t {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := t[n]
		if n == "" {
			return fmt.Errorf("domain: empty name")
		}
		if d.Kind == "" {
			return fmt.Errorf("domain %q: kind is required", n)
		}
		if d.Parent != "" {
			if _, ok := t[d.Parent]; !ok {
				return fmt.Errorf("domain %q: unknown parent %q", n, d.Parent)
			}
		}
		seen := map[string]bool{n: true}
		for p := d.Parent; p != ""; p = t[p].Parent {
			if seen[p] {
				return fmt.Errorf("domain %q: parent cycle through %q", n, p)
			}
			seen[p] = true
		}
	}
	return nil
}

// Check reports an error for any of names that is not a domain of t.
func (t Tree) Check(names []string) error {
	for _, n := range names {
		if _, ok := t[n]; !ok {
			return fmt.Errorf("unknown domain %q", n)
		}
	}
	return nil
}

// Closure returns names plus all their ancestors, sorted and de-duplicated.
// Names t does not know are kept as they are (no ancestors).
func (t Tree) Closure(names []string) []string {
	set := map[string]bool{}
	for _, n := range names {
		for p := n; p != "" && !set[p]; p = t[p].Parent {
			set[p] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// OfKind returns the domains in names (after Closure) whose kind is kind.
func (t Tree) OfKind(names []string, kind string) []string {
	var out []string
	for _, n := range t.Closure(names) {
		if t[n].Kind == kind {
			out = append(out, n)
		}
	}
	return out
}

// Shared returns the domains every one of members (each a unit's declared
// domains) is in, after Closure, sorted. Empty when they share none.
func (t Tree) Shared(members ...[]string) []string {
	if len(members) == 0 {
		return nil
	}
	count := map[string]int{}
	for _, m := range members {
		for _, d := range t.Closure(m) {
			count[d]++
		}
	}
	var out []string
	for d, c := range count {
		if c == len(members) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// ScarceCaps returns the capabilities scarce on a host whose units advertise
// unitCaps (one slice per unit): a capability held by between 1 and maxUnits
// units, plus overrides set true, minus overrides set false. Sorted.
func ScarceCaps(unitCaps [][]string, maxUnits int, overrides map[string]bool) []string {
	count := map[string]int{}
	for _, caps := range unitCaps {
		seen := map[string]bool{}
		for _, c := range caps {
			if !seen[c] {
				seen[c] = true
				count[c]++
			}
		}
	}
	set := map[string]bool{}
	for c, n := range count {
		if n >= 1 && n <= maxUnits {
			set[c] = true
		}
	}
	for c, v := range overrides {
		if v {
			set[c] = true
		} else {
			delete(set, c)
		}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

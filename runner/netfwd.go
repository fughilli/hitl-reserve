package runner

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// netavarkHostportChain is the nat chain netavark (iptables driver) jumps from for
// every published host port. Each rule there carries the owning container's id:
//
//	-A NETAVARK-HOSTPORT-DNAT -p tcp -m tcp --dport 2223 -m comment --comment "dnat name: podman id: <cid>" -j NETAVARK-DN-<net>
//
// and the per-network chain it jumps to holds the DNAT itself:
//
//	-A NETAVARK-DN-<net> -p tcp -m tcp --dport 2223 -j DNAT --to-destination 10.88.6.148:22
const netavarkHostportChain = "NETAVARK-HOSTPORT-DNAT"

// findIptables picks the iptables binary: PATH first, then the NixOS system
// profile (the daemon's unit PATH does not include iptables on the rigs). "none"
// when neither exists, which disables purgeStaleForwards.
func findIptables() string {
	if p, err := exec.LookPath("iptables"); err == nil {
		return p
	}
	const nixos = "/run/current-system/sw/bin/iptables"
	if _, err := os.Stat(nixos); err == nil {
		return nixos
	}
	return "none"
}

// purgeStaleForwards removes netavark port forwards for host port `port` whose
// container no longer exists, before a new environment publishes that port.
//
// A unit's ssh port is sticky (one environment per unit at a time), so when Start
// runs no live container should own it. A forward left by a podman killed mid-run
// (see lifecycleCtx) DNATs the port to a dead container IP; netavark appends the
// new container's rule after it, so the stale one wins and every later holder of
// the unit gets "connection refused"/"timed out" on ssh. Best effort: errors are
// logged, never fatal; with the nftables driver the chain is absent and this is a
// no-op.
func (p *PodmanRunner) purgeStaleForwards(ctx context.Context, port int) {
	if p.cfg.Iptables == "" || p.cfg.Iptables == "none" || port <= 0 {
		return
	}
	rules, err := p.iptables(ctx, "-t", "nat", "-S", netavarkHostportChain)
	if err != nil {
		return // no netavark iptables chain (nftables driver, or no ports yet)
	}
	dport := strconv.Itoa(port)
	type jump struct {
		cid, target string
		spec        []string
	}
	var forPort []jump
	for _, line := range strings.Split(rules, "\n") {
		f := splitRule(line)
		if len(f) < 2 || f[0] != "-A" || f[1] != netavarkHostportChain || flagValue(f, "--dport") != dport {
			continue
		}
		forPort = append(forPort, jump{cid: podmanIDOf(f), target: flagValue(f, "-j"), spec: f[2:]})
	}
	if len(forPort) == 0 {
		return
	}
	out, err := p.podman(ctx, "ps", "-a", "-q", "--no-trunc")
	if err != nil {
		log.Printf("podman: stale-forward check for :%d skipped: %v", port, err)
		return
	}
	live := map[string]bool{}
	for _, id := range strings.Fields(out) {
		live[id] = true
	}
	var stale []jump
	for _, j := range forPort {
		if j.cid == "" || live[j.cid] {
			// Owned by a live container (or not attributable): leave the port alone;
			// podman run reports the conflict itself.
			log.Printf("podman: host port %d still forwarded to container %q; not purging", port, short(j.cid))
			return
		}
		stale = append(stale, j)
	}
	targets := map[string]string{}
	for _, j := range stale {
		if _, err := p.iptables(ctx, append([]string{"-w", "-t", "nat", "-D", netavarkHostportChain}, j.spec...)...); err != nil {
			log.Printf("podman: purge stale forward :%d (container %s gone): %v", port, short(j.cid), err)
			continue
		}
		log.Printf("podman: purged stale netavark forward for host port %d (container %s no longer exists)", port, short(j.cid))
		if strings.HasPrefix(j.target, "NETAVARK-") {
			targets[j.target] = j.target
		}
	}
	// The DNAT rules for this port in the per-network chains the stale jumps used.
	// Every forward for the port was stale, so every DNAT for it there is too.
	for _, chain := range sortedKeys(targets) {
		rules, err := p.iptables(ctx, "-t", "nat", "-S", chain)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(rules, "\n") {
			f := splitRule(line)
			if len(f) < 2 || f[0] != "-A" || f[1] != chain || flagValue(f, "--dport") != dport {
				continue
			}
			if _, err := p.iptables(ctx, append([]string{"-w", "-t", "nat", "-D", chain}, f[2:]...)...); err != nil {
				log.Printf("podman: purge stale DNAT :%d in %s: %v", port, chain, err)
				continue
			}
			log.Printf("podman: purged stale DNAT for host port %d in %s (-> %s)", port, chain, flagValue(f, "--to-destination"))
		}
	}
}

func (p *PodmanRunner) iptables(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, p.cfg.Iptables, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("iptables %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// splitRule splits one `iptables -S` line into argv, honouring double quotes (the
// --comment value has spaces).
func splitRule(line string) []string {
	var out []string
	var cur strings.Builder
	inQ, have := false, false
	for _, r := range strings.TrimSpace(line) {
		switch {
		case r == '"':
			inQ, have = !inQ, true
		case r == ' ' && !inQ:
			if have {
				out = append(out, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if have {
		out = append(out, cur.String())
	}
	return out
}

// flagValue returns the argument after the first occurrence of flag, or "".
func flagValue(f []string, flag string) string {
	for i := 0; i+1 < len(f); i++ {
		if f[i] == flag {
			return f[i+1]
		}
	}
	return ""
}

// podmanIDOf extracts the container id from netavark's "dnat name: podman id: <cid>"
// rule comment.
func podmanIDOf(f []string) string {
	c := flagValue(f, "--comment")
	const marker = "podman id: "
	if i := strings.Index(c, marker); i >= 0 {
		return strings.TrimSpace(c[i+len(marker):])
	}
	return ""
}

func short(cid string) string {
	if len(cid) > 12 {
		return cid[:12]
	}
	return cid
}

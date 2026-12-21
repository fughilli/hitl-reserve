package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The nat rules hitl-rig-1 held from 2026-12-21 21:20Z: container 8ec70baeaa65
// (reservation 1c1242fbb4460e31, its podman run SIGKILLed by the redeploy) was
// removed, but its forward for :2223 stayed, ahead of every later container's.
// 41ec5460a9c7 is a live environment on :2222.
const (
	staleCID = "8ec70baeaa656c84ca8d53ddc053c6123b3ba1200030b326c3a3eb548c20358d"
	liveCID  = "41ec5460a9c7aaf04d8a070ca4250588069c335674cfe9f983d16376d6f6ebda"
	dnChain  = "NETAVARK-DN-1D8721804F16F"
)

var rig1Hostport = `-N NETAVARK-HOSTPORT-DNAT
-A NETAVARK-HOSTPORT-DNAT -p tcp -m tcp --dport 2223 -m comment --comment "dnat name: podman id: ` + staleCID + `" -j ` + dnChain + `
-A NETAVARK-HOSTPORT-DNAT -p tcp -m tcp --dport 2222 -m comment --comment "dnat name: podman id: ` + liveCID + `" -j ` + dnChain + `
`

var rig1DN = `-N ` + dnChain + `
-A ` + dnChain + ` -p tcp -m tcp --dport 2223 -j DNAT --to-destination 10.88.6.148:22
-A ` + dnChain + ` -p tcp -m tcp --dport 2222 -j DNAT --to-destination 10.88.7.27:22
`

// fakeIptables logs each call as one line of bracketed argv (so a quoted comment
// shows up as ONE argument) and prints the canned chains for -S.
func fakeIptables(t *testing.T, dir string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "hostport.rules"), []byte(rig1Hostport), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dn.rules"), []byte(rig1DN), 0o644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "iptables")
	script := `#!/bin/sh
for a in "$@"; do printf '[%s]' "$a" >> ` + filepath.Join(dir, "ipt.log") + `; done
echo >> ` + filepath.Join(dir, "ipt.log") + `
case "$*" in
"-t nat -S NETAVARK-HOSTPORT-DNAT") cat ` + filepath.Join(dir, "hostport.rules") + ` ;;
"-t nat -S ` + dnChain + `") cat ` + filepath.Join(dir, "dn.rules") + ` ;;
*"-D"*) ;;
*) echo "iptables: No chain/target/match by that name." >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func iptLog(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "ipt.log"))
	return string(b)
}

func TestPurgeStaleForwardsRemovesDeadContainersRuleOnly(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", `[ "$1" = ps ] && echo `+liveCID+"\n")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Iptables: fakeIptables(t, dir)})

	p.purgeStaleForwards(context.Background(), 2223)

	got := iptLog(t, dir)
	wantJump := "[-w][-t][nat][-D][NETAVARK-HOSTPORT-DNAT][-p][tcp][-m][tcp][--dport][2223][-m][comment][--comment][dnat name: podman id: " + staleCID + "][-j][" + dnChain + "]"
	wantDNAT := "[-w][-t][nat][-D][" + dnChain + "][-p][tcp][-m][tcp][--dport][2223][-j][DNAT][--to-destination][10.88.6.148:22]"
	if !strings.Contains(got, wantJump) {
		t.Fatalf("the dead container's jump rule must be deleted verbatim:\n%s", got)
	}
	if !strings.Contains(got, wantDNAT) {
		t.Fatalf("its DNAT to the dead IP must be deleted:\n%s", got)
	}
	if strings.Contains(got, "[2222]") {
		t.Fatalf("the live environment's :2222 forward must not be touched:\n%s", got)
	}
}

func TestPurgeStaleForwardsLeavesLiveOwner(t *testing.T) {
	dir := t.TempDir()
	// The :2223 owner still exists: nothing is stale, nothing is deleted.
	podman := fakeBin(t, dir, "podman", `[ "$1" = ps ] && printf '%s\n%s\n' `+staleCID+" "+liveCID+"\n")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Iptables: fakeIptables(t, dir)})

	p.purgeStaleForwards(context.Background(), 2223)

	if got := iptLog(t, dir); strings.Contains(got, "[-D]") {
		t.Fatalf("a forward owned by a live container must stay:\n%s", got)
	}
}

func TestPurgeStaleForwardsNoRulesForPort(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", `[ "$1" = ps ] && echo `+liveCID+"\n")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Iptables: fakeIptables(t, dir)})

	p.purgeStaleForwards(context.Background(), 2230)

	if got := iptLog(t, dir); strings.Contains(got, "[-D]") {
		t.Fatalf("no forward for the port: nothing to delete:\n%s", got)
	}
	if strings.Contains(readLog(t, dir), "podman ps") {
		t.Fatal("no candidate rule: podman need not be asked")
	}
}

func TestPurgeStaleForwardsDisabled(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", "")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Iptables: "none"})
	p.purgeStaleForwards(context.Background(), 2223) // must not exec anything
	if l := readLog(t, dir); l != "" {
		t.Fatalf("disabled: no calls expected, got %s", l)
	}
}

// Regression (hitl-rig-1, 2026-12-21 21:20:02Z): the redeploy's SIGTERM cancelled
// the daemon ctx while a Start was inside `podman run`, and exec.CommandContext
// killed podman after netavark had installed the :2223 forward. Start must run the
// container lifecycle to completion even when its ctx is already cancelled.
func TestStartRunsPodmanToCompletionAfterShutdownCancel(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", "")
	sdrun := fakeBin(t, dir, "systemd-run", `
# systemd-run --scope execs the command in place: run it.
while [ "$1" != "--" ]; do shift; done; shift
exec "$@"
`)
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: filepath.Join(dir, "state"), SystemdRun: sdrun, Iptables: fakeIptables(t, dir), Host: "rig"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // SIGTERM arrived: the daemon's root ctx is done

	ep, err := p.Start(ctx, "1c1242fbb4460e31", "agent", "ssh-ed25519 AAAA k", Unit{Name: "c6-123170", SSHPort: 2223})
	if err != nil {
		t.Fatalf("a cancelled ctx must not abort the container lifecycle: %v", err)
	}
	if ep == nil || ep.Port != 2223 {
		t.Fatalf("endpoint = %+v", ep)
	}
	log := readLog(t, dir)
	if !strings.Contains(log, podman+" run -d --name hitl-1c1242fbb4460e31") {
		t.Fatalf("podman run must have executed to completion:\n%s", log)
	}
	// The stale-forward check ran before the port was published.
	if !strings.Contains(iptLog(t, dir), "[-S][NETAVARK-HOSTPORT-DNAT]") {
		t.Fatalf("Start must check the unit port for stale forwards first:\n%s", iptLog(t, dir))
	}
}

func TestStopRemovesAfterShutdownCancel(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", "")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Iptables: "none"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Stop(ctx, "abc"); err != nil {
		t.Fatalf("Stop with a cancelled ctx: %v", err)
	}
	if !strings.Contains(readLog(t, dir), "rm -f -t 5 hitl-abc") {
		t.Fatalf("podman rm must run: %s", readLog(t, dir))
	}
}

func TestSplitRuleQuotedComment(t *testing.T) {
	f := splitRule(`-A X -p tcp --dport 2223 -m comment --comment "dnat name: podman id: abc" -j Y`)
	if got := flagValue(f, "--comment"); got != "dnat name: podman id: abc" {
		t.Fatalf("comment = %q (%q)", got, f)
	}
	if podmanIDOf(f) != "abc" || flagValue(f, "-j") != "Y" || flagValue(f, "--dport") != "2223" {
		t.Fatalf("parse: %q", f)
	}
}

package health

// The ssh probe: a network DUT (a Raspberry Pi the rig reaches over its LAN) is
// checked from the rig over ssh, because a Pi that boots without its Wi-Fi
// firmware, or whose Bluetooth address no longer matches the catalog, is still
// "on the network" and would otherwise stay ok forever.
//
// On 2026-12-23 one ledmapper Pi came up after a rig power loss with no wlan0
// (its brcmfmac firmware download failed) and the other's BLE address differed
// from the catalog's HITL_DUT_BLE_MAC: improv_e2e was red for 9 hours while both
// units showed ok. The probe runs one short read-only script per DUT every few
// minutes (never touching the shared BLE adapter: the address is read from
// BlueZ's D-Bus property, no scan), and its result goes through the usual
// tracker: one failure withholds the unit, a streak suspends it (rig-down).
//
// What is checked is per unit type (--health-ssh-checks TYPE=CHECK,...):
//
//	wlan0        /sys/class/net/wlan0 exists
//	ble-mac      BlueZ hci0's Address equals the component's HITL_DUT_BLE_MAC
//	svc:NAME     systemd unit NAME is active
//	render-loop  "render loop disabled" is not in this boot's journal
//
// A type with no checks is not probed. A missing key file or ssh binary is not
// a failure: the component is then not probed (logged once).

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

// ProbeSSH is the ssh probe's kind.
const ProbeSSH = "ssh"

// Component env the ssh probe reads (the seeded network-DUT convention).
const (
	envDUTAddr    = "HITL_DUT_ADDR"
	envDUTSSHUser = "HITL_DUT_SSH_USER"
	envDUTSSHPort = "HITL_DUT_SSH_PORT"
	envDUTBLEMAC  = "HITL_DUT_BLE_MAC"
)

// Defaults for the ssh probe.
const (
	DefaultSSHEvery   = 2 * time.Minute
	DefaultSSHTimeout = 20 * time.Second
	// DefaultSSHChecks is what a led-mapper Pi must pass.
	DefaultSSHChecks = "led-mapper-pi=wlan0,ble-mac,svc:sbc-improv,svc:bluetooth,svc:sbc-led-driver,render-loop"
)

// renderDisabled is the player's log line when it gives up rendering.
const renderDisabled = "render loop disabled"

// SSHChecks is what the ssh probe verifies on one unit type.
type SSHChecks struct {
	WLAN0      bool
	BLEMAC     bool
	RenderLoop bool
	Services   []string
}

var serviceName = regexp.MustCompile(`^[A-Za-z0-9@._-]+$`)

// ParseSSHChecks parses "TYPE=CHECK,CHECK,..." (see the package comment).
func ParseSSHChecks(spec string) (string, SSHChecks, error) {
	typ, list, ok := strings.Cut(spec, "=")
	typ = strings.TrimSpace(typ)
	if !ok || typ == "" {
		return "", SSHChecks{}, fmt.Errorf("ssh checks %q: want TYPE=CHECK,...", spec)
	}
	var ch SSHChecks
	for _, c := range strings.Split(list, ",") {
		c = strings.TrimSpace(c)
		switch {
		case c == "":
		case c == "wlan0":
			ch.WLAN0 = true
		case c == "ble-mac":
			ch.BLEMAC = true
		case c == "render-loop":
			ch.RenderLoop = true
		case strings.HasPrefix(c, "svc:") && serviceName.MatchString(c[4:]):
			ch.Services = append(ch.Services, c[4:])
		default:
			return "", SSHChecks{}, fmt.Errorf("ssh checks %q: unknown check %q (want wlan0, ble-mac, render-loop or svc:NAME)", spec, c)
		}
	}
	return typ, ch, nil
}

// script is the read-only shell script that reports what ch needs, one
// key=value per line. It always exits 0: a non-zero ssh exit is the transport.
func (ch SSHChecks) script() string {
	var b strings.Builder
	if ch.WLAN0 {
		b.WriteString("if [ -e /sys/class/net/wlan0 ]; then echo wlan0=yes; else echo wlan0=no; fi\n")
	}
	if ch.BLEMAC {
		// BlueZ's adapter property: no HCI traffic, no scan.
		b.WriteString(`echo "bdaddr=$(timeout 5 busctl get-property org.bluez /org/bluez/hci0 org.bluez.Adapter1 Address 2>/dev/null | cut -d'"' -f2)"` + "\n")
	}
	for _, s := range ch.Services {
		fmt.Fprintf(&b, "echo \"svc.%s=$(systemctl is-active %s 2>/dev/null)\"\n", s, s)
	}
	if ch.RenderLoop {
		fmt.Fprintf(&b, "echo \"render_disabled=$(journalctl -b -o cat --no-pager 2>/dev/null | grep -c -F '%s')\"\n", renderDisabled)
	}
	b.WriteString("exit 0\n")
	return b.String()
}

// evaluate turns the script's output into the failures it shows (nil = pass).
func (ch SSHChecks) evaluate(out string, c runner.Component) []string {
	kv := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "="); ok {
			kv[k] = strings.TrimSpace(v)
		}
	}
	var bad []string
	if ch.WLAN0 && kv["wlan0"] != "yes" {
		bad = append(bad, "no wlan0 (Wi-Fi firmware not loaded?)")
	}
	if want := c.Env[envDUTBLEMAC]; ch.BLEMAC && want != "" {
		got := kv["bdaddr"]
		switch {
		case got == "":
			bad = append(bad, "no Bluetooth adapter address (BlueZ hci0 missing?)")
		case !runner.SameSerial(got, want):
			bad = append(bad, fmt.Sprintf("Bluetooth adapter is %s, catalog %s is %s", got, envDUTBLEMAC, want))
		}
	}
	for _, s := range ch.Services {
		if st := kv["svc."+s]; st != "active" {
			if st == "" {
				st = "unknown"
			}
			bad = append(bad, fmt.Sprintf("%s is %s", s, st))
		}
	}
	if ch.RenderLoop {
		if n := kv["render_disabled"]; n != "0" {
			if n == "" {
				bad = append(bad, "journal unreadable (render loop check)")
			} else {
				bad = append(bad, fmt.Sprintf("%q logged %s times this boot", renderDisabled, n))
			}
		}
	}
	return bad
}

// sshTarget is the user, host and port a network component is reached at.
func sshTarget(c runner.Component) (user, host, port string) {
	addr := c.Address
	if addr == "" {
		addr = c.Env[envDUTAddr]
	}
	host, port = addr, ""
	if h, p, err := net.SplitHostPort(addr); err == nil {
		host, port = h, p
	}
	if v := c.Env[envDUTSSHPort]; v != "" {
		port = v
	}
	if port == "" {
		port = "22"
	}
	user = c.Env[envDUTSSHUser]
	if user == "" {
		user = "root"
	}
	return user, host, port
}

// sshDue reports whether c's ssh probe is due at now (every SSHEvery), and
// marks it run.
func (p *Prober) sshDue(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.lastSSH == nil {
		p.lastSSH = map[string]time.Time{}
	}
	every := p.SSHEvery
	if every <= 0 {
		every = DefaultSSHEvery
	}
	if last, ok := p.lastSSH[name]; ok && now.Sub(last) < every {
		return false
	}
	p.lastSSH[name] = now
	return true
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Prober) ssh(ctx context.Context, c runner.Component) error {
	if _, err := os.Stat(p.SSHKey); err != nil {
		return errNoTool{fmt.Sprintf("ssh key %s unreadable (%v)", p.SSHKey, err)}
	}
	ch := p.SSHChecks[c.Type]
	user, host, port := sshTarget(c)
	ip := host
	if net.ParseIP(host) == nil {
		var err error
		if ip, err = p.ResolveHost(ctx, host); err != nil {
			return fmt.Errorf("%s does not resolve: %v", host, err)
		}
	}
	out, err := p.SSHRun(ctx, p.SSHKey, user, ip, port, ch.script())
	if err != nil {
		if isMissingTool(err) {
			return errNoTool{fmt.Sprintf("ssh: %v", err)}
		}
		if ctx.Err() != nil {
			return fmt.Errorf("ssh %s@%s (%s) timed out", user, host, ip)
		}
		return fmt.Errorf("ssh %s@%s (%s): %v", user, host, ip, err)
	}
	if bad := ch.evaluate(out, c); len(bad) > 0 {
		return fmt.Errorf("%s: %s", host, strings.Join(bad, "; "))
	}
	return nil
}

// isMissingTool reports whether err means a tool itself could not be run.
func isMissingTool(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission)
}

// SSHChecksString renders a checks map for logs.
func SSHChecksString(m map[string]SSHChecks) string {
	var parts []string
	for t := range m {
		parts = append(parts, t)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// resolveHost resolves a host name with the host's NSS (mDNS included), as
// the reservation runner does.
func resolveHost(ctx context.Context, host string) (string, error) {
	out, err := exec.CommandContext(ctx, "getent", "hosts", host).Output()
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out))
	if len(f) == 0 || net.ParseIP(f[0]) == nil {
		return "", fmt.Errorf("getent hosts %s: no address", host)
	}
	return f[0], nil
}

// sshRun runs script on user@ip with key (batch mode; a reflashed Pi's new host
// key is accepted: this is a health check, not a trust decision).
func sshRun(ctx context.Context, key, user, ip, port, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-p", port, user+"@"+ip, "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && !isMissingTool(err) {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return string(out), fmt.Errorf("%v: %s", err, msg)
		}
	}
	return string(out), err
}

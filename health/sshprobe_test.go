package health

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

// fakePi scripts one ledmapper Pi as the ssh probe sees it.
type fakePi struct {
	wlan0    bool
	bdaddr   string
	services map[string]string // unit -> is-active
	renders  int               // "render loop disabled" lines this boot
	sshErr   error             // transport failure
	resolve  map[string]string // host -> ip ("" = does not resolve)
	runs     []string          // "user@ip:port"
	scripts  []string
}

func healthyPi() *fakePi {
	return &fakePi{
		wlan0: true, bdaddr: "00:00:5E:00:53:A1",
		services: map[string]string{"sbc-improv": "active", "bluetooth": "active", "sbc-led-driver": "active"},
		resolve:  map[string]string{"splanc-max-1.local": "192.0.2.11"},
	}
}

// run answers the probe script like the Pi's shell would: only what it asks.
func (f *fakePi) run(_ context.Context, key, user, ip, port, script string) (string, error) {
	f.runs = append(f.runs, fmt.Sprintf("%s@%s:%s", user, ip, port))
	f.scripts = append(f.scripts, script)
	if f.sshErr != nil {
		return "", f.sshErr
	}
	var b strings.Builder
	if strings.Contains(script, "/sys/class/net/wlan0") {
		if f.wlan0 {
			b.WriteString("wlan0=yes\n")
		} else {
			b.WriteString("wlan0=no\n")
		}
	}
	if strings.Contains(script, "org.bluez.Adapter1 Address") {
		fmt.Fprintf(&b, "bdaddr=%s\n", f.bdaddr)
	}
	for _, s := range []string{"sbc-improv", "bluetooth", "sbc-led-driver"} {
		if strings.Contains(script, "systemctl is-active "+s+" ") {
			st := f.services[s]
			if st == "" {
				st = "inactive"
			}
			fmt.Fprintf(&b, "svc.%s=%s\n", s, st)
		}
	}
	if strings.Contains(script, renderDisabled) {
		fmt.Fprintf(&b, "render_disabled=%d\n", f.renders)
	}
	return b.String(), nil
}

func (f *fakePi) prober(t *testing.T, clock *time.Time) *Prober {
	t.Helper()
	key := filepath.Join(t.TempDir(), "deploy_key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ch, err := ParseSSHChecks(DefaultSSHChecks)
	if err != nil {
		t.Fatal(err)
	}
	return &Prober{
		SSHKey: key, SSHChecks: map[string]SSHChecks{"led-mapper-pi": ch}, SSHEvery: 2 * time.Minute,
		SSHRun: f.run,
		ResolveHost: func(_ context.Context, host string) (string, error) {
			if ip := f.resolve[host]; ip != "" {
				return ip, nil
			}
			return "", errors.New("exit status 2")
		},
		Now: func() time.Time { return *clock },
	}
}

func ledmapper() runner.Component {
	return runner.Component{Name: "pi-ledmapper-2", Type: "led-mapper-pi", Kind: "network",
		Address: "splanc-max-1.local", Env: map[string]string{
			"HITL_DUT_ADDR": "splanc-max-1.local", "HITL_DUT_SSH_USER": "root", "HITL_DUT_SSH_PORT": "22",
			"HITL_DUT_BLE_MAC": "00:00:5e:00:53:a1"}}
}

func TestSSHProbeHealthyPi(t *testing.T) {
	now := time.Unix(1798070000, 0)
	f := healthyPi()
	p := f.prober(t, &now)
	kind, err := p.Probe(context.Background(), ledmapper())
	if kind != ProbeSSH || err != nil {
		t.Fatalf("healthy Pi: kind=%q err=%v", kind, err)
	}
	if strings.Join(f.runs, ",") != "root@192.0.2.11:22" {
		t.Errorf("ssh target %v: the .local name must be resolved at probe time", f.runs)
	}
	// The script reads; it never scans or changes anything.
	for _, banned := range []string{"scan", "hcitool", "bluetoothctl", "restart", "modprobe", "rm "} {
		if strings.Contains(f.scripts[0], banned) {
			t.Errorf("probe script contains %q:\n%s", banned, f.scripts[0])
		}
	}
}

// 2026-12-23's two faults, and the rest of the checks.
func TestSSHProbeFaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*fakePi)
		want   string
	}{
		{"no wlan0 (brcmfmac firmware load failed)", func(f *fakePi) { f.wlan0 = false }, "splanc-max-1.local: no wlan0 (Wi-Fi firmware not loaded?)"},
		{"BLE address differs from the catalog", func(f *fakePi) { f.bdaddr = "00:00:5E:00:53:B2" },
			"Bluetooth adapter is 00:00:5E:00:53:B2, catalog HITL_DUT_BLE_MAC is 00:00:5e:00:53:a1"},
		{"no adapter", func(f *fakePi) { f.bdaddr = "" }, "no Bluetooth adapter address"},
		{"improv down", func(f *fakePi) { f.services["sbc-improv"] = "failed" }, "sbc-improv is failed"},
		{"bluetooth down", func(f *fakePi) { delete(f.services, "bluetooth") }, "bluetooth is inactive"},
		{"led driver down", func(f *fakePi) { f.services["sbc-led-driver"] = "activating" }, "sbc-led-driver is activating"},
		{"render loop gave up", func(f *fakePi) { f.renders = 2 }, `"render loop disabled" logged 2 times this boot`},
		{"unreachable", func(f *fakePi) {
			f.sshErr = errors.New("exit status 255: ssh: connect to host 192.0.2.11 port 22: No route to host")
		},
			"ssh root@splanc-max-1.local (192.0.2.11): exit status 255"},
		{"not on the network", func(f *fakePi) { f.resolve = nil }, "splanc-max-1.local does not resolve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1798070000, 0)
			f := healthyPi()
			tc.break_(f)
			_, err := f.prober(t, &now).Probe(context.Background(), ledmapper())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	// Both of 2026-12-23's faults at once are both named.
	now := time.Unix(1798070000, 0)
	f := healthyPi()
	f.wlan0, f.bdaddr = false, "00:00:5E:00:53:B2"
	_, err := f.prober(t, &now).Probe(context.Background(), ledmapper())
	if err == nil || !strings.Contains(err.Error(), "no wlan0") || !strings.Contains(err.Error(), "catalog HITL_DUT_BLE_MAC") {
		t.Fatalf("both faults: %v", err)
	}
}

// The probe runs every SSHEvery, not every sweep; in between nothing is
// recorded. A streak of failed ssh probes suspends the unit.
func TestSSHProbeCadenceAndSuspension(t *testing.T) {
	now := time.Unix(1798070000, 0)
	f := healthyPi()
	f.wlan0 = false
	p := f.prober(t, &now)
	th := DefaultThresholds
	var rec Record
	for i := 0; rec.State != api.HealthSuspended && i < 1000; i++ {
		kind, err := p.Probe(context.Background(), ledmapper())
		if kind != "" {
			rec = th.Observe(rec, kind, err, now)
		}
		now = now.Add(15 * time.Second)
	}
	if rec.State != api.HealthSuspended || rec.Probes != uint64(th.SuspendAfter) {
		t.Fatalf("after the streak: %+v", rec)
	}
	if len(f.runs) != th.SuspendAfter {
		t.Fatalf("ssh ran %d times for %d probes (it must not run every sweep)", len(f.runs), th.SuspendAfter)
	}
}

// Nothing to check, or nothing to check with, is never a failure.
func TestSSHProbeOffCases(t *testing.T) {
	now := time.Unix(1798070000, 0)
	f := healthyPi()
	p := f.prober(t, &now)
	bridge := ledmapper()
	bridge.Type = "pi-bridge" // no checks configured for it
	if k := p.Kind(bridge); k != "" {
		t.Errorf("a type with no checks is probed as %q", k)
	}
	off := ledmapper()
	off.Probe = "off"
	if k := p.Kind(off); k != "" {
		t.Errorf("probe off is probed as %q", k)
	}
	noAddr := ledmapper()
	noAddr.Address, noAddr.Env = "", map[string]string{}
	if k := p.Kind(noAddr); k != "" {
		t.Errorf("no address is probed as %q", k)
	}
	p2 := f.prober(t, &now)
	p2.SSHKey = ""
	if k := p2.Kind(ledmapper()); k != "" {
		t.Errorf("no key configured is probed as %q", k)
	}
	// Key file gone: unprobed, not failed.
	p3 := f.prober(t, &now)
	p3.SSHKey = filepath.Join(t.TempDir(), "missing")
	if kind, err := p3.Probe(context.Background(), ledmapper()); kind != "" || err != nil {
		t.Errorf("missing key: kind=%q err=%v", kind, err)
	}
	// ssh binary gone: unprobed, not failed.
	p4 := f.prober(t, &now)
	_, notFound := exec.LookPath("ssh-definitely-not-on-path")
	p4.SSHRun = func(context.Context, string, string, string, string, string) (string, error) { return "", notFound }
	if kind, err := p4.Probe(context.Background(), ledmapper()); kind != "" || err != nil {
		t.Errorf("missing ssh: kind=%q err=%v", kind, err)
	}
	// No catalog BLE MAC: the address is not judged.
	noMAC := ledmapper()
	delete(noMAC.Env, "HITL_DUT_BLE_MAC")
	f.bdaddr = "00:00:5E:00:53:FF"
	if _, err := f.prober(t, &now).Probe(context.Background(), noMAC); err != nil {
		t.Errorf("no catalog BLE MAC: %v", err)
	}
}

func TestParseSSHChecks(t *testing.T) {
	typ, ch, err := ParseSSHChecks(DefaultSSHChecks)
	if err != nil || typ != "led-mapper-pi" || !ch.WLAN0 || !ch.BLEMAC || !ch.RenderLoop ||
		strings.Join(ch.Services, ",") != "sbc-improv,bluetooth,sbc-led-driver" {
		t.Fatalf("default = %q %+v %v", typ, ch, err)
	}
	for _, bad := range []string{"", "=wlan0", "x=wifi", "x=svc:", "x=svc:a;reboot", "x=svc:$(id)"} {
		if _, _, err := ParseSSHChecks(bad); err == nil {
			t.Errorf("ParseSSHChecks(%q) accepted", bad)
		}
	}
}

// The monitor gives an ssh probe its own (longer) timeout.
func TestMonitorUsesTheProbesTimeout(t *testing.T) {
	now := time.Unix(1798070000, 0)
	f := healthyPi()
	p := f.prober(t, &now)
	p.SSHTimeout = 20 * time.Second
	var got time.Duration
	p.SSHRun = func(ctx context.Context, _, _, _, _, _ string) (string, error) {
		dl, _ := ctx.Deadline()
		got = time.Until(dl)
		return "", errors.New("stop")
	}
	tgt := &oneTarget{c: ledmapper()}
	(&Monitor{Target: tgt, Checker: p, Timeout: 5 * time.Second}).Sweep(context.Background())
	if got < 15*time.Second {
		t.Fatalf("ssh probe deadline %s, want ~20s (not the 5s default)", got)
	}
}

type oneTarget struct {
	c    runner.Component
	done bool
}

func (o *oneTarget) ProbeCandidates() []string { return []string{o.c.Name} }
func (o *oneTarget) BeginProbe(string) (runner.Component, bool) {
	return o.c, true
}
func (o *oneTarget) EndProbe(context.Context, string, string, error) { o.done = true }

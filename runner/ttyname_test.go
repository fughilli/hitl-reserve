package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const byID = "/dev/serial/by-id/usb-Espressif_USB_JTAG_serial_debug_unit_98:88:E0:70:DB:A8-if00"

// The rig-5 case: two CH343 bridges own the host's ttyACM0/1, the C6 is ttyACM2.
// It is exposed as /dev/ttyACM2 (so sysfs lookups by name hit the C6), with the
// catalog's /dev/ttyACM0 and the by-id path as symlinks, and HITL_TTY follows.
func TestPlanRenamesToHostKernelName(t *testing.T) {
	plan := planDevices([]resolvedDevice{{host: byID, real: "/dev/ttyACM2", container: "/dev/ttyACM0"}})
	wantDev := []string{"/dev/ttyACM2:/dev/ttyACM2", "/dev/ttyACM2:/dev/ttyACM0"}
	if !reflect.DeepEqual(plan.devices, wantDev) {
		t.Fatalf("devices = %v, want %v", plan.devices, wantDev)
	}
	wantLinks := map[string]string{"/dev/ttyACM0": "/dev/ttyACM2", byID: "/dev/ttyACM2"}
	if !reflect.DeepEqual(plan.links, wantLinks) {
		t.Fatalf("links = %v, want %v", plan.links, wantLinks)
	}
	env := map[string]string{"HITL_TTY": "/dev/ttyACM0", "HITL_ADAPTER_SERIAL": "98:88:E0:70:DB:A8"}
	rewriteEnv(env, plan.renames)
	if env["HITL_TTY"] != "/dev/ttyACM2" || env["HITL_ADAPTER_SERIAL"] != "98:88:E0:70:DB:A8" {
		t.Fatalf("env = %v", env)
	}
}

// The common case: the board already IS the host's ttyACM0. One node, no alias
// symlink, just the by-id link; env unchanged.
func TestPlanSameNameNeedsNoAlias(t *testing.T) {
	plan := planDevices([]resolvedDevice{{host: byID, real: "/dev/ttyACM0", container: "/dev/ttyACM0"}})
	if !reflect.DeepEqual(plan.devices, []string{"/dev/ttyACM0:/dev/ttyACM0"}) {
		t.Fatalf("devices = %v", plan.devices)
	}
	if !reflect.DeepEqual(plan.links, map[string]string{byID: "/dev/ttyACM0"}) {
		t.Fatalf("links = %v", plan.links)
	}
	if len(plan.renames) != 0 {
		t.Fatalf("renames = %v", plan.renames)
	}
}

// Two DUTs whose catalog paths cross their host names (DUT 0 pinned to ttyACM0 is
// the host's ttyACM1; DUT 1 pinned to ttyACM1 is the host's ttyACM0): renaming
// would make /dev/ttyACM0 mean DUT 1, so the unit keeps the catalog mapping.
func TestPlanCollisionKeepsCatalogNames(t *testing.T) {
	plan := planDevices([]resolvedDevice{
		{host: "/dev/serial/by-id/a", real: "/dev/ttyACM1", container: "/dev/ttyACM0"},
		{host: "/dev/serial/by-id/b", real: "/dev/ttyACM0", container: "/dev/ttyACM1"},
	})
	want := []string{"/dev/ttyACM1:/dev/ttyACM0", "/dev/ttyACM0:/dev/ttyACM1"}
	if !reflect.DeepEqual(plan.devices, want) || len(plan.links) != 0 || len(plan.renames) != 0 {
		t.Fatalf("plan = %+v, want catalog mapping only", plan)
	}
}

// Two DUTs, no collision (the amd-rig SDR bench shape): each keeps its host name.
func TestPlanTwoDUTsNoCollision(t *testing.T) {
	plan := planDevices([]resolvedDevice{
		{host: "/dev/serial/by-id/a", real: "/dev/ttyACM2", container: "/dev/ttyACM0"},
		{host: "/dev/serial/by-id/b", real: "/dev/ttyACM3", container: "/dev/ttyACM1"},
	})
	if plan.renames["/dev/ttyACM0"] != "/dev/ttyACM2" || plan.renames["/dev/ttyACM1"] != "/dev/ttyACM3" {
		t.Fatalf("renames = %v", plan.renames)
	}
	env := map[string]string{"HITL_TTY": "/dev/ttyACM0", "HITL_TTY_1": "/dev/ttyACM1"}
	rewriteEnv(env, plan.renames)
	if env["HITL_TTY"] != "/dev/ttyACM2" || env["HITL_TTY_1"] != "/dev/ttyACM3" {
		t.Fatalf("env = %v", env)
	}
}

// Non-tty devices (a /dev/kvm, a v4l node, a host-path-only mapping) pass through.
func TestPlanNonTTYUnchanged(t *testing.T) {
	plan := planDevices([]resolvedDevice{
		{host: "/dev/kvm", real: "/dev/kvm", container: "/dev/kvm"},
		{host: "/dev/v4l/by-id/cam", real: "/dev/video2", container: "/dev/video0"},
		{host: "/dev/bus/usb/001/004", real: "/dev/bus/usb/001/004"},
	})
	want := []string{"/dev/kvm:/dev/kvm", "/dev/video2:/dev/video0", "/dev/bus/usb/001/004"}
	if !reflect.DeepEqual(plan.devices, want) || len(plan.links) != 0 {
		t.Fatalf("plan = %+v", plan)
	}
}

// linkScript replaces the fallback node with a symlink and creates the by-id dir.
func TestLinkScriptMakesSymlinks(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	target := filepath.Join(root, "dev", "ttyACM2")
	alias := filepath.Join(root, "dev", "ttyACM0")
	byid := filepath.Join(root, "dev", "serial", "by-id", "usb-x-if00")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{target, alias} { // alias starts as the fallback "node"
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := linkScript(map[string]string{alias: target, byid: target})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v %s\n%s", err, out, script)
	}
	for _, l := range []string{alias, byid} {
		got, err := os.Readlink(l)
		if err != nil || got != target {
			t.Fatalf("readlink %s = %q,%v; want %q", l, got, err, target)
		}
	}
	if linkScript(nil) != "" {
		t.Fatal("no links -> no script")
	}
	if !strings.HasPrefix(linkScript(map[string]string{"/dev/a b": "/dev/ttyACM1"}), "set -e") {
		t.Fatal("script prefix")
	}
}

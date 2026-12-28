package runner

import (
	"path/filepath"
	"sort"
	"strings"
)

// Serial ttys keep their HOST kernel name inside the environment.
//
// The environment sees the host's /sys (sysfs is not namespaced per container), and
// serial tooling identifies a port by looking its NAME up there: pyserial's
// list_ports and esptool read /sys/class/tty/<name>/device for the USB VID/PID. If a
// board that is the host's ttyACM2 is mapped in as /dev/ttyACM0, that lookup reads
// whatever owns the host's ttyACM0 — on a hub where a USB-UART bridge (a CH343)
// enumerated first, esptool then takes a native USB-Serial-JTAG ESP32 for a UART
// bridge, uses the classic DTR/RTS reset, and never reaches download mode.
//
// So a serial tty is mapped in under its resolved host kernel name (ttyACM2 ->
// /dev/ttyACM2), and the names the catalog promised (the container path, e.g.
// /dev/ttyACM0, and the host's by-id symlink) become symlinks to it inside the
// environment. Tools that follow symlinks (esptool, pyserial) then resolve to the
// name whose sysfs entry is the right device. Env values that named the catalog
// path (HITL_TTY=/dev/ttyACM0) are rewritten to the host kernel name.
//
// The catalog path is ALSO mapped as a plain device node, which the symlink then
// replaces once the environment is up (see linkScript). If the symlinks can't be
// made (an image without sh), the catalog path still works exactly as before.
//
// A unit whose catalog paths and host kernel names collide (DUT 0 pinned to
// /dev/ttyACM0 while DUT 1 IS the host's ttyACM0) keeps the old mapping for all of
// its ttys: the catalog's names are the contract its tooling addresses DUTs by.

// resolvedDevice is one component device mapping after glob expansion and symlink
// resolution: host is the (expanded) catalog host path, which may be a by-id
// symlink; real is the device node it resolves to; container is the catalog's
// container path ("" = same as host).
type resolvedDevice struct {
	host, real, container string
}

// ttyPlan is how a unit's devices are exposed: the podman --device values, the
// in-environment symlinks (link path -> target), and catalog-path -> host-name
// renames for env rewriting.
type ttyPlan struct {
	devices []string
	links   map[string]string
	renames map[string]string
	// rename is false when the unit's catalog paths and host names collide, so
	// every tty kept its catalog mapping.
	rename bool
}

// isHostTTY reports whether p is a top-level /dev tty node (/dev/ttyACM2,
// /dev/ttyUSB0), the only nodes renamed.
func isHostTTY(p string) bool {
	return filepath.Dir(p) == "/dev" && strings.HasPrefix(filepath.Base(p), "tty")
}

func isTTYPath(p string) bool { return strings.HasPrefix(p, "/dev/tty") }

// planDevices decides each device's podman --device value(s) and the symlinks.
func planDevices(devs []resolvedDevice) ttyPlan {
	plan := ttyPlan{links: map[string]string{}, renames: map[string]string{}}

	renamable := func(d resolvedDevice) bool {
		return d.container != "" && isTTYPath(d.container) && isHostTTY(d.real)
	}
	// Collision check: a renamed tty's host name must not be another device's
	// catalog path (or host name) in this unit.
	rename := true
	claimed := map[string]int{}
	for i, d := range devs {
		c := d.container
		if c == "" {
			c = d.real
		}
		claimed[c] = i
	}
	for i, d := range devs {
		if !renamable(d) {
			continue
		}
		if j, ok := claimed[d.real]; ok && j != i {
			rename = false
			break
		}
	}
	plan.rename = rename

	for _, d := range devs {
		switch {
		case d.container == "":
			plan.devices = append(plan.devices, d.real)
		case rename && renamable(d):
			plan.devices = append(plan.devices, d.real+":"+d.real)
			if d.container != d.real {
				// The catalog path as a node too: the fallback if the symlink step fails.
				plan.devices = append(plan.devices, d.real+":"+d.container)
				plan.links[d.container] = d.real
				plan.renames[d.container] = d.real
			}
			if d.host != d.real && strings.HasPrefix(d.host, "/dev/") && !isHostTTY(d.host) {
				plan.links[d.host] = d.real // e.g. /dev/serial/by-id/usb-…-if00
			}
		default:
			plan.devices = append(plan.devices, d.real+":"+d.container)
		}
	}
	return plan
}

// rewriteEnv replaces every env value that names a renamed catalog path with the
// host kernel name (HITL_TTY=/dev/ttyACM0 -> /dev/ttyACM2).
func rewriteEnv(env map[string]string, renames map[string]string) {
	for k, v := range env {
		if r, ok := renames[v]; ok {
			env[k] = r
		}
	}
}

// linkScript is the sh script that makes the plan's symlinks inside the
// environment (replacing the fallback catalog-path nodes), or "" if there are none.
func linkScript(links map[string]string) string {
	if len(links) == 0 {
		return ""
	}
	paths := make([]string, 0, len(links))
	for l := range links {
		paths = append(paths, l)
	}
	sort.Strings(paths)
	var b strings.Builder
	b.WriteString("set -e")
	for _, l := range paths {
		b.WriteString("; mkdir -p " + shQuote(filepath.Dir(l)))
		b.WriteString("; ln -sfn " + shQuote(links[l]) + " " + shQuote(l))
	}
	return b.String()
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

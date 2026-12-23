package runner

// Board identity: which physical board is attached at a component's USB port,
// read live from sysfs.
//
// A catalog can key a component by its USB *port* (a /dev/serial/by-path/...
// device) instead of a board serial (by-id), so a board swapped on the same port
// needs no catalog change. The serial is then a property of whatever is attached
// right now: ProbeBoard reads it from the usb_device's sysfs `serial` file, for
// /status and for the reservation env ({usb_serial}). A component that must be
// ONE exact board (a calibrated or modified one) pins it with MatchSerial, and a
// reservation fails loudly when a different board sits on the port.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SerialPlaceholder in a component's env value is replaced, at reservation start,
// with the USB serial of the board attached at the component's device.
const SerialPlaceholder = "{usb_serial}"

// BoardIdentity is what a component's USB device resolves to right now.
type BoardIdentity struct {
	// DevicePath is the catalog's host device path (e.g. a by-path or by-id link),
	// glob-expanded.
	DevicePath string
	// Port is the stable sysfs id of the physical USB port (e.g. "8-1", "3-1.2").
	Port string
	// Serial is the attached board's USB serial (an ESP32-C6's is its MAC); empty
	// when the device reports none.
	Serial string
	// VendorID, ProductID and BCDDevice are the usb_device's descriptor fields as
	// sysfs spells them (lower-case hex, e.g. "303a", "1001", "0102"); empty when
	// unreadable (and on darwin). See DescriptorChips.
	VendorID, ProductID, BCDDevice string
}

// probeBoard is ProbeBoard, a package var so tests can stand in a board.
var probeBoard = ProbeBoard

// ProbeBoard resolves a component's first serial-tty device to the board attached
// there. ok=false when the component has no tty device or nothing is attached.
func ProbeBoard(c Component) (BoardIdentity, bool) {
	if c.Kind == "network" {
		return BoardIdentity{}, false
	}
	if c.USBLocation != "" {
		return probeUSBLocation(c.USBLocation)
	}
	for _, d := range c.Devices {
		host := ttyOf(d)
		if host == "" {
			continue
		}
		real := host
		if r, err := filepath.EvalSymlinks(host); err == nil {
			real = r
		}
		portDir, portID, err := resolveUSBPort(real)
		if err != nil {
			return BoardIdentity{DevicePath: host}, false
		}
		b := BoardIdentity{DevicePath: host, Port: portID}
		b.Serial = readAttr(portDir, "serial")
		b.VendorID = strings.ToLower(readAttr(portDir, "idVendor"))
		b.ProductID = strings.ToLower(readAttr(portDir, "idProduct"))
		b.BCDDevice = strings.ToLower(readAttr(portDir, "bcdDevice"))
		return b, true
	}
	return BoardIdentity{}, false
}

// readAttr reads one sysfs attribute, trimmed; "" when it is unreadable.
func readAttr(dir, name string) string {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// USBPort returns the physical USB port id (e.g. "1-1.2") of the usb_device that
// owns a serial tty node (a /dev/ttyACMx or a link to one).
func USBPort(ttyNode string) (string, error) {
	real := ttyNode
	if r, err := filepath.EvalSymlinks(ttyNode); err == nil {
		real = r
	}
	_, id, err := resolveUSBPort(real)
	return id, err
}

// SameSerial compares two board serials ignoring case and punctuation (a MAC may
// be written with or without colons).
func SameSerial(a, b string) bool {
	return normSerial(a) == normSerial(b)
}

func normSerial(s string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// componentEnv returns c.Env with SerialPlaceholder filled from the attached
// board, after checking c.MatchSerial. It errors when the component pins a serial
// and the board at its port is another one (or no board is attached), so the
// reservation fails rather than handing out the wrong hardware.
func componentEnv(c Component, probe func(Component) (BoardIdentity, bool)) (map[string]string, error) {
	needs := c.MatchSerial != ""
	for _, v := range c.Env {
		if strings.Contains(v, SerialPlaceholder) {
			needs = true
		}
	}
	if !needs {
		return c.Env, nil
	}
	b, ok := probe(c)
	if c.MatchSerial != "" {
		if !ok {
			return nil, fmt.Errorf("component %s: no board attached at its device (pinned to serial %s)", c.Name, c.MatchSerial)
		}
		if !SameSerial(b.Serial, c.MatchSerial) {
			return nil, fmt.Errorf("component %s: board at port %s is serial %q, catalog pins %q", c.Name, b.Port, b.Serial, c.MatchSerial)
		}
	}
	env := make(map[string]string, len(c.Env))
	for k, v := range c.Env {
		env[k] = strings.ReplaceAll(v, SerialPlaceholder, b.Serial)
	}
	return env, nil
}

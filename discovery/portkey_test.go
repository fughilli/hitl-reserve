package discovery

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// portRig fakes one host: a tty node per board, a by-id link (named by the
// board's MAC) and a by-path link (named by its USB port) to it, and a sysfs
// lookup tty -> port id. It returns the by-id glob.
func portRig(t *testing.T, boards map[string]string) string { // port id -> MAC
	t.Helper()
	root := t.TempDir()
	dev, byID, byPath := filepath.Join(root, "dev"), filepath.Join(root, "by-id"), filepath.Join(root, "by-path")
	for _, d := range []string{dev, byID, byPath} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ports := map[string]string{} // resolved tty -> port id
	n := 0
	for port, mac := range boards {
		tty := filepath.Join(dev, fmt.Sprintf("ttyACM%d", n))
		n++
		writeFile(t, tty, "")
		if err := os.Symlink(tty, filepath.Join(byID, byIDName(mac))); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tty, filepath.Join(byPath, "pci-0000:01:00.0-usb-0:"+port+":1.0")); err != nil {
			t.Fatal(err)
		}
		real, _ := filepath.EvalSymlinks(tty)
		ports[real] = port
	}
	oldDir, oldPort := byPathDir, usbPortOf
	byPathDir = byPath
	usbPortOf = func(tty string) (string, error) {
		real, _ := filepath.EvalSymlinks(tty)
		if p, ok := ports[real]; ok {
			return "1-" + p, nil
		}
		return "", fmt.Errorf("no usb port for %s", tty)
	}
	t.Cleanup(func() { byPathDir, usbPortOf = oldDir, oldPort })
	return filepath.Join(byID, "usb-Espressif_USB_JTAG_serial_debug_unit_*-if00")
}

func portCfg(glob string) Config {
	return Config{
		Enabled: true, Glob: glob, Type: "esp32c6", NamePrefix: "c6-", SSHPortBase: 2300, Max: 8,
		Key:       "port",
		Host:      "rig-a",
		PortNames: map[string]map[string]string{"rig-a": {"1-1.2": "c6-003f08"}, "rig-b": {"1-1.3": "c6-other"}},
	}
}

// A board on a named port takes the port's unit name and maps by-path; its
// HITL_ADAPTER_SERIAL is the attached board's own serial.
func TestPortKeyNamesUnitByPort(t *testing.T) {
	glob := portRig(t, map[string]string{"1.2": "7C:0C:5F:CB:7D:9C"})
	units, err := NewMonitor(portCfg(glob), chipTypeCaps, nil).Scan()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unitByName(units, "c6-003f08")
	if !ok {
		t.Fatalf("board on port 1-1.2 not named after the port: %+v", units)
	}
	c := u.Components[0]
	if len(c.Devices) != 1 || !strings.Contains(c.Devices[0], "/by-path/") {
		t.Errorf("device not mapped by-path: %v", c.Devices)
	}
	if got := c.Env["HITL_ADAPTER_SERIAL"]; got != "7C:0C:5F:CB:7D:9C" {
		t.Errorf("HITL_ADAPTER_SERIAL = %q, want the attached board's serial", got)
	}
}

// Swapping the board on a named port keeps the unit name (the point of port
// keying); a board on an unlisted port falls back to its serial-derived name;
// another host's port names don't apply.
func TestPortKeySwapKeepsNameUnlistedFallsBack(t *testing.T) {
	glob := portRig(t, map[string]string{"1.2": "8C:FD:49:12:56:E8", "1.3": "58:E6:C5:11:FC:B0"})
	units, err := NewMonitor(portCfg(glob), chipTypeCaps, nil).Scan()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unitByName(units, "c6-003f08")
	if !ok || u.Components[0].Env["HITL_ADAPTER_SERIAL"] != "8C:FD:49:12:56:E8" {
		t.Fatalf("swapped board did not inherit the port's unit: %+v", units)
	}
	if _, ok := unitByName(units, "c6-11fcb0"); !ok {
		t.Errorf("board on unlisted port (rig-b's name must not apply) not serial-named: %+v", units)
	}
}

// Default (serial) keying is unchanged: by-id device, serial name.
func TestSerialKeyUnchanged(t *testing.T) {
	glob := portRig(t, map[string]string{"1.2": "7C:0C:5F:CB:7D:9C"})
	cfg := portCfg(glob)
	cfg.Key = ""
	units, err := NewMonitor(cfg, chipTypeCaps, nil).Scan()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unitByName(units, "c6-cb7d9c")
	if !ok {
		t.Fatalf("serial keying renamed the unit: %+v", units)
	}
	if !strings.Contains(u.Components[0].Devices[0], "/by-id/") {
		t.Errorf("serial keying should map by-id: %v", u.Components[0].Devices)
	}
}

// Chip overrides still key on serial under port keying (the "serial for specific
// cases" path): the override's type applies on a named port too.
func TestPortKeyChipOverrideStillBySerial(t *testing.T) {
	glob := portRig(t, map[string]string{"1.2": "AC:27:6E:7F:18:60"})
	cfg := portCfg(glob)
	cfg.ChipOverrides = map[string]ChipOverride{"AC:27:6E:7F:18:60": {Type: "esp32c3", NamePrefix: "c3-"}}
	units, err := NewMonitor(cfg, chipTypeCaps, nil).Scan()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unitByName(units, "c6-003f08")
	if !ok || u.Type != "esp32c3" {
		t.Fatalf("override type lost under port keying: %+v", units)
	}
}

func TestParseConfigRejectsUnknownKey(t *testing.T) {
	raw := json.RawMessage(`{"enabled": true, "glob": "/x", "key": "location"}`)
	if _, err := ParseConfig(&raw); err == nil {
		t.Fatal("unknown discovery key accepted")
	}
}

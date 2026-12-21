package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBoard builds a sysfs-shaped tree for one USB tty: a usb_device dir (busnum,
// serial) on port portID with an interface child, /sys/class/tty/<tty>/device
// pointing at that interface, and a /dev-style by-path symlink to a tty node file.
// Returns the by-path link (what a catalog names).
func fakeBoard(t *testing.T, root, tty, portID, serial string) string {
	t.Helper()
	usbdev := filepath.Join(root, "sys/devices/pci0000:00/usb8", portID)
	iface := filepath.Join(usbdev, portID+":1.0")
	must(t, os.MkdirAll(iface, 0o755))
	must(t, os.WriteFile(filepath.Join(usbdev, "busnum"), []byte("8\n"), 0o644))
	if serial != "" {
		must(t, os.WriteFile(filepath.Join(usbdev, "serial"), []byte(serial+"\n"), 0o644))
	}
	classDir := filepath.Join(root, "sys/class/tty", tty)
	must(t, os.MkdirAll(classDir, 0o755))
	must(t, os.Symlink(iface, filepath.Join(classDir, "device")))
	node := filepath.Join(root, "dev", tty)
	must(t, os.MkdirAll(filepath.Dir(node), 0o755))
	must(t, os.WriteFile(node, nil, 0o644))
	byPath := filepath.Join(root, "dev/serial/by-path", "pci-0000:76:00.4-usb-0:1:1.0")
	must(t, os.MkdirAll(filepath.Dir(byPath), 0o755))
	must(t, os.Symlink(node, byPath))
	return byPath
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func withSysClassTTY(t *testing.T, dir string) {
	t.Helper()
	old := sysClassTTY
	sysClassTTY = dir
	t.Cleanup(func() { sysClassTTY = old })
}

func TestProbeBoardReadsPortAndSerialThroughByPath(t *testing.T) {
	root := t.TempDir()
	withSysClassTTY(t, filepath.Join(root, "sys/class/tty"))
	byPath := fakeBoard(t, root, "ttyACM1", "8-1", "7C:0C:5F:CB:7D:9C")

	c := Component{Name: "c6-a", Devices: []string{byPath + ":/dev/ttyACM0"}}
	b, ok := ProbeBoard(c)
	if !ok {
		t.Fatalf("ProbeBoard: not ok (%+v)", b)
	}
	if b.Port != "8-1" || b.Serial != "7C:0C:5F:CB:7D:9C" || b.DevicePath != byPath {
		t.Fatalf("ProbeBoard = %+v", b)
	}
}

func TestProbeBoardNothingAttached(t *testing.T) {
	root := t.TempDir()
	withSysClassTTY(t, filepath.Join(root, "sys/class/tty"))
	gone := filepath.Join(root, "dev/serial/by-path/pci-0000:76:00.4-usb-0:1:1.0")
	if b, ok := ProbeBoard(Component{Name: "c", Devices: []string{gone + ":/dev/ttyACM0"}}); ok {
		t.Fatalf("absent device probed as %+v", b)
	}
	if _, ok := ProbeBoard(Component{Name: "n", Kind: "network", Address: "x"}); ok {
		t.Fatal("a network component has no board")
	}
}

func stubProbe(b BoardIdentity, ok bool) func(Component) (BoardIdentity, bool) {
	return func(Component) (BoardIdentity, bool) { return b, ok }
}

func TestComponentEnvPortKeyedFillsSerial(t *testing.T) {
	c := Component{Name: "c6-a", Env: map[string]string{
		"HITL_ADAPTER_SERIAL": SerialPlaceholder,
		"OTHER":               "x",
	}}
	env, err := componentEnv(c, stubProbe(BoardIdentity{Port: "8-1", Serial: "7C:0C:5F:CB:7D:9C"}, true))
	if err != nil {
		t.Fatal(err)
	}
	if env["HITL_ADAPTER_SERIAL"] != "7C:0C:5F:CB:7D:9C" || env["OTHER"] != "x" {
		t.Fatalf("env = %v", env)
	}
	if c.Env["HITL_ADAPTER_SERIAL"] != SerialPlaceholder {
		t.Fatal("componentEnv must not mutate the catalog's env")
	}
}

func TestComponentEnvLiteralEnvSkipsProbe(t *testing.T) {
	c := Component{Name: "c", Env: map[string]string{"HITL_ADAPTER_SERIAL": "AA"}}
	probe := func(Component) (BoardIdentity, bool) {
		t.Fatal("probed a component with nothing to derive")
		return BoardIdentity{}, false
	}
	env, err := componentEnv(c, probe)
	if err != nil || env["HITL_ADAPTER_SERIAL"] != "AA" {
		t.Fatalf("env=%v err=%v", env, err)
	}
}

func TestComponentEnvSerialPin(t *testing.T) {
	c := Component{Name: "c6-cal", MatchSerial: "7c0c5fcb7d9c",
		Env: map[string]string{"HITL_ADAPTER_SERIAL": SerialPlaceholder}}
	// Same board (punctuation/case differ): accepted.
	if _, err := componentEnv(c, stubProbe(BoardIdentity{Port: "8-1", Serial: "7C:0C:5F:CB:7D:9C"}, true)); err != nil {
		t.Fatalf("pinned board rejected: %v", err)
	}
	// Another board on the port: refused, naming both serials.
	_, err := componentEnv(c, stubProbe(BoardIdentity{Port: "8-1", Serial: "8C:FD:49:11:32:18"}, true))
	if err == nil || !strings.Contains(err.Error(), "8C:FD:49:11:32:18") || !strings.Contains(err.Error(), "7c0c5fcb7d9c") {
		t.Fatalf("wrong board accepted or unclear error: %v", err)
	}
	// Nothing attached: refused.
	if _, err := componentEnv(c, stubProbe(BoardIdentity{}, false)); err == nil {
		t.Fatal("pinned component with no board accepted")
	}
}

func TestSameSerial(t *testing.T) {
	if !SameSerial("7C:0C:5F:CB:7D:9C", "7c0c5fcb7d9c") || SameSerial("7C:0C:5F:CB:7D:9C", "7C:0C:5F:CB:7D:9D") {
		t.Fatal("SameSerial")
	}
}

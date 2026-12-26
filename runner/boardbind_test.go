package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rig is a sysfs-shaped tree where tty names can move between USB ports, as the
// kernel moves them on re-enumeration.
type rig struct {
	t    *testing.T
	root string
}

func newRig(t *testing.T) *rig {
	root := t.TempDir()
	withSysClassTTY(t, filepath.Join(root, "sys/class/tty"))
	return &rig{t: t, root: root}
}

func (r *rig) usbdev(port string) string {
	return filepath.Join(r.root, "sys/devices/platform/xhci/usb3", port)
}

// board attaches a configured board with serial on port (its usb_device dir and
// interface child).
func (r *rig) board(port, serial string) {
	iface := filepath.Join(r.usbdev(port), port+":1.0")
	must(r.t, os.MkdirAll(iface, 0o755))
	must(r.t, os.WriteFile(filepath.Join(r.usbdev(port), "busnum"), []byte("3\n"), 0o644))
	must(r.t, os.WriteFile(filepath.Join(r.usbdev(port), "serial"), []byte(serial+"\n"), 0o644))
}

// tty points tty name at the board on port (cdc_acm bound it), and makes the /dev
// node; port "" removes the tty (the board disconnected or failed to configure).
func (r *rig) tty(name, port string) string {
	classDir := filepath.Join(r.root, "sys/class/tty", name)
	must(r.t, os.RemoveAll(classDir))
	node := filepath.Join(r.root, "dev", name)
	if port != "" {
		must(r.t, os.MkdirAll(classDir, 0o755))
		must(r.t, os.Symlink(filepath.Join(r.usbdev(port), port+":1.0"), filepath.Join(classDir, "device")))
		must(r.t, os.MkdirAll(filepath.Dir(node), 0o755))
		must(r.t, os.WriteFile(node, nil, 0o644))
	}
	return node
}

// unconfigured models "can't set config #1, error -71": the usb_device is
// enumerated (serial readable) but has no interface, so no tty.
func (r *rig) unconfigured(port string) {
	must(r.t, os.RemoveAll(filepath.Join(r.usbdev(port), port+":1.0")))
}

// c6Unit is a discovery-made unit: by-id style device, HITL_ADAPTER_SERIAL = its
// board's serial (discovery.go).
func c6Unit(name, node, serial string) Unit {
	return Unit{Name: name, Components: []Component{{
		Name: "dut", Devices: []string{node + ":/dev/ttyACM0"},
		Env: map[string]string{"HITL_TTY": "/dev/ttyACM0", "HITL_ADAPTER_SERIAL": serial},
	}}}
}

func testPodman(t *testing.T) (*PodmanRunner, *[]string) {
	p := NewPodman(PodmanConfig{StateDir: t.TempDir()})
	var killed []string
	old := killEnv
	killEnv = func(_ context.Context, _ *PodmanRunner, id string) error {
		killed = append(killed, id)
		return nil
	}
	t.Cleanup(func() { killEnv = old })
	return p, &killed
}

func startBound(t *testing.T, p *PodmanRunner, id string, u Unit) {
	t.Helper()
	bs, err := bindBoards(u)
	if err != nil {
		t.Fatalf("bind %s: %v", id, err)
	}
	p.bind(id, boundEnv{Unit: u.Name, Boards: bs})
}

const (
	serial11f914 = "02:00:00:11:F9:14"
	serial10ffcc = "02:00:00:10:FF:CC"
)

// TestReplayRig2HubGlitch replays hitl-rig-2, 2026-12-26 (CI run 51912396889,
// train 1226-445):
//
//	07:28:36 00298453c86fbec6 active unit=c6-11f914 (tls_badmac), /dev/ttyACM2
//	07:28:40 28ad6b079b666dfa active unit=c6-10ffcc (ble_rename), /dev/ttyACM3
//	07:28:59.146 usb 3-2.2: USB disconnect (c6-11f914)
//	07:28:59.654 usb 3-2.2: can't set config #1, error -71
//	07:28:59.662 usb 3-2.3: USB disconnect (c6-10ffcc)
//	07:29:00.134 cdc_acm 3-2.3:1.0: ttyACM2: USB ACM device
//	07:29:51 c85e768bdeec57b7 active unit=c6-10ffcc (ota_gate), /dev/ttyACM2
//
// Without binding, tls_badmac kept ttyACM2 and provisioned c6-10ffcc, and ota_gate
// then flashed the board both were driving. With it, the first check after the
// re-enumeration cuts tls_badmac, naming both serials; ota_gate starts cleanly.
func TestReplayRig2HubGlitch(t *testing.T) {
	r := newRig(t)
	p, killed := testPodman(t)
	ctx := context.Background()

	r.board("3-2.2", serial11f914)
	r.board("3-2.3", serial10ffcc)
	acm2 := r.tty("ttyACM2", "3-2.2")
	acm3 := r.tty("ttyACM3", "3-2.3")

	const tls, ble, ota = "00298453c86fbec6", "28ad6b079b666dfa", "c85e768bdeec57b7"
	startBound(t, p, tls, c6Unit("c6-11f914", acm2, serial11f914))
	startBound(t, p, ble, c6Unit("c6-10ffcc", acm3, serial10ffcc))
	for _, id := range []string{tls, ble} {
		if err := p.CheckBoards(ctx, id); err != nil {
			t.Fatalf("before the glitch %s: %v", id, err)
		}
	}

	// 07:28:59: both boards drop; 11f914 fails to configure; 10ffcc comes back first
	// and takes ttyACM2.
	r.tty("ttyACM2", "")
	r.tty("ttyACM3", "")
	r.unconfigured("3-2.2")
	for _, id := range []string{tls, ble} {
		if err := p.CheckBoards(ctx, id); err != nil {
			t.Fatalf("mid-enumeration (no tty) is not a mismatch, %s: %v", id, err)
		}
	}
	r.tty("ttyACM2", "3-2.3") // 07:29:00.134

	err := p.CheckBoards(ctx, tls)
	var mm *BoardMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("tls_badmac after ttyACM2 moved to 10ffcc: err = %v, want a BoardMismatchError", err)
	}
	if !SameSerial(mm.Want, serial11f914) || !SameSerial(mm.Got, serial10ffcc) || mm.Port != "3-2.3" || mm.AtStart {
		t.Fatalf("mismatch = %+v", mm)
	}
	for _, s := range []string{serial11f914, serial10ffcc, "c6-11f914", "ttyACM2", "access cut"} {
		if !strings.Contains(mm.Error(), s) {
			t.Errorf("message %q does not name %q", mm.Error(), s)
		}
	}
	if len(*killed) != 1 || (*killed)[0] != tls {
		t.Fatalf("killed = %v, want only %s", *killed, tls)
	}
	// ble_rename's ttyACM3 is simply gone (its board is on another node it was
	// never given): not a mismatch, it never touches another board.
	if err := p.CheckBoards(ctx, ble); err != nil {
		t.Fatalf("ble_rename: %v", err)
	}
	// tls_badmac is no longer checked (and never killed twice).
	if err := p.CheckBoards(ctx, tls); err != nil {
		t.Fatalf("second check of a cut environment: %v", err)
	}

	// 07:29:51: ota_gate is granted c6-10ffcc, now legitimately on ttyACM2.
	startBound(t, p, ota, c6Unit("c6-10ffcc", acm2, serial10ffcc))
	if err := p.CheckBoards(ctx, ota); err != nil {
		t.Fatalf("ota_gate: %v", err)
	}
	if len(*killed) != 1 {
		t.Fatalf("killed = %v", *killed)
	}
}

// A catalog/discovery device that already resolves to another board at Start is
// refused before the environment exists.
func TestBindRefusesOtherBoardAtStart(t *testing.T) {
	r := newRig(t)
	r.board("3-2.3", serial10ffcc)
	acm2 := r.tty("ttyACM2", "3-2.3")
	_, err := bindBoards(c6Unit("c6-11f914", acm2, serial11f914))
	var mm *BoardMismatchError
	if !errors.As(err, &mm) || !mm.AtStart {
		t.Fatalf("err = %v, want an at-start BoardMismatchError", err)
	}
	if !strings.Contains(mm.Error(), "not started") {
		t.Fatalf("message %q", mm.Error())
	}
}

// A flash resets the board: its tty vanishes and comes back on the same name with
// the same serial. Not a mismatch.
func TestBoardResetIsNotAMismatch(t *testing.T) {
	r := newRig(t)
	p, killed := testPodman(t)
	r.board("3-2.2", serial11f914)
	acm2 := r.tty("ttyACM2", "3-2.2")
	startBound(t, p, "a", c6Unit("c6-11f914", acm2, serial11f914))
	r.tty("ttyACM2", "")
	if err := p.CheckBoards(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	r.tty("ttyACM2", "3-2.2")
	if err := p.CheckBoards(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if len(*killed) != 0 {
		t.Fatalf("killed %v", *killed)
	}
}

// With no promised serial (a catalog unit without one), the board seen at Start is
// the binding; a different board later on that node is still caught. A
// "{usb_serial}" template promises nothing.
func TestBindUsesBoardSeenAtStart(t *testing.T) {
	r := newRig(t)
	p, _ := testPodman(t)
	r.board("3-2.2", serial11f914)
	r.board("3-2.3", serial10ffcc)
	acm2 := r.tty("ttyACM2", "3-2.2")
	u := Unit{Name: "u", Components: []Component{{Name: "dut", Devices: []string{acm2},
		Env: map[string]string{"HITL_ADAPTER_SERIAL": SerialPlaceholder}}}}
	startBound(t, p, "a", u)
	r.tty("ttyACM2", "3-2.3")
	var mm *BoardMismatchError
	if err := p.CheckBoards(context.Background(), "a"); !errors.As(err, &mm) {
		t.Fatalf("err = %v", err)
	}
}

// Bindings survive a daemon restart: Adopt reloads what Start saved.
func TestBindingsPersistForAdopt(t *testing.T) {
	r := newRig(t)
	p, _ := testPodman(t)
	r.board("3-2.2", serial11f914)
	acm2 := r.tty("ttyACM2", "3-2.2")
	startBound(t, p, "a", c6Unit("c6-11f914", acm2, serial11f914))
	b, ok := loadBindings(p.cfg.StateDir, "a")
	if !ok || len(b.Boards) != 1 || b.Boards[0].Node != acm2 || !SameSerial(b.Boards[0].Serial, serial11f914) {
		t.Fatalf("saved bindings = %+v ok=%v", b, ok)
	}
	// Stop shells out to podman (absent here: it errors); the binding goes anyway.
	_ = p.Stop(context.Background(), "a")
	if err := p.CheckBoards(context.Background(), "a"); err != nil {
		t.Fatalf("stopped environment still checked: %v", err)
	}
}

package health

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/fughilli/hitl-reserve/runner"
)

// fakeHost is a scripted host: which adb serials answer "device", which device
// links resolve, which boards sit on which ports, which ttys open, which USB
// serials are attached and which addresses accept a connection. Every call is
// recorded so a test can assert what was (not) touched.
type fakeHost struct {
	adb      map[string]string // serial -> get-state output ("" = adb error)
	links    map[string]string // host device path -> real node
	boards   map[string]runner.BoardIdentity
	opens    map[string]error // real node -> open error (missing = ok)
	attached map[string]bool  // USB serial -> attached
	dial     map[string]bool  // addr -> accepts
	calls    []string
}

func (f *fakeHost) prober(serialOpen bool, goos string) *Prober {
	return &Prober{
		ADB: "adb", SerialOpen: serialOpen, GOOS: goos,
		Run: func(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
			f.calls = append(f.calls, name+" "+strings.Join(args, " ")+" env="+strings.Join(env, ","))
			out, ok := f.adb[args[1]]
			if !ok || out == "" {
				return nil, errors.New("error: device 'X' not found")
			}
			return []byte(out + "\n"), nil
		},
		Board: func(c runner.Component) (runner.BoardIdentity, bool) {
			key := c.USBLocation
			if key == "" {
				key = firstTTY(c)
			}
			b, ok := f.boards[key]
			return b, ok
		},
		Resolve: func(p string) (string, error) {
			if r, ok := f.links[p]; ok {
				return r, nil
			}
			return "", errors.New("no such file")
		},
		Open: func(_ context.Context, p string) error {
			f.calls = append(f.calls, "open "+p)
			return f.opens[p]
		},
		SerialAttached: func(s string) (bool, error) { return f.attached[s], nil },
		Dial: func(_ context.Context, addr string) error {
			if f.dial[addr] {
				return nil
			}
			return errors.New("connection refused")
		},
	}
}

func phone(serial string) runner.Component {
	return runner.Component{Name: "moto", Kind: "usb", Env: map[string]string{
		"HITL_ANDROID_SERIAL": serial, "ADB_SERVER_SOCKET": "tcp:127.0.0.1:5037", "ADB": "/bin/adb"}}
}

func board(name, link string) runner.Component {
	return runner.Component{Name: name, Kind: "usb", Devices: []string{link + ":/dev/ttyACM0"}}
}

const link = "/dev/serial/by-path/platform-xhci-usb-0:1.2:1.0"

func TestADBProbe(t *testing.T) {
	f := &fakeHost{adb: map[string]string{"OK1": "device", "UNAUTH": "unauthorized"}}
	p := f.prober(true, "darwin")
	if kind, err := p.Probe(context.Background(), phone("OK1")); kind != ProbeADB || err != nil {
		t.Fatalf("attached phone: kind=%q err=%v", kind, err)
	}
	if !strings.Contains(f.calls[0], "/bin/adb -s OK1 get-state") || !strings.Contains(f.calls[0], "ADB_SERVER_SOCKET=tcp:127.0.0.1:5037") {
		t.Errorf("adb call = %q (component ADB + socket env expected)", f.calls[0])
	}
	if _, err := p.Probe(context.Background(), phone("UNAUTH")); err == nil || !strings.Contains(err.Error(), `"unauthorized", not device`) {
		t.Errorf("unauthorized phone: err=%v", err)
	}
	if _, err := p.Probe(context.Background(), phone("GONE")); err == nil || !strings.Contains(err.Error(), "GONE get-state") {
		t.Errorf("phone off USB: err=%v", err)
	}
}

func TestUSBProbe(t *testing.T) {
	f := &fakeHost{
		links:  map[string]string{link: "/dev/ttyACM3"},
		boards: map[string]runner.BoardIdentity{link: {Port: "1-1.2", Serial: "98:88:E0:71:11:30"}},
	}
	p := f.prober(true, "linux")
	c := board("c6-711130", link)
	if kind, err := p.Probe(context.Background(), c); kind != ProbeUSB || err != nil {
		t.Fatalf("healthy board: kind=%q err=%v", kind, err)
	}
	if f.calls[len(f.calls)-1] != "open /dev/ttyACM3" {
		t.Errorf("tty not opened: %v", f.calls)
	}

	f.opens = map[string]error{"/dev/ttyACM3": errors.New("input/output error")}
	if _, err := p.Probe(context.Background(), c); err == nil || !strings.Contains(err.Error(), "does not open") {
		t.Errorf("wedged tty: err=%v", err)
	}

	// Identity: a pinned board must be the one on the port.
	pinned := c
	pinned.MatchSerial = "AA:BB:CC:DD:EE:FF"
	f.opens = nil
	if _, err := p.Probe(context.Background(), pinned); err == nil || !strings.Contains(err.Error(), "catalog pins") {
		t.Errorf("wrong board on the port: err=%v", err)
	}

	// Link gone (board unplugged).
	delete(f.links, link)
	if _, err := p.Probe(context.Background(), c); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("unplugged board: err=%v", err)
	}
}

// probe "presence" never opens the tty (a board whose lines must stay untouched).
func TestPresenceNeverOpens(t *testing.T) {
	f := &fakeHost{
		links:  map[string]string{link: "/dev/ttyACM3"},
		boards: map[string]runner.BoardIdentity{link: {Port: "1-1.2"}},
	}
	c := board("coil", link)
	c.Probe = "presence"
	if _, err := f.prober(true, "linux").Probe(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "open ") {
			t.Fatalf("presence probe opened the tty: %v", f.calls)
		}
	}
	c.Probe = "off"
	if kind, err := f.prober(true, "linux").Probe(context.Background(), c); kind != "" || err != nil {
		t.Fatalf("probe off: kind=%q err=%v", kind, err)
	}
}

func TestUSBLocationAndIOS(t *testing.T) {
	f := &fakeHost{
		boards:   map[string]runner.BoardIdentity{"0x03120000": {Port: "0x03120000", Serial: "98:88:E0:71:1B:88"}},
		attached: map[string]bool{"00008140-001E11942279401C": true},
	}
	p := f.prober(true, "darwin")
	if kind, err := p.Probe(context.Background(), runner.Component{Name: "c6-blue", USBLocation: "0x03120000"}); kind != ProbeUSBLocation || err != nil {
		t.Fatalf("board at location: kind=%q err=%v", kind, err)
	}
	if _, err := p.Probe(context.Background(), runner.Component{Name: "c6-x", USBLocation: "0x03110000"}); err == nil {
		t.Error("empty location should fail")
	}
	ios := runner.Component{Name: "iphone", Env: map[string]string{"HITL_IOS_UDID": "00008140-001E11942279401C"}}
	if kind, err := p.Probe(context.Background(), ios); kind != ProbeIOS || err != nil {
		t.Fatalf("attached iPhone: kind=%q err=%v", kind, err)
	}
	ios.Env = map[string]string{"HITL_IOS_UDID": "00008120-000A7C9220A14032"}
	if _, err := p.Probe(context.Background(), ios); err == nil || !strings.Contains(err.Error(), "not on USB") {
		t.Errorf("iPhone off USB: err=%v", err)
	}
	// No iPhone check off darwin (nothing to ask): not probed.
	if kind, _ := f.prober(true, "linux").Probe(context.Background(), ios); kind != "" {
		t.Errorf("iOS on linux: kind=%q, want unprobed", kind)
	}
}

func TestNetworkProbe(t *testing.T) {
	f := &fakeHost{dial: map[string]bool{"10.0.0.5:22": true}}
	p := f.prober(true, "linux")
	// Default: a network DUT is not probed (its tests may take it down on purpose).
	if kind, err := p.Probe(context.Background(), runner.Component{Name: "pi", Kind: "network", Address: "10.0.0.6"}); kind != "" || err != nil {
		t.Fatalf("network default: kind=%q err=%v, want unprobed", kind, err)
	}
	if kind, err := p.Probe(context.Background(), runner.Component{Name: "pi", Kind: "network", Address: "10.0.0.5", Probe: "tcp"}); kind != ProbeNetwork || err != nil {
		t.Fatalf("reachable pi: kind=%q err=%v", kind, err)
	}
	if _, err := p.Probe(context.Background(), runner.Component{Name: "pi", Kind: "network", Address: "10.0.0.6:8080", Probe: "tcp"}); err == nil {
		t.Error("unreachable pi should fail")
	}
}

// A host without adb never suspends its phones: the phone is unprobed (and the
// daemon logs why), not failed.
func TestMissingADBIsNotAFailure(t *testing.T) {
	f := &fakeHost{}
	p := f.prober(true, "linux")
	p.Run = func(context.Context, []string, string, ...string) ([]byte, error) {
		return nil, &exec.Error{Name: "adb", Err: exec.ErrNotFound}
	}
	if kind, err := p.Probe(context.Background(), phone("ANY")); kind != "" || err != nil {
		t.Fatalf("missing adb: kind=%q err=%v, want unprobed", kind, err)
	}
}

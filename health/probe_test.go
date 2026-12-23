package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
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
		SerialOpen: serialOpen, GOOS: goos,
		ADBState: func(_ context.Context, addr, serial string) (string, error) {
			f.calls = append(f.calls, "adb "+addr+" "+serial)
			out, ok := f.adb[serial]
			if !ok || out == "" {
				return "", fmt.Errorf("device '%s' not found", serial)
			}
			return out, nil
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
	if f.calls[0] != "adb 127.0.0.1:5037 OK1" {
		t.Errorf("adb query = %q (the component's ADB_SERVER_SOCKET expected)", f.calls[0])
	}
	if _, err := p.Probe(context.Background(), phone("UNAUTH")); err == nil || !strings.Contains(err.Error(), `"unauthorized", not device`) {
		t.Errorf("unauthorized phone: err=%v", err)
	}
	if _, err := p.Probe(context.Background(), phone("GONE")); err == nil || !strings.Contains(err.Error(), "get-state GONE: device 'GONE' not found") {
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

// A board whose USB descriptor rules out its catalog chip fails as wrong-chip
// (train 1223-302: an ESP32-C3 under an esp32c6 entry), before the tty is opened,
// and the tracker suspends it like any failing component.
func TestUSBProbeWrongChip(t *testing.T) {
	c3 := runner.BoardIdentity{Port: "3-2.2", Serial: "02:00:00:00:00:c3", VendorID: "303a", ProductID: "1001", BCDDevice: "0101"}
	f := &fakeHost{
		links:  map[string]string{link: "/dev/ttyACM5"},
		boards: map[string]runner.BoardIdentity{link: c3},
	}
	p := f.prober(true, "linux")
	c := board("c6-x", link)
	c.Type, c.Capabilities = "esp32c6", []string{"flash", "chip:esp32c6"}
	kind, err := p.Probe(context.Background(), c)
	if kind != ProbeUSB || err == nil {
		t.Fatalf("C3 under an esp32c6 entry: kind=%q err=%v", kind, err)
	}
	want := `wrong-chip: catalog says esp32c6, but the board at port 3-2.2 (serial "02:00:00:00:00:c3") reports USB-Serial-JTAG bcdDevice 0x0101, which only esp32c3/esp32s3 report`
	if err.Error() != want {
		t.Errorf("reason:\n got %s\nwant %s", err, want)
	}
	if len(f.calls) != 0 {
		t.Errorf("a wrong chip's tty was touched: %v", f.calls)
	}

	th := DefaultThresholds
	var rec Record
	now := time.Unix(1798000000, 0)
	for i := 0; i < th.SuspendAfter; i++ {
		_, err := p.Probe(context.Background(), c)
		rec = th.Observe(rec, ProbeUSB, err, now.Add(time.Duration(i)*15*time.Second))
	}
	if rec.State != api.HealthSuspended || !strings.HasPrefix(rec.Reason, ReasonWrongChip) {
		t.Fatalf("after %d probes: %+v", th.SuspendAfter, rec)
	}

	// The same board under a C3 entry, and a C6 under the C6 entry, are fine.
	c.Type, c.Capabilities = "esp32c3", []string{"chip:esp32c3"}
	if _, err := p.Probe(context.Background(), c); err != nil {
		t.Errorf("C3 under an esp32c3 entry: %v", err)
	}
	f.boards[link] = runner.BoardIdentity{Port: "1-2.2", Serial: "02:00:00:00:00:c6", VendorID: "303a", ProductID: "1001", BCDDevice: "0102"}
	c.Type, c.Capabilities = "esp32c6", []string{"chip:esp32c6"}
	if _, err := p.Probe(context.Background(), c); err != nil {
		t.Errorf("C6 under an esp32c6 entry: %v", err)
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

// A host whose adb server is not running never suspends its phones, and the probe
// never starts a server (a root-started one would hold the wrong adb key): the
// phone is unprobed and the daemon logs why.
func TestNoADBServerIsNotAFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now: connection refused
	p := &Prober{ADBState: adbState}
	c := phone("ANY")
	c.Env["ADB_SERVER_SOCKET"] = "tcp:" + addr
	if kind, err := p.Probe(context.Background(), c); kind != "" || err != nil {
		t.Fatalf("no adb server: kind=%q err=%v, want unprobed", kind, err)
	}
}

// adbState speaks the adb host protocol to a (fake, in-process) adb server.
func TestADBHostProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	reqs := make(chan string, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var head [4]byte
			io.ReadFull(conn, head[:])
			n, _ := strconv.ParseUint(string(head[:]), 16, 16)
			body := make([]byte, n)
			io.ReadFull(conn, body)
			reqs <- string(body)
			if strings.Contains(string(body), ":OK1:") {
				conn.Write([]byte("OKAY0006device"))
			} else {
				msg := "device 'ZY00000GONE' not found"
				fmt.Fprintf(conn, "FAIL%04x%s", len(msg), msg)
			}
			conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if st, err := adbState(ctx, ln.Addr().String(), "OK1"); st != "device" || err != nil {
		t.Fatalf("OK1: %q %v", st, err)
	}
	if got := <-reqs; got != "host-serial:OK1:get-state" {
		t.Errorf("request = %q", got)
	}
	if _, err := adbState(ctx, ln.Addr().String(), "ZY00000GONE"); err == nil || err.Error() != "device 'ZY00000GONE' not found" {
		t.Errorf("gone: %v", err)
	}
}

func TestADBServerAddr(t *testing.T) {
	for in, want := range map[string]string{"": "127.0.0.1:5037", "tcp:5038": "127.0.0.1:5038",
		"tcp:10.0.0.2:5037": "10.0.0.2:5037", "localfilesystem:/x": "127.0.0.1:5037"} {
		if got := adbServerAddr(in); got != want {
			t.Errorf("adbServerAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadADBReply(t *testing.T) {
	for _, c := range []struct{ in, st, err string }{
		{"OKAY0006device", "device", ""}, {"OKAY000cunauthorized", "unauthorized", ""},
		{"FAIL0004nope", "", "nope"}, {"FAIL", "", "adb server: FAIL"},
		{"OK", "", "adb server: short reply"}, {"OKAYzzzz", "", "adb server: bad length"},
		{"OKAY0010dev", "", "adb server: short reply"}, {"WHAT0000", "", "adb server: unexpected reply"},
	} {
		st, err := readADBReply(strings.NewReader(c.in))
		if st != c.st || (c.err == "") != (err == nil) || (err != nil && !strings.HasPrefix(err.Error(), c.err)) {
			t.Errorf("%q: %q, %v; want %q, %q", c.in, st, err, c.st, c.err)
		}
	}
}

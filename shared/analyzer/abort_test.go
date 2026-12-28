package analyzer

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBus builds a sysfs-like USB tree: root hub usb3, a hub 3-1, the analyzer on
// 3-1.1, a board on 3-1.2 (tty ttyACM1) and one on bus 1 that must not be reported.
func fakeBus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dev := func(name string, attrs map[string]string) {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for k, v := range attrs {
			if err := os.WriteFile(filepath.Join(d, k), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	dev("usb3", map[string]string{"busnum": "3", "devnum": "1", "urbnum": "10", "bDeviceClass": "09", "idVendor": "1d6b", "idProduct": "0002"})
	dev("3-1", map[string]string{"busnum": "3", "devnum": "2", "urbnum": "20", "bDeviceClass": "09", "idVendor": "2109", "idProduct": "3431"})
	dev("3-1.1", map[string]string{"busnum": "3", "devnum": "3", "urbnum": "1000", "bDeviceClass": "ff", "idVendor": "0925", "idProduct": "3881"})
	dev("3-1.2", map[string]string{"busnum": "3", "devnum": "4", "urbnum": "100", "bDeviceClass": "ef", "idVendor": "303a", "idProduct": "1001", "product": "USB JTAG/serial debug unit", "serial": "58:E6:C5:00:00:01"})
	dev("3-1.2/3-1.2:1.0/tty/ttyACM1", nil)
	dev("1-1", map[string]string{"busnum": "1", "devnum": "2", "urbnum": "7", "bDeviceClass": "ef", "idVendor": "303a", "idProduct": "1001"})
	return root
}

// srWithSamples writes a minimal .sr (zip) holding n bytes of logic data (n=0: a
// metadata-only session, what an acquisition with no samples can leave behind).
func srWithSamples(t *testing.T, n int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "good.sr")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("metadata")
	fmt.Fprint(w, "[device 1]\nsamplerate=24 MHz\n")
	if n > 0 {
		w, _ = zw.Create("logic-1-1")
		w.Write(make([]byte, n))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

// sequencedSigrok is a sigrok-cli stand-in. Each capture call (-o) takes the next
// mode from modes: "abort" (exit 0, no file, a message on stderr), "nodata" (exit 0,
// a .sr with no samples), "ok" (copies good), "fail" (exit 1), "hang" (never
// triggers). A capture also adds 500 URBs to the board on 3-1.2, as serial traffic
// during the acquisition would. Decode calls (-i) print two pixels.
func sequencedSigrok(t *testing.T, bus, good, empty string, modes ...string) (script, callsPath string) {
	t.Helper()
	dir := t.TempDir()
	callsPath = filepath.Join(dir, "calls")
	modeFile := filepath.Join(dir, "modes")
	os.WriteFile(modeFile, []byte(strings.Join(modes, "\n")+"\n"), 0o644)
	script = filepath.Join(dir, "sigrok-cli")
	body := `#!/bin/sh
case " $* " in *" -i "*) echo "rgb_led_ws281x-1: #ff0000"; echo "rgb_led_ws281x-1: #00ff00"; exit 0;; esac
out=""; prev=""
for a in "$@"; do [ "$prev" = "-o" ] && out="$a"; prev="$a"; done
echo capture >> ` + callsPath + `
n=$(wc -l < ` + callsPath + `)
mode=$(sed -n "${n}p" ` + modeFile + `)
u=$(cat ` + bus + `/3-1.2/urbnum); echo $((u + 500)) > ` + bus + `/3-1.2/urbnum
case "$mode" in
  abort) echo "fx2lafw: Failed to start acquisition: LIBUSB_ERROR_IO" >&2; exit 0;;
  nodata) cp ` + empty + ` "$out"; exit 0;;
  ok) cp ` + good + ` "$out"; exit 0;;
  fail) echo "sr: device busy" >&2; exit 1;;
  hang) exec sleep 30;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, callsPath
}

func calls(t *testing.T, p string) int {
	b, _ := os.ReadFile(p)
	return strings.Count(string(b), "capture")
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(f string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
	l.mu.Unlock()
}

func newAbortBroker(t *testing.T, modes ...string) (*Broker, string, *logSink) {
	bus := fakeBus(t)
	script, callsPath := sequencedSigrok(t, bus, srWithSamples(t, 4096), srWithSamples(t, 0), modes...)
	sink := &logSink{}
	b := New(Config{Driver: "fx2lafw", SigrokCLI: script, SysfsUSB: bus, Logf: sink.logf,
		CaptureTimeout: 300 * time.Millisecond, Samples: 1000,
		Map: map[string]UnitMap{"c6-a": {Channels: []string{"D7"}}}})
	b.NoteUnitTTYs("c6-a", []string{"/dev/ttyACM1"})
	return b, callsPath, sink
}

// The train-1975 shape: the first acquisition returns nothing, the second works.
// The result carries the first one's report (sigrok's exit and stderr, what came
// back, the bus), it is logged and counted, and nothing calls it a silent line.
func TestAbortThenSecondAcquisition(t *testing.T) {
	b, callsPath, sink := newAbortBroker(t, "abort", "ok")
	resp, status, err := b.Access(context.Background(), "c6-a", []byte(`{"op":"capture"}`))
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v resp=%s", status, err, resp)
	}
	var res CaptureResult
	if err := json.Unmarshal(resp, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Pixels) != 2 {
		t.Fatalf("pixels from the second acquisition: %+v", res.Pixels)
	}
	r := res.Reacquired
	if r == nil {
		t.Fatal("a recovered abort must be returned with the result, not dropped")
	}
	if r.ExitCode != 0 || !strings.Contains(r.Stderr, "LIBUSB_ERROR_IO") || r.SRBytes != -1 || r.SampleBytes != 0 {
		t.Fatalf("report lost sigrok's account: %+v", r)
	}
	if r.SampleRate != "24m" || r.SamplesWanted != 1000 || r.Bus != 3 {
		t.Fatalf("report lost the request or the bus: %+v", r)
	}
	if len(r.BusPeers) != 1 || r.BusPeers[0].Dev != "3-1.2" || r.BusPeers[0].Unit != "c6-a" || r.BusPeers[0].URBs != 500 {
		t.Fatalf("bus peers: %+v (want only the board on 3-1.2, named, 500 urbs; no hub, no analyzer, no bus 1)", r.BusPeers)
	}
	if strings.Contains(r.String(), "58:E6") || strings.Contains(r.JSON(), "58:E6") {
		t.Fatal("a board's USB serial (its MAC) must not reach the report")
	}
	if calls(t, callsPath) != 2 {
		t.Fatalf("sigrok captures: %d, want 2", calls(t, callsPath))
	}
	st := b.Stats()
	if st.Acquisitions["aborted"] != 1 || st.Acquisitions["ok"] != 1 || st.Reacquired["ok"] != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if len(sink.lines) != 2 || !strings.Contains(sink.lines[0], "acquisition aborted") || !strings.Contains(sink.lines[0], `"exit_code":0`) {
		t.Fatalf("log: %q", sink.lines)
	}
}

// Two aborts in a row fail the request with both reports, as an abort, never as
// "trigger never fired" (the clients treat that one as a finding about the line).
func TestAbortTwiceFailsAsAbort(t *testing.T) {
	b, callsPath, _ := newAbortBroker(t, "abort", "nodata", "ok")
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	msg := string(resp)
	if status != 500 || !strings.Contains(msg, "acquisition aborted twice") || strings.Contains(msg, "never fired") {
		t.Fatalf("status=%d resp=%s", status, msg)
	}
	if !strings.Contains(msg, "no .sr written") || !strings.Contains(msg, "with 0 B of samples") {
		t.Fatalf("both reports should be in the error: %s", msg)
	}
	if calls(t, callsPath) != 2 {
		t.Fatalf("captures: %d, want exactly 2 (one second acquisition, no more)", calls(t, callsPath))
	}
	if st := b.Stats(); st.Acquisitions["aborted"] != 2 || st.Reacquired["aborted"] != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

// A trigger that never fires is a finding and is not acquired again; nor is a
// sigrok failure. Both are counted under their own result.
func TestNoTriggerAndFailureAreNotReacquired(t *testing.T) {
	b, callsPath, _ := newAbortBroker(t, "hang")
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	if status != 500 || !strings.Contains(string(resp), "never fired") || !strings.Contains(string(resp), ") after ") {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if calls(t, callsPath) != 1 {
		t.Fatalf("a timed-out trigger must not be acquired again: %d captures", calls(t, callsPath))
	}
	b2, calls2, _ := newAbortBroker(t, "fail")
	resp, status, _ = b2.Access(context.Background(), "c6-a", nil)
	if status != 500 || !strings.Contains(string(resp), "device busy") {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if calls(t, calls2) != 1 {
		t.Fatalf("a failed sigrok must not be acquired again: %d captures", calls(t, calls2))
	}
	if st := b.Stats(); st.Acquisitions["no_trigger"] != 1 || len(st.Reacquired) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	if st := b2.Stats(); st.Acquisitions["error"] != 1 || len(st.Reacquired) != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

// A normal capture is one acquisition with no report.
func TestCaptureOKHasNoReport(t *testing.T) {
	b, callsPath, sink := newAbortBroker(t, "ok")
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	if status != 200 || strings.Contains(string(resp), "reacquired") {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if calls(t, callsPath) != 1 || len(sink.lines) != 0 || b.Stats().Acquisitions["ok"] != 1 {
		t.Fatalf("captures=%d log=%q stats=%+v", calls(t, callsPath), sink.lines, b.Stats())
	}
}

// The previous op on the instrument appears in the next abort's report.
func TestAbortReportNamesThePreviousOp(t *testing.T) {
	b, _, _ := newAbortBroker(t, "ok", "abort", "ok")
	if _, status, _ := b.Access(context.Background(), "c6-a", nil); status != 200 {
		t.Fatal(status)
	}
	resp, _, _ := b.Access(context.Background(), "c6-a", nil)
	var res CaptureResult
	json.Unmarshal(resp, &res)
	if res.Reacquired == nil || !strings.HasPrefix(res.Reacquired.PrevOp, "capture c6-a, ended ") {
		t.Fatalf("prev op: %+v", res.Reacquired)
	}
}

func TestBusPeersReenumeratedGoneNew(t *testing.T) {
	before := map[string]usbDev{
		"3-1.1": {bus: 3, devnum: 3, vidpid: "0925:3881"},
		"3-1.2": {bus: 3, devnum: 4, urbs: 100, ttys: []string{"ttyACM1"}},
		"3-1.3": {bus: 3, devnum: 5, urbs: 50},
	}
	after := map[string]usbDev{
		"3-1.1": {bus: 3, devnum: 3, vidpid: "0925:3881"},
		"3-1.2": {bus: 3, devnum: 9, urbs: 12, ttys: []string{"ttyACM1"}},
		"3-1.4": {bus: 3, devnum: 10, urbs: 3},
	}
	bus, peers, unseen := busPeers(before, after, func(tty string) string {
		if tty == "ttyACM1" {
			return "c6-a"
		}
		return ""
	})
	if bus != 3 || unseen != "" || len(peers) != 3 {
		t.Fatalf("bus=%d unseen=%q peers=%+v", bus, unseen, peers)
	}
	if p := peers[0]; p.Dev != "3-1.2" || !p.Reenumerated || p.URBs != 12 || p.Unit != "c6-a" {
		t.Fatalf("re-enumerated board: %+v", p)
	}
	if !peers[1].Gone || !peers[2].New {
		t.Fatalf("gone/new: %+v", peers)
	}
	if _, _, unseen := busPeers(map[string]usbDev{}, map[string]usbDev{}, nil); unseen == "" {
		t.Fatal("no analyzer in sysfs should say so")
	}
}

func TestSRContents(t *testing.T) {
	if s, d := srContents(filepath.Join(t.TempDir(), "none.sr")); s != -1 || d != 0 {
		t.Fatalf("missing: %d %d", s, d)
	}
	if s, d := srContents(srWithSamples(t, 0)); s <= 0 || d != 0 {
		t.Fatalf("metadata only: %d %d", s, d)
	}
	if _, d := srContents(srWithSamples(t, 777)); d != 777 {
		t.Fatalf("samples: %d", d)
	}
	junk := filepath.Join(t.TempDir(), "junk.sr")
	os.WriteFile(junk, []byte("not a zip"), 0o644)
	if s, d := srContents(junk); s != 9 || d != -1 {
		t.Fatalf("junk: %d %d", s, d)
	}
}

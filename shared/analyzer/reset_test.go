package analyzer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// resetFake resets "the analyzer" in the fake sysfs: it records the call and
// brings the device back with a new device number, as an FX2 that lost its
// firmware does.
type resetFake struct {
	bus   string
	calls [][2]int
	back  bool
}

func (r *resetFake) reset(bus, devnum int) error {
	r.calls = append(r.calls, [2]int{bus, devnum})
	dir := filepath.Join(r.bus, "3-1.1")
	if !r.back {
		return os.Remove(filepath.Join(dir, "devnum"))
	}
	return os.WriteFile(filepath.Join(dir, "devnum"), []byte("9\n"), 0o644)
}

func decodeCapture(t *testing.T, resp []byte) CaptureResult {
	t.Helper()
	var res CaptureResult
	if err := json.Unmarshal(resp, &res); err != nil {
		t.Fatalf("%v: %s", err, resp)
	}
	return res
}

// After an abort the analyzer alone (never its hub or a board) is reset, the
// broker waits until it is back on its port, then acquires again; the reset is
// in the report and the second acquisition is counted apart.
func TestAbortResetsTheAnalyzerBeforeTheSecondAcquisition(t *testing.T) {
	b, callsPath, _ := newAbortBroker(t, "abort", "ok")
	rf := &resetFake{bus: b.cfg.SysfsUSB, back: true}
	b.cfg.ResetUSB = rf.reset
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	if status != 200 {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if len(rf.calls) != 1 || rf.calls[0] != [2]int{3, 3} {
		t.Fatalf("reset calls %v, want exactly the analyzer (bus 3, device 3)", rf.calls)
	}
	r := decodeCapture(t, resp).Reacquired
	if r == nil || !strings.Contains(r.Reset, "reset 3-1.1 (device 3 -> 9), back after") {
		t.Fatalf("report: %+v", r)
	}
	if calls(t, callsPath) != 2 {
		t.Fatalf("acquisitions: %d", calls(t, callsPath))
	}
	if st := b.Stats(); st.Reacquired["ok_after_reset"] != 1 || st.Reacquired["ok"] != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

// Twice aborted stays a failure, after the reset too.
func TestAbortAfterResetStillFails(t *testing.T) {
	b, _, _ := newAbortBroker(t, "abort", "abort")
	rf := &resetFake{bus: b.cfg.SysfsUSB, back: true}
	b.cfg.ResetUSB = rf.reset
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	if status != 500 || !strings.Contains(string(resp), "acquisition aborted twice") || !strings.Contains(string(resp), "then reset 3-1.1") {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if st := b.Stats(); st.Reacquired["aborted_after_reset"] != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

// With two analyzers on the host nothing is reset (sigrok's is unknown), and a
// device that doesn't come back is reported, bounded.
func TestAbortResetRefusalsAndTimeout(t *testing.T) {
	b, _, _ := newAbortBroker(t, "abort", "ok")
	rf := &resetFake{bus: b.cfg.SysfsUSB, back: true}
	b.cfg.ResetUSB = rf.reset
	second := filepath.Join(b.cfg.SysfsUSB, "3-1.4")
	must(t, os.MkdirAll(second, 0o755))
	for k, v := range map[string]string{"busnum": "3", "devnum": "7", "urbnum": "1", "bDeviceClass": "ff", "idVendor": "1d50", "idProduct": "608c"} {
		must(t, os.WriteFile(filepath.Join(second, k), []byte(v+"\n"), 0o644))
	}
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	r := decodeCapture(t, resp).Reacquired
	if status != 200 || len(rf.calls) != 0 || r == nil || !strings.Contains(r.Reset, "2 analyzers") {
		t.Fatalf("status=%d calls=%v report=%+v", status, rf.calls, r)
	}
	if st := b.Stats(); st.Reacquired["ok"] != 1 {
		t.Fatalf("stats: %+v", st)
	}

	b2, _, _ := newAbortBroker(t, "abort", "ok")
	rf2 := &resetFake{bus: b2.cfg.SysfsUSB, back: false}
	b2.cfg.ResetUSB, b2.cfg.ResetWait = rf2.reset, 200*time.Millisecond
	t0 := time.Now()
	resp, _, _ = b2.Access(context.Background(), "c6-a", nil)
	if time.Since(t0) > 3*time.Second {
		t.Fatal("the wait for the analyzer is not bounded")
	}
	if r := decodeCapture(t, resp).Reacquired; r == nil || !strings.Contains(r.Reset, "not back on its port after 200ms") {
		t.Fatalf("report: %+v", r)
	}
}

// Every triggered capture runs at the configured sigrok log level; the (long)
// debug text is kept only in an abort report, its end first in line.
func TestCaptureLogLevelAndStderrOnlyOnAbort(t *testing.T) {
	bus := fakeBus(t)
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	good := srWithSamples(t, 4096)
	mode := filepath.Join(dir, "mode")
	must(t, os.WriteFile(mode, []byte("ok"), 0o644))
	script := filepath.Join(dir, "sigrok-cli")
	body := `#!/bin/sh
case " $* " in *" -i "*) echo "rgb_led_ws281x-1: #ff0000"; exit 0;; esac
echo "$@" >> ` + argsPath + `
out=""; prev=""
for a in "$@"; do [ "$prev" = "-o" ] && out="$a"; prev="$a"; done
i=0; while [ $i -lt 400 ]; do echo "sr: fx2lafw: debug line $i" >&2; i=$((i+1)); done
if [ "$(cat ` + mode + `)" = ok ]; then cp ` + good + ` "$out"; else echo "sr: fx2lafw: too many empty transfers, stopping" >&2; fi
exit 0
`
	must(t, os.WriteFile(script, []byte(body), 0o755))
	sink := &logSink{}
	b := New(Config{Driver: "fx2lafw", SigrokCLI: script, SysfsUSB: bus, Logf: sink.logf, Samples: 1000,
		SigrokLogLevel: 4, Map: map[string]UnitMap{"c6-a": {Channels: []string{"D7"}}}})
	resp, status, _ := b.Access(context.Background(), "c6-a", nil)
	if status != 200 || strings.Contains(string(resp), "debug line") || len(sink.lines) != 0 {
		t.Fatalf("an ok capture must not carry the debug text: status=%d resp=%.300s log=%q", status, resp, sink.lines)
	}
	args, _ := os.ReadFile(argsPath)
	if !strings.HasPrefix(string(args), "-l 4 --driver fx2lafw") {
		t.Fatalf("args %q", args)
	}
	must(t, os.WriteFile(mode, []byte("abort"), 0o644))
	resp, status, _ = b.Access(context.Background(), "c6-a", nil)
	if status != 500 || !strings.Contains(string(resp), "too many empty transfers, stopping") {
		t.Fatalf("the abort must name sigrok's last words: status=%d resp=%.2000s", status, resp)
	}
	if len(sink.lines) == 0 || !strings.Contains(sink.lines[0], "too many empty transfers") {
		t.Fatalf("log %q", sink.lines)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

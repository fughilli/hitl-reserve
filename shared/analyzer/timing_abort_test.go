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

// timingSigrok is a streaming sigrok-cli stand-in: each call takes the next mode,
// "abort" (exit 0, nothing on stdout, a message on stderr), "ok" (streams raw)
// or "fail" (exit 1). Each call adds 500 URBs to the board on 3-1.2.
func timingSigrok(t *testing.T, bus string, raw []byte, modes ...string) (script, callsPath string) {
	t.Helper()
	dir := t.TempDir()
	callsPath = filepath.Join(dir, "calls")
	modeFile := filepath.Join(dir, "modes")
	data := filepath.Join(dir, "raw")
	os.WriteFile(modeFile, []byte(strings.Join(modes, "\n")+"\n"), 0o644)
	os.WriteFile(data, raw, 0o644)
	script = filepath.Join(dir, "sigrok-cli")
	body := `#!/bin/sh
echo capture >> ` + callsPath + `
n=$(wc -l < ` + callsPath + `)
mode=$(sed -n "${n}p" ` + modeFile + `)
u=$(cat ` + bus + `/3-1.2/urbnum); echo $((u + 500)) > ` + bus + `/3-1.2/urbnum
case "$mode" in
  abort) echo "fx2lafw: Failed to start acquisition: LIBUSB_ERROR_IO" >&2; exit 0;;
  ok) exec cat ` + data + `;;
  fail) echo "sr: device busy" >&2; exit 1;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, callsPath
}

func newTimingAbortBroker(t *testing.T, modes ...string) (*Broker, string, *logSink, int) {
	raw := interleave([]int{7}, []*wave{(&wave{}).lowUs(100).frame(4).lowUs(400)}, 0)
	bus := fakeBus(t)
	script, callsPath := timingSigrok(t, bus, raw, modes...)
	sink := &logSink{}
	b := New(Config{Driver: "fx2lafw", SigrokCLI: script, SysfsUSB: bus, Logf: sink.logf,
		CaptureTimeout: 300 * time.Millisecond,
		Map:            map[string]UnitMap{"c6-a": {Channels: []string{"D7"}}}})
	b.NoteUnitTTYs("c6-a", []string{"/dev/ttyACM1"})
	return b, callsPath, sink, len(raw)
}

// The timing op (streamed) treats "sigrok exited 0 with no samples" as the capture
// path does: reported with sigrok's account and the bus, logged, counted, and
// acquired once more; the recovered abort is returned with the result.
func TestTimingAbortThenSecondAcquisition(t *testing.T) {
	b, callsPath, sink, n := newTimingAbortBroker(t, "abort", "ok")
	resp, status, err := b.Access(context.Background(), "c6-a", []byte(`{"op":"timing","samples":`+itoa(n)+`}`))
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v resp=%s", status, err, resp)
	}
	var res TimingResult
	if err := json.Unmarshal(resp, &res); err != nil {
		t.Fatal(err)
	}
	if res.Summary.Frames != 1 {
		t.Fatalf("frames from the second acquisition: %+v", res.Summary)
	}
	r := res.Reacquired
	if r == nil {
		t.Fatal("a recovered abort must be returned with the result")
	}
	if r.ExitCode != 0 || !strings.Contains(r.Stderr, "LIBUSB_ERROR_IO") || r.SampleBytes != 0 || r.SamplesWanted != n {
		t.Fatalf("report: %+v", r)
	}
	if len(r.BusPeers) != 1 || r.BusPeers[0].Unit != "c6-a" || r.BusPeers[0].URBs != 500 {
		t.Fatalf("bus peers: %+v", r.BusPeers)
	}
	if calls(t, callsPath) != 2 {
		t.Fatalf("acquisitions: %d, want 2", calls(t, callsPath))
	}
	st := b.Stats()
	if st.TimingAcquisitions["aborted"] != 1 || st.TimingAcquisitions["ok"] != 1 || st.TimingReacquired["ok"] != 1 || len(st.Acquisitions) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	if len(sink.lines) != 2 || !strings.Contains(sink.lines[0], "timing acquisition aborted") {
		t.Fatalf("log: %q", sink.lines)
	}
}

// Two aborts fail the request as an abort, after exactly one second acquisition.
func TestTimingAbortTwiceFailsAsAbort(t *testing.T) {
	b, callsPath, _, n := newTimingAbortBroker(t, "abort", "abort", "ok")
	resp, status, _ := b.Access(context.Background(), "c6-a", []byte(`{"op":"timing","samples":`+itoa(n)+`}`))
	if status != 500 || !strings.Contains(string(resp), "acquisition aborted twice") {
		t.Fatalf("status=%d resp=%s", status, resp)
	}
	if calls(t, callsPath) != 2 {
		t.Fatalf("acquisitions: %d, want 2", calls(t, callsPath))
	}
	if st := b.Stats(); st.TimingAcquisitions["aborted"] != 2 || st.TimingReacquired["aborted"] != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

// A failed sigrok is counted as an error and not acquired again; a normal timing
// capture is one acquisition, counted ok, with no report.
func TestTimingFailureAndOKCounted(t *testing.T) {
	b, callsPath, _, n := newTimingAbortBroker(t, "fail")
	resp, status, _ := b.Access(context.Background(), "c6-a", []byte(`{"op":"timing","samples":`+itoa(n)+`}`))
	if status != 500 || !strings.Contains(string(resp), "device busy") || calls(t, callsPath) != 1 {
		t.Fatalf("status=%d resp=%s calls=%d", status, resp, calls(t, callsPath))
	}
	if st := b.Stats(); st.TimingAcquisitions["error"] != 1 || len(st.TimingReacquired) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	b2, calls2, sink, _ := newTimingAbortBroker(t, "ok")
	resp, status, _ = b2.Access(context.Background(), "c6-a", []byte(`{"op":"timing","samples":`+itoa(n)+`}`))
	if status != 200 || strings.Contains(string(resp), "reacquired") || calls(t, calls2) != 1 || len(sink.lines) != 0 {
		t.Fatalf("status=%d resp=%.200s calls=%d log=%q", status, resp, calls(t, calls2), sink.lines)
	}
	if st := b2.Stats(); st.TimingAcquisitions["ok"] != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

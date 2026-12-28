package analyzer

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// An acquisition ABORT is sigrok-cli exiting 0 with no samples: no .sr file, an
// empty one, or one with no logic data in it. It is the analyzer's failure, not the
// wire's: a line that never moves keeps sigrok waiting for its trigger until
// CaptureTimeout kills it ("never fired after Ns"). Until this file the broker
// reported an abort as "trigger never fired" and kept nothing of sigrok's own
// output, so an abort could not be told from a silent line or explained afterwards.
//
// Now an abort is reported as one, with what was going on at the time (AbortReport),
// logged, counted (CaptureStats), and acquired once more. A second abort fails the
// request with both reports; an abort the second acquisition recovered is returned
// with the result (CaptureResult.Reacquired), never dropped.

// AbortReport is everything known about one aborted acquisition.
type AbortReport struct {
	At       time.Time `json:"at"`
	Unit     string    `json:"unit,omitempty"`
	Channels []string  `json:"channels"`
	// sigrok-cli's own account: its exit status and output, which nobody kept before.
	ExitCode int    `json:"exit_code"`
	Stderr   string `json:"stderr,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	// What came back: the .sr file's size (-1: none written) and the logic data in it.
	SRBytes     int64 `json:"sr_bytes"`
	SampleBytes int64 `json:"sample_bytes"`
	// What was asked for.
	SampleRate    string `json:"samplerate"`
	SamplesWanted int    `json:"samples_wanted"`
	// How long sigrok ran against how long the sample window alone takes.
	RunMs    int64 `json:"run_ms"`
	WindowMs int64 `json:"window_ms"`
	// Other use of the analyzer: requests waiting on it, and the op before this one.
	Waiting int    `json:"waiting"`
	PrevOp  string `json:"prev_op,omitempty"`
	// Other use of the analyzer's USB bus during the acquisition (busSnapshot).
	Bus       int       `json:"bus,omitempty"`
	BusPeers  []BusPeer `json:"bus_peers,omitempty"`
	BusUnseen string    `json:"bus_unseen,omitempty"` // why there is no bus picture
	// Reset is what the broker did to the analyzer before acquiring again
	// (resetAnalyzer): reset and back after N ms, or why not.
	Reset string `json:"reset,omitempty"`
}

// BusPeer is one other device on the analyzer's USB bus and what it did during the
// acquisition. URBs counts the transfer requests the kernel submitted for it
// (sysfs urbnum, before to after): serial logging, a flash, a reset all show here.
// Deliberately no USB serial: a board's is its MAC, and these reports reach CI logs.
type BusPeer struct {
	Dev          string `json:"dev"`            // sysfs port path, e.g. "3-1.2"
	Unit         string `json:"unit,omitempty"` // the unit whose tty it is, when known
	Product      string `json:"product,omitempty"`
	URBs         int64  `json:"urbs"`
	Reenumerated bool   `json:"reenumerated,omitempty"` // devnum changed: reset or flash mode
	Gone         bool   `json:"gone,omitempty"`         // left the bus during the acquisition
	New          bool   `json:"new,omitempty"`          // appeared during the acquisition
}

// String is the one-line form the error and the daemon log carry.
func (r *AbortReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "sigrok exit %d, ", r.ExitCode)
	if r.SRBytes < 0 {
		b.WriteString("no .sr written")
	} else {
		fmt.Fprintf(&b, ".sr %d B with %d B of samples", r.SRBytes, r.SampleBytes)
	}
	fmt.Fprintf(&b, " (wanted %d samples at %s on %s), ran %d ms for a %d ms window",
		r.SamplesWanted, r.SampleRate, strings.Join(r.Channels, ","), r.RunMs, r.WindowMs)
	fmt.Fprintf(&b, "; %d other request(s) waiting", r.Waiting)
	if r.PrevOp != "" {
		b.WriteString("; before it: " + r.PrevOp)
	}
	if r.BusUnseen != "" {
		b.WriteString("; bus: " + r.BusUnseen)
	} else {
		fmt.Fprintf(&b, "; bus %d during it:", r.Bus)
		if len(r.BusPeers) == 0 {
			b.WriteString(" no other device")
		}
		for _, p := range r.BusPeers {
			name := p.Dev
			if p.Unit != "" {
				name += "=" + p.Unit
			}
			fmt.Fprintf(&b, " %s %d urbs", name, p.URBs)
			switch {
			case p.Gone:
				b.WriteString(" (left the bus)")
			case p.New:
				b.WriteString(" (joined the bus)")
			case p.Reenumerated:
				b.WriteString(" (re-enumerated)")
			}
			b.WriteString(";")
		}
	}
	if s := tailLine(r.Stderr); s != "" {
		b.WriteString("; sigrok stderr (end): " + s)
	}
	if r.Reset != "" {
		b.WriteString("; then " + r.Reset)
	}
	return strings.TrimSuffix(b.String(), ";")
}

// JSON is the report as one JSON object (the daemon log line).
func (r *AbortReport) JSON() string {
	j, _ := json.Marshal(r)
	return string(j)
}

// srContents reports the size of a .sr file (-1 when absent) and the bytes of logic
// data in it: the summed uncompressed size of its "logic-*" members. A file that is
// not a readable zip reports -1 samples (unknown): the decoder judges it, as before.
func srContents(path string) (size, samples int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, 0
	}
	if fi.Size() == 0 {
		return 0, 0
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fi.Size(), -1
	}
	defer zr.Close()
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "logic-") {
			samples += int64(f.UncompressedSize64)
		}
	}
	return fi.Size(), samples
}

// usbDev is one USB device as sysfs shows it.
type usbDev struct {
	bus, devnum int
	urbs        int64
	product     string
	vidpid      string
	hub         bool
	ttys        []string
}

// busSnapshot reads every USB device under root (normally /sys/bus/usb/devices):
// its bus, device number, URB count, product, and the tty nodes of its interfaces.
// Interfaces ("3-1:1.0") are folded into their device. Cheap (a few dozen small
// files) and needs no privilege.
func busSnapshot(root string) (map[string]usbDev, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	out := map[string]usbDev{}
	for _, e := range entries {
		name := e.Name()
		if strings.Contains(name, ":") {
			continue // an interface; read below via its device
		}
		dir := filepath.Join(root, name)
		bus, err := readInt(filepath.Join(dir, "busnum"))
		if err != nil {
			continue
		}
		d := usbDev{bus: bus}
		d.devnum, _ = readInt(filepath.Join(dir, "devnum"))
		if n, err := readInt(filepath.Join(dir, "urbnum")); err == nil {
			d.urbs = int64(n)
		}
		d.product = readTrim(filepath.Join(dir, "product"))
		d.vidpid = readTrim(filepath.Join(dir, "idVendor")) + ":" + readTrim(filepath.Join(dir, "idProduct"))
		d.hub = readTrim(filepath.Join(dir, "bDeviceClass")) == "09"
		ifaces, _ := filepath.Glob(filepath.Join(dir, name+":*"))
		for _, in := range ifaces {
			ttys, _ := filepath.Glob(filepath.Join(in, "tty", "*"))
			ttys2, _ := filepath.Glob(filepath.Join(in, "tty*")) // usb-serial: <iface>/ttyUSB0
			for _, t := range append(ttys, ttys2...) {
				if b := filepath.Base(t); b != "tty" {
					d.ttys = append(d.ttys, b)
				}
			}
		}
		out[name] = d
	}
	return out, nil
}

// findAnalyzer is the sysfs name of the FX2 analyzer in a snapshot ("" if none).
func findAnalyzer(s map[string]usbDev) string {
	names := make([]string, 0, len(s))
	for n := range s {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if fx2USBIDs[s[n].vidpid] {
			return n
		}
	}
	return ""
}

// busPeers compares two snapshots for the analyzer's bus: every other non-hub
// device, the URBs it submitted in between, and whether it re-enumerated, left or
// joined. unitFor names a device's unit from its tty nodes (nil: unnamed).
func busPeers(before, after map[string]usbDev, unitFor func(tty string) string) (bus int, peers []BusPeer, unseen string) {
	an := findAnalyzer(before)
	if an == "" {
		an = findAnalyzer(after)
	}
	if an == "" {
		return 0, nil, "analyzer not found in sysfs"
	}
	if d, ok := before[an]; ok {
		bus = d.bus
	} else {
		bus = after[an].bus
	}
	names := map[string]bool{}
	for n, d := range before {
		if d.bus == bus {
			names[n] = true
		}
	}
	for n, d := range after {
		if d.bus == bus {
			names[n] = true
		}
	}
	keys := make([]string, 0, len(names))
	for n := range names {
		keys = append(keys, n)
	}
	sort.Strings(keys)
	for _, n := range keys {
		if n == an || strings.HasPrefix(n, "usb") {
			continue // the analyzer itself; the root hub
		}
		b, inB := before[n]
		a, inA := after[n]
		d := a
		if !inA {
			d = b
		}
		if d.hub {
			continue
		}
		p := BusPeer{Dev: n, Product: d.product, Gone: inB && !inA, New: inA && !inB}
		if inA && inB {
			p.URBs = a.urbs - b.urbs
			p.Reenumerated = a.devnum != b.devnum
			if p.URBs < 0 { // urbnum restarts with a new device instance
				p.URBs = a.urbs
			}
		}
		if unitFor != nil {
			for _, t := range d.ttys {
				if u := unitFor(t); u != "" {
					p.Unit = u
					break
				}
			}
		}
		peers = append(peers, p)
	}
	return bus, peers, ""
}

func readInt(path string) (int, error) {
	s := readTrim(path)
	if s == "" {
		return 0, os.ErrNotExist
	}
	return strconv.Atoi(s)
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// oneLine squashes output to one line, capped so a report stays readable.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 600 {
		s = s[:600] + "…"
	}
	return s
}

// tailLine is oneLine keeping the END of the output (where a debug log says why
// an acquisition ended), capped the same way.
func tailLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 600 {
		s = "…" + string(r[len(r)-600:])
	}
	return s
}

// keepTail caps kept output to its last n bytes.
func keepTail(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// reacqResult is a second acquisition's counter key: "_after_reset" when the
// analyzer was reset before it, so the reset's effect shows apart.
func reacqResult(r string, reset bool) string {
	if reset {
		return r + "_after_reset"
	}
	return r
}

// CaptureStats counts the broker's triggered captures by outcome since start.
type CaptureStats struct {
	// Acquisitions by result: ok, aborted (no samples), no_trigger (timed out), error.
	Acquisitions map[string]uint64
	// Second acquisitions after an abort, by result: ok, aborted, error, each
	// with "_after_reset" when the analyzer was reset before it.
	Reacquired map[string]uint64
	// The same for the timing op (streamed, untriggered): acquisitions by
	// result ok, aborted (no samples), error; and its second acquisitions.
	TimingAcquisitions map[string]uint64
	TimingReacquired   map[string]uint64
}

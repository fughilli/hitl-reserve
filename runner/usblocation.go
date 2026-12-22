package runner

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ioregUSB returns `ioreg -p IOUSB -l -w0` (the macOS USB plane with properties).
// A package var so tests can stand in a host.
var ioregUSB = func() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "ioreg", "-p", "IOUSB", "-l", "-w0").Output()
}

// ioregTTL bounds how stale a probe may be: /status probes every USB component
// under the engine lock, so one ioreg run serves a whole status call.
const ioregTTL = 2 * time.Second

var ioregCache struct {
	sync.Mutex
	at  time.Time
	out []byte
}

func cachedIOReg() ([]byte, error) {
	ioregCache.Lock()
	defer ioregCache.Unlock()
	if ioregCache.out != nil && time.Since(ioregCache.at) < ioregTTL {
		return ioregCache.out, nil
	}
	out, err := ioregUSB()
	if err != nil {
		return nil, err
	}
	ioregCache.out, ioregCache.at = out, time.Now()
	return out, nil
}

// usbDevice is one IOUSB node: its locationID (the physical port) and serial.
type usbDevice struct {
	location uint64
	serial   string
}

// parseIOReg pulls every USB device's locationID and serial out of ioreg's
// IOUSB plane. A node's location comes from its "locationID" property, or the
// "@<hex>" suffix of its "+-o Name@<hex>" line when the property is absent.
func parseIOReg(out []byte) []usbDevice {
	var devs []usbDevice
	var cur *usbDevice
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimLeft(sc.Text(), " |")
		if strings.HasPrefix(line, "+-o ") {
			devs = append(devs, usbDevice{})
			cur = &devs[len(devs)-1]
			name := strings.TrimPrefix(line, "+-o ")
			if i := strings.Index(name, "  <"); i >= 0 {
				name = name[:i]
			}
			if i := strings.LastIndex(name, "@"); i >= 0 {
				if v, err := strconv.ParseUint(name[i+1:], 16, 64); err == nil {
					cur.location = v
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		k, v, ok := strings.Cut(line, " = ")
		if !ok {
			continue
		}
		switch strings.Trim(k, `"`) {
		case "locationID":
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
				cur.location = n
			}
		case "USB Serial Number", "kUSBSerialNumberString":
			if cur.serial == "" {
				cur.serial = strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
	}
	return devs
}

// parseLocation reads a catalog locationID: hex with or without 0x ("0x01120000",
// "01120000").
func parseLocation(s string) (uint64, error) {
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x")
	return strconv.ParseUint(s, 16, 64)
}

// FormatLocation renders a locationID the way catalogs and /status spell it.
func FormatLocation(v uint64) string { return fmt.Sprintf("0x%08x", v) }

// probeUSBLocation finds the board at a macOS USB locationID. ok=false when the
// location is malformed, ioreg fails, or nothing is attached there; the Port is
// filled whenever the location parses, so /status still shows the port.
func probeUSBLocation(loc string) (BoardIdentity, bool) {
	want, err := parseLocation(loc)
	if err != nil {
		return BoardIdentity{}, false
	}
	b := BoardIdentity{Port: FormatLocation(want)}
	out, err := cachedIOReg()
	if err != nil {
		return b, false
	}
	for _, d := range parseIOReg(out) {
		if d.location == want && d.serial != "" {
			b.Serial = d.serial
			return b, true
		}
	}
	return b, false
}

// USBSerialAttached reports whether a device with this USB serial is anywhere in
// the macOS USB tree (`ioreg -p IOUSB`, cached like probeUSBLocation). Serials
// compare ignoring case and punctuation, so an iPhone UDID with or without its
// hyphen matches the serial the phone reports over USB. An error means ioreg
// itself failed (the answer is unknown, not "absent").
func USBSerialAttached(serial string) (bool, error) {
	out, err := cachedIOReg()
	if err != nil {
		return false, err
	}
	for _, d := range parseIOReg(out) {
		if d.serial != "" && SameSerial(d.serial, serial) {
			return true, nil
		}
	}
	return false, nil
}

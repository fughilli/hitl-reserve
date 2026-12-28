package analyzer

import (
	"fmt"
	"path/filepath"
	"time"
)

// After an abort the broker resets the analyzer's USB device before the second
// acquisition: in the rig-2 aborts of 2026-12-28 (sigrok exits 0 with no samples,
// empty stderr, a constant 1.2 s run) the state outlasted an immediate retry a
// third of the time. Only the analyzer is reset (a USB port reset of that one
// device, never its hub, which DUTs hang on too), and only when it is the only
// FX2 on the host: with two, nothing tells which one sigrok used.

// resetAnalyzer resets the analyzer and waits, bounded, until it is back on its
// port (same sysfs path; the FX2 may come back with a new device number, e.g.
// without its firmware). It returns what it did, for the abort report, and
// whether the device was reset and came back.
func (b *Broker) resetAnalyzer() (string, bool) {
	if b.cfg.ResetUSB == nil {
		return "", false
	}
	snap, err := busSnapshot(b.cfg.SysfsUSB)
	if err != nil {
		return fmt.Sprintf("not reset: sysfs unreadable (%v)", err), false
	}
	var fx2 []string
	for n, d := range snap {
		if fx2USBIDs[d.vidpid] && !d.hub && len(d.ttys) == 0 {
			fx2 = append(fx2, n)
		}
	}
	switch len(fx2) {
	case 0:
		return "not reset: analyzer not found in sysfs", false
	case 1:
	default:
		return fmt.Sprintf("not reset: %d analyzers on the host, sigrok's is unknown", len(fx2)), false
	}
	name := fx2[0]
	d := snap[name]
	t0 := time.Now()
	if err := b.cfg.ResetUSB(d.bus, d.devnum); err != nil {
		return fmt.Sprintf("not reset: %s: %v", name, err), false
	}
	deadline := t0.Add(b.cfg.ResetWait)
	for {
		dir := filepath.Join(b.cfg.SysfsUSB, name)
		vp := readTrim(filepath.Join(dir, "idVendor")) + ":" + readTrim(filepath.Join(dir, "idProduct"))
		if n, err := readInt(filepath.Join(dir, "devnum")); err == nil && n > 0 && fx2USBIDs[vp] {
			return fmt.Sprintf("reset %s (device %d -> %d), back after %d ms", name, d.devnum, n,
				time.Since(t0).Milliseconds()), true
		}
		if time.Now().After(deadline) {
			return fmt.Sprintf("reset %s: not back on its port after %s", name, b.cfg.ResetWait), false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

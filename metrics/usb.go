package metrics

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// USBSysfs is where ReadHost looks for USB ports (a package var so tests and
// non-standard hosts can point it elsewhere).
var USBSysfs = "/sys/bus/usb/devices"

// ReadOverCurrent sums every USB port's over_current_count under root (the
// kernel's per-port count of over-current events, hub ports and root ports alike:
// <root>/<hub-interface>/<port>/over_current_count). It is cumulative since boot.
// ok is false when no port exposes the counter (not Linux, or no USB).
func ReadOverCurrent(root string) (total uint64, ports int, ok bool) {
	files, _ := filepath.Glob(filepath.Join(root, "*", "*-port*", "over_current_count"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			continue
		}
		total += v
		ports++
	}
	return total, ports, ports > 0
}

func readUSB(h *HostStats) {
	if v, n, ok := ReadOverCurrent(USBSysfs); ok {
		h.USBOverCurrent, h.USBPorts, h.USBOverCurrentOK = v, n, true
	}
	h.CPUs = runtime.NumCPU()
}

package runner

// Chip identity from the USB descriptor: which Espressif chip family a board's
// built-in USB-Serial-JTAG controller says it is, read from sysfs with no I/O to
// the board at all.
//
// Every Espressif chip with a built-in USB-Serial-JTAG enumerates as the same
// 303a:1001, which is why a discovered or hand-written catalog entry can carry the
// wrong chip type unnoticed. The controller's bcdDevice differs between silicon
// generations, though: measured on the fleet (2026-12-23), every ESP32-C3 reads
// 0x0101 and every ESP32-C6 and ESP32-C5 reads 0x0102. The descriptor therefore
// tells a C3 (or S3, same controller generation) from a C6/C5/H2, but not a C6
// from a C5: that pair needs the ROM's chip id, which means resetting the board
// into its bootloader, so it is not done here.

import "strings"

// Espressif's USB-Serial-JTAG controller.
const (
	espressifVID     = "303a"
	usbSerialJTAGPID = "1001"
)

// usbSerialJTAGChips maps the controller's bcdDevice to the chips that report
// it. Only chips whose value is known go in: a chip in no entry is never judged.
var usbSerialJTAGChips = map[string][]string{
	"0101": {"esp32c3", "esp32s3"},
	"0102": {"esp32c6", "esp32c5", "esp32h2"},
}

// DescriptorChips returns the chips the board's USB descriptor allows, or nil
// when the descriptor says nothing (not a USB-Serial-JTAG device, e.g. behind a
// CH343 bridge; an unknown bcdDevice; or no descriptor read at all).
func (b BoardIdentity) DescriptorChips() []string {
	if !strings.EqualFold(b.VendorID, espressifVID) || !strings.EqualFold(b.ProductID, usbSerialJTAGPID) {
		return nil
	}
	return usbSerialJTAGChips[strings.ToLower(b.BCDDevice)]
}

// CatalogChip is the chip the catalog says a component is: its "chip:NAME"
// capability, else an "esp32..." type up to the first '-' or '+'
// ("esp32c6-quarantine" -> "esp32c6"). "" when the catalog names none.
func CatalogChip(c Component) string {
	for _, cap := range c.Capabilities {
		if chip, ok := strings.CutPrefix(cap, "chip:"); ok && chip != "" {
			return strings.ToLower(chip)
		}
	}
	t := strings.ToLower(c.Type)
	if !strings.HasPrefix(t, "esp32") {
		return ""
	}
	if i := strings.IndexAny(t, "-+"); i >= 0 {
		t = t[:i]
	}
	return t
}

// WrongChip reports whether the board's descriptor rules out the catalog's chip,
// with the chips the descriptor allows. It is false whenever either side is
// unknown: only a definite contradiction counts.
func WrongChip(c Component, b BoardIdentity) (bool, []string) {
	chip := CatalogChip(c)
	allowed := b.DescriptorChips()
	if chip == "" || allowed == nil || !knownChip(chip) {
		return false, allowed
	}
	for _, a := range allowed {
		if a == chip {
			return false, allowed
		}
	}
	return true, allowed
}

func knownChip(chip string) bool {
	for _, chips := range usbSerialJTAGChips {
		for _, c := range chips {
			if c == chip {
				return true
			}
		}
	}
	return false
}

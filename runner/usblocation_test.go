package runner

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// A trimmed `ioreg -p IOUSB -l -w0` from a Mac bench: a hub, two C6 boards (one
// with no locationID property, located only by its @suffix), and a phone.
const ioregSample = `+-o Root  <class IORegistryEntry, id 0x100000100, retain 31>
  +-o AppleT8112USBXHCI@00000000  <class AppleT8112USBXHCI, id 0x100000aa1, registered, matched, active, busy 0 (0 ms), retain 52>
    +-o USB2.1 Hub@01100000  <class IOUSBHostDevice, id 0x100000c01, registered, matched, active, busy 0 (1 ms), retain 30>
    | {
    |   "USB Product Name" = "USB2.1 Hub"
    |   "locationID" = 17825792
    | }
    | +-o USB JTAG/serial debug unit@01120000  <class IOUSBHostDevice, id 0x100000c55, registered, matched, active, busy 0 (2 ms), retain 22>
    | | {
    | |   "USB Serial Number" = "7C:0C:5F:CB:7D:9C"
    | |   "locationID" = 17956864
    | |   "kUSBSerialNumberString" = "7C:0C:5F:CB:7D:9C"
    | | }
    | +-o USB JTAG/serial debug unit@01130000  <class IOUSBHostDevice, id 0x100000c66, registered, matched, active, busy 0 (2 ms), retain 22>
    |   {
    |     "kUSBSerialNumberString" = "58:E6:C5:11:FC:B0"
    |   }
    +-o iPhone@02100000  <class IOUSBHostDevice, id 0x100000d01, registered, matched, active, busy 0 (5 ms), retain 40>
      {
        "USB Serial Number" = "00008110000A1B2C3D4E801E"
        "locationID" = 34603008
      }
`

func fakeIOReg(t *testing.T, out string) {
	t.Helper()
	old := ioregUSB
	ioregUSB = func() ([]byte, error) { return []byte(out), nil }
	ioregCache.Lock()
	ioregCache.out, ioregCache.at = nil, time.Time{}
	ioregCache.Unlock()
	t.Cleanup(func() {
		ioregUSB = old
		ioregCache.Lock()
		ioregCache.out = nil
		ioregCache.Unlock()
	})
}

func TestProbeUSBLocation(t *testing.T) {
	fakeIOReg(t, ioregSample)
	for _, tc := range []struct{ loc, serial string }{
		{"0x01120000", "7C:0C:5F:CB:7D:9C"},
		{"01130000", "58:E6:C5:11:FC:B0"}, // @suffix only, no 0x
		{"0x02100000", "00008110000A1B2C3D4E801E"},
	} {
		b, ok := ProbeBoard(Component{Name: "c6", USBLocation: tc.loc})
		if !ok || b.Serial != tc.serial {
			t.Errorf("%s: got %+v ok=%v, want serial %s", tc.loc, b, ok, tc.serial)
		}
		if !strings.HasPrefix(b.Port, "0x") || len(b.Port) != 10 {
			t.Errorf("%s: port %q not normalised", tc.loc, b.Port)
		}
	}
	// Nothing at the location: the port is still reported, ok=false.
	b, ok := ProbeBoard(Component{Name: "c6", USBLocation: "0x01140000"})
	if ok || b.Port != "0x01140000" || b.Serial != "" {
		t.Errorf("empty location: got %+v ok=%v", b, ok)
	}
}

// The darwin runner fills {usb_serial} from the board at the component's
// location and refuses a reservation whose match_serial pin isn't attached.
func TestDarwinUSBLocationEnvAndPin(t *testing.T) {
	fakeIOReg(t, ioregSample)
	d := NewDarwin(DarwinConfig{StateDir: t.TempDir()})
	c := Component{Name: "c6-a", USBLocation: "0x01120000", Env: map[string]string{"HITL_ADAPTER_SERIAL": SerialPlaceholder}}
	env, err := d.unitEnv(Unit{Name: "u", Components: []Component{c}})
	if err != nil || env["HITL_ADAPTER_SERIAL"] != "7C:0C:5F:CB:7D:9C" {
		t.Fatalf("env = %v err = %v", env, err)
	}
	c.MatchSerial = "7c0c5fcb7d9c"
	if _, err := d.unitEnv(Unit{Name: "u", Components: []Component{c}}); err != nil {
		t.Errorf("matching pin refused: %v", err)
	}
	c.MatchSerial = "AA:BB:CC:DD:EE:FF"
	_, err = d.Start(context.Background(), "r1", "o", "ssh-ed25519 AAAA k", Unit{Name: "u", Components: []Component{c}})
	if err == nil || !strings.Contains(err.Error(), "AA:BB:CC:DD:EE:FF") {
		t.Errorf("mismatched pin should fail Start naming the pin, got %v", err)
	}
}

// A real `ioreg -p IOUSB -l -w0` from hitl-rig-mac-2 (macOS, 2026-12-21): every
// bench C6 is found at its port with its serial.
func TestParseIORegRealMac(t *testing.T) {
	raw, err := os.ReadFile("testdata/ioreg-mac-2.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, d := range parseIOReg(raw) {
		if d.serial != "" {
			got[FormatLocation(d.location)] = d.serial
		}
	}
	for loc, ser := range map[string]string{
		"0x03110000": "98:88:E0:71:1B:88",
		"0x03120000": "98:88:E0:71:4F:54",
		"0x03131000": "98:88:E0:71:3C:DC",
		"0x03134000": "98:88:E0:71:0B:E0",
		"0x03140000": "98:88:E0:71:5F:C8",
	} {
		if got[loc] != ser {
			t.Errorf("%s: got %q, want %s", loc, got[loc], ser)
		}
	}
}

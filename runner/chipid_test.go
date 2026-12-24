package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func jtag(bcd string) BoardIdentity {
	return BoardIdentity{Port: "3-2.2", Serial: "02:00:00:00:00:c3", VendorID: "303a", ProductID: "1001", BCDDevice: bcd}
}

func TestCatalogChip(t *testing.T) {
	for _, tc := range []struct {
		c    Component
		want string
	}{
		{Component{Type: "esp32c6", Capabilities: []string{"flash", "chip:esp32c6"}}, "esp32c6"},
		{Component{Type: "esp32p4-c6", Capabilities: []string{"chip:esp32p4"}}, "esp32p4"}, // the capability wins
		{Component{Type: "esp32c6-quarantine"}, "esp32c6"},
		{Component{Type: "esp32c6+hackrf"}, "esp32c6"},
		{Component{Type: "ESP32C5"}, "esp32c5"},
		{Component{Type: "android-phone"}, ""},
		{Component{Type: "led-mapper-pi", Capabilities: []string{"wss-app"}}, ""},
	} {
		if got := CatalogChip(tc.c); got != tc.want {
			t.Errorf("CatalogChip(%+v) = %q, want %q", tc.c, got, tc.want)
		}
	}
}

func TestDescriptorChips(t *testing.T) {
	if got := jtag("0101").DescriptorChips(); !reflect.DeepEqual(got, []string{"esp32c3", "esp32s3"}) {
		t.Errorf("bcd 0101 = %v", got)
	}
	if got := jtag("0102").DescriptorChips(); !reflect.DeepEqual(got, []string{"esp32c6", "esp32c5", "esp32h2"}) {
		t.Errorf("bcd 0102 = %v", got)
	}
	for name, b := range map[string]BoardIdentity{
		"unknown bcd":       jtag("0199"),
		"CH343 bridge":      {VendorID: "1a86", ProductID: "55d3", BCDDevice: "0445"},
		"other 303a device": {VendorID: "303a", ProductID: "4001", BCDDevice: "0101"},
		"nothing read":      {Port: "1-1"},
	} {
		if got := b.DescriptorChips(); got != nil {
			t.Errorf("%s: DescriptorChips = %v, want nil (says nothing)", name, got)
		}
	}
}

func TestWrongChip(t *testing.T) {
	c6 := Component{Type: "esp32c6", Capabilities: []string{"chip:esp32c6"}}
	c5 := Component{Type: "esp32c5", Capabilities: []string{"chip:esp32c5"}}
	c3 := Component{Type: "esp32c3", Capabilities: []string{"chip:esp32c3"}}
	p4 := Component{Type: "esp32p4-c6", Capabilities: []string{"chip:esp32p4"}}
	phone := Component{Type: "android-phone"}
	for _, tc := range []struct {
		name  string
		c     Component
		b     BoardIdentity
		wrong bool
	}{
		{"C3 typed esp32c6 (train 1223-302)", c6, jtag("0101"), true},
		{"C6 typed esp32c3", c3, jtag("0102"), true},
		{"C6 typed esp32c6", c6, jtag("0102"), false},
		{"C5 typed esp32c5", c5, jtag("0102"), false},
		{"C5 typed esp32c6: same descriptor, not judged", c6, jtag("0102"), false},
		{"C3 typed esp32c3", c3, jtag("0101"), false},
		{"chip with no known descriptor is never judged", p4, jtag("0101"), false},
		{"no catalog chip", phone, jtag("0101"), false},
		{"bridge chip: descriptor says nothing", c6, BoardIdentity{VendorID: "1a86", ProductID: "55d3", BCDDevice: "0445"}, false},
		{"unknown bcd", c6, jtag("0103"), false},
	} {
		if got, _ := WrongChip(tc.c, tc.b); got != tc.wrong {
			t.Errorf("%s: WrongChip = %v, want %v", tc.name, got, tc.wrong)
		}
	}
}

func TestProbeBoardReadsDescriptor(t *testing.T) {
	root := t.TempDir()
	withSysClassTTY(t, filepath.Join(root, "sys/class/tty"))
	byPath := fakeBoard(t, root, "ttyACM5", "3-2.2", "02:00:00:00:00:c3")
	usbdev := filepath.Join(root, "sys/devices/pci0000:00/usb8", "3-2.2")
	for k, v := range map[string]string{"idVendor": "303a", "idProduct": "1001", "bcdDevice": "0101"} {
		must(t, os.WriteFile(filepath.Join(usbdev, k), []byte(v+"\n"), 0o644))
	}
	b, ok := ProbeBoard(Component{Name: "c6-x", Devices: []string{byPath + ":/dev/ttyACM0"}})
	if !ok {
		t.Fatalf("ProbeBoard: not ok")
	}
	if b.VendorID != "303a" || b.ProductID != "1001" || b.BCDDevice != "0101" {
		t.Fatalf("descriptor = %+v", b)
	}
	if wrong, _ := WrongChip(Component{Type: "esp32c6"}, b); !wrong {
		t.Fatal("a C3's descriptor under an esp32c6 entry is not flagged")
	}
}

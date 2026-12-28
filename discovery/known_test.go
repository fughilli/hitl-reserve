package discovery

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// knownMonitor is a port-keyed monitor over portRig with a settable clock.
func knownMonitor(t *testing.T, boards map[string]string) (*Monitor, string, *time.Time) {
	t.Helper()
	glob := portRig(t, boards)
	cfg := portCfg(glob)
	cfg.RetentionSeconds = 30
	now := time.Date(2026, 12, 26, 7, 28, 0, 0, time.UTC)
	m := NewMonitor(cfg, chipTypeCaps, nil)
	m.now = func() time.Time { return now }
	return m, filepath.Dir(glob), &now
}

func scan(t *testing.T, m *Monitor) map[string]bool {
	t.Helper()
	units, err := m.Scan()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, u := range units {
		out[u.Name] = true
	}
	return out
}

// A board on a catalog port that leaves the bus stays a unit (so the health checks
// suspend it and report it) and is listed as missing since it was last seen; a
// board on an unlisted port is dropped after retention as before. When the board
// comes back it is no longer missing and its device is the live one.
func TestKnownBoardThatLeavesStaysListedAsMissing(t *testing.T) {
	m, byID, now := knownMonitor(t, map[string]string{"1.2": "98:88:E0:11:F9:14", "1.4": "58:E6:C5:11:FC:B0"})
	if got := scan(t, m); !got["c6-003f08"] || !got["c6-11fcb0"] {
		t.Fatalf("initial units %v", got)
	}
	lastSeen := *now
	// portRig numbers the ttys in map order: remember where the returning board's
	// link pointed rather than assuming ttyACM0.
	target, err := os.Readlink(filepath.Join(byID, byIDName("98:88:E0:11:F9:14")))
	if err != nil {
		t.Fatal(err)
	}
	for _, mac := range []string{"98:88:E0:11:F9:14", "58:E6:C5:11:FC:B0"} {
		if err := os.Remove(filepath.Join(byID, byIDName(mac))); err != nil {
			t.Fatal(err)
		}
	}
	*now = now.Add(31 * time.Second)
	got := scan(t, m)
	if !got["c6-003f08"] {
		t.Fatalf("known board dropped after retention: %v", got)
	}
	if got["c6-11fcb0"] {
		t.Fatalf("board on an unlisted port kept: %v", got)
	}
	miss := m.Missing()
	if len(miss) != 1 || miss[0].Unit != "c6-003f08" || miss[0].Port != "1-1.2" || !miss[0].Since.Equal(lastSeen) {
		t.Fatalf("Missing() = %+v, want c6-003f08 on 1-1.2 since %s", miss, lastSeen)
	}
	// Still missing (and still since the same time) on later scans.
	*now = now.Add(time.Hour)
	scan(t, m)
	if miss := m.Missing(); len(miss) != 1 || !miss[0].Since.Equal(lastSeen) {
		t.Fatalf("Missing() moved: %+v", miss)
	}
	// It comes back.
	if err := os.Symlink(target, filepath.Join(byID, byIDName("98:88:E0:11:F9:14"))); err != nil {
		t.Fatal(err)
	}
	units, err := m.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Missing()) != 0 {
		t.Fatalf("still missing after it came back: %+v", m.Missing())
	}
	u, ok := unitByName(units, "c6-003f08")
	if !ok || strings.Contains(u.Components[0].Devices[0], placeholderDevice) {
		t.Fatalf("returned board's unit: %+v", u)
	}
}

// A catalog port with no board since the daemon started gets a placeholder unit
// once the retention window has passed, whose device never exists (so the health
// probe reports it missing), listed as missing since the start.
func TestKnownPortEmptyAtStartupGetsAPlaceholder(t *testing.T) {
	m, _, now := knownMonitor(t, map[string]string{"1.4": "58:E6:C5:11:FC:B0"})
	start := *now
	if got := scan(t, m); got["c6-003f08"] {
		t.Fatalf("placeholder before the retention window: %v", got)
	}
	*now = now.Add(31 * time.Second)
	units, err := m.Scan()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unitByName(units, "c6-003f08")
	if !ok {
		t.Fatalf("no placeholder for the empty catalog port: %+v", units)
	}
	if d := u.Components[0].Devices[0]; !strings.Contains(d, placeholderDevice+"1-1.2") {
		t.Fatalf("placeholder device %q", d)
	}
	if u.Type != "esp32c6" || u.SSHPort == 0 {
		t.Fatalf("placeholder unit %+v", u)
	}
	if miss := m.Missing(); len(miss) != 1 || !miss[0].Since.Equal(start) {
		t.Fatalf("Missing() = %+v, want since the start %s", miss, start)
	}
}

// fakeSysfs makes usbSysfsDir/<port>/{idVendor,bConfigurationValue}.
func fakeSysfs(t *testing.T, ports map[string]string) string { // port -> vendor id
	t.Helper()
	root := t.TempDir()
	for port, vid := range ports {
		if err := os.MkdirAll(filepath.Join(root, port), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, port, "idVendor"), vid+"\n")
		writeFile(t, filepath.Join(root, port, "bConfigurationValue"), "\n")
	}
	old := usbSysfsDir
	usbSysfsDir = root
	t.Cleanup(func() { usbSysfsDir = old })
	return root
}

func readCfg(t *testing.T, root, port string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, port, "bConfigurationValue"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// An Espressif board left unconfigured on a catalog port whose unit is missing is
// configured again (configuration 1), at most reconfigMax times, reconfigEvery
// apart. An unconfigured device that is not Espressif's, or on a port the catalog
// does not list, is never touched. Coming back restores the budget.
func TestUnconfiguredEspressifBoardOnACatalogPortIsReconfigured(t *testing.T) {
	m, _, now := knownMonitor(t, map[string]string{"1.4": "58:E6:C5:11:FC:B0"})
	m.cfg.PortNames["rig-a"]["1-1.3"] = "c6-hub3" // a catalog port holding a non-Espressif device
	root := fakeSysfs(t, map[string]string{"1-1.2": "303a", "1-1.3": "0bda", "1-1.9": "303a"})
	scan(t, m)
	*now = now.Add(31 * time.Second)
	scan(t, m) // placeholders: c6-003f08 and c6-hub3 missing -> first attempt on 1-1.2
	if got := readCfg(t, root, "1-1.2"); got != "1" {
		t.Fatalf("1-1.2 not reconfigured: %q", got)
	}
	if readCfg(t, root, "1-1.3") != "" || readCfg(t, root, "1-1.9") != "" {
		t.Fatal("touched a non-Espressif device or a port outside the catalog")
	}
	if st := m.reconfig["1-1.2"]; st.attempts != 1 {
		t.Fatalf("attempts = %d", st.attempts)
	}
	// Still unconfigured (the write didn't take): retried only reconfigEvery apart,
	// and never more than reconfigMax times.
	for i := 0; i < 10; i++ {
		writeFile(t, filepath.Join(root, "1-1.2", "bConfigurationValue"), "\n")
		*now = now.Add(5 * time.Second)
		scan(t, m)
	}
	if st := m.reconfig["1-1.2"]; st.attempts != 3 || !st.gaveUp {
		t.Fatalf("after 50 s: %+v, want 3 attempts then give up", st)
	}
	*now = now.Add(time.Hour)
	writeFile(t, filepath.Join(root, "1-1.2", "bConfigurationValue"), "\n")
	scan(t, m)
	if got := readCfg(t, root, "1-1.2"); got != "" {
		t.Fatalf("wrote past the budget: %q", got)
	}
	if st := m.reconfig["1-1.2"]; st.attempts != reconfigMax {
		t.Fatalf("attempts grew past the budget: %+v", st)
	}
	// The board comes back on its own: missing cleared, budget restored.
	m.present("c6-003f08", *now)
	if _, ok := m.reconfig["1-1.2"]; ok {
		t.Fatal("budget not restored after the board came back")
	}
}

// Serial keying has no catalog ports: nothing is kept, placed or reconfigured.
func TestSerialKeyHasNoKnownBoards(t *testing.T) {
	glob := portRig(t, map[string]string{"1.2": "98:88:E0:11:F9:14"})
	cfg := portCfg(glob)
	cfg.Key = "serial"
	root := fakeSysfs(t, map[string]string{"1-1.2": "303a"})
	now := time.Date(2026, 12, 26, 7, 28, 0, 0, time.UTC)
	m := NewMonitor(cfg, chipTypeCaps, nil)
	m.now = func() time.Time { return now }
	scan(t, m)
	if err := os.Remove(filepath.Join(filepath.Dir(glob), byIDName("98:88:E0:11:F9:14"))); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * time.Second)
	if got := scan(t, m); len(got) != 0 {
		t.Fatalf("units kept under serial keying: %v", got)
	}
	if len(m.Missing()) != 0 || readCfg(t, root, "1-1.2") != "" {
		t.Fatal("serial keying reported or reconfigured a board")
	}
}

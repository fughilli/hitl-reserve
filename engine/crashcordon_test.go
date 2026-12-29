package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A host that went down while the daemon ran (power cut, thermal poweroff: a new boot id)
// comes back cordoned, and stays so across restarts until released; a clean stop, or a
// daemon restart on the same boot, does not cordon.
func TestCrashCordon(t *testing.T) {
	dir := t.TempDir()
	boot := filepath.Join(dir, "boot_id")
	state := filepath.Join(dir, "state")
	setBoot := func(id string) {
		if err := os.WriteFile(boot, []byte(id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := func() *Manager {
		return New("h", time.Minute, nil, WithStateDir(state), WithCrashCordon(boot))
	}
	cordoned := func(m *Manager) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.cordoned
	}

	setBoot("boot-1")
	m := start() // first start ever: no marker
	if cordoned(m) {
		t.Fatal("first start cordoned")
	}
	m = start() // daemon crashed and restarted, same boot
	if cordoned(m) {
		t.Fatal("same-boot daemon restart cordoned")
	}
	m.StoppedCleanly()
	setBoot("boot-2") // planned reboot: the daemon was stopped first
	m = start()
	if cordoned(m) {
		t.Fatal("clean stop + reboot cordoned")
	}
	setBoot("boot-3") // the host went down while the daemon ran
	m = start()
	if !cordoned(m) {
		t.Fatal("host that went down did not come back cordoned")
	}
	m.StoppedCleanly()
	m = start() // still in maintenance until released (persisted like a manual cordon)
	if !cordoned(m) {
		t.Fatal("cordon lost across a restart")
	}
	m.Uncordon(context.Background())
	m = start()
	if cordoned(m) {
		t.Fatal("released host cordoned again")
	}
}

// Without the option (or a state dir) nothing is written and nothing is cordoned.
func TestCrashCordonOffByDefault(t *testing.T) {
	dir := t.TempDir()
	m := New("h", time.Minute, nil, WithStateDir(dir))
	m.StoppedCleanly()
	if _, err := os.Stat(filepath.Join(dir, runningMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker written without the option: %v", err)
	}
	m = New("h", time.Minute, nil, WithCrashCordon(filepath.Join(dir, "nope")))
	if m.cordoned {
		t.Fatal("cordoned without a state dir")
	}
}

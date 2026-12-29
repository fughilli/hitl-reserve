package engine

import (
	"log"
	"os"
	"path/filepath"
	"strings"
)

// runningMarker is written under the state dir while the daemon runs (holding the host's
// boot id) and removed on a clean stop (StoppedCleanly). Found at startup with a DIFFERENT
// boot id, it means the host itself went down while the daemon ran: a power cut, a thermal
// poweroff, a kernel panic or watchdog reset. The same boot id is only a daemon restart.
const runningMarker = "running"

// DefaultBootIDPath is the kernel's per-boot random id (Linux).
const DefaultBootIDPath = "/proc/sys/kernel/random/boot_id"

// WithCrashCordon makes a host that went down without a clean stop come back in
// maintenance (cordoned, persisted like a manual cordon): nothing new starts on it until an
// operator has looked at why it went down and lifts it (POST /maintenance/release). A
// planned reboot stops the daemon first (SIGTERM), so it comes back as it was. Needs a state
// dir; bootIDPath is where the boot id is read ("" = DefaultBootIDPath).
func WithCrashCordon(bootIDPath string) Option {
	return func(m *Manager) {
		if bootIDPath == "" {
			bootIDPath = DefaultBootIDPath
		}
		m.crashBootIDPath = bootIDPath
	}
}

func (m *Manager) runningPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, runningMarker)
}

// checkUncleanBoot runs once from New, after the persisted state is loaded. It reports
// whether the previous run ended with the host going down, and arms the marker for this run.
func (m *Manager) checkUncleanBoot() bool {
	p := m.runningPath()
	if m.crashBootIDPath == "" || p == "" {
		return false
	}
	raw, err := os.ReadFile(m.crashBootIDPath)
	if err != nil {
		log.Printf("maintenance: crash cordon off: boot id unreadable: %v", err)
		return false
	}
	boot := strings.TrimSpace(string(raw))
	unclean := false
	if prev, err := os.ReadFile(p); err == nil {
		was := strings.TrimSpace(string(prev))
		if was != "" && was != boot {
			unclean = true
			log.Printf("maintenance: the host went down while the daemon ran (boot %s, now %s): starting cordoned until released", was, boot)
		} else {
			log.Printf("maintenance: daemon restarted without a clean stop on the same boot: not cordoned")
		}
	}
	if err := os.MkdirAll(m.stateDir, 0o755); err != nil {
		log.Printf("maintenance: mkdir state dir: %v", err)
	}
	if err := os.WriteFile(p, []byte(boot+"\n"), 0o644); err != nil {
		log.Printf("maintenance: write %s: %v", p, err)
	}
	return unclean
}

// StoppedCleanly marks a clean stop (SIGTERM / SIGINT, after the server shut down): the next
// start is not taken for a host that went down.
func (m *Manager) StoppedCleanly() {
	if p := m.runningPath(); p != "" && m.crashBootIDPath != "" {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("maintenance: remove %s: %v", p, err)
		}
	}
}

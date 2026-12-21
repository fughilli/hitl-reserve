package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBin writes an executable shell script that logs its argv to log and prints
// out for the commands it is asked to fake.
func fakeBin(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho \"$0 $*\" >> "+filepath.Join(dir, "log")+"\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func readLog(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(b)
}

func TestPodmanAdoptAndCleanupExcept(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", `
case "$1" in
inspect)
  case "$4" in
  hitl-live) echo "true u0" ;;
  hitl-other) echo "true u9" ;;
  hitl-dead) echo "false u0" ;;
  *) echo "no such container" >&2; exit 125 ;;
  esac ;;
ps) printf 'hitl-live\nhitl-stale\n' ;;
esac
`)
	state := filepath.Join(dir, "state")
	_ = os.MkdirAll(filepath.Join(state, "stale"), 0o755)
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: state})
	ctx := context.Background()
	if err := p.Adopt(ctx, "live", Unit{Name: "u0"}); err != nil {
		t.Fatalf("running container must adopt: %v", err)
	}
	if err := p.Adopt(ctx, "dead", Unit{Name: "u0"}); err == nil {
		t.Fatal("a stopped container must not adopt")
	}
	if err := p.Adopt(ctx, "gone", Unit{Name: "u0"}); err == nil {
		t.Fatal("a missing container must not adopt")
	}
	if err := p.Adopt(ctx, "other", Unit{Name: "u0"}); err == nil {
		t.Fatal("a container on another unit must not adopt")
	}
	if err := p.CleanupExcept(ctx, map[string]bool{"live": true}); err != nil {
		t.Fatal(err)
	}
	log := readLog(t, dir)
	if !strings.Contains(log, "rm -f hitl-stale") || strings.Contains(log, "rm -f hitl-live") {
		t.Fatalf("cleanup must remove only the unheld container:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(state, "stale")); !os.IsNotExist(err) {
		t.Fatal("the unheld container's state dir must go")
	}
}

func TestPodmanRunInOwnScope(t *testing.T) {
	dir := t.TempDir()
	podman := fakeBin(t, dir, "podman", "")
	sdrun := fakeBin(t, dir, "systemd-run", "")
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, SystemdRun: sdrun})
	if _, err := p.podmanRun(context.Background(), "abc", []string{"run", "-d", "img"}); err != nil {
		t.Fatal(err)
	}
	log := readLog(t, dir)
	want := "--scope --quiet --collect --slice=machine.slice --unit=hitl-env-abc"
	if !strings.Contains(log, want) || !strings.Contains(log, "-- "+podman+" run -d img") {
		t.Fatalf("podman run must go through systemd-run --scope:\n%s", log)
	}
	// Without SystemdRun, podman is called directly.
	p2 := NewPodman(PodmanConfig{Podman: podman, StateDir: dir})
	_ = os.Remove(filepath.Join(dir, "log"))
	_, _ = p2.podmanRun(context.Background(), "abc", []string{"run", "-d", "img"})
	if l := readLog(t, dir); strings.Contains(l, "systemd-run") || !strings.Contains(l, "podman run -d img") {
		t.Fatalf("direct run: %s", l)
	}
}

func TestDarwinAdopt(t *testing.T) {
	dir := t.TempDir()
	d := NewDarwin(DarwinConfig{StateDir: dir, Host: "mac"})
	ctx := context.Background()
	if _, err := d.Start(ctx, "keep", "o", "ssh-ed25519 AAAA k", Unit{Name: "u"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, "drop", "o", "ssh-ed25519 BBBB k", Unit{Name: "u2"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Adopt(ctx, "keep", Unit{Name: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Adopt(ctx, "nope", Unit{Name: "u"}); err == nil {
		t.Fatal("unknown grant must not adopt")
	}
	if err := d.CleanupExcept(ctx, map[string]bool{"keep": true}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "authorized_keys"))
	if !strings.Contains(string(b), "AAAA") || strings.Contains(string(b), "BBBB") {
		t.Fatalf("authorized_keys after cleanup:\n%s", b)
	}
}

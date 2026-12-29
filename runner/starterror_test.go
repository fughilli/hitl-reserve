package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The reason a client gets names what the container runtime said, never a value from
// the unit's environment, even when the runtime repeats it.
func TestStartErrorReasonHasNoEnvironmentValues(t *testing.T) {
	dir := t.TempDir()
	podman := filepath.Join(dir, "podman")
	script := `#!/bin/sh
[ "$1" = run ] || exit 0
echo 'pulling' >&2
echo 'Error: bad env hunter2-long and hunter2 and a\"b\"c: port is already allocated' >&2
exit 125
`
	if err := os.WriteFile(podman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := NewPodman(PodmanConfig{Podman: podman, StateDir: dir, Image: "img", SSHUser: "agent"})
	_, err := p.Start(context.Background(), "r1", "a", "ssh-ed25519 AAAA t", Unit{Name: "u0",
		Env: map[string]string{"A": "hunter2", "B": "hunter2-long", "C": `a"b"c`}})
	if err == nil {
		t.Fatal("want an error")
	}
	want := "container runtime: exit status 125: Error: bad env *** and *** and ***: port is already allocated"
	if got := PublicReason(err); got != want {
		t.Errorf("reason %q\nwant   %q", got, want)
	}
	if !strings.Contains(err.Error(), "hunter2") {
		t.Error("the log's error must stay complete")
	}
	if got := PublicReason(os.ErrPermission); got != "see the daemon's log" {
		t.Errorf("unknown error: %q", got)
	}
}

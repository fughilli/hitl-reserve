package runner

import (
	"cmp"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// StartError is a failed Start with a Reason fit for the reservation's client. Err
// has everything (the whole command line, with the unit's environment values) and is
// for the daemon's log only.
type StartError struct {
	Reason string
	Err    error
}

func (e *StartError) Error() string { return e.Err.Error() }
func (e *StartError) Unwrap() error { return e.Err }

// PublicReason is what a client may be told about a failed Start: only what a runner
// wrote for clients, since any other error may carry credentials.
func PublicReason(err error) string {
	var mm *BoardMismatchError
	if errors.As(err, &mm) {
		return mm.Error()
	}
	var se *StartError
	if errors.As(err, &se) {
		return se.Reason
	}
	return "see the daemon's log"
}

// maxReason bounds the runtime's own words in a reason.
const maxReason = 300

// containerReason is the reason for a failed `podman run args`: how it ended and the
// last line it printed, without the values of the environment it was given.
func containerReason(err error, out string, args []string) string {
	reason := "container runtime"
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		reason += ": " + exit.Error()
	}
	var values []string
	for i := 1; i < len(args); i++ {
		if _, v, ok := strings.Cut(args[i], "="); ok && args[i-1] == "-e" && len(v) >= 4 {
			quoted := strconv.Quote(v)
			values = append(values, v, quoted[1:len(quoted)-1])
		}
	}
	// Longest first: a value may be part of another.
	slices.SortFunc(values, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, v := range values {
		out = strings.ReplaceAll(out, v, "***")
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if len(last) > maxReason {
		last = strings.ToValidUTF8(last[:maxReason], "") + "..."
	}
	if last != "" {
		reason += ": " + last
	}
	return reason
}

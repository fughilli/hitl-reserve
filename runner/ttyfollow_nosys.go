//go:build !linux || !(amd64 || arm64)

package runner

import "errors"

// openEnvOfPID: following ttys needs Linux (openat2, cgroup device programs) on
// amd64 or arm64.
func openEnvOfPID(pid int, withGate bool) (envFS, func(gateState) (ttyGate, error), error) {
	return nil, nil, errors.New("following serial ttys needs linux on amd64 or arm64")
}

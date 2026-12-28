package runner

// Board binding: a reservation is tied to the USB serial of each board it was
// granted, not to the tty name it was handed.
//
// The environment gets a board's serial tty as a plain device node (/dev/ttyACM2,
// see ttyname.go). The kernel hands tty names out first come, first served, so
// when a hub glitch re-enumerates two boards at once the name can move to the
// OTHER board: on hitl-rig-2 at 2026-12-26 07:28:59Z c6-11f914 dropped (USB
// error -71) and c6-10ffcc, re-enumerating beside it, came back as ttyACM2. The
// reservation on c6-11f914 then drove c6-10ffcc for a minute, and the next
// reservation granted c6-10ffcc (on the same ttyACM2) had its board flashed and
// reset under it. Both tests failed, each blamed on the wrong lamp.
//
// So each environment records, at Start, the serial of the board behind every tty
// it maps in (BoardBinding), and checks it: at Start against the serial the
// catalog or discovery promised, then again whenever asked (CheckBoards, polled by
// the daemon every second, which is how a re-enumeration is noticed). A node that
// is absent or mid-enumeration is not a mismatch (a board resetting during a
// flash looks like that). A node that now belongs to a board with a DIFFERENT
// serial is: the environment is killed at once, cutting its access to the other
// board, and the error names both serials so the engine fails the reservation as
// rig-down. The environment never carries on with the other board.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// BoardBinding is one board an environment was granted.
type BoardBinding struct {
	// Component is the unit component the board backs.
	Component string `json:"component"`
	// Node is the host tty node mapped into the environment (e.g. /dev/ttyACM2).
	Node string `json:"node"`
	// Port is the physical USB port the board was on at Start (e.g. "3-2.2").
	Port string `json:"port,omitempty"`
	// Serial is the board's USB serial (an ESP32-C6's is its MAC).
	Serial string `json:"serial"`
}

// BoardMismatchError reports a tty node that no longer (or never did) belong to
// the board a reservation was granted.
type BoardMismatchError struct {
	Unit, Component, Node, Port string
	// Want is the granted board's serial; Got the serial now behind Node.
	Want, Got string
	// AtStart is true when the mismatch was found before the environment started.
	AtStart bool
}

func (e *BoardMismatchError) Error() string {
	port := ""
	if e.Port != "" {
		port = " (USB port " + e.Port + ")"
	}
	if e.AtStart {
		return fmt.Sprintf("unit %s component %s: %s is board %s%s, but the reservation was granted board %s; environment not started",
			e.Unit, e.Component, e.Node, e.Got, port, e.Want)
	}
	return fmt.Sprintf("unit %s component %s: %s re-enumerated as board %s%s, but the reservation holds board %s; access cut, the other board is not used",
		e.Unit, e.Component, e.Node, e.Got, port, e.Want)
}

// BoardChecker is implemented by a Runner that binds environments to board
// serials. CheckBoards returns a *BoardMismatchError (after cutting the
// environment's device access) when a granted board was replaced; nil otherwise,
// including for an unknown id.
type BoardChecker interface {
	CheckBoards(ctx context.Context, id string) error
}

// expectedSerial is the serial a component is promised to be: the catalog's
// MatchSerial, else the board serial discovery recorded for it (HITL_ADAPTER_SERIAL
// is the attached board's own USB serial everywhere in the stack).
func expectedSerial(c Component) string {
	if c.MatchSerial != "" {
		return c.MatchSerial
	}
	if s := c.Env["HITL_ADAPTER_SERIAL"]; !strings.Contains(s, SerialPlaceholder) {
		return s // discovery's live read; a "{usb_serial}" template promises nothing
	}
	return ""
}

// serialAt reads the USB serial of the board that owns host tty node, through
// sysfs. ok=false while the node is absent or the board is mid-enumeration.
func serialAt(node string) (serial, port string, ok bool) {
	portDir, portID, err := resolveUSBPort(node)
	if err != nil {
		return "", "", false
	}
	s := readAttr(portDir, "serial")
	if s == "" {
		return "", portID, false
	}
	return s, portID, true
}

// bindBoards resolves every tty a unit maps in to the board behind it and returns
// the bindings. It errors with a *BoardMismatchError when a board already differs
// from the serial its component was promised.
func bindBoards(unit Unit) ([]BoardBinding, error) {
	var out []BoardBinding
	for _, c := range unit.Components {
		if c.Kind == "network" || c.USBLocation != "" {
			continue
		}
		want := expectedSerial(c)
		for _, d := range c.Devices {
			host := ttyOf(d)
			if host == "" {
				continue
			}
			real := host
			if r, err := filepath.EvalSymlinks(host); err == nil {
				real = r
			}
			got, port, ok := serialAt(real)
			if !ok {
				if want != "" {
					// Not attached right now; bind to the promise so a different
					// board appearing on this node is still caught.
					out = append(out, BoardBinding{Component: c.Name, Node: real, Serial: want})
				}
				continue
			}
			if want != "" && !SameSerial(got, want) {
				return nil, &BoardMismatchError{Unit: unit.Name, Component: c.Name, Node: real, Port: port,
					Want: want, Got: got, AtStart: true}
			}
			out = append(out, BoardBinding{Component: c.Name, Node: real, Port: port, Serial: got})
		}
	}
	return out, nil
}

// checkBindings returns the first binding whose node now belongs to a board with
// another serial.
func checkBindings(unitName string, bs []BoardBinding) *BoardMismatchError {
	for _, b := range bs {
		if b.Serial == "" {
			continue
		}
		got, port, ok := serialAt(b.Node)
		if !ok || SameSerial(got, b.Serial) {
			continue
		}
		return &BoardMismatchError{Unit: unitName, Component: b.Component, Node: b.Node, Port: port,
			Want: b.Serial, Got: got}
	}
	return nil
}

// boundEnv is one environment's bindings, kept by the PodmanRunner.
type boundEnv struct {
	Unit   string         `json:"unit"`
	Boards []BoardBinding `json:"boards"`
}

const bindingsFile = "boards.json"

// saveBindings persists an environment's bindings so a restarted daemon (Adopt)
// keeps checking the same boards.
func saveBindings(stateDir, id string, b boundEnv) {
	raw, err := json.Marshal(b)
	if err != nil {
		return
	}
	dir := filepath.Join(stateDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("podman: %s: board bindings not saved: %v", id, err)
		return
	}
	if err := os.WriteFile(filepath.Join(dir, bindingsFile), raw, 0o600); err != nil {
		log.Printf("podman: %s: board bindings not saved: %v", id, err)
	}
}

func loadBindings(stateDir, id string) (boundEnv, bool) {
	raw, err := os.ReadFile(filepath.Join(stateDir, id, bindingsFile))
	if err != nil {
		return boundEnv{}, false
	}
	var b boundEnv
	if json.Unmarshal(raw, &b) != nil {
		return boundEnv{}, false
	}
	return b, true
}

func describeBindings(bs []BoardBinding) string {
	parts := make([]string, 0, len(bs))
	for _, b := range bs {
		parts = append(parts, b.Component+"="+b.Serial+"@"+b.Node)
	}
	return strings.Join(parts, " ")
}

// bind records an environment's bindings (memory and disk).
func (p *PodmanRunner) bind(id string, b boundEnv) {
	p.mu.Lock()
	p.bound[id] = b
	p.mu.Unlock()
	saveBindings(p.cfg.StateDir, id, b)
	if len(b.Boards) > 0 {
		log.Printf("podman: %s bound unit %s to boards %s", containerName(id), b.Unit, describeBindings(b.Boards))
	}
}

func (p *PodmanRunner) unbind(id string) {
	p.mu.Lock()
	delete(p.bound, id)
	p.mu.Unlock()
}

// killEnv is how CheckBoards cuts an environment's access; a package var so tests
// can observe it.
var killEnv = func(ctx context.Context, p *PodmanRunner, id string) error {
	lctx, cancel := lifecycleCtx(ctx)
	defer cancel()
	_, err := p.podman(lctx, "kill", "--signal", "KILL", containerName(id))
	return err
}

// CheckBoards re-reads the serial behind every tty environment id was granted.
// On a mismatch it kills the environment at once (SIGKILL: no grace period in
// which the holder keeps driving the other board), stops checking it, and
// returns the *BoardMismatchError for the engine to fail the reservation with.
func (p *PodmanRunner) CheckBoards(ctx context.Context, id string) error {
	p.mu.Lock()
	f := p.follow[id]
	p.mu.Unlock()
	if f != nil {
		// Followed ttys: every follower re-checks and moves its nodes (all of
		// them, two-phase; see syncAllFollowers); one found late is cut there.
		// The fixed bindings' node names are stale once a board has moved.
		p.syncAllFollowers(ctx)
	}
	p.mu.Lock()
	b, ok := p.bound[id]
	f = p.follow[id]
	late := p.late[id]
	delete(p.late, id)
	p.mu.Unlock()
	var mm *BoardMismatchError
	switch {
	case late != nil:
		mm = late // a sync already cut it
	case f != nil:
		return nil
	case ok:
		mm = checkBindings(b.Unit, b.Boards)
	}
	if mm == nil {
		return nil
	}
	p.unbind(id)
	p.unfollow(id)
	p.stopUSBSync(id)
	log.Printf("podman: %s: %v", containerName(id), mm)
	if late != nil {
		return mm
	}
	if err := killEnv(ctx, p, id); err != nil {
		log.Printf("podman: %s: kill after board mismatch: %v (release removes it)", containerName(id), err)
	}
	return mm
}

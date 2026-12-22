package health

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

// Probe kinds, reported in api.UnitHealth.Probe.
const (
	ProbeADB         = "adb"          // Android phone: adb -s SERIAL get-state == device
	ProbeIOS         = "ios"          // iPhone: its UDID is in the USB tree (darwin)
	ProbeUSB         = "usb"          // tty board: link resolves, port + identity, tty opens
	ProbeUSBLocation = "usb-location" // darwin board: present at its IOKit location
	ProbeNetwork     = "network"      // network component (probe "tcp" only): TCP connect to its address
)

// Env keys a component uses to name a phone (the same ones the reservation
// environment gets).
const (
	envAndroidSerial = "HITL_ANDROID_SERIAL"
	envIOSUDID       = "HITL_IOS_UDID"
	envADB           = "ADB"
	envADBSocket     = "ADB_SERVER_SOCKET"
)

// Prober runs one component's check. Every OS touchpoint is a field so a test
// drives it with fakes; NewProber fills the real ones. A probe never takes longer
// than its context allows (the Monitor bounds each one).
type Prober struct {
	// ADB is the adb binary when a component's env names none ($ADB).
	ADB string
	// SerialOpen enables the "tty opens" part of the USB check. Opening with
	// O_NONBLOCK|O_NOCTTY raises DTR and RTS together and closing drops them
	// together, which never resets an Espressif USB-Serial-JTAG board (that needs
	// RTS up with DTR down); measured on an idle board before enabling it.
	SerialOpen bool

	// Run runs a command with extra env and returns its stdout.
	Run func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
	// Board resolves a component's USB tty / location to the attached board.
	Board func(runner.Component) (runner.BoardIdentity, bool)
	// Resolve returns the real device node a host device path points at.
	Resolve func(path string) (string, error)
	// Open opens and closes a tty without waiting for carrier.
	Open func(ctx context.Context, path string) error
	// SerialAttached reports whether a USB serial is attached (darwin ioreg).
	SerialAttached func(serial string) (bool, error)
	// Dial connects to a TCP address.
	Dial func(ctx context.Context, addr string) error
	// GOOS is the host OS ("darwin" enables the ioreg-based phone check).
	GOOS string

	mu     sync.Mutex
	warned map[string]bool
}

// NewProber returns a Prober wired to the real host.
func NewProber(adb string, serialOpen bool, goos string) *Prober {
	return &Prober{
		ADB:            adb,
		SerialOpen:     serialOpen,
		Run:            runCmd,
		Board:          runner.ProbeBoard,
		Resolve:        filepath.EvalSymlinks,
		Open:           openTTY,
		SerialAttached: runner.USBSerialAttached,
		Dial:           dialTCP,
		GOOS:           goos,
	}
}

// Kind is the check Probe would run for c ("" = nothing to probe).
func (p *Prober) Kind(c runner.Component) string {
	if c.Probe == "off" {
		return ""
	}
	switch {
	case c.Env[envAndroidSerial] != "":
		return ProbeADB
	case c.Env[envIOSUDID] != "":
		if p.GOOS == "darwin" {
			return ProbeIOS
		}
		return ""
	case c.Kind == "network":
		// Opt-in only: a network DUT may be down on purpose (a test power-cycles or
		// netboots it and recovers it itself), and suspending it would block the
		// very test that brings it back.
		if c.Probe == "tcp" && c.Address != "" {
			return ProbeNetwork
		}
		return ""
	case c.USBLocation != "":
		return ProbeUSBLocation
	case firstTTY(c) != "":
		return ProbeUSB
	}
	return ""
}

// Probe checks one component. It returns the check that ran ("" = nothing
// probeable, err is nil) and why it failed.
func (p *Prober) Probe(ctx context.Context, c runner.Component) (string, error) {
	kind := p.Kind(c)
	var err error
	switch kind {
	case ProbeADB:
		err = p.adb(ctx, c)
	case ProbeIOS:
		err = p.ios(c)
	case ProbeNetwork:
		err = p.Dial(ctx, withPort(c.Address, "22"))
	case ProbeUSBLocation:
		err = p.usbLocation(c)
	case ProbeUSB:
		err = p.usb(ctx, c)
	}
	if err == nil && ctx.Err() != nil {
		err = fmt.Errorf("probe timed out: %w", ctx.Err())
	}
	var nt errNoTool
	if errors.As(err, &nt) {
		p.warnOnce(c.Name, nt.msg)
		return "", nil
	}
	return kind, err
}

// errNoTool: the check cannot run on this host (a missing binary). The component
// is then unprobed, never failed: a daemon misconfiguration must not read as
// broken hardware.
type errNoTool struct{ msg string }

func (e errNoTool) Error() string { return e.msg }

func (p *Prober) warnOnce(name, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.warned == nil {
		p.warned = map[string]bool{}
	}
	if !p.warned[name] {
		p.warned[name] = true
		log.Printf("health: component %s is NOT probed: %s", name, msg)
	}
}

func (p *Prober) adb(ctx context.Context, c runner.Component) error {
	bin := c.Env[envADB]
	if bin == "" {
		bin = p.ADB
	}
	if bin == "" {
		bin = "adb"
	}
	var env []string
	if s := c.Env[envADBSocket]; s != "" {
		env = append(env, envADBSocket+"="+s)
	}
	serial := c.Env[envAndroidSerial]
	out, err := p.Run(ctx, env, bin, "-s", serial, "get-state")
	state := strings.TrimSpace(string(out))
	if errors.Is(err, exec.ErrNotFound) {
		// The host has no adb: that is the daemon's configuration (--adb), not the
		// phone. Never suspend a phone for it; say so loudly instead.
		return errNoTool{fmt.Sprintf("adb binary %q not found (set --adb or the component's ADB env)", bin)}
	}
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("adb -s %s get-state timed out", serial)
		}
		msg := strings.TrimSpace(errText(err))
		return fmt.Errorf("adb -s %s get-state: %s", serial, msg)
	}
	if state != "device" {
		return fmt.Errorf("adb -s %s get-state: %q, not device", serial, state)
	}
	return nil
}

func (p *Prober) ios(c runner.Component) error {
	udid := c.Env[envIOSUDID]
	ok, err := p.SerialAttached(udid)
	if err != nil {
		return fmt.Errorf("USB tree unreadable: %v", err)
	}
	if !ok {
		return fmt.Errorf("iPhone %s not on USB", udid)
	}
	return nil
}

func (p *Prober) usbLocation(c runner.Component) error {
	b, ok := p.Board(c)
	if !ok {
		return fmt.Errorf("no board at USB location %s", c.USBLocation)
	}
	return matchIdentity(c, b)
}

func (p *Prober) usb(ctx context.Context, c runner.Component) error {
	tty := firstTTY(c)
	real, err := p.Resolve(tty)
	if err != nil {
		return fmt.Errorf("device %s missing", tty)
	}
	b, ok := p.Board(c)
	if !ok {
		return fmt.Errorf("device %s: no USB board behind it", tty)
	}
	if err := matchIdentity(c, b); err != nil {
		return err
	}
	if p.SerialOpen && c.Probe != "presence" {
		if err := p.Open(ctx, real); err != nil {
			return fmt.Errorf("tty %s (port %s) does not open: %v", real, b.Port, err)
		}
	}
	return nil
}

// matchIdentity checks the cheap, passive identity: a component pinned to one
// board (MatchSerial) must find that board's serial at its port.
func matchIdentity(c runner.Component, b runner.BoardIdentity) error {
	if c.MatchSerial != "" && !runner.SameSerial(b.Serial, c.MatchSerial) {
		return fmt.Errorf("board at port %s is serial %q, catalog pins %q", b.Port, b.Serial, c.MatchSerial)
	}
	return nil
}

// firstTTY is the host side of the component's first serial device mapping.
func firstTTY(c runner.Component) string {
	for _, d := range c.Devices {
		host := d
		if i := strings.LastIndex(d, ":/"); i >= 0 {
			host = d[:i]
		}
		base := filepath.Base(host)
		if strings.HasPrefix(host, "/dev/serial/") || strings.HasPrefix(base, "ttyACM") ||
			strings.HasPrefix(base, "ttyUSB") || strings.HasPrefix(base, "cu.") {
			if strings.ContainsAny(host, "*?[") {
				if m, _ := filepath.Glob(host); len(m) > 0 {
					return m[0]
				}
				return host
			}
			return host
		}
	}
	return ""
}

func withPort(addr, port string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, port)
}

func errText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		return string(ee.Stderr)
	}
	return err.Error()
}

func runCmd(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = time.Second // a wedged child's pipes never hold the probe past its timeout
	return cmd.Output()
}

// openTTY opens and closes a tty without blocking on carrier. A kernel stuck in
// open (a wedged USB device) cannot be cancelled, so the open runs aside and the
// probe gives up at the context deadline; the stuck goroutine ends with the open.
func openTTY(ctx context.Context, path string) error {
	done := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
		if err == nil {
			err = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("open hung past the probe timeout")
	}
}

func dialTCP(ctx context.Context, addr string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect %s: %v", addr, err)
	}
	return conn.Close()
}

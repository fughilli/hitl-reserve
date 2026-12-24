package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

// Probe kinds, reported in api.UnitHealth.Probe.
const (
	ProbeADB         = "adb"          // Android phone: the adb server says SERIAL is "device"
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
	// SerialOpen enables the "tty opens" part of the USB check. Opening with
	// O_NONBLOCK|O_NOCTTY raises DTR and RTS together and closing drops them
	// together, which never resets an Espressif USB-Serial-JTAG board (that needs
	// RTS up with DTR down); measured on an idle board before enabling it.
	SerialOpen bool

	// ADBState asks the adb server at addr for a device's state.
	ADBState func(ctx context.Context, addr, serial string) (string, error)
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

	// The ssh probe of network DUTs (sshprobe.go): off unless SSHKey is set and
	// the component's type has checks.
	SSHKey      string
	SSHChecks   map[string]SSHChecks
	SSHEvery    time.Duration
	SSHTimeout  time.Duration
	SSHRun      func(ctx context.Context, key, user, ip, port, script string) (string, error)
	ResolveHost func(ctx context.Context, host string) (string, error)
	Now         func() time.Time
	lastSSH     map[string]time.Time

	mu     sync.Mutex
	warned map[string]bool
}

// NewProber returns a Prober wired to the real host.
func NewProber(serialOpen bool, goos string) *Prober {
	return &Prober{
		SerialOpen:     serialOpen,
		ADBState:       adbState,
		Board:          runner.ProbeBoard,
		Resolve:        filepath.EvalSymlinks,
		Open:           openTTY,
		SerialAttached: runner.USBSerialAttached,
		Dial:           dialTCP,
		GOOS:           goos,
		SSHRun:         sshRun,
		ResolveHost:    resolveHost,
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
		// A network DUT's own tests may take its address down on purpose, so a TCP
		// connect is opt-in ("probe": "tcp"); the ssh probe runs when the host has
		// a key and checks for the component's type.
		if c.Probe == "tcp" && c.Address != "" {
			return ProbeNetwork
		}
		if _, ok := p.SSHChecks[c.Type]; ok && p.SSHKey != "" {
			if _, host, _ := sshTarget(c); host != "" {
				return ProbeSSH
			}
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
	case ProbeSSH:
		if !p.sshDue(c.Name) {
			return "", nil // not due: nothing recorded this sweep
		}
		err = p.ssh(ctx, c)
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

// errNoTool: the check cannot run on this host (no adb server). The component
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

// adb asks the host's running adb server for the phone's state, over the adb
// host protocol (host-serial:SERIAL:get-state). It never execs adb: an adb client
// with no server starts one, and a server started by this (root) daemon would
// hold a different adb key than the one the phones authorised, so every later
// session would see them "unauthorized". No server reachable leaves the phone
// unprobed (the server is host infrastructure, not the phone).
func (p *Prober) adb(ctx context.Context, c runner.Component) error {
	addr := adbServerAddr(c.Env[envADBSocket])
	serial := c.Env[envAndroidSerial]
	state, err := p.ADBState(ctx, addr, serial)
	var nt errNoTool
	switch {
	case errors.As(err, &nt):
		return err
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("adb get-state %s timed out", serial)
	case err != nil:
		return fmt.Errorf("adb get-state %s: %s", serial, err)
	case state != "device":
		return fmt.Errorf("adb get-state %s: %q, not device", serial, state)
	}
	return nil
}

// adbServerAddr turns $ADB_SERVER_SOCKET ("tcp:HOST:PORT" or "tcp:PORT"; unset is
// adb's default) into a dial address.
func adbServerAddr(sock string) string {
	rest, ok := strings.CutPrefix(sock, "tcp:")
	switch {
	case !ok || rest == "":
		return "127.0.0.1:5037"
	case !strings.Contains(rest, ":"):
		return "127.0.0.1:" + rest
	}
	return rest
}

// adbState is the real ADBState: one host-protocol request to the adb server at
// addr. The reply is "OKAY" + 4-hex length + state ("device", "offline",
// "unauthorized", ...) or "FAIL" + 4-hex length + why ("device 'X' not found").
func adbState(ctx context.Context, addr, serial string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctx.Err() == nil {
			return "", errNoTool{fmt.Sprintf("no adb server at %s (%v); not starting one", addr, err)}
		}
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	svc := "host-serial:" + serial + ":get-state"
	if _, err := fmt.Fprintf(conn, "%04x%s", len(svc), svc); err != nil {
		return "", err
	}
	return readADBReply(conn)
}

func readADBReply(r io.Reader) (string, error) {
	var head [8]byte
	n, err := io.ReadFull(r, head[:])
	if n < 4 {
		return "", fmt.Errorf("adb server: short reply: %v", err)
	}
	status := string(head[:4])
	if n < 8 {
		if status == "FAIL" {
			return "", errors.New("adb server: FAIL")
		}
		return "", fmt.Errorf("adb server: short reply %q", head[:n])
	}
	size, perr := strconv.ParseUint(string(head[4:8]), 16, 16)
	if perr != nil {
		return "", fmt.Errorf("adb server: bad length %q", head[4:8])
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return "", fmt.Errorf("adb server: short reply: %v", err)
	}
	switch status {
	case "OKAY":
		return string(body), nil
	case "FAIL":
		return "", errors.New(string(body))
	}
	return "", fmt.Errorf("adb server: unexpected reply %q", head[:4])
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

// TimeoutFor is the bound on c's probe when it needs longer than the monitor's
// default (an ssh round trip to a Pi); 0 = the default.
func (p *Prober) TimeoutFor(c runner.Component) time.Duration {
	if p.Kind(c) == ProbeSSH {
		if p.SSHTimeout > 0 {
			return p.SSHTimeout
		}
		return DefaultSSHTimeout
	}
	return 0
}

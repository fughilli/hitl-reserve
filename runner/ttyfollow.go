package runner

// Following a board's serial tty across re-enumeration (PodmanConfig.FollowTTY).
//
// An environment used to get each board's tty as a fixed device node: podman
// --device /dev/ttyACM6, i.e. char device 166:6 inside the container, with
// HITL_TTY=/dev/ttyACM6. The kernel hands tty numbers out per enumeration, lowest
// free first, and a number stays taken while anything still holds the old node
// open. So when a board re-enumerates (a hub glitch, a chip reset that drops USB)
// while its old node is held, it comes back under a NEW number, and the
// environment's node then points at nothing: the test reads a silent board that is
// in fact running (hitl-rig-5, 2026-12-28 18:40:17, port 6-1: ttyACM6 -> ttyACM5,
// right after the flash's final reset). Worse, the freed number can be taken by
// ANOTHER board, and the environment's node then reaches that board (hitl-rig-2,
// 2026-12-26 07:29: boardbind.go cuts such an environment once it notices).
//
// With FollowTTY the environment holds the board, not the number:
//
//   - Each tty is followed by its USB interface (e.g. "6-1:1.0", stable per
//     physical port) AND the board's USB serial. A tty is this board's only when
//     both match, read from sysfs at that moment.
//   - The board's node lives in the environment's /dev under its CURRENT host
//     kernel name (so sysfs lookups by name stay right, see ttyname.go), and the
//     daemon replaces it when the name moves. It writes through
//     /proc/<pid>/root/dev: the environment itself can't make device nodes
//     (--cap-drop mknod), so it only ever has the nodes put there for it.
//   - HITL_TTY (and every env value that named the tty) is a stable symlink,
//     /dev/hitl/serial-<component>, pointing at the current node. The catalog's
//     path (/dev/ttyACM0) and the host by-id path point at that symlink. They
//     stay valid across any number of re-enumerations.
//   - Safety first. A node is removed as soon as its tty is gone (a kernel
//     uevent wakes the daemon, and CheckBoards re-checks every second): the kernel
//     can't give that number to another board before the board's own disconnect
//     has finished, so the node is normally gone well before the number can be
//     reused. A new node is made only for a tty whose interface and serial are
//     this board's. If a check ever finds that a node the environment still had
//     already belongs to another board (the daemon was late), the node is removed
//     and the environment is cut and failed as rig-down, exactly as before: it
//     may have reached the other board, and nothing proves it didn't.
//   - The device cgroup allows the tty major (166:* for ttyACM) so a moved node
//     can be opened without restarting the environment; which minors it can reach
//     is decided by which nodes exist in its /dev, and only the daemon makes those.
//
// When a board comes back under a new name, the daemon also logs which processes
// still held the old node when it vanished (the hold is what makes the kernel
// pick a new number), so the holder can be fixed.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// procRoot is /proc; a package var so tests can point holder scans elsewhere.
var procRoot = "/proc"

// followLinkDir is where the stable names live inside the environment.
const followLinkDir = "/dev/hitl"

// followedTTY is one serial tty an environment follows.
type followedTTY struct {
	Component string `json:"component"`
	// Iface is the tty's USB interface id ("6-1:1.0"): its port and interface,
	// stable across re-enumeration on the same physical port.
	Iface string `json:"iface"`
	// Serial is the board's USB serial; a tty on Iface is this board's only if it
	// matches.
	Serial string `json:"serial"`
	// Link is the stable in-environment path (/dev/hitl/serial-dut).
	Link string `json:"link"`
	// Aliases are in-environment paths that point at Link: the catalog's path and
	// the host's by-id path.
	Aliases []string `json:"aliases,omitempty"`
	// Name/Major/Minor are the node the environment has now ("" = none: the board
	// is absent or mid-enumeration).
	Name  string `json:"name,omitempty"`
	Major int    `json:"major,omitempty"`
	Minor int    `json:"minor,omitempty"`

	// TTYMajor is the tty driver's major (166 for ttyACM), kept while the tty
	// has no node, so stray nodes of that major are still swept.
	TTYMajor int `json:"tty_major,omitempty"`

	lostName             string   // the name it had when it vanished, until it is back
	lostMajor, lostMinor int      // its number
	wantHolders          bool     // holders not looked up yet
	holders              []string // who still held the old node when it vanished
}

// ttyFollower keeps one environment's tty nodes on its boards.
type ttyFollower struct {
	mu   sync.Mutex
	unit string
	// fs is the environment's root (from /proc/<pid>/root, held open so a
	// recycled pid can't redirect it); gate its tty device gate.
	fs   envFS
	gate ttyGate
	ttys []*followedTTY
}

// hostTTY is a host tty on a USB interface, as sysfs shows it now.
type hostTTY struct {
	name, iface, port, serial string
	major, minor              int
}

// scanTTYs lists the host's USB ttys with the serial of the board behind each.
// A tty whose "dev" attribute isn't readable yet (mid-registration) is skipped.
func scanTTYs() []hostTTY {
	ents, err := os.ReadDir(sysClassTTY)
	if err != nil {
		return nil
	}
	var out []hostTTY
	for _, e := range ents {
		name := e.Name()
		real, err := filepath.EvalSymlinks(filepath.Join(sysClassTTY, name, "device"))
		if err != nil {
			continue
		}
		portDir, portID, err := resolveUSBPort(name)
		if err != nil {
			continue
		}
		major, minor, err := readDevNode(filepath.Join(sysClassTTY, name, "dev"))
		if err != nil {
			continue
		}
		out = append(out, hostTTY{name: name, iface: filepath.Base(real), port: portID,
			serial: readAttr(portDir, "serial"), major: major, minor: minor})
	}
	return out
}

// ttyIface returns the USB interface id of host tty node ("6-1:1.0").
func ttyIface(node string) (string, error) {
	real, err := filepath.EvalSymlinks(filepath.Join(sysClassTTY, filepath.Base(node), "device"))
	if err != nil {
		return "", err
	}
	return filepath.Base(real), nil
}

// followLink is the stable in-environment name of a component's n-th tty.
func followLink(component string, n int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(component) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name := "serial-" + b.String()
	if n > 0 {
		name += "-" + strconv.Itoa(n)
	}
	return followLinkDir + "/" + name
}

// envRel maps an in-environment /dev path to a path relative to the
// environment's root ("/dev/ttyACM5" -> "dev/ttyACM5"), or "" for a path outside
// /dev.
func envRel(p string) string {
	rel, ok := strings.CutPrefix(filepath.Clean(p), "/dev/")
	if !ok || rel == "" || strings.HasPrefix(rel, "..") {
		return ""
	}
	return "dev/" + rel
}

// envFS changes files in an environment's root. Every path is relative to that
// root and resolved inside it (openat2 RESOLVE_IN_ROOT): the environment owns its
// /dev and can turn any directory there into a symlink, which must never lead the
// daemon (root on the host) out of it.
type envFS interface {
	// mknod makes rel a char device major:minor; rel must not exist.
	mknod(rel string, major, minor int) error
	// isNode reports whether rel is itself (no symlink) char device major:minor.
	isNode(rel string, major, minor int) bool
	// remove removes rel itself (never what a symlink points at); absent is fine.
	remove(rel string) error
	// symlink atomically makes rel a symlink to target, making parent dirs.
	symlink(rel, target string) error
	readlink(rel string) (string, error)
	close()
}

// ttyGate is the kernel-side gate on which tty device numbers the environment
// may open at all (a cgroup device program, see ttygate_linux.go). The device
// node is only the way in; the gate is what makes an old number unusable even
// through a handle the environment kept (an O_PATH fd, a hard link) after the
// node was removed.
type ttyGate interface {
	// followMajor makes every number of major closed unless allowed.
	followMajor(major int) error
	allow(major, minor int) error
	deny(major, minor int) error
	close()
}

// sync brings the environment's nodes in line with where its boards are now.
// It returns a *BoardMismatchError when a number the environment still had was
// already held by a tty that isn't provably its board's (the number is closed
// and the node removed either way).
func (f *ttyFollower) sync() (*BoardMismatchError, error) {
	return f.syncWith(scanTTYs())
}

func (f *ttyFollower) syncWith(host []hostTTY) (*BoardMismatchError, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var mm *BoardMismatchError
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Pass 1: close every number that isn't provably this board's any more,
	// then remove its node. Diagnostics come after, so they never delay it.
	var lost []*followedTTY
	for _, t := range f.ttys {
		if t.Name == "" {
			continue
		}
		var now *hostTTY // whatever has this device number now
		for i := range host {
			if host[i].major == t.Major && host[i].minor == t.Minor {
				now = &host[i]
			}
		}
		if now != nil && now.name == t.Name && now.iface == t.Iface && SameSerial(now.serial, t.Serial) {
			keep(f.ensureNode(t.Name, t.Major, t.Minor)) // still ours; (re)make if missing
			continue
		}
		if err := f.gate.deny(t.Major, t.Minor); err != nil {
			keep(fmt.Errorf("close %d:%d: %w", t.Major, t.Minor, err))
		}
		keep(f.fs.remove("dev/" + t.Name))
		// The number is held by something else: unless it is this board's own port
		// coming back mid-enumeration (serial not readable yet), the environment
		// may have reached another board.
		if now != nil && mm == nil && !(now.iface == t.Iface && now.serial == "") {
			got := now.serial
			if got == "" {
				got = "unknown (interface " + now.iface + ")"
			}
			mm = &BoardMismatchError{Unit: f.unit, Component: t.Component, Node: "/dev/" + t.Name,
				Port: now.port, Want: t.Serial, Got: got}
		}
		t.lostName = t.Name
		lost = append(lost, t)
	}
	for _, t := range lost {
		// Who still holds it is looked up after every environment's numbers are
		// closed (scanHolders), not here.
		t.lostMajor, t.lostMinor, t.wantHolders = t.Major, t.Minor, true
		t.holders = nil
		t.Name, t.Major, t.Minor = "", 0, 0
	}
	if mm != nil {
		// Don't hand the environment anything more; it is being cut.
		return mm, firstErr
	}

	// Pass 2: expose each board where it is now: open its number, then make the
	// node.
	for _, t := range f.ttys {
		if t.Name != "" {
			continue
		}
		var h *hostTTY
		for i := range host {
			if host[i].iface == t.Iface && host[i].serial != "" && SameSerial(host[i].serial, t.Serial) {
				h = &host[i]
			}
		}
		if h == nil {
			continue // absent or mid-enumeration: no node until it is back
		}
		if err := f.gate.followMajor(h.major); err != nil {
			keep(err)
			continue
		}
		if err := f.gate.allow(h.major, h.minor); err != nil {
			keep(fmt.Errorf("open %d:%d: %w", h.major, h.minor, err))
			continue
		}
		if err := f.ensureNode(h.name, h.major, h.minor); err != nil {
			keep(err)
			_ = f.gate.deny(h.major, h.minor)
			continue
		}
		t.Name, t.Major, t.Minor = h.name, h.major, h.minor
		t.TTYMajor = h.major
		keep(f.point(t))
		if t.lostName != "" && t.lostName != h.name {
			held := "nothing found holding it"
			if t.wantHolders {
				held = "not looked up (it came back within one check)"
			}
			if len(t.holders) > 0 {
				held = "still held open by " + strings.Join(t.holders, "; ")
			}
			log.Printf("podman: %s component %s: board %s re-enumerated as %s (was %s; the old node was %s); followed it",
				f.unit, t.Component, t.Serial, h.name, t.lostName, held)
		}
		t.lostName, t.holders, t.wantHolders = "", nil, false
	}
	keep(f.placeAliases())
	return mm, firstErr
}

// scanHolders looks up who still holds the numbers that vanished since the last
// call: holding one is what makes the kernel pick a new number for the board.
func (f *ttyFollower) scanHolders() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.ttys {
		if t.wantHolders {
			t.holders = holdersOf(t.lostMajor, t.lostMinor)
			t.wantHolders = false
		}
	}
}

// ensureNode makes /dev/<name> in the environment char device major:minor,
// replacing whatever else is at that path.
func (f *ttyFollower) ensureNode(name string, major, minor int) error {
	rel := "dev/" + name
	if f.fs.isNode(rel, major, minor) {
		return nil
	}
	if err := f.fs.remove(rel); err != nil {
		return err
	}
	if err := f.fs.mknod(rel, major, minor); err != nil {
		return fmt.Errorf("mknod /%s (%d:%d): %w", rel, major, minor, err)
	}
	return nil
}

// charDev returns the device number of the char device at p (following
// symlinks), ok=false if p isn't one.
func charDev(p string) (int, bool) {
	fi, err := os.Stat(p)
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Rdev), true
}

// point (re)points t's stable link at its current node.
func (f *ttyFollower) point(t *followedTTY) error {
	return f.fs.symlink(envRel(t.Link), relLink(t.Link, "/dev/"+t.Name))
}

// placeAliases points every alias at its stable link, except where one of the
// environment's real nodes now sits on the alias path (a board renamed onto
// it): the node stays, and the alias comes back once the node moves away.
func (f *ttyFollower) placeAliases() error {
	nodes := map[string]bool{}
	for _, t := range f.ttys {
		if t.Name != "" {
			nodes["/dev/"+t.Name] = true
		}
	}
	var firstErr error
	for _, t := range f.ttys {
		for _, a := range t.Aliases {
			if nodes[filepath.Clean(a)] || envRel(a) == "" {
				continue
			}
			target := relLink(a, t.Link)
			if cur, err := f.fs.readlink(envRel(a)); err == nil && cur == target {
				continue
			}
			if err := f.fs.symlink(envRel(a), target); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// relLink is the relative symlink target from link to target (both
// in-environment paths).
func relLink(link, target string) string {
	r, err := filepath.Rel(filepath.Dir(link), target)
	if err != nil {
		return target
	}
	return r
}

// holdersOf lists the processes holding char device major:minor open (at most 8),
// as "pid N (comm) [scope]".
func holdersOf(major, minor int) []string {
	want := makedev(major, minor)
	pids, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var out []string
	for _, pe := range pids {
		pid := pe.Name()
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(procRoot, pid, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if d, ok := charDev(filepath.Join(procRoot, pid, "fd", fd.Name())); ok && d == want {
				out = append(out, describeProc(pid))
				break
			}
		}
		if len(out) >= 8 {
			break
		}
	}
	sort.Strings(out)
	return out
}

func describeProc(pid string) string {
	comm := readAttr(filepath.Join(procRoot, pid), "comm")
	s := "pid " + pid + " (" + comm + ")"
	if cg := readAttr(filepath.Join(procRoot, pid), "cgroup"); cg != "" {
		// "0::/machine.slice/libpod-<id>.scope/..." -> the environment's scope.
		for _, part := range strings.Split(cg, "/") {
			if strings.HasPrefix(part, "libpod-") || strings.HasPrefix(part, "hitl-env-") {
				if len(part) > 24 {
					part = part[:24]
				}
				s += " [" + part + "]"
				break
			}
		}
	}
	return s
}

// isTTYUevent reports whether a kernel uevent (NUL-separated "KEY=value" fields
// after an "action@devpath" header) adds or removes a tty.
func isTTYUevent(msg []byte) bool {
	var tty, action bool
	for _, f := range strings.Split(string(msg), "\x00") {
		switch f {
		case "SUBSYSTEM=tty":
			tty = true
		case "ACTION=add", "ACTION=remove":
			action = true
		}
	}
	return tty && action
}

const followFile = "follow.json"

type savedFollow struct {
	Unit string         `json:"unit"`
	TTYs []*followedTTY `json:"ttys"`
}

var saveMu sync.Mutex

func saveFollow(stateDir, id string, f *ttyFollower) {
	saveMu.Lock()
	defer saveMu.Unlock()
	f.mu.Lock()
	raw, err := json.Marshal(savedFollow{Unit: f.unit, TTYs: f.ttys})
	f.mu.Unlock()
	if err != nil {
		return
	}
	dir := filepath.Join(stateDir, id)
	if err = os.MkdirAll(dir, 0o700); err == nil {
		tmp := filepath.Join(dir, followFile+".new")
		if err = os.WriteFile(tmp, raw, 0o600); err == nil {
			err = os.Rename(tmp, filepath.Join(dir, followFile))
		}
	}
	if err != nil {
		log.Printf("podman: %s: tty follow state not saved: %v", id, err)
	}
}

func loadFollow(stateDir, id string) (*ttyFollower, bool) {
	raw, err := os.ReadFile(filepath.Join(stateDir, id, followFile))
	if err != nil {
		return nil, false
	}
	var s savedFollow
	if json.Unmarshal(raw, &s) != nil || len(s.TTYs) == 0 {
		return nil, false
	}
	return &ttyFollower{unit: s.Unit, ttys: s.TTYs}, true
}

// followPlan is how a unit's ttys are exposed when followed.
type followPlan struct {
	follower *ttyFollower
	devices  []string          // podman --device values
	renames  map[string]string // env value -> stable link
	majors   []int             // tty majors for the device cgroup
}

// planFollow decides, for a unit's resolved devices, which ttys are followed. It
// returns nil (the unit keeps the fixed mapping of planDevices) when a tty can't
// be followed: its board's interface or serial can't be read now, or the unit's
// catalog paths collide with host names (see planDevices).
func planFollow(unitName string, devs []resolvedDevice, comps []string, boards []BoardBinding) *followPlan {
	base := planDevices(devs)
	if !base.rename {
		return nil
	}
	fp := &followPlan{follower: &ttyFollower{unit: unitName}, renames: map[string]string{}}
	majors := map[int]bool{}
	perComp := map[string]int{}
	for i, d := range devs {
		if !(d.container != "" && isTTYPath(d.container) && isHostTTY(d.real)) {
			if d.container == "" {
				fp.devices = append(fp.devices, d.real)
			} else {
				fp.devices = append(fp.devices, d.real+":"+d.container)
			}
			continue
		}
		iface, err := ttyIface(d.real)
		if err != nil {
			log.Printf("podman: %s: %s can't be followed (%v); fixed mapping", unitName, d.real, err)
			return nil
		}
		serial := ""
		for _, b := range boards {
			if b.Node == d.real {
				serial = b.Serial
			}
		}
		if serial == "" {
			s, _, ok := serialAt(d.real)
			if !ok {
				log.Printf("podman: %s: no board serial behind %s; fixed mapping", unitName, d.real)
				return nil
			}
			serial = s
		}
		major, minor, err := readDevNode(filepath.Join(sysClassTTY, filepath.Base(d.real), "dev"))
		if err != nil {
			log.Printf("podman: %s: %s device number unreadable (%v); fixed mapping", unitName, d.real, err)
			return nil
		}
		link := followLink(comps[i], perComp[comps[i]])
		perComp[comps[i]]++
		t := &followedTTY{Component: comps[i], Iface: iface, Serial: serial, Link: link,
			Name: filepath.Base(d.real), Major: major, Minor: minor, TTYMajor: major}
		if d.container != d.real {
			t.Aliases = append(t.Aliases, d.container)
		}
		if d.host != d.real && strings.HasPrefix(d.host, "/dev/") && !isHostTTY(d.host) {
			t.Aliases = append(t.Aliases, d.host) // e.g. /dev/serial/by-id/usb-…-if00
		}
		fp.follower.ttys = append(fp.follower.ttys, t)
		// Only the board's own current node; the catalog path becomes a symlink
		// (no second node that would keep this number after the board moves).
		fp.devices = append(fp.devices, d.real+":"+d.real)
		for _, v := range []string{d.container, d.real, d.host} {
			fp.renames[v] = link
		}
		majors[major] = true
	}
	if len(fp.follower.ttys) == 0 {
		return nil
	}
	if len(fp.follower.ttys) > 1 {
		// Several boards: a board renamed onto another one's catalog tty name
		// would take that path over. Their env names the stable links; leave out
		// the catalog tty paths (by-id aliases name one board and stay).
		for _, t := range fp.follower.ttys {
			var keep []string
			for _, a := range t.Aliases {
				if !isHostTTY(a) {
					keep = append(keep, a)
				}
			}
			t.Aliases = keep
		}
	}
	for m := range majors {
		fp.majors = append(fp.majors, m)
	}
	sort.Ints(fp.majors)
	return fp
}

// openEnv opens environment id's root and its tty device gate. adopt says the
// environment was started by an earlier daemon (reuse its gate). A package var
// so tests can supply fakes.
var openEnv = func(ctx context.Context, p *PodmanRunner, id string, adopt bool) (envFS, ttyGate, error) {
	out, err := p.podman(ctx, "inspect", "--format", "{{.State.Pid}}", containerName(id))
	if err != nil {
		return nil, nil, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid <= 0 {
		return nil, nil, fmt.Errorf("container %s has no pid (%q)", containerName(id), strings.TrimSpace(out))
	}
	return openEnvOfPID(pid, adopt)
}

// startFollow attaches follower f to running environment id: it opens the
// environment's root and tty gate, opens the boards' current numbers, puts the
// stable links and aliases in place, checks every node, and keeps them current
// from then on.
func (p *PodmanRunner) startFollow(ctx context.Context, id string, f *ttyFollower, adopt bool) error {
	fs, gate, err := openEnv(ctx, p, id, adopt)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		fs.close()
		gate.close()
		return err
	}
	f.mu.Lock()
	f.fs, f.gate = fs, gate
	var first error
	for _, t := range f.ttys {
		for _, m := range []int{t.Major, t.TTYMajor} {
			if m != 0 && first == nil {
				first = gate.followMajor(m)
			}
		}
		if t.Name != "" && first == nil {
			first = gate.allow(t.Major, t.Minor)
		}
		if t.Name != "" && first == nil {
			first = f.point(t)
		}
	}
	f.mu.Unlock()
	if first != nil {
		return fail(first)
	}
	mm, err := f.sync()
	if mm != nil {
		return fail(mm)
	}
	if err != nil {
		return fail(err)
	}
	p.mu.Lock()
	if old := p.follow[id]; old != nil && old != f {
		old.release()
	}
	p.follow[id] = f
	p.mu.Unlock()
	saveFollow(p.cfg.StateDir, id, f)
	p.followOnce.Do(func() { go p.followEvents() })
	var names []string
	for _, t := range f.ttys {
		names = append(names, t.Component+"="+t.Serial+"@"+t.Iface+" as "+t.Link)
	}
	log.Printf("podman: %s follows %s", containerName(id), strings.Join(names, " "))
	return nil
}

// release closes the follower's handles on the environment.
func (f *ttyFollower) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fs != nil {
		f.fs.close()
	}
	if f.gate != nil {
		f.gate.close()
	}
	f.fs, f.gate = nil, nil
}

func (p *PodmanRunner) unfollow(id string) {
	p.mu.Lock()
	f := p.follow[id]
	delete(p.follow, id)
	p.mu.Unlock()
	if f != nil {
		f.release()
	}
}

// syncFollow runs one sync of environment id's follower and persists any move.
func (p *PodmanRunner) syncFollow(id string, f *ttyFollower, host []hostTTY) *BoardMismatchError {
	f.mu.Lock()
	gone := f.fs == nil
	f.mu.Unlock()
	if gone {
		return nil // released (stopped) meanwhile
	}
	mm, err := f.syncWith(host)
	if err != nil {
		log.Printf("podman: %s: tty follow: %v", containerName(id), err)
	}
	if mm == nil {
		saveFollow(p.cfg.StateDir, id, f)
	}
	return mm
}

// syncFollowOne is CheckBoards' sync of one environment.
func (p *PodmanRunner) syncFollowOne(id string, f *ttyFollower) *BoardMismatchError {
	mm := p.syncFollow(id, f, scanTTYs())
	f.scanHolders()
	return mm
}

// followEvents syncs every followed environment as soon as a tty appears or
// vanishes on the host (a kernel uevent), so a vanished board's number is closed
// before it can be handed to another board. CheckBoards' 1 s poll is the
// fallback when uevents aren't available.
func (p *PodmanRunner) followEvents() {
	kick := make(chan struct{}, 1)
	go watchTTYUevents(kick)
	for range kick {
		p.syncAllFollowers(context.Background())
	}
}

// syncAllFollowers syncs every followed environment (one sysfs scan for all);
// one found late is cut at once and its mismatch kept for CheckBoards to fail
// the reservation with.
func (p *PodmanRunner) syncAllFollowers(ctx context.Context) {
	p.mu.Lock()
	fs := make(map[string]*ttyFollower, len(p.follow))
	for id, f := range p.follow {
		fs[id] = f
	}
	p.mu.Unlock()
	host := scanTTYs()
	for id, f := range fs {
		mm := p.syncFollow(id, f, host)
		if mm == nil {
			continue
		}
		p.mu.Lock()
		delete(p.follow, id)
		p.late[id] = mm
		p.mu.Unlock()
		log.Printf("podman: %s: %v", containerName(id), mm)
		if err := killEnv(ctx, p, id); err != nil {
			log.Printf("podman: %s: kill after board mismatch: %v (release removes it)", containerName(id), err)
		}
		f.release()
	}
	for _, f := range fs {
		f.scanHolders()
	}
}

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

	lostName string   // the name it had when it vanished, until it is back
	holders  []string // who still held the old node when it vanished
}

// ttyFollower keeps one environment's tty nodes on its boards.
type ttyFollower struct {
	mu   sync.Mutex
	unit string
	// devRoot is the environment's /dev as the host sees it
	// (/proc/<pid>/root/dev).
	devRoot string
	ttys    []*followedTTY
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

// inDev maps an in-environment /dev path to the host's view of it, or "" for a
// path outside /dev.
func (f *ttyFollower) inDev(p string) string {
	rel, ok := strings.CutPrefix(filepath.Clean(p), "/dev/")
	if !ok || rel == "" || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.Join(f.devRoot, rel)
}

// sync brings the environment's nodes in line with where its boards are now.
// It returns a *BoardMismatchError when a node the environment still had already
// belonged to another board (the node is removed either way).
func (f *ttyFollower) sync() (*BoardMismatchError, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host := scanTTYs()
	var mm *BoardMismatchError
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Pass 1: take away every node that isn't provably this board's any more.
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
			keep(f.makeNode(t.Name, t.Major, t.Minor)) // still ours; (re)make if missing
			continue
		}
		if now != nil && now.serial != "" && !SameSerial(now.serial, t.Serial) && mm == nil {
			mm = &BoardMismatchError{Unit: f.unit, Component: t.Component, Node: "/dev/" + t.Name,
				Port: now.port, Want: t.Serial, Got: now.serial}
		}
		t.holders = holdersOf(t.Major, t.Minor)
		t.lostName = t.Name
		t.TTYMajor = t.Major
		keep(f.removeNode(t.Name))
		t.Name, t.Major, t.Minor = "", 0, 0
	}
	// Any other node with a followed major is not one the environment may keep:
	// e.g. a hard link it made to a node before the node was removed (links need
	// no CAP_MKNOD), which would otherwise outlive the board's number.
	keep(f.sweep())
	if mm != nil {
		// Late: don't hand the environment anything more; it is being cut.
		return mm, firstErr
	}

	// Pass 2: expose each board where it is now.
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
		if err := f.makeNode(h.name, h.major, h.minor); err != nil {
			keep(err)
			continue
		}
		t.Name, t.Major, t.Minor = h.name, h.major, h.minor
		t.TTYMajor = h.major
		keep(f.point(t))
		if t.lostName != "" && t.lostName != h.name {
			held := "nothing found holding it"
			if len(t.holders) > 0 {
				held = "still held open by " + strings.Join(t.holders, "; ")
			}
			log.Printf("podman: %s component %s: board %s re-enumerated as %s (was %s; the old node was %s); followed it",
				f.unit, t.Component, t.Serial, h.name, t.lostName, held)
		}
		t.lostName, t.holders = "", nil
	}
	keep(f.placeAliases())
	return mm, firstErr
}

// devNodeMajor reports the major of the device node at p without following a
// symlink (ok=false for anything else). A package var so tests can recognise
// their simulated nodes.
var devNodeMajor = func(p string) (int, bool) {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	r := uint64(st.Rdev)
	return int((r>>8)&0xfff | (r>>32)&^0xfff), true
}

// sweep removes every device node in the environment's /dev whose major is a
// followed tty's, except the followed ttys' current nodes.
func (f *ttyFollower) sweep() error {
	majors := map[int]bool{}
	current := map[string]bool{}
	for _, t := range f.ttys {
		majors[t.Major] = true
		majors[t.TTYMajor] = true // also while it has no node
		if t.Name != "" {
			current[filepath.Join(f.devRoot, t.Name)] = true
		}
	}
	delete(majors, 0)
	if len(majors) == 0 {
		return nil
	}
	var first error
	_ = filepath.Walk(f.devRoot, func(p string, fi os.FileInfo, err error) error {
		if err != nil || current[p] {
			return nil
		}
		if fi.IsDir() && p != f.devRoot && (fi.Name() == "pts" || fi.Name() == "shm" || fi.Name() == "mqueue") {
			return filepath.SkipDir // other filesystems: a link can't cross into them
		}
		if m, ok := devNodeMajor(p); ok && majors[m] {
			if err := os.Remove(p); err != nil && first == nil {
				first = err
			}
			log.Printf("podman: %s: removed stray tty node %s", f.unit, strings.TrimPrefix(p, f.devRoot))
		}
		return nil
	})
	return first
}

// makeNode makes /dev/<name> in the environment as char device major:minor,
// replacing whatever else is at that path.
func (f *ttyFollower) makeNode(name string, major, minor int) error {
	p := filepath.Join(f.devRoot, name)
	if st, ok := charDev(p); ok && st == makedev(major, minor) {
		return nil
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := mknodChar(p, makedev(major, minor)); err != nil {
		return fmt.Errorf("mknod %s (%d:%d): %w", p, major, minor, err)
	}
	return nil
}

func (f *ttyFollower) removeNode(name string) error {
	if err := os.Remove(filepath.Join(f.devRoot, name)); err != nil && !os.IsNotExist(err) {
		return err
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
	return replaceSymlink(f.inDev(t.Link), relLink(t.Link, "/dev/"+t.Name))
}

// placeAliases points every alias at its stable link, except where one of the
// environment's real nodes now sits on the alias path (a board renamed onto it):
// the node stays, and the alias comes back once the node moves away.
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
			if nodes[filepath.Clean(a)] || f.inDev(a) == "" {
				continue
			}
			if err := replaceSymlink(f.inDev(a), relLink(a, t.Link)); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// relLink is the relative symlink target from link to target (both
// in-environment paths), so it resolves the same inside the environment and from
// the host through devRoot.
func relLink(link, target string) string {
	r, err := filepath.Rel(filepath.Dir(link), target)
	if err != nil {
		return target
	}
	return r
}

// replaceSymlink atomically makes path a symlink to target.
func replaceSymlink(path, target string) error {
	if path == "" {
		return nil
	}
	if cur, err := os.Readlink(path); err == nil && cur == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".hitl-new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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

func saveFollow(stateDir, id string, f *ttyFollower) {
	f.mu.Lock()
	raw, err := json.Marshal(savedFollow{Unit: f.unit, TTYs: f.ttys})
	f.mu.Unlock()
	if err != nil {
		return
	}
	dir := filepath.Join(stateDir, id)
	if err := os.MkdirAll(dir, 0o700); err == nil {
		err = os.WriteFile(filepath.Join(dir, followFile), raw, 0o600)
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
	for m := range majors {
		fp.majors = append(fp.majors, m)
	}
	sort.Ints(fp.majors)
	return fp
}

// envPID is the host pid of an environment's init process.
var envPID = func(ctx context.Context, p *PodmanRunner, id string) (string, error) {
	out, err := p.podman(ctx, "inspect", "--format", "{{.State.Pid}}", containerName(id))
	if err != nil {
		return "", err
	}
	pid := strings.TrimSpace(out)
	if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
		return "", fmt.Errorf("container %s has no pid (%q)", containerName(id), pid)
	}
	return pid, nil
}

// startFollow attaches follower f to running environment id: it resolves the
// environment's /dev, puts the stable links and aliases in place, checks every
// node, and keeps them current from then on.
func (p *PodmanRunner) startFollow(ctx context.Context, id string, f *ttyFollower) error {
	pid, err := envPID(ctx, p, id)
	if err != nil {
		return err
	}
	f.devRoot = filepath.Join(procRoot, pid, "root", "dev")
	f.mu.Lock()
	var first error
	for _, t := range f.ttys {
		if t.Name != "" {
			if err := f.point(t); err != nil && first == nil {
				first = err
			}
		}
	}
	f.mu.Unlock()
	if first != nil {
		return first
	}
	mm, err := f.sync()
	if mm != nil {
		return mm
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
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

func (p *PodmanRunner) unfollow(id string) {
	p.mu.Lock()
	delete(p.follow, id)
	p.mu.Unlock()
}

// syncFollow runs one sync of environment id's follower and persists any move.
func (p *PodmanRunner) syncFollow(id string, f *ttyFollower) *BoardMismatchError {
	mm, err := f.sync()
	if err != nil {
		log.Printf("podman: %s: tty follow: %v", containerName(id), err)
	}
	if mm == nil {
		saveFollow(p.cfg.StateDir, id, f)
	}
	return mm
}

// followEvents syncs every followed environment as soon as a tty appears or
// vanishes on the host (a kernel uevent), so a vanished board's node is removed
// before its number can be handed to another board. CheckBoards' 1 s poll is the
// fallback when uevents aren't available.
func (p *PodmanRunner) followEvents() {
	kick := make(chan struct{}, 1)
	go watchTTYUevents(kick)
	for range kick {
		p.syncAllFollowers(context.Background())
	}
}

// syncAllFollowers syncs every followed environment; one found late is cut at
// once and its mismatch kept for CheckBoards to fail the reservation with.
func (p *PodmanRunner) syncAllFollowers(ctx context.Context) {
	p.mu.Lock()
	fs := make(map[string]*ttyFollower, len(p.follow))
	for id, f := range p.follow {
		fs[id] = f
	}
	p.mu.Unlock()
	for id, f := range fs {
		mm := p.syncFollow(id, f)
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
	}
}

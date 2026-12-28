//go:build linux && (amd64 || arm64)

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The simulated devices are ptys. Each stands for one tty device NUMBER: the fake
// sysfs gives a tty the pty's real major:minor, and the stubbed mknod makes the
// environment's "node" a symlink to that pty's slave. So bytes written through an
// environment path land on exactly the pty (device number) the node names, and a
// number "passing to another board" is the same pty re-pointed in sysfs at
// another board's port, as the kernel does.

type ptyDev struct {
	master       *os.File
	slave        string
	major, minor int
}

func openPty(t *testing.T) *ptyDev {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("ptys + /proc: Linux only")
	}
	// Non-blocking, so os.NewFile puts it on the poller and read deadlines work.
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no ptys here: %v", err)
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { m.Close() })
	var n uint32
	var unlock int32
	var e1, e2 syscall.Errno
	rc, err := m.SyscallConn() // not Fd(): that would make the file blocking again
	if err != nil {
		t.Skipf("pty conn: %v", err)
	}
	_ = rc.Control(func(fd uintptr) {
		_, _, e1 = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n)))
		_, _, e2 = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock)))
	})
	if e1 != 0 || e2 != 0 {
		t.Skipf("pty ioctls: %v %v", e1, e2)
	}
	slave := fmt.Sprintf("/dev/pts/%d", n)
	var st syscall.Stat_t
	if err := syscall.Stat(slave, &st); err != nil {
		t.Skipf("stat %s: %v", slave, err)
	}
	r := uint64(st.Rdev)
	return &ptyDev{master: m, slave: slave,
		major: int((r>>8)&0xfff | (r>>32)&^0xfff), minor: int(r&0xff | (r>>12)&^0xff)}
}

// got reads what reached the pty's master within d.
func (p *ptyDev) got(t *testing.T, d time.Duration) string {
	t.Helper()
	if err := p.master.SetReadDeadline(time.Now().Add(d)); err != nil {
		t.Fatalf("pty deadline: %v", err)
	}
	buf := make([]byte, 256)
	n, _ := p.master.Read(buf)
	return string(buf[:n])
}

// followRig is a fake host (sysfs) plus fake environments.
type followRig struct {
	*rig
	nodes map[int]string // device number -> pty slave
	log   []string       // gate and node operations, in order
}

func newFollowRig(t *testing.T) *followRig {
	return &followRig{rig: newRig(t), nodes: map[int]string{}}
}

// fakeFS is an environment root in a temp dir; a "node" is a symlink straight
// to the pty slave standing for that device number.
type fakeFS struct {
	fr   *followRig
	root string
}

func (f *fakeFS) p(rel string) string { return filepath.Join(f.root, rel) }
func (f *fakeFS) mknod(rel string, major, minor int) error {
	target, ok := f.fr.nodes[makedev(major, minor)]
	if !ok {
		return fmt.Errorf("no simulated device %d:%d", major, minor)
	}
	f.fr.log = append(f.fr.log, fmt.Sprintf("mknod %s %d:%d", rel, major, minor))
	must(f.fr.t, os.MkdirAll(filepath.Dir(f.p(rel)), 0o755))
	return os.Symlink(target, f.p(rel))
}
func (f *fakeFS) isNode(rel string, major, minor int) bool {
	l, err := os.Readlink(f.p(rel))
	return err == nil && l == f.fr.nodes[makedev(major, minor)]
}
func (f *fakeFS) remove(rel string) error {
	if _, err := os.Lstat(f.p(rel)); err == nil {
		f.fr.log = append(f.fr.log, "remove "+rel)
	}
	if err := os.Remove(f.p(rel)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
func (f *fakeFS) symlink(rel, target string) error {
	must(f.fr.t, os.MkdirAll(filepath.Dir(f.p(rel)), 0o755))
	_ = os.Remove(f.p(rel))
	return os.Symlink(target, f.p(rel))
}
func (f *fakeFS) readlink(rel string) (string, error) { return os.Readlink(f.p(rel)) }
func (f *fakeFS) charNodes() ([]envNode, error) {
	var out []envNode
	err := filepath.Walk(f.root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		l, _ := os.Readlink(p)
		for d, slave := range f.fr.nodes {
			if l == slave {
				rel, _ := filepath.Rel(f.root, p)
				out = append(out, envNode{rel: rel, major: int(devMajor(uint64(d))), minor: int(devMinor(uint64(d)))})
			}
		}
		return nil
	})
	return out, err
}
func (f *fakeFS) close() {}

// fakeGate records which numbers the environment may open.
type fakeGate struct {
	fr       *followRig
	majors   map[int]bool
	open     map[int]bool
	failDeny bool
}

func (g *fakeGate) followMajor(m int) error { g.majors[m] = true; return nil }
func (g *fakeGate) allow(ma, mi int) error {
	g.fr.log = append(g.fr.log, fmt.Sprintf("allow %d:%d", ma, mi))
	g.open[makedev(ma, mi)] = true
	return nil
}
func (g *fakeGate) deny(ma, mi int) error {
	if g.failDeny {
		return errors.New("map update: no memory")
	}
	g.fr.log = append(g.fr.log, fmt.Sprintf("deny %d:%d", ma, mi))
	g.open[makedev(ma, mi)] = false
	return nil
}
func (g *fakeGate) close() {}

// opens reports whether the gate lets the environment open p's number.
func (g *fakeGate) opens(p *ptyDev) bool {
	return !g.majors[p.major] || g.open[makedev(p.major, p.minor)]
}

// ttyAt registers tty name as device pty on port (cdc_acm bound it); port ""
// removes it.
func (fr *followRig) ttyAt(name, port string, p *ptyDev) string {
	node := fr.tty(name, port)
	if port != "" {
		fr.nodes[makedev(p.major, p.minor)] = p.slave
		must(fr.t, os.WriteFile(filepath.Join(fr.root, "sys/class/tty", name, "dev"),
			[]byte(fmt.Sprintf("%d:%d\n", p.major, p.minor)), 0o644))
	}
	return node
}

// env builds what Start would for unit, attached through startFollow with a
// fake root and gate.
func (fr *followRig) env(p *PodmanRunner, id string, u Unit) (*ttyFollower, *followPlan, *fakeFS, *fakeGate) {
	fr.t.Helper()
	gate := &fakeGate{fr: fr, majors: map[int]bool{}, open: map[int]bool{}}
	f, fp, fs, _ := fr.envGate(p, id, u, gate)
	return f, fp, fs, gate
}

// envGate is env with the given gate (nopGate{}: without --tty-gate).
func (fr *followRig) envGate(p *PodmanRunner, id string, u Unit, g ttyGate) (*ttyFollower, *followPlan, *fakeFS, ttyGate) {
	fr.t.Helper()
	var devs []resolvedDevice
	var comps []string
	for _, c := range u.Components {
		for _, d := range c.Devices {
			rd, ok := resolveDevice(d)
			if !ok {
				fr.t.Fatalf("device %s does not resolve", d)
			}
			// The fake host's nodes live under the rig root; name them as the host
			// would (top-level /dev/<name>).
			rd.real = "/dev/" + filepath.Base(rd.real)
			devs = append(devs, rd)
			comps = append(comps, c.Name)
		}
	}
	bs, err := bindBoards(u)
	if err != nil {
		fr.t.Fatal(err)
	}
	for i := range bs {
		bs[i].Node = "/dev/" + filepath.Base(bs[i].Node)
	}
	fp := planFollow(u.Name, devs, comps, bs)
	if fp == nil {
		fr.t.Fatal("unit not followed")
	}
	fs := &fakeFS{fr: fr, root: fr.t.TempDir()}
	// podman's --device made the board's node at its host name.
	for _, tt := range fp.follower.ttys {
		must(fr.t, fs.mknod(tt.Name, tt.Major, tt.Minor))
	}
	old := openEnv
	openEnv = func(context.Context, *PodmanRunner, string) (envFS, func(gateState) (ttyGate, error), error) {
		return fs, func(st gateState) (ttyGate, error) {
			if gate, ok := g.(*fakeGate); ok {
				for _, m := range st.majors {
					gate.majors[m] = true
				}
				for _, n := range st.open {
					gate.open[makedev(n[0], n[1])] = true
				}
			}
			fr.log = append(fr.log, fmt.Sprintf("attach %v", st.open))
			return g, nil
		}, nil
	}
	defer func() { openEnv = old }()
	if err := p.startFollow(context.Background(), id, fp.follower); err != nil {
		fr.t.Fatalf("startFollow: %v", err)
	}
	return fp.follower, fp, fs, g
}

// write sends s through an environment path; it returns the open/write error.
func write(fs *fakeFS, envPath, s string) error {
	fd, err := os.OpenFile(fs.p(envRel(envPath)), os.O_WRONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	defer fd.Close()
	_, err = fd.WriteString(s)
	return err
}

// devNumbersIn lists every device number reachable from the environment's /dev.
func devNumbersIn(t *testing.T, root string) map[int]string {
	t.Helper()
	out := map[int]string{}
	_ = filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			if d, ok := charDev(p); ok {
				out[d] = "/dev" + strings.TrimPrefix(p, root) // the fake root is the environment's /dev
			}
		}
		return nil
	})
	return out
}

const (
	serialA = "02:00:00:00:00:0A"
	serialB = "02:00:00:00:00:0B"
)

// The case that must never reach another board: board A is ttyACM6; it
// re-enumerates while its node is held and comes back as ttyACM5; board B then
// takes number 6. The environment's HITL_TTY keeps working (now on A's ttyACM5),
// number 6 is closed in the gate before its node goes (so a handle the
// environment kept can't reopen it), and nothing in its /dev reaches 6.
func TestFollowSixBecomesFiveAnotherBoardTakesSix(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	acm6 := fr.ttyAt("ttyACM6", "6-1", six)
	p, killed := testPodman(t)
	f, fp, fs, gate := fr.env(p, "env", c6Unit("c6-board-a", acm6, serialA))

	env := map[string]string{"HITL_TTY": "/dev/ttyACM0"}
	rewriteEnv(env, fp.renames)
	if env["HITL_TTY"] != "/dev/hitl/serial-dut" {
		t.Fatalf("HITL_TTY = %q, want the stable link", env["HITL_TTY"])
	}
	if !gate.opens(six) {
		t.Fatal("the board's own number is not open")
	}
	must(t, write(fs, env["HITL_TTY"], "before\n"))
	if s := six.got(t, 2*time.Second); !strings.Contains(s, "before") {
		t.Fatalf("number 6 (board A) got %q", s)
	}
	must(t, write(fs, "/dev/ttyACM0", "catalog\n")) // the catalog path follows too
	if s := six.got(t, 2*time.Second); !strings.Contains(s, "catalog") {
		t.Fatalf("catalog path: number 6 got %q", s)
	}

	// A drops off the bus. Something still holds number 6 open (that's why the
	// kernel won't reuse it for A).
	held, err := os.OpenFile(six.slave, os.O_RDWR|syscall.O_NOCTTY, 0)
	must(t, err)
	defer held.Close()
	fr.ttyAt("ttyACM6", "", nil)
	fr.log = nil
	p.syncAllFollowers(context.Background()) // the remove uevent
	if strings.Join(fr.log, ", ") != "deny "+devStr(six)+", remove ttyACM6" {
		t.Fatalf("on disconnect: %v, want the gate closed first, then the node removed", fr.log)
	}
	if gate.opens(six) {
		t.Fatal("number 6 still open in the gate")
	}
	if err := write(fs, env["HITL_TTY"], "x"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("while A is away HITL_TTY must not open (err %v)", err)
	}
	// The holder scan runs off the sync path; wait for it (bounded).
	var h []string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		h = f.ttys[0].holders
		f.mu.Unlock()
		if len(h) > 0 {
			break
		}
	}
	if !strings.Contains(strings.Join(h, " "), "pid "+strconv.Itoa(os.Getpid())+" ") {
		t.Errorf("holders of the vanished node = %v, want this test's pid", h)
	}

	// A comes back as ttyACM5; B enumerates and gets number 6.
	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six)
	fr.log = nil
	p.syncAllFollowers(context.Background()) // the add uevents
	if strings.Join(fr.log, ", ") != "allow "+devStr(five)+", mknod ttyACM5 "+devStr(five) {
		t.Fatalf("on return: %v, want the gate opened, then the node made", fr.log)
	}
	nums := devNumbersIn(t, fs.root)
	if _, ok := nums[makedev(six.major, six.minor)]; ok || gate.opens(six) {
		t.Fatalf("the environment can still reach number 6 (board B): nodes %v, gate %v", nums, gate.opens(six))
	}
	if q, ok := nums[makedev(five.major, five.minor)]; !ok || q != "/dev/ttyACM5" {
		t.Fatalf("A's node: %v, want /dev/ttyACM5", nums)
	}
	must(t, write(fs, env["HITL_TTY"], "after\n"))
	if s := five.got(t, 2*time.Second); !strings.Contains(s, "after") {
		t.Fatalf("HITL_TTY after the rename: board A (number 5) got %q", s)
	}
	if s := six.got(t, 200*time.Millisecond); s != "" {
		t.Fatalf("board B (number 6) got %q", s)
	}
	if len(*killed) != 0 {
		t.Fatalf("killed %v", *killed)
	}
}

func devStr(p *ptyDev) string { return fmt.Sprintf("%d:%d", p.major, p.minor) }

// If the daemon only looks after B already has number 6 (no uevent, between
// polls), number 6 is closed, the node removed, and the environment cut and
// failed as rig-down: it may have reached B in that window.
func TestFollowLateCheckCutsTheEnvironment(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	p, killed := testPodman(t)
	_, _, fs, gate := fr.env(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))

	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six) // B took 6 before any check

	err := p.CheckBoards(context.Background(), "env")
	var mm *BoardMismatchError
	if !errors.As(err, &mm) || !SameSerial(mm.Want, serialA) || !SameSerial(mm.Got, serialB) || mm.Port != "8-1" {
		t.Fatalf("err = %v, want a mismatch A -> B on 8-1", err)
	}
	if len(*killed) != 1 || (*killed)[0] != "env" {
		t.Fatalf("killed = %v", *killed)
	}
	if n := devNumbersIn(t, fs.root); len(n) != 0 || gate.opens(six) || gate.opens(five) {
		t.Fatalf("a cut environment kept access: nodes %v, gate 6 %v 5 %v", n, gate.opens(six), gate.opens(five))
	}
	if err := p.CheckBoards(context.Background(), "env"); err != nil {
		t.Fatalf("a cut environment is not checked again: %v", err)
	}
}

// A number found on a tty whose board serial can't be read (on another port)
// is not provably the environment's: cut as well.
func TestFollowLateUnknownOwnerCuts(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", "")
	p, killed := testPodman(t)
	fr.env(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	must(t, os.Remove(filepath.Join(fr.usbdev("8-1"), "serial")))
	fr.ttyAt("ttyACM6", "8-1", six)
	var mm *BoardMismatchError
	if err := p.CheckBoards(context.Background(), "env"); !errors.As(err, &mm) || !strings.Contains(mm.Got, "unknown") {
		t.Fatalf("err = %v, want a mismatch with an unknown owner", err)
	}
	if len(*killed) != 1 {
		t.Fatalf("killed = %v", *killed)
	}
}

// hitl-rig-5, 2026-12-25 15:25:58: ports 8-1 and 6-1 dropped together and came
// back with their numbers swapped (8-1: 5 -> 4, 6-1: 4 -> 5). With the uevent
// sync at the disconnect, each environment follows its own board and never
// reaches the other.
func TestFollowSimultaneousSwap(t *testing.T) {
	fr := newFollowRig(t)
	four, five := openPty(t), openPty(t)
	fr.board("8-1", serialB)
	fr.board("6-1", serialA)
	p, killed := testPodman(t)
	_, _, fsb, gb := fr.env(p, "b", c6Unit("c6-board-b", fr.ttyAt("ttyACM5", "8-1", five), serialB))
	_, _, fsa, ga := fr.env(p, "a", c6Unit("c6-board-a", fr.ttyAt("ttyACM4", "6-1", four), serialA))

	fr.ttyAt("ttyACM5", "", nil)
	fr.ttyAt("ttyACM4", "", nil)
	p.syncAllFollowers(context.Background()) // the remove uevents
	fr.ttyAt("ttyACM4", "8-1", four)
	fr.ttyAt("ttyACM5", "6-1", five)
	p.syncAllFollowers(context.Background()) // the add uevents

	for _, c := range []struct {
		name      string
		fs        *fakeFS
		g         *fakeGate
		mine, not *ptyDev
	}{{"b", fsb, gb, four, five}, {"a", fsa, ga, five, four}} {
		must(t, write(c.fs, "/dev/hitl/serial-dut", "hi\n"))
		if s := c.mine.got(t, 2*time.Second); !strings.Contains(s, "hi") {
			t.Fatalf("%s: own board got %q", c.name, s)
		}
		if s := c.not.got(t, 200*time.Millisecond); s != "" {
			t.Fatalf("%s: the other board got %q", c.name, s)
		}
		if !c.g.opens(c.mine) || c.g.opens(c.not) {
			t.Fatalf("%s: gate opens own %v, other %v", c.name, c.g.opens(c.mine), c.g.opens(c.not))
		}
	}
	if len(*killed) != 0 {
		t.Fatalf("killed %v", *killed)
	}
	for _, id := range []string{"a", "b"} {
		if err := p.CheckBoards(context.Background(), id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

// The same swap seen only after both boards are back (no uevents): both
// environments held a number that is now the other board's; both are cut.
func TestFollowSwapSeenLateCutsBoth(t *testing.T) {
	fr := newFollowRig(t)
	four, five := openPty(t), openPty(t)
	fr.board("8-1", serialB)
	fr.board("6-1", serialA)
	p, killed := testPodman(t)
	fr.env(p, "b", c6Unit("c6-board-b", fr.ttyAt("ttyACM5", "8-1", five), serialB))
	fr.env(p, "a", c6Unit("c6-board-a", fr.ttyAt("ttyACM4", "6-1", four), serialA))
	fr.ttyAt("ttyACM4", "8-1", four)
	fr.ttyAt("ttyACM5", "6-1", five)
	p.syncAllFollowers(context.Background())
	if len(*killed) != 2 {
		t.Fatalf("killed = %v, want both", *killed)
	}
	for _, id := range []string{"a", "b"} {
		var mm *BoardMismatchError
		if err := p.CheckBoards(context.Background(), id); !errors.As(err, &mm) {
			t.Fatalf("%s: err = %v, want the mismatch found by the background sync", id, err)
		}
	}
	if len(*killed) != 2 {
		t.Fatalf("killed twice: %v", *killed)
	}
}

// A reset that keeps the number: the node goes while the board is away and comes
// back on the same number.
func TestFollowResetSameNumber(t *testing.T) {
	fr := newFollowRig(t)
	two := openPty(t)
	fr.board("3-2.2", serialA)
	p, _ := testPodman(t)
	f, _, fs, _ := fr.env(p, "e", c6Unit("c6-board-c", fr.ttyAt("ttyACM2", "3-2.2", two), serialA))
	fr.ttyAt("ttyACM2", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	fr.ttyAt("ttyACM2", "3-2.2", two)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	must(t, write(fs, "/dev/hitl/serial-dut", "back\n"))
	if s := two.got(t, 2*time.Second); !strings.Contains(s, "back") {
		t.Fatalf("got %q", s)
	}
}

// Another board plugged into the followed port is not followed.
func TestFollowIgnoresOtherBoardOnSamePort(t *testing.T) {
	fr := newFollowRig(t)
	three := openPty(t)
	fr.board("3-2.3", serialA)
	p, _ := testPodman(t)
	f, _, fs, gate := fr.env(p, "e", c6Unit("c6-board-d", fr.ttyAt("ttyACM3", "3-2.3", three), serialA))
	fr.ttyAt("ttyACM3", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil { // the remove uevent
		t.Fatal(mm, err)
	}
	must(t, os.WriteFile(filepath.Join(fr.usbdev("3-2.3"), "serial"), []byte(serialB+"\n"), 0o644))
	fr.ttyAt("ttyACM3", "3-2.3", three)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if n := devNumbersIn(t, fs.root); len(n) != 0 || gate.opens(three) {
		t.Fatalf("a different board on the port got access: %v %v", n, gate.opens(three))
	}
}

// A board renamed onto the catalog path's name gets its real node there (it is
// the same board); the alias comes back once it moves on.
func TestFollowRenameOntoCatalogName(t *testing.T) {
	fr := newFollowRig(t)
	two, zero := openPty(t), openPty(t)
	fr.board("1-2.3", serialA)
	p, _ := testPodman(t)
	f, _, fs, _ := fr.env(p, "e", c6Unit("c6-board-e", fr.ttyAt("ttyACM2", "1-2.3", two), serialA))
	fr.ttyAt("ttyACM2", "", nil)
	fr.ttyAt("ttyACM0", "1-2.3", zero)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if l, _ := fs.readlink("hitl/serial-dut"); l != "../ttyACM0" {
		t.Fatalf("link -> %q", l)
	}
	must(t, write(fs, "/dev/ttyACM0", "z\n"))
	if s := zero.got(t, 2*time.Second); !strings.Contains(s, "z") {
		t.Fatalf("got %q", s)
	}
	fr.ttyAt("ttyACM0", "", nil)
	fr.ttyAt("ttyACM2", "1-2.3", two)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if l, _ := fs.readlink("ttyACM0"); l != "hitl/serial-dut" {
		t.Fatalf("alias back: /dev/ttyACM0 -> %q", l)
	}
}

func TestPlanFollowDevicesAndCgroup(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	p, _ := testPodman(t)
	_, fp, _, _ := fr.env(p, "e", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	if len(fp.devices) != 1 || fp.devices[0] != "/dev/ttyACM6:/dev/ttyACM6" {
		t.Fatalf("devices = %v: only the board's own node, no second catalog node", fp.devices)
	}
	if len(fp.majors) != 1 || fp.majors[0] != six.major {
		t.Fatalf("majors = %v", fp.majors)
	}
	tt := fp.follower.ttys[0]
	if tt.Iface != "6-1:1.0" || !SameSerial(tt.Serial, serialA) || len(tt.Aliases) != 1 || tt.Aliases[0] != "/dev/ttyACM0" {
		t.Fatalf("followed = %+v", tt)
	}
}

func TestFollowStatePersistsForAdopt(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	p, _ := testPodman(t)
	fr.env(p, "id", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	g, ok := loadFollow(p.cfg.StateDir, "id")
	if !ok || g.unit != "c6-board-a" || len(g.ttys) != 1 || g.ttys[0].Name != "ttyACM6" || g.ttys[0].Iface != "6-1:1.0" || g.ttys[0].TTYMajor != six.major {
		t.Fatalf("loaded %+v %v", g, ok)
	}
}

func TestIsTTYUevent(t *testing.T) {
	ev := func(fields ...string) []byte { return []byte(strings.Join(fields, "\x00") + "\x00") }
	for _, c := range []struct {
		msg  []byte
		want bool
	}{
		{ev("remove@/devices/platform/usb6/6-1/6-1:1.0/tty/ttyACM6", "ACTION=remove", "SUBSYSTEM=tty", "MAJOR=166", "MINOR=6", "DEVNAME=ttyACM6"), true},
		{ev("add@/devices/platform/usb6/6-1/6-1:1.0/tty/ttyACM5", "ACTION=add", "SUBSYSTEM=tty", "DEVNAME=ttyACM5"), true},
		{ev("change@/devices/virtual/tty/tty1", "ACTION=change", "SUBSYSTEM=tty"), false},
		{ev("remove@/devices/platform/usb6/6-1", "ACTION=remove", "SUBSYSTEM=usb", "DEVTYPE=usb_device"), false},
	} {
		if got := isTTYUevent(c.msg); got != c.want {
			t.Errorf("isTTYUevent(%q) = %v", c.msg, got)
		}
	}
}

// An environment whose root or gate can't be opened is not handed out.
func TestStartFollowFailsClosed(t *testing.T) {
	p, _ := testPodman(t)
	old := openEnv
	t.Cleanup(func() { openEnv = old })
	openEnv = func(context.Context, *PodmanRunner, string) (envFS, func(gateState) (ttyGate, error), error) {
		return &fakeFS{root: t.TempDir()}, func(gateState) (ttyGate, error) {
			return nil, errors.New("attach: operation not permitted")
		}, nil
	}
	f := &ttyFollower{unit: "u", ttys: []*followedTTY{{Component: "dut", TTYMajor: 166}}}
	if err := p.startFollow(context.Background(), "x", f); err == nil {
		t.Fatal("startFollow must fail (Start then removes the environment)")
	}
	if _, ok := p.follow["x"]; ok {
		t.Fatal("followed anyway")
	}
}

// The kernel frees a removed tty's number right after its remove uevent; the
// number is closed from the uevent itself, and a sysfs scan taken before that
// (which still lists the tty) does not open it again.
func TestFollowRemoveUeventClosesBeforeAnyScan(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	p, killed := testPodman(t)
	f, _, fs, gate := fr.env(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	seq := forgetSeq.Load()
	stale := scanTTYs() // still lists ttyACM6 as board A's
	fr.log = nil
	p.forgetNumber(six.major, six.minor)
	if strings.Join(fr.log, ", ") != "deny "+devStr(six)+", remove ttyACM6" || gate.opens(six) {
		t.Fatalf("on the uevent: %v (open %v)", fr.log, gate.opens(six))
	}
	if mm, err := f.lose(stale); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	must(t, f.gain(stale, seq))
	if gate.opens(six) || len(devNumbersIn(t, fs.root)) != 0 {
		t.Fatalf("a scan from before the uevent opened the number again (log %v)", fr.log)
	}
	// A scan after it may (the board is back on the same number).
	must(t, f.gain(scanTTYs(), forgetSeq.Load()))
	if !gate.opens(six) || len(*killed) != 0 {
		t.Fatalf("the board's own number after a fresh scan: open %v, killed %v", gate.opens(six), *killed)
	}
}

func TestTTYRemoval(t *testing.T) {
	ev := func(fields ...string) []byte { return []byte(strings.Join(fields, "\x00") + "\x00") }
	ma, mi, ok := ttyRemoval(ev("remove@/devices/x/tty/ttyACM6", "ACTION=remove", "SUBSYSTEM=tty", "MAJOR=166", "MINOR=6", "DEVNAME=ttyACM6"))
	if !ok || ma != 166 || mi != 6 {
		t.Fatalf("remove: %d %d %v", ma, mi, ok)
	}
	if _, _, ok := ttyRemoval(ev("add@/devices/x/tty/ttyACM6", "ACTION=add", "SUBSYSTEM=tty", "MAJOR=166", "MINOR=6")); ok {
		t.Fatal("an add is not a removal")
	}
	if _, _, ok := ttyRemoval(ev("remove@/devices/x", "ACTION=remove", "SUBSYSTEM=usb", "MAJOR=189", "MINOR=6")); ok {
		t.Fatal("not a tty")
	}
}

// A number that can't be closed in the gate cuts the environment.
func TestFollowGateFailureCuts(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	p, killed := testPodman(t)
	_, _, _, gate := fr.env(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	gate.failDeny = true
	fr.ttyAt("ttyACM6", "", nil)
	var mm *BoardMismatchError
	if err := p.CheckBoards(context.Background(), "env"); !errors.As(err, &mm) || !strings.Contains(mm.Got, "tty gate failed") {
		t.Fatalf("err = %v, want a cut for the gate failure", err)
	}
	if len(*killed) != 1 {
		t.Fatalf("killed = %v", *killed)
	}
}

// Adopting after a daemon restart: the saved number now belongs to another
// board. The fresh gate does not open it, and the environment is not adopted.
func TestFollowAdoptDoesNotReopenAMovedNumber(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	p, _ := testPodman(t)
	fr.env(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	saved, ok := loadFollow(p.cfg.StateDir, "env")
	if !ok {
		t.Fatal("no saved state")
	}
	p.unfollow("env") // the daemon stops
	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six) // B took 6 meanwhile
	fs := &fakeFS{fr: fr, root: t.TempDir()}
	gate := &fakeGate{fr: fr, majors: map[int]bool{}, open: map[int]bool{}}
	var attached gateState
	old := openEnv
	t.Cleanup(func() { openEnv = old })
	openEnv = func(context.Context, *PodmanRunner, string) (envFS, func(gateState) (ttyGate, error), error) {
		return fs, func(st gateState) (ttyGate, error) {
			attached = st
			for _, m := range st.majors {
				gate.majors[m] = true
			}
			for _, n := range st.open {
				gate.open[makedev(n[0], n[1])] = true
			}
			return gate, nil
		}, nil
	}
	var mm *BoardMismatchError
	if err := p.startFollow(context.Background(), "env", saved); !errors.As(err, &mm) {
		t.Fatalf("adopt: %v, want the mismatch", err)
	}
	if len(attached.open) != 0 || gate.opens(six) || gate.opens(five) {
		t.Fatalf("the fresh gate opened %v", attached.open)
	}
	if len(attached.majors) != 1 || attached.majors[0] != six.major {
		t.Fatalf("majors %v", attached.majors)
	}
}

// One environment is never given a number another still has open: every close
// of a sync comes before any open.
func TestFollowClosesEverywhereBeforeOpening(t *testing.T) {
	for i := 0; i < 20; i++ {
		fr := newFollowRig(t)
		four, five := openPty(t), openPty(t)
		fr.board("6-1", serialA)
		fr.board("8-1", serialB)
		p, _ := testPodman(t)
		fr.env(p, "x", c6Unit("c6-board-a", fr.ttyAt("ttyACM5", "6-1", five), serialA))
		fr.env(p, "y", c6Unit("c6-board-b", fr.ttyAt("ttyACM4", "8-1", four), serialB))
		fr.ttyAt("ttyACM5", "", nil)
		fr.ttyAt("ttyACM4", "", nil)
		fr.ttyAt("ttyACM5", "8-1", five) // B now has 5, which x had
		fr.log = nil
		p.syncAllFollowers(context.Background())
		d, a := -1, -1
		for j, l := range fr.log {
			if l == "deny "+devStr(five) && d < 0 {
				d = j
			}
			if l == "allow "+devStr(five) && a < 0 {
				a = j
			}
		}
		if d < 0 || a < 0 || d > a {
			t.Fatalf("run %d: %v, want x's close of 5 before y's open", i, fr.log)
		}
	}
}

// Without --tty-gate: a copy of the node the environment made in its /dev (a
// hard link needs no capability) is swept as soon as the number leaves, so
// nothing in the environment reaches the board that takes it next.
func TestFollowWithoutGateSweepsCopies(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	p, killed := testPodman(t)
	_, _, fs, _ := fr.envGate(p, "env", c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA), nopGate{})
	must(t, os.MkdirAll(fs.p("x/y"), 0o755))
	must(t, os.Symlink(six.slave, fs.p("x/y/copy"))) // stands for a hard link to number 6
	fr.ttyAt("ttyACM6", "", nil)
	p.forgetNumber(six.major, six.minor)
	if n := devNumbersIn(t, fs.root); len(n) != 0 {
		t.Fatalf("after the uevent the environment still has %v", n)
	}
	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six)
	p.syncAllFollowers(context.Background())
	n := devNumbersIn(t, fs.root)
	if _, ok := n[makedev(six.major, six.minor)]; ok || len(n) != 1 {
		t.Fatalf("nodes %v: want only A's ttyACM5", n)
	}
	must(t, write(fs, "/dev/hitl/serial-dut", "a\n"))
	if s := five.got(t, 2*time.Second); !strings.Contains(s, "a") {
		t.Fatalf("A got %q", s)
	}
	if len(*killed) != 0 {
		t.Fatalf("killed %v", *killed)
	}
}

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

// followRig is a fake host (sysfs) plus one fake environment /dev per env.
type followRig struct {
	*rig
	nodes map[int]string // device number -> pty slave
}

func newFollowRig(t *testing.T) *followRig {
	fr := &followRig{rig: newRig(t), nodes: map[int]string{}}
	old := mknodChar
	mknodChar = func(path string, dev int) error {
		target, ok := fr.nodes[dev]
		if !ok {
			return fmt.Errorf("no simulated device %d", dev)
		}
		return os.Symlink(target, path)
	}
	// A simulated node is a symlink straight to a pty slave.
	oldMajor := devNodeMajor
	devNodeMajor = func(p string) (int, bool) {
		target, err := os.Readlink(p)
		if err != nil || !strings.HasPrefix(target, "/dev/pts/") {
			return 0, false
		}
		var st syscall.Stat_t
		if syscall.Stat(target, &st) != nil {
			return 0, false
		}
		r := uint64(st.Rdev)
		return int((r>>8)&0xfff | (r>>32)&^0xfff), true
	}
	t.Cleanup(func() { mknodChar, devNodeMajor = old, oldMajor })
	return fr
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

// follower builds what Start would for unit (the one tty podman maps in, at its
// host name) with the environment /dev at a temp dir.
func (fr *followRig) follower(u Unit) (*ttyFollower, *followPlan) {
	fr.t.Helper()
	var devs []resolvedDevice
	var comps []string
	for _, c := range u.Components {
		for _, d := range c.Devices {
			rd, ok := resolveDevice(d)
			if !ok {
				fr.t.Fatalf("device %s does not resolve", d)
			}
			// The fake host's nodes live under the rig root; the real ones are
			// top-level /dev/<name>. Name them as the host would.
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
	f := fp.follower
	f.devRoot = fr.t.TempDir()
	// podman's --device made the board's node at its host name.
	for _, tt := range f.ttys {
		must(fr.t, mknodChar(filepath.Join(f.devRoot, tt.Name), makedev(tt.Major, tt.Minor)))
		must(fr.t, f.point(tt))
	}
	if mm, err := f.sync(); mm != nil || err != nil {
		fr.t.Fatalf("first sync: %v %v", mm, err)
	}
	return f, fp
}

// write sends s through an environment path; it returns the open/write error.
func write(f *ttyFollower, envPath, s string) error {
	fd, err := os.OpenFile(f.inDev(envPath), os.O_WRONLY|syscall.O_NOCTTY, 0)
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
				out[d] = strings.TrimPrefix(p, root)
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
// and nothing in its /dev reaches number 6 any more.
func TestFollowSixBecomesFiveAnotherBoardTakesSix(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	acm6 := fr.ttyAt("ttyACM6", "6-1", six)
	f, fp := fr.follower(c6Unit("c6-board-a", acm6, serialA))

	env := map[string]string{"HITL_TTY": "/dev/ttyACM0"}
	rewriteEnv(env, fp.renames)
	if env["HITL_TTY"] != "/dev/hitl/serial-dut" {
		t.Fatalf("HITL_TTY = %q, want the stable link", env["HITL_TTY"])
	}
	must(t, write(f, env["HITL_TTY"], "before\n"))
	if s := six.got(t, 2*time.Second); !strings.Contains(s, "before") {
		t.Fatalf("number 6 (board A) got %q", s)
	}
	must(t, write(f, "/dev/ttyACM0", "catalog\n")) // the catalog path follows too
	if s := six.got(t, 2*time.Second); !strings.Contains(s, "catalog") {
		t.Fatalf("catalog path: number 6 got %q", s)
	}

	// A drops off the bus. Something in the environment still holds number 6 open
	// (that's why the kernel won't reuse it for A).
	held, err := os.OpenFile(six.slave, os.O_RDWR|syscall.O_NOCTTY, 0)
	must(t, err)
	defer held.Close()
	fr.ttyAt("ttyACM6", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatalf("sync on disconnect: %v %v", mm, err)
	}
	if err := write(f, env["HITL_TTY"], "x"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("while A is away HITL_TTY must not open (err %v)", err)
	}
	if len(devNumbersIn(t, f.devRoot)) != 0 {
		t.Fatalf("nodes left while A is away: %v", devNumbersIn(t, f.devRoot))
	}
	if h := f.ttys[0].holders; len(h) == 0 || !strings.Contains(strings.Join(h, " "), "pid "+strconv.Itoa(os.Getpid())+" ") {
		t.Errorf("holders of the vanished node = %v, want this test's pid", h)
	}

	// A comes back as ttyACM5; B enumerates and gets number 6.
	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatalf("sync after the rename: %v %v", mm, err)
	}
	nums := devNumbersIn(t, f.devRoot)
	if _, ok := nums[makedev(six.major, six.minor)]; ok {
		t.Fatalf("the environment can still reach number 6 (board B): %v", nums)
	}
	if p, ok := nums[makedev(five.major, five.minor)]; !ok || p != "/ttyACM5" {
		t.Fatalf("A's node: %v, want /ttyACM5", nums)
	}
	must(t, write(f, env["HITL_TTY"], "after\n"))
	if s := five.got(t, 2*time.Second); !strings.Contains(s, "after") {
		t.Fatalf("HITL_TTY after the rename: board A (number 5) got %q", s)
	}
	if s := six.got(t, 200*time.Millisecond); s != "" {
		t.Fatalf("board B (number 6) got %q", s)
	}
	if f.ttys[0].Name != "ttyACM5" {
		t.Fatalf("followed name = %q", f.ttys[0].Name)
	}
}

// If the daemon only looks after B already has number 6 (no uevent, between
// polls), the node is removed and the environment is cut and failed as rig-down:
// it may have reached B in that window.
func TestFollowLateCheckCutsTheEnvironment(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	acm6 := fr.ttyAt("ttyACM6", "6-1", six)
	f, _ := fr.follower(c6Unit("c6-board-a", acm6, serialA))
	p, killed := testPodman(t)
	p.follow["env"] = f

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
	if n := devNumbersIn(t, f.devRoot); len(n) != 0 {
		t.Fatalf("nodes left in a cut environment: %v", n)
	}
	if err := p.CheckBoards(context.Background(), "env"); err != nil {
		t.Fatalf("a cut environment is not checked again: %v", err)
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
	acm5 := fr.ttyAt("ttyACM5", "8-1", five)
	acm4 := fr.ttyAt("ttyACM4", "6-1", four)
	fb, _ := fr.follower(c6Unit("c6-board-b", acm5, serialB))
	fa, _ := fr.follower(c6Unit("c6-board-a", acm4, serialA))
	p, killed := testPodman(t)
	p.follow["b"], p.follow["a"] = fb, fa

	fr.ttyAt("ttyACM5", "", nil)
	fr.ttyAt("ttyACM4", "", nil)
	p.syncAllFollowers(context.Background()) // the remove uevents
	fr.ttyAt("ttyACM4", "8-1", four)
	fr.ttyAt("ttyACM5", "6-1", five)
	p.syncAllFollowers(context.Background()) // the add uevents

	for _, c := range []struct {
		f    *ttyFollower
		mine *ptyDev
		not  *ptyDev
	}{{fb, four, five}, {fa, five, four}} {
		must(t, write(c.f, "/dev/hitl/serial-dut", "hi\n"))
		if s := c.mine.got(t, 2*time.Second); !strings.Contains(s, "hi") {
			t.Fatalf("%s: own board got %q", c.f.unit, s)
		}
		if s := c.not.got(t, 200*time.Millisecond); s != "" {
			t.Fatalf("%s: the other board got %q", c.f.unit, s)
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
	fb, _ := fr.follower(c6Unit("c6-board-b", fr.ttyAt("ttyACM5", "8-1", five), serialB))
	fa, _ := fr.follower(c6Unit("c6-board-a", fr.ttyAt("ttyACM4", "6-1", four), serialA))
	p, killed := testPodman(t)
	p.follow["b"], p.follow["a"] = fb, fa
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
	f, _ := fr.follower(c6Unit("c6-board-c", fr.ttyAt("ttyACM2", "3-2.2", two), serialA))
	fr.ttyAt("ttyACM2", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	fr.ttyAt("ttyACM2", "3-2.2", two)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	must(t, write(f, "/dev/hitl/serial-dut", "back\n"))
	if s := two.got(t, 2*time.Second); !strings.Contains(s, "back") {
		t.Fatalf("got %q", s)
	}
}

// Another board plugged into the followed port is not followed.
func TestFollowIgnoresOtherBoardOnSamePort(t *testing.T) {
	fr := newFollowRig(t)
	three := openPty(t)
	fr.board("3-2.3", serialA)
	f, _ := fr.follower(c6Unit("c6-board-d", fr.ttyAt("ttyACM3", "3-2.3", three), serialA))
	fr.ttyAt("ttyACM3", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil { // the remove uevent
		t.Fatal(mm, err)
	}
	must(t, os.WriteFile(filepath.Join(fr.usbdev("3-2.3"), "serial"), []byte(serialB+"\n"), 0o644))
	fr.ttyAt("ttyACM3", "3-2.3", three)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if n := devNumbersIn(t, f.devRoot); len(n) != 0 {
		t.Fatalf("a different board on the port got a node: %v", n)
	}
}

// A board renamed onto the catalog path's name gets its real node there (it is
// the same board); the alias comes back once it moves on.
func TestFollowRenameOntoCatalogName(t *testing.T) {
	fr := newFollowRig(t)
	two, zero := openPty(t), openPty(t)
	fr.board("1-2.3", serialA)
	f, _ := fr.follower(c6Unit("c6-board-e", fr.ttyAt("ttyACM2", "1-2.3", two), serialA))
	fr.ttyAt("ttyACM2", "", nil)
	fr.ttyAt("ttyACM0", "1-2.3", zero)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if l, _ := os.Readlink(f.inDev("/dev/hitl/serial-dut")); l != "../ttyACM0" {
		t.Fatalf("link -> %q", l)
	}
	must(t, write(f, "/dev/ttyACM0", "z\n"))
	if s := zero.got(t, 2*time.Second); !strings.Contains(s, "z") {
		t.Fatalf("got %q", s)
	}
	fr.ttyAt("ttyACM0", "", nil)
	fr.ttyAt("ttyACM2", "1-2.3", two)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if l, _ := os.Readlink(f.inDev("/dev/ttyACM0")); l != "hitl/serial-dut" {
		t.Fatalf("alias back: /dev/ttyACM0 -> %q", l)
	}
}

func TestPlanFollowDevicesAndCgroup(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	_, fp := fr.follower(c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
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
	f, _ := fr.follower(c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	dir := t.TempDir()
	saveFollow(dir, "id", f)
	g, ok := loadFollow(dir, "id")
	if !ok || g.unit != "c6-board-a" || len(g.ttys) != 1 || g.ttys[0].Name != "ttyACM6" || g.ttys[0].Iface != "6-1:1.0" {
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

// Start attaches the follower through the environment's /proc/<pid>/root/dev, and
// an environment whose pid can't be found is not handed out.
func TestStartFollowThroughProcRoot(t *testing.T) {
	fr := newFollowRig(t)
	six := openPty(t)
	fr.board("6-1", serialA)
	_, fp := fr.follower(c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	f := &ttyFollower{unit: fp.follower.unit, ttys: fp.follower.ttys}

	proc := t.TempDir()
	oldProc, oldPID := procRoot, envPID
	t.Cleanup(func() { procRoot, envPID = oldProc, oldPID })
	procRoot = proc
	envPID = func(context.Context, *PodmanRunner, string) (string, error) { return "4242", nil }
	dev := filepath.Join(proc, "4242", "root", "dev")
	must(t, os.MkdirAll(dev, 0o755))
	must(t, mknodChar(filepath.Join(dev, "ttyACM6"), makedev(six.major, six.minor))) // podman's --device

	p, _ := testPodman(t)
	must(t, p.startFollow(context.Background(), "env", f))
	if f.devRoot != dev {
		t.Fatalf("devRoot = %s", f.devRoot)
	}
	must(t, write(f, "/dev/hitl/serial-dut", "via proc\n"))
	if s := six.got(t, 2*time.Second); !strings.Contains(s, "via proc") {
		t.Fatalf("got %q", s)
	}
	if _, ok := loadFollow(p.cfg.StateDir, "env"); !ok {
		t.Fatal("follow state not saved for Adopt")
	}

	envPID = func(context.Context, *PodmanRunner, string) (string, error) {
		return "", errors.New("no such container")
	}
	if err := p.startFollow(context.Background(), "other", &ttyFollower{unit: "u", ttys: f.ttys}); err == nil {
		t.Fatal("startFollow without a pid must fail (Start then removes the environment)")
	}
}

// The environment can't make nodes, but it can hard-link one it has (no
// CAP_MKNOD needed) to keep it past its removal. Such a copy is swept with the
// node, so it can't reach the board that takes the number next.
func TestFollowSweepsCopiesOfARemovedNode(t *testing.T) {
	fr := newFollowRig(t)
	six, five := openPty(t), openPty(t)
	fr.board("6-1", serialA)
	fr.board("8-1", serialB)
	f, _ := fr.follower(c6Unit("c6-board-a", fr.ttyAt("ttyACM6", "6-1", six), serialA))
	keep := filepath.Join(f.devRoot, "keep")
	must(t, mknodChar(keep, makedev(six.major, six.minor))) // the "hard link"
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if _, err := os.Lstat(keep); !os.IsNotExist(err) {
		t.Fatalf("a copy of a node is swept at the next sync: %v", err)
	}
	// Made between syncs, and the board vanishes before the next one.
	must(t, mknodChar(keep, makedev(six.major, six.minor)))
	fr.ttyAt("ttyACM6", "", nil)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if _, err := os.Lstat(keep); !os.IsNotExist(err) {
		t.Fatalf("the copy outlived its node: %v", err)
	}
	fr.ttyAt("ttyACM5", "6-1", five)
	fr.ttyAt("ttyACM6", "8-1", six)
	if mm, err := f.sync(); mm != nil || err != nil {
		t.Fatal(mm, err)
	}
	if _, ok := devNumbersIn(t, f.devRoot)[makedev(six.major, six.minor)]; ok {
		t.Fatal("number 6 reachable")
	}
}

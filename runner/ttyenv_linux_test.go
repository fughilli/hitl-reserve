//go:build linux && (amd64 || arm64)

package runner

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// The environment owns its /dev: any directory there can be a symlink. The
// daemon's writes must stay inside the environment root however it is laid out.
func TestRootFSStaysInsideTheRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "dev"), 0o755))
	must(t, os.WriteFile(filepath.Join(outside, "passwd"), []byte("host"), 0o644))
	must(t, os.Symlink(outside, filepath.Join(root, "dev/hitl")))                       // dir -> host dir
	must(t, os.Symlink(outside, filepath.Join(root, "dev/a")))                          // another
	must(t, os.Symlink(filepath.Join(outside, "passwd"), filepath.Join(root, "dev/x"))) // file -> host file
	fs, err := openRootFS(root)
	must(t, err)
	defer fs.close()

	_ = fs.symlink("dev/hitl/serial-dut", "../ttyACM5")
	must(t, fs.remove("dev/a/passwd")) // the parent resolves inside the root: nothing there
	must(t, fs.remove("dev/x"))        // removes the link, not what it points at
	_ = fs.mknod("dev/hitl/ttyACM5", 166, 5)

	ents, _ := os.ReadDir(outside)
	if len(ents) != 1 || ents[0].Name() != "passwd" {
		t.Fatalf("the host dir was changed: %v", ents)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "passwd")); string(b) != "host" {
		t.Fatal("the host file was changed")
	}
	if _, err := os.Lstat(filepath.Join(root, "dev/x")); !os.IsNotExist(err) {
		t.Fatalf("dev/x not removed: %v", err)
	}
}

func TestRootFSLinks(t *testing.T) {
	root := t.TempDir()
	fs, err := openRootFS(root)
	must(t, err)
	defer fs.close()
	must(t, fs.symlink("dev/hitl/serial-dut", "../ttyACM5"))
	must(t, fs.symlink("dev/hitl/serial-dut", "../ttyACM6")) // atomic replace
	if l, err := fs.readlink("dev/hitl/serial-dut"); err != nil || l != "../ttyACM6" {
		t.Fatalf("readlink = %q %v", l, err)
	}
	must(t, fs.symlink("dev/serial/by-id/usb-x-if00", "../../hitl/serial-dut"))
	if l, _ := os.Readlink(filepath.Join(root, "dev/serial/by-id/usb-x-if00")); l != "../../hitl/serial-dut" {
		t.Fatalf("alias -> %q", l)
	}
	if fs.isNode("dev/hitl/serial-dut", 166, 6) {
		t.Fatal("a symlink is not a node")
	}
	must(t, fs.remove("dev/hitl/serial-dut"))
	must(t, fs.remove("dev/hitl/serial-dut")) // absent is fine
	must(t, fs.remove("dev/nodir/x"))
}

func TestEnvCgroupIsThePodScope(t *testing.T) {
	proc := t.TempDir()
	old := procRoot
	t.Cleanup(func() { procRoot = old })
	procRoot = proc
	must(t, os.MkdirAll(filepath.Join(proc, "42"), 0o755))
	must(t, os.WriteFile(filepath.Join(proc, "42/cgroup"),
		[]byte("0::/machine.slice/libpod-25644206b67d.scope/container\n"), 0o644))
	cg, err := envCgroup(42)
	if err != nil || cg != "/sys/fs/cgroup/machine.slice/libpod-25644206b67d.scope" {
		t.Fatalf("cgroup = %q %v", cg, err)
	}
}

// runGate interprets the gate program (the instructions it uses) for one
// device access, with m as its map.
func runGate(t *testing.T, prog []byte, m map[uint32]uint32, devType, major, minor uint32) uint64 {
	t.Helper()
	type val struct {
		v      uint64
		region string // "", "ctx", "stack", "map"
	}
	var r [11]val
	ctx := []uint32{devType | 3<<16, major, minor}
	stack := make([]byte, 512)
	var mapVal uint32
	r[1] = val{0, "ctx"}
	r[10] = val{512, "stack"}
	load := func(base val, off int16) uint64 {
		a := int64(base.v) + int64(off)
		switch base.region {
		case "ctx":
			return uint64(ctx[a/4])
		case "stack":
			return uint64(binary.LittleEndian.Uint32(stack[a:]))
		case "map":
			return uint64(mapVal)
		}
		t.Fatalf("load from %q", base.region)
		return 0
	}
	n := len(prog) / 8
	for pc := 0; pc < n; pc++ {
		b := prog[pc*8:]
		code, dst, src := b[0], b[1]&0xf, b[1]>>4
		off := int16(binary.LittleEndian.Uint16(b[2:]))
		imm := int32(binary.LittleEndian.Uint32(b[4:]))
		switch code {
		case 0xbf:
			r[dst] = r[src]
		case 0xb7:
			r[dst] = val{uint64(int64(imm)), ""}
		case 0x61:
			r[dst] = val{load(r[src], off), ""}
		case 0x63:
			a := int64(r[dst].v) + int64(off)
			binary.LittleEndian.PutUint32(stack[a:], uint32(r[src].v))
		case 0x57:
			r[dst].v &= uint64(int64(imm))
		case 0x47:
			r[dst].v |= uint64(int64(imm))
		case 0x4f:
			r[dst].v |= r[src].v
		case 0x07:
			r[dst].v = uint64(int64(r[dst].v) + int64(imm))
		case 0x67:
			r[dst].v <<= uint(imm)
		case 0x15:
			if r[dst].v == uint64(int64(imm)) && r[dst].region == "" {
				pc += int(off)
			}
		case 0x55:
			if r[dst].v != uint64(int64(imm)) {
				pc += int(off)
			}
		case 0x05:
			pc += int(off)
		case 0x18:
			if src != bpfPseudoMapFD || imm != 7 {
				t.Fatalf("ld_imm64 src %d imm %d", src, imm)
			}
			r[dst] = val{uint64(imm), "mapref"}
			pc++
		case 0x85:
			if imm != bpfFuncMapLookupElem || r[1].region != "mapref" || r[2].region != "stack" {
				t.Fatalf("call %d with %v %v", imm, r[1], r[2])
			}
			key := binary.LittleEndian.Uint32(stack[r[2].v:])
			if v, ok := m[key]; ok {
				mapVal = v
				r[0] = val{0, "map"}
			} else {
				r[0] = val{0, ""}
			}
		case 0x95:
			return r[0].v
		default:
			t.Fatalf("pc %d: opcode %#x", pc, code)
		}
	}
	t.Fatal("ran off the end")
	return 0
}

func TestTTYGateProgram(t *testing.T) {
	prog := ttyGateProg(7)
	if len(prog)%8 != 0 || len(prog)/8 != 31 {
		t.Fatalf("program is %d bytes", len(prog))
	}
	m := map[uint32]uint32{
		ttyGateKey(166, ttyGateMajorSentinel): 1, // ttyACM followed
		ttyGateKey(166, 5):                    1, // open
		ttyGateKey(166, 6):                    0, // closed (was this board's)
	}
	for _, c := range []struct {
		name              string
		typ, major, minor uint32
		want              uint64
	}{
		{"own current number", 2, 166, 5, 1},
		{"closed old number", 2, 166, 6, 0},
		{"never-opened number", 2, 166, 7, 0},
		{"another major: crun's rules decide", 2, 188, 6, 1},
		{"a block device", 1, 166, 6, 1},
		{"/dev/null", 2, 1, 3, 1},
	} {
		if got := runGate(t, prog, m, c.typ, c.major, c.minor); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// The walk reports char devices only by what they are, never through a symlink.
func TestRootFSCharNodesFollowsNoSymlink(t *testing.T) {
	root := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "a/b"), 0o755))
	must(t, os.Symlink("/dev/null", filepath.Join(root, "a/null")))
	must(t, os.Symlink("/dev", filepath.Join(root, "a/b/hostdev")))
	fs, err := openRootFS(root)
	must(t, err)
	defer fs.close()
	n, err := fs.charNodes()
	if err != nil || len(n) != 0 {
		t.Fatalf("charNodes = %v %v, want none", n, err)
	}
}

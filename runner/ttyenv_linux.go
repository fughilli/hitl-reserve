//go:build linux && (amd64 || arm64)

package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	oPath            = 0x200000 // O_PATH (same on amd64 and arm64)
	resolveNoXdev    = 0x01     // RESOLVE_NO_XDEV
	resolveNoMagic   = 0x02     // RESOLVE_NO_MAGICLINKS
	resolveInRoot    = 0x10     // RESOLVE_IN_ROOT
	atSymlinkNoFollo = 0x100    // AT_SYMLINK_NOFOLLOW
)

// openEnvOfPID opens the /dev of the environment whose init is pid (held as an
// fd, so a recycled pid can't redirect later writes) and returns it with the
// function that attaches its tty gate.
func openEnvOfPID(pid int, withGate bool) (envFS, func(gateState) (ttyGate, error), error) {
	root, err := syscall.Open(filepath.Join(procRoot, strconv.Itoa(pid), "root"), oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	dev, err := openat2Dir(root, "dev", resolveInRoot|resolveNoMagic)
	syscall.Close(root)
	if err != nil {
		return nil, nil, fmt.Errorf("open the environment's /dev: %w", err)
	}
	fs := &rootFS{root: dev}
	if !withGate {
		return fs, func(gateState) (ttyGate, error) { return nopGate{}, nil }, nil
	}
	cg, err := envCgroup(pid)
	if err != nil {
		fs.close()
		return nil, nil, err
	}
	attach := func(st gateState) (ttyGate, error) {
		g, err := openBPFGate(cg, st)
		if err != nil {
			return nil, fmt.Errorf("tty gate on %s: %w", cg, err)
		}
		return g, nil
	}
	return fs, attach, nil
}

// openat2Dir opens rel under dirfd as an O_PATH directory with resolve flags.
func openat2Dir(dirfd int, rel string, resolve uint64) (int, error) {
	return openat2(dirfd, rel, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, resolve)
}

func openat2(dirfd int, rel string, flags, resolve uint64) (int, error) {
	p, err := syscall.BytePtrFromString(rel)
	if err != nil {
		return -1, err
	}
	how := openHow{flags: flags, resolve: resolve}
	fd, _, e := syscall.Syscall6(sysOpenat2, uintptr(dirfd), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(fd), nil
}

// envCgroup is the cgroup directory covering every process of the environment
// whose init is pid: its libpod-<id>.scope (crun puts the init in a "container"
// child, podman exec may use the scope itself), else the init's own cgroup.
func envCgroup(pid int) (string, error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", err
	}
	var path string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			path = p
		}
	}
	if path == "" {
		return "", errors.New("no cgroup v2 path for the environment")
	}
	parts := strings.Split(path, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.HasPrefix(parts[i], "libpod-") && strings.HasSuffix(parts[i], ".scope") {
			path = strings.Join(parts[:i+1], "/")
			break
		}
	}
	return filepath.Join(cgroupRoot, path), nil
}

// cgroupRoot is the cgroup v2 mount; a package var for tests.
var cgroupRoot = "/sys/fs/cgroup"

// rootFS is an envFS over a directory (the environment's /dev) held open as an
// O_PATH fd. Paths resolve inside it, never crossing a mount (so never into
// /dev/pts, /dev/shm or a bind mount such as /dev/bus/usb) and never through a
// /proc magic link.
type rootFS struct{ root int }

func openRootFS(path string) (*rootFS, error) {
	fd, err := syscall.Open(path, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &rootFS{root: fd}, nil
}

type openHow struct{ flags, mode, resolve uint64 }

// openIn opens rel (resolved inside the root; symlinks are followed as if the
// root were /, mounts are not crossed, magic /proc links are refused) as an
// O_PATH directory fd.
func (r *rootFS) openIn(rel string) (int, error) {
	if rel == "" || rel == "." {
		return syscall.Dup(r.root)
	}
	return openat2Dir(r.root, rel, resolveInRoot|resolveNoXdev|resolveNoMagic)
}

// parent opens rel's parent directory (making missing directories, inside the
// root) and returns it with rel's last component.
func (r *rootFS) parent(rel string, create bool) (int, string, error) {
	rel = filepath.Clean(rel)
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "..") {
		return -1, "", fmt.Errorf("path %q is not inside the environment", rel)
	}
	dir, base := filepath.Dir(rel), filepath.Base(rel)
	fd, err := r.openIn(dir)
	if err == nil || !create || !errors.Is(err, syscall.ENOENT) {
		return fd, base, err
	}
	// Make each missing component, each parent opened inside the root.
	comps := strings.Split(dir, "/")
	for i := range comps {
		prefix := strings.Join(comps[:i+1], "/")
		if fd, err := r.openIn(prefix); err == nil {
			syscall.Close(fd)
			continue
		}
		pfd, err := r.openIn(filepath.Dir(prefix))
		if err != nil {
			return -1, "", err
		}
		err = syscall.Mkdirat(pfd, comps[i], 0o755)
		syscall.Close(pfd)
		if err != nil && !errors.Is(err, syscall.EEXIST) {
			return -1, "", err
		}
	}
	fd, err = r.openIn(dir)
	return fd, base, err
}

// mknodAt makes a char device node; a package var so tests can stub it (mknod
// needs CAP_MKNOD).
var mknodAt = func(dirfd int, name string, dev int) error {
	if err := syscall.Mknodat(dirfd, name, syscall.S_IFCHR|0o666, dev); err != nil {
		return err
	}
	// 0666 despite the daemon's umask (the environment's user is not root). Not
	// fchmodat by name: the environment could swap the node for a symlink to a
	// host file in between. Pin the inode without following, check it is still
	// our char device, and chmod that inode.
	fd, err := syscall.Openat(dirfd, name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFCHR || int(st.Rdev) != dev {
		return fmt.Errorf("%s changed under us", name)
	}
	return syscall.Chmod("/proc/self/fd/"+strconv.Itoa(fd), 0o666)
}

func (r *rootFS) mknod(rel string, major, minor int) error {
	d, name, err := r.parent(rel, true)
	if err != nil {
		return err
	}
	defer syscall.Close(d)
	return mknodAt(d, name, makedev(major, minor))
}

func (r *rootFS) isNode(rel string, major, minor int) bool {
	d, name, err := r.parent(rel, false)
	if err != nil {
		return false
	}
	defer syscall.Close(d)
	var st syscall.Stat_t
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return false
	}
	if _, _, e := syscall.Syscall6(sysFstatat, uintptr(d), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&st)), atSymlinkNoFollo, 0, 0); e != 0 {
		return false
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFCHR && int(st.Rdev) == makedev(major, minor)
}

func (r *rootFS) remove(rel string) error {
	d, name, err := r.parent(rel, false)
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.Close(d)
	if err := syscall.Unlinkat(d, name); err != nil && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	return nil
}

func (r *rootFS) symlink(rel, target string) error {
	d, name, err := r.parent(rel, true)
	if err != nil {
		return err
	}
	defer syscall.Close(d)
	tmp := name + ".hitl-new"
	_ = syscall.Unlinkat(d, tmp)
	if err := symlinkat(target, d, tmp); err != nil {
		return err
	}
	return renameat(d, tmp, d, name)
}

func (r *rootFS) readlink(rel string) (string, error) {
	d, name, err := r.parent(rel, false)
	if err != nil {
		return "", err
	}
	defer syscall.Close(d)
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return "", err
	}
	buf := make([]byte, 4096)
	n, _, e := syscall.Syscall6(sysReadlinkat, uintptr(d), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if e != 0 {
		return "", e
	}
	return string(buf[:n]), nil
}

func (r *rootFS) close() { syscall.Close(r.root) }

const (
	resolveNoSymlinks = 0x04 // RESOLVE_NO_SYMLINKS
	resolveBeneath    = 0x08 // RESOLVE_BENEATH
)

// charNodes walks the tree from readable directory fds: entries are examined
// with fstatat(AT_SYMLINK_NOFOLLOW), subdirectories opened one component at a
// time without following symlinks or crossing a mount (EXDEV: pts, shm, mqueue,
// bind mounts are skipped).
func (r *rootFS) charNodes() ([]envNode, error) {
	top, err := openat2(r.root, ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, resolveBeneath|resolveNoXdev|resolveNoMagic|resolveNoSymlinks)
	if err != nil {
		return nil, err
	}
	var out []envNode
	budget := 20000
	var walk func(fd int, prefix string, depth int) error
	walk = func(fd int, prefix string, depth int) error {
		d := os.NewFile(uintptr(fd), prefix)
		defer d.Close()
		names, err := d.Readdirnames(-1)
		if err != nil {
			return err
		}
		for _, name := range names {
			if budget--; budget < 0 {
				return errors.New("too many entries")
			}
			var st syscall.Stat_t
			p, err := syscall.BytePtrFromString(name)
			if err != nil {
				continue
			}
			if _, _, e := syscall.Syscall6(sysFstatat, uintptr(fd), uintptr(unsafe.Pointer(p)),
				uintptr(unsafe.Pointer(&st)), atSymlinkNoFollo, 0, 0); e != 0 {
				continue
			}
			rel := filepath.Join(prefix, name)
			switch st.Mode & syscall.S_IFMT {
			case syscall.S_IFCHR:
				out = append(out, envNode{rel: rel, major: int(devMajor(uint64(st.Rdev))), minor: int(devMinor(uint64(st.Rdev)))})
			case syscall.S_IFDIR:
				if depth >= 8 {
					continue
				}
				sub, err := openat2(fd, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, resolveBeneath|resolveNoXdev|resolveNoMagic|resolveNoSymlinks)
				if err != nil {
					continue // another mount (EXDEV), or gone
				}
				if err := walk(sub, rel, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return out, walk(top, "", 0)
}

// devMajor/devMinor decode a Linux dev_t (glibc's gnu_dev_major/minor).
func devMajor(dev uint64) uint64 { return ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xfffff000) }
func devMinor(dev uint64) uint64 { return (dev & 0xff) | ((dev >> 12) & 0xffffff00) }

func symlinkat(target string, dirfd int, name string) error {
	t, err := syscall.BytePtrFromString(target)
	if err != nil {
		return err
	}
	n, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall(sysSymlinkat, uintptr(unsafe.Pointer(t)), uintptr(dirfd), uintptr(unsafe.Pointer(n))); e != 0 {
		return e
	}
	return nil
}

func renameat(olddir int, oldname string, newdir int, newname string) error {
	o, err := syscall.BytePtrFromString(oldname)
	if err != nil {
		return err
	}
	n, err := syscall.BytePtrFromString(newname)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(sysRenameat2, uintptr(olddir), uintptr(unsafe.Pointer(o)),
		uintptr(newdir), uintptr(unsafe.Pointer(n)), 0, 0); e != 0 {
		return e
	}
	return nil
}

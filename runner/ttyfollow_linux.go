package runner

import (
	"log"
	"syscall"
)

// watchTTYUevents sends on kick (without blocking) whenever the kernel announces
// a tty added or removed; for a removal it first calls removed with the tty's
// number, on this goroutine, so that number is closed before any sysfs scan. It
// returns only if the netlink socket can't be opened.
func watchTTYUevents(kick chan<- struct{}, removed func(major, minor int)) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, syscall.NETLINK_KOBJECT_UEVENT)
	if err != nil {
		log.Printf("podman: tty uevents unavailable (%v); followed ttys are checked once a second", err)
		return
	}
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK, Groups: 1}); err != nil {
		syscall.Close(fd)
		log.Printf("podman: tty uevents unavailable (%v); followed ttys are checked once a second", err)
		return
	}
	buf := make([]byte, 64<<10)
	for {
		n, from, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if err == syscall.EINTR || err == syscall.ENOBUFS {
				// ENOBUFS: events were dropped; sync anyway.
				select {
				case kick <- struct{}{}:
				default:
				}
				continue
			}
			log.Printf("podman: tty uevents: %v; followed ttys are checked once a second", err)
			syscall.Close(fd)
			return
		}
		if nl, ok := from.(*syscall.SockaddrNetlink); !ok || nl.Pid != 0 {
			continue // not from the kernel
		}
		if isTTYUevent(buf[:n]) {
			if major, minor, ok := ttyRemoval(buf[:n]); ok {
				removed(major, minor)
			}
			select {
			case kick <- struct{}{}:
			default:
			}
		}
	}
}

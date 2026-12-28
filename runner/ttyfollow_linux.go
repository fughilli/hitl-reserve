package runner

import (
	"log"
	"syscall"
)

// watchTTYUevents sends on kick (without blocking) whenever the kernel announces
// a tty added or removed. It returns only if the netlink socket can't be opened.
func watchTTYUevents(kick chan<- struct{}) {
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
		n, _, err := syscall.Recvfrom(fd, buf, 0)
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
		if isTTYUevent(buf[:n]) {
			select {
			case kick <- struct{}{}:
			default:
			}
		}
	}
}

package analyzer

import (
	"fmt"
	"syscall"
)

// usbdevfsReset is USBDEVFS_RESET, _IO('U', 20): a port reset of one device.
const usbdevfsReset = 0x5514

// ResetUSBDevice resets USB device bus/devnum through usbfs (needs root).
func ResetUSBDevice(bus, devnum int) error {
	fd, err := syscall.Open(fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, devnum), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), usbdevfsReset, 0); e != 0 {
		return e
	}
	return nil
}

//go:build !linux

package analyzer

import "errors"

// ResetUSBDevice: usbfs is Linux-only.
func ResetUSBDevice(bus, devnum int) error { return errors.New("USB reset needs Linux usbfs") }

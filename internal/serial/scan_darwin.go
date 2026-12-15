//go:build darwin

package serial

import (
	"path/filepath"
	"slices"
)

// ScanDevices returns the available USB serial device paths in sorted order.
// cu.* callout devices are used so open never blocks waiting for carrier.
func ScanDevices() []string {
	var paths []string
	for _, pattern := range []string{
		"/dev/cu.usbserial*",      // FTDI and generic USB serial
		"/dev/cu.usbmodem*",       // CDC ACM
		"/dev/cu.wchusbserial*",   // WCH CH340/CH341
		"/dev/cu.SLAB_USBtoUART*", // Silicon Labs CP210x
		"/dev/cu.PL2303*",         // Prolific PL2303
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		paths = append(paths, matches...)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

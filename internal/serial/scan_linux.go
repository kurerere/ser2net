//go:build linux

package serial

import (
	"path/filepath"
	"slices"
)

// ScanDevices returns the available USB serial device paths in sorted order.
func ScanDevices() []string {
	var paths []string
	for _, pattern := range []string{"/dev/ttyUSB*", "/dev/ttyACM*"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		paths = append(paths, matches...)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

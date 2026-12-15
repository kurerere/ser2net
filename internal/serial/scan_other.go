//go:build !linux && !windows && !darwin

package serial

// ScanDevices returns no devices on platforms without enumeration support.
func ScanDevices() []string {
	return nil
}

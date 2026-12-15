//go:build windows

package serial

import (
	"cmp"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// Ports class GUID {4d36e978-e325-11ce-bfc1-08002be10318}.
	portsClassGUIDData1 = 0x4d36e978
	portsClassGUIDData2 = 0xe325
	portsClassGUIDData3 = 0x11ce

	propertyBufferSize = 1024
)

var (
	portsClassGUID = windows.GUID{
		Data1: portsClassGUIDData1,
		Data2: portsClassGUIDData2,
		Data3: portsClassGUIDData3,
		Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18},
	}

	modSetupAPI                           = windows.NewLazySystemDLL("setupapi.dll")
	procSetupDiGetClassDevsW              = modSetupAPI.NewProc("SetupDiGetClassDevsW")
	procSetupDiEnumDeviceInfo             = modSetupAPI.NewProc("SetupDiEnumDeviceInfo")
	procSetupDiGetDeviceRegistryPropertyW = modSetupAPI.NewProc("SetupDiGetDeviceRegistryPropertyW")
	procSetupDiDestroyDeviceInfoList      = modSetupAPI.NewProc("SetupDiDestroyDeviceInfoList")
)

type spDevInfoData struct {
	cbSize    uint32
	classGUID windows.GUID
	devInst   uint32
	reserved  uintptr
}

type serialPort struct {
	name   string
	number int
	usb    bool
}

// ScanDevices enumerates present COM ports, preferring USB serial devices.
func ScanDevices() []string {
	for _, proc := range []*windows.LazyProc{
		procSetupDiGetClassDevsW,
		procSetupDiEnumDeviceInfo,
		procSetupDiGetDeviceRegistryPropertyW,
		procSetupDiDestroyDeviceInfoList,
	} {
		if err := proc.Find(); err != nil {
			return nil
		}
	}
	hdev, _, _ := procSetupDiGetClassDevsW.Call(
		uintptr(unsafe.Pointer(&portsClassGUID)),
		0,
		0,
		uintptr(windows.DIGCF_PRESENT),
	)
	runtime.KeepAlive(&portsClassGUID)
	if hdev == 0 || hdev == uintptr(windows.InvalidHandle) {
		return nil
	}
	defer procSetupDiDestroyDeviceInfoList.Call(hdev)

	var ports []serialPort
	for index := uint32(0); ; index++ {
		var info spDevInfoData
		info.cbSize = uint32(unsafe.Sizeof(info))
		result, _, _ := procSetupDiEnumDeviceInfo.Call(hdev, uintptr(index), uintptr(unsafe.Pointer(&info)))
		runtime.KeepAlive(&info)
		if result == 0 {
			break
		}
		port, ok := readSerialPort(hdev, &info)
		if ok {
			ports = append(ports, port)
		}
	}
	return selectSerialPorts(ports)
}

func readSerialPort(hdev uintptr, info *spDevInfoData) (serialPort, bool) {
	displayName := readDeviceString(hdev, info, uint32(windows.SPDRP_FRIENDLYNAME))
	if displayName == "" {
		displayName = readDeviceString(hdev, info, uint32(windows.SPDRP_DEVICEDESC))
	}
	name, number, ok := parseCOMName(displayName)
	if !ok {
		return serialPort{}, false
	}
	usb := isUSBDisplayName(displayName)
	if !usb {
		ids := readDeviceMultiString(hdev, info, uint32(windows.SPDRP_HARDWAREID))
		usb = hasUSBHardwareID(ids)
	}
	return serialPort{name: name, number: number, usb: usb}, true
}

func readDeviceString(hdev uintptr, info *spDevInfoData, property uint32) string {
	raw, ok := readDeviceProperty(hdev, info, property)
	if !ok {
		return ""
	}
	return decodeUTF16String(raw)
}

func readDeviceMultiString(hdev uintptr, info *spDevInfoData, property uint32) []string {
	raw, ok := readDeviceProperty(hdev, info, property)
	if !ok {
		return nil
	}
	return decodeUTF16MultiString(raw)
}

func readDeviceProperty(hdev uintptr, info *spDevInfoData, property uint32) ([]byte, bool) {
	size := uintptr(propertyBufferSize)
	var required uint32
	for range 2 {
		buf := make([]byte, size)
		var regType uint32
		ok, _, callErr := procSetupDiGetDeviceRegistryPropertyW.Call(
			hdev,
			uintptr(unsafe.Pointer(info)),
			uintptr(property),
			uintptr(unsafe.Pointer(&regType)),
			uintptr(unsafe.Pointer(&buf[0])),
			size,
			uintptr(unsafe.Pointer(&required)),
		)
		runtime.KeepAlive(info)
		runtime.KeepAlive(buf)
		if ok != 0 {
			return buf, true
		}
		if !errors.Is(callErr, windows.ERROR_INSUFFICIENT_BUFFER) || required == 0 || uintptr(required) <= size {
			return nil, false
		}
		size = uintptr(required)
	}
	return nil, false
}

func decodeUTF16String(raw []byte) string {
	if len(raw) < 2 {
		return ""
	}
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	return windows.UTF16ToString(u)
}

func decodeUTF16MultiString(raw []byte) []string {
	if len(raw) < 2 {
		return nil
	}
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	var out []string
	start := 0
	for i, v := range u {
		if v != 0 {
			continue
		}
		if i > start {
			out = append(out, windows.UTF16ToString(u[start:i]))
		}
		start = i + 1
	}
	return out
}

// parseCOMName extracts a COM port name such as COM4 from a device name
// like "USB-SERIAL CH340 (COM4)". The match is case-insensitive.
func parseCOMName(displayName string) (string, int, bool) {
	upper := strings.ToUpper(displayName)
	start := strings.Index(upper, "(COM")
	if start < 0 {
		return "", 0, false
	}
	digitsStart := start + len("(COM")
	digitsEnd := digitsStart
	for digitsEnd < len(upper) && upper[digitsEnd] >= '0' && upper[digitsEnd] <= '9' {
		digitsEnd++
	}
	if digitsEnd == digitsStart || digitsEnd >= len(upper) || upper[digitsEnd] != ')' {
		return "", 0, false
	}
	number, err := strconv.Atoi(upper[digitsStart:digitsEnd])
	if err != nil {
		return "", 0, false
	}
	return "COM" + strconv.Itoa(number), number, true
}

func hasUSBHardwareID(ids []string) bool {
	for _, id := range ids {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(id)), `USB\`) {
			return true
		}
	}
	return false
}

func isUSBDisplayName(displayName string) bool {
	return strings.Contains(strings.ToUpper(displayName), "USB")
}

// selectSerialPorts returns port names ordered by COM number. When at least
// one port is a USB serial device, only USB ports are returned.
func selectSerialPorts(ports []serialPort) []string {
	hasUSB := false
	for _, p := range ports {
		if p.usb {
			hasUSB = true
			break
		}
	}
	seen := make(map[string]struct{}, len(ports))
	chosen := make([]serialPort, 0, len(ports))
	for _, p := range ports {
		if p.name == "" || (hasUSB && !p.usb) {
			continue
		}
		if _, ok := seen[p.name]; ok {
			continue
		}
		seen[p.name] = struct{}{}
		chosen = append(chosen, p)
	}
	if len(chosen) == 0 {
		return nil
	}
	slices.SortFunc(chosen, func(a, b serialPort) int {
		if c := cmp.Compare(a.number, b.number); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	names := make([]string, len(chosen))
	for i, p := range chosen {
		names[i] = p.name
	}
	return names
}

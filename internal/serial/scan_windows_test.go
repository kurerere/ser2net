//go:build windows

package serial

import (
	"slices"
	"testing"
	"unsafe"
)

func TestParseCOMName(t *testing.T) {
	cases := []struct {
		in     string
		name   string
		number int
		ok     bool
	}{
		{in: "USB-SERIAL CH340 (COM4)", name: "COM4", number: 4, ok: true},
		{in: "USB-SERIAL CH340 (com12)", name: "COM12", number: 12, ok: true},
		{in: "Standard Serial over Bluetooth link (COM10)", name: "COM10", number: 10, ok: true},
		{in: "Communications Port (COM1)", name: "COM1", number: 1, ok: true},
		{in: "USB-SERIAL CH340", ok: false},
		{in: "USB-SERIAL CH340 (COM)", ok: false},
		{in: "USB-SERIAL CH340 (COM4", ok: false},
		{in: "USB-SERIAL CH340 (COMx)", ok: false},
		{in: "", ok: false},
	}
	for _, tc := range cases {
		name, number, ok := parseCOMName(tc.in)
		if ok != tc.ok || name != tc.name || number != tc.number {
			t.Errorf("parseCOMName(%q) = (%q, %d, %v), want (%q, %d, %v)",
				tc.in, name, number, ok, tc.name, tc.number, tc.ok)
		}
	}
}

func TestUSBHardwareID(t *testing.T) {
	cases := []struct {
		ids  []string
		want bool
	}{
		{ids: []string{`USB\VID_1A86&PID_7523&REV_0264`, `USB\VID_1A86&PID_7523`}, want: true},
		{ids: []string{`usb\vid_1a86&pid_7523`}, want: true},
		{ids: []string{`ACPI\PNP0501`}, want: false},
		{ids: []string{`PCI\VEN_1C59&DEV_0A02`}, want: false},
		{ids: nil, want: false},
	}
	for _, tc := range cases {
		if got := hasUSBHardwareID(tc.ids); got != tc.want {
			t.Errorf("hasUSBHardwareID(%q) = %v, want %v", tc.ids, got, tc.want)
		}
	}
}

func TestDecodeUTF16(t *testing.T) {
	raw := []byte{'U', 0, 'S', 0, 'B', 0, '-', 0, 'C', 0, 'H', 0, '3', 0, '4', 0, '0', 0, 0, 0}
	if got := decodeUTF16String(raw); got != "USB-CH340" {
		t.Errorf("decodeUTF16String = %q", got)
	}
	multi := []byte{
		'U', 0, 'S', 0, 'B', 0, '\\', 0, 'A', 0, 0, 0,
		'U', 0, 'S', 0, 'B', 0, '\\', 0, 'B', 0, 0, 0,
		0, 0,
	}
	got := decodeUTF16MultiString(multi)
	want := []string{`USB\A`, `USB\B`}
	if !slices.Equal(got, want) {
		t.Errorf("decodeUTF16MultiString = %q, want %q", got, want)
	}
}

func TestSelectSerialPorts(t *testing.T) {
	t.Run("sorts by COM number", func(t *testing.T) {
		ports := []serialPort{
			{name: "COM10", number: 10, usb: true},
			{name: "COM4", number: 4, usb: true},
			{name: "COM2", number: 2, usb: true},
		}
		got := selectSerialPorts(ports)
		want := []string{"COM2", "COM4", "COM10"}
		if !slices.Equal(got, want) {
			t.Fatalf("selectSerialPorts = %v, want %v", got, want)
		}
	})

	t.Run("prefers USB ports", func(t *testing.T) {
		ports := []serialPort{
			{name: "COM1", number: 1},
			{name: "COM5", number: 5, usb: true},
			{name: "COM3", number: 3},
			{name: "COM2", number: 2, usb: true},
		}
		got := selectSerialPorts(ports)
		want := []string{"COM2", "COM5"}
		if !slices.Equal(got, want) {
			t.Fatalf("selectSerialPorts = %v, want %v", got, want)
		}
	})

	t.Run("falls back to all ports without USB", func(t *testing.T) {
		ports := []serialPort{
			{name: "COM3", number: 3},
			{name: "COM1", number: 1},
		}
		got := selectSerialPorts(ports)
		want := []string{"COM1", "COM3"}
		if !slices.Equal(got, want) {
			t.Fatalf("selectSerialPorts = %v, want %v", got, want)
		}
	})

	t.Run("deduplicates ports", func(t *testing.T) {
		ports := []serialPort{
			{name: "COM4", number: 4, usb: true},
			{name: "COM4", number: 4, usb: true},
			{name: "COM2", number: 2},
			{name: "COM2", number: 2, usb: true},
		}
		got := selectSerialPorts(ports)
		want := []string{"COM2", "COM4"}
		if !slices.Equal(got, want) {
			t.Fatalf("selectSerialPorts = %v, want %v", got, want)
		}
	})

	t.Run("empty", func(t *testing.T) {
		if got := selectSerialPorts(nil); len(got) != 0 {
			t.Fatalf("selectSerialPorts(nil) = %v, want empty", got)
		}
	})
}

func TestSPDevInfoDataLayout(t *testing.T) {
	if unsafe.Sizeof(spDevInfoData{}) != 32 && unsafe.Sizeof(uintptr(0)) == 8 {
		t.Fatalf("SP_DEVINFO_DATA size = %d, want 32 on 64-bit", unsafe.Sizeof(spDevInfoData{}))
	}
	if unsafe.Sizeof(spDevInfoData{}) != 28 && unsafe.Sizeof(uintptr(0)) == 4 {
		t.Fatalf("SP_DEVINFO_DATA size = %d, want 28 on 32-bit", unsafe.Sizeof(spDevInfoData{}))
	}
	if unsafe.Offsetof(spDevInfoData{}.classGUID) != 4 {
		t.Fatalf("ClassGuid offset = %d, want 4", unsafe.Offsetof(spDevInfoData{}.classGUID))
	}
}

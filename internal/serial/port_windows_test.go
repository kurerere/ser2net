//go:build windows

package serial

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestNormalizeDevicePath(t *testing.T) {
	cases := map[string]string{
		"COM4":                          `\\.\COM4`,
		"COM10":                         `\\.\COM10`,
		`\\.\COM4`:                      `\\.\COM4`,
		`\\?\COM4`:                      `\\?\COM4`,
		`\\?\GLOBALROOT\Device\Serial0`: `\\?\GLOBALROOT\Device\Serial0`,
	}
	for in, want := range cases {
		if got := normalizeDevicePath(in); got != want {
			t.Errorf("normalizeDevicePath(%q) = %q, want %q", in, got, want)
		}
		if again := normalizeDevicePath(want); again != want {
			t.Errorf("normalizeDevicePath(%q) = %q, want idempotent %q", want, again, want)
		}
	}
}

func TestApplyDCB(t *testing.T) {
	parities := map[Parity]uint8{
		ParityNone:  windows.NOPARITY,
		ParityEven:  windows.EVENPARITY,
		ParityOdd:   windows.ODDPARITY,
		ParityMark:  windows.MARKPARITY,
		ParitySpace: windows.SPACEPARITY,
	}
	stops := map[StopBits]uint8{
		Stop1: windows.ONESTOPBIT,
		Stop2: windows.TWOSTOPBITS,
	}

	for dataBits := 5; dataBits <= 8; dataBits++ {
		for parity, wantParity := range parities {
			for stop, wantStop := range stops {
				for _, baud := range []int{1200, 115200, 4000000} {
					cfg := Config{Baud: baud, DataBits: dataBits, Parity: parity, StopBits: stop}
					dcb := windows.DCB{
						DCBlength: 1,
						BaudRate:  1,
						Flags:     0xFFFFFFFF,
						ByteSize:  1,
						Parity:    99,
						StopBits:  99,
					}
					if err := applyDCB(&dcb, cfg); err != nil {
						t.Fatalf("applyDCB(%+v): %v", cfg, err)
					}
					if want := uint32(unsafe.Sizeof(windows.DCB{})); dcb.DCBlength != want {
						t.Errorf("%+v: DCBlength = %d, want %d", cfg, dcb.DCBlength, want)
					}
					if dcb.BaudRate != uint32(baud) {
						t.Errorf("%+v: BaudRate = %d, want %d", cfg, dcb.BaudRate, baud)
					}
					if dcb.ByteSize != uint8(dataBits) {
						t.Errorf("%+v: ByteSize = %d, want %d", cfg, dcb.ByteSize, dataBits)
					}
					if dcb.Parity != wantParity {
						t.Errorf("%+v: Parity = %d, want %d", cfg, dcb.Parity, wantParity)
					}
					if dcb.StopBits != wantStop {
						t.Errorf("%+v: StopBits = %d, want %d", cfg, dcb.StopBits, wantStop)
					}
					wantFlags := uint32(dcbBinary | windows.DTR_CONTROL_ENABLE | windows.RTS_CONTROL_ENABLE)
					if parity != ParityNone {
						wantFlags |= dcbParity
					}
					if dcb.Flags != wantFlags {
						t.Errorf("%+v: Flags = %#x, want %#x", cfg, dcb.Flags, wantFlags)
					}
					const flowAndAbort = 0x0004 | 0x0008 | 0x0100 | 0x0200 | 0x4000
					if dcb.Flags&flowAndAbort != 0 {
						t.Errorf("%+v: flow control/abort flags still set: %#x", cfg, dcb.Flags)
					}
				}
			}
		}
	}

	bad := []Config{
		{Baud: 12345, DataBits: 8, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 4, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 9, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: Parity(9), StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: StopBits(3)},
	}
	for _, cfg := range bad {
		var dcb windows.DCB
		if err := applyDCB(&dcb, cfg); err == nil {
			t.Errorf("applyDCB(%+v) succeeded, want error", cfg)
		}
	}
}

func TestAddCommErrorFlags(t *testing.T) {
	check := func(flags, amount uint32, want Counters) {
		t.Helper()
		var c Counters
		addCommErrorFlags(&c, flags, amount)
		if c != want {
			t.Errorf("addCommErrorFlags(%#x, %d) = %+v, want %+v", flags, amount, c, want)
		}
	}
	check(0, 5, Counters{})
	check(ceFrame, 4, Counters{Frame: 4})
	check(ceRXParity, 1, Counters{Parity: 1})
	check(ceOverrun, 3, Counters{Overrun: 3})
	check(ceRXOver, 3, Counters{Overrun: 3})
	check(ceOverrun|ceRXOver, 3, Counters{Overrun: 3})
	check(ceBreak, 7, Counters{Break: 7})
	check(ceFrame|ceRXParity|ceOverrun|ceBreak, 2, Counters{Frame: 2, Parity: 2, Overrun: 2, Break: 2})
}

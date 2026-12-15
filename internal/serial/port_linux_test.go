package serial

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestParseConfig(t *testing.T) {
	valid := []struct{ in, want string }{
		{"115200", "115200:8N1"},
		{"9600:7O2", "9600:7O2"},
		{" 115200:8E1 ", "115200:8E1"},
		{"4800:5M1", "4800:5M1"},
		{"19200:6S2", "19200:6S2"},
		{"4000000:8N1", "4000000:8N1"},
	}
	for _, tc := range valid {
		cfg, err := ParseConfig(tc.in)
		if err != nil {
			t.Errorf("ParseConfig(%q) error: %v", tc.in, err)
			continue
		}
		if got := cfg.String(); got != tc.want {
			t.Errorf("ParseConfig(%q).String() = %q, want %q", tc.in, got, tc.want)
		}
		again, err := ParseConfig(cfg.String())
		if err != nil || again != cfg {
			t.Errorf("roundtrip %q: got %+v, err %v", cfg.String(), again, err)
		}
	}

	bauds := []int{1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400, 460800, 500000, 576000, 921600, 1000000, 1152000, 1500000, 2000000, 2500000, 3000000, 3500000, 4000000}
	for _, baud := range bauds {
		cfg, err := ParseConfig(strconv.Itoa(baud))
		if err != nil {
			t.Errorf("baud %d rejected: %v", baud, err)
			continue
		}
		if cfg.Baud != baud || cfg.DataBits != 8 || cfg.Parity != ParityNone || cfg.StopBits != Stop1 {
			t.Errorf("baud %d parsed as %+v", baud, cfg)
		}
	}

	invalid := []string{
		"", "   ", "115200:", ":8N1", "abc", "12345", "115200:8N", "115200:8N12",
		"115200:9N1", "115200:4N1", "115200:8X1", "115200:8N3", "115200:8n1",
		"115200:8N1:extra",
	}
	for _, in := range invalid {
		if cfg, err := ParseConfig(in); err == nil {
			t.Errorf("ParseConfig(%q) = %+v, want error", in, cfg)
		}
	}
}

func TestParseConfigs(t *testing.T) {
	cfgs, err := ParseConfigs("9600:8N1, 115200 , 57600:7E2")
	if err != nil {
		t.Fatalf("ParseConfigs: %v", err)
	}
	want := []string{"9600:8N1", "115200:8N1", "57600:7E2"}
	if len(cfgs) != len(want) {
		t.Fatalf("got %d configs, want %d", len(cfgs), len(want))
	}
	for i := range want {
		if cfgs[i].String() != want[i] {
			t.Errorf("config %d = %q, want %q", i, cfgs[i].String(), want[i])
		}
	}

	for _, in := range []string{"", " ", "9600:8N1,", ",9600", "9600:8N1,,19200", "9600,12345"} {
		if got, err := ParseConfigs(in); err == nil {
			t.Errorf("ParseConfigs(%q) = %+v, want error", in, got)
		}
	}
}

func TestConfigValidateAndString(t *testing.T) {
	if err := (Config{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: Stop1}).Validate(); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	bad := []Config{
		{Baud: 12345, DataBits: 8, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 4, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 9, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: Parity(9), StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: StopBits(3)},
	}
	for _, cfg := range bad {
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded, want error", cfg)
		}
	}
	if got := (Config{115200, 8, ParityMark, Stop2}).String(); got != "115200:8M2" {
		t.Errorf("String() = %q", got)
	}
	for p, want := range map[Parity]string{
		ParityNone: "N", ParityEven: "E", ParityOdd: "O", ParityMark: "M", ParitySpace: "S",
	} {
		if p.String() != want {
			t.Errorf("Parity(%d).String() = %q, want %q", p, p.String(), want)
		}
	}
	if Stop1.String() != "1" || Stop2.String() != "2" {
		t.Errorf("StopBits strings = %q, %q", Stop1, Stop2)
	}
}

func openPTY(t *testing.T) (master *os.File, slavePath string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(fd), "ptmx")
	if master == nil {
		_ = unix.Close(fd)
		t.Fatal("os.NewFile returned nil")
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("TIOCSPTLCK: %v", err)
	}
	n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("TIOCGPTN: %v", err)
	}
	return master, fmt.Sprintf("/dev/pts/%d", n)
}

func readDeadline(t *testing.T, r interface {
	SetReadDeadline(time.Time) error
	io.Reader
}, n int, timeout time.Duration) []byte {
	t.Helper()
	if err := r.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return buf
}

func TestApplyTermios(t *testing.T) {
	const rawI = unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	const rawL = unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	const parityMask = unix.PARENB | unix.PARODD | unix.CMSPAR

	for db := 5; db <= 8; db++ {
		for _, parity := range []Parity{ParityNone, ParityEven, ParityOdd, ParityMark, ParitySpace} {
			for _, stop := range []StopBits{Stop1, Stop2} {
				for _, baud := range []int{1200, 115200, 4000000} {
					cfg := Config{Baud: baud, DataBits: db, Parity: parity, StopBits: stop}
					tio := &unix.Termios{
						Iflag: 0xffffffff,
						Oflag: 0xffffffff,
						Lflag: 0xffffffff,
						Cflag: unix.CS5 | unix.PARENB | unix.PARODD | unix.CMSPAR | unix.CSTOPB | unix.CRTSCTS | unix.CBAUD,
					}
					tio.Cc[unix.VMIN] = 9
					tio.Cc[unix.VTIME] = 9
					if err := applyTermios(tio, cfg); err != nil {
						t.Fatalf("applyTermios(%+v): %v", cfg, err)
					}
					if tio.Iflag&rawI != 0 {
						t.Errorf("%+v: Iflag = %#x", cfg, tio.Iflag)
					}
					if tio.Oflag&unix.OPOST != 0 {
						t.Errorf("%+v: OPOST set", cfg)
					}
					if tio.Lflag&rawL != 0 {
						t.Errorf("%+v: Lflag = %#x", cfg, tio.Lflag)
					}
					if tio.Cflag&(unix.CREAD|unix.CLOCAL) != unix.CREAD|unix.CLOCAL {
						t.Errorf("%+v: CREAD/CLOCAL missing: %#x", cfg, tio.Cflag)
					}
					if tio.Cflag&unix.CRTSCTS != 0 {
						t.Errorf("%+v: CRTSCTS set", cfg)
					}
					wantCS := map[int]uint32{5: unix.CS5, 6: unix.CS6, 7: unix.CS7, 8: unix.CS8}[db]
					if tio.Cflag&unix.CSIZE != wantCS {
						t.Errorf("%+v: CSIZE = %#x, want %#x", cfg, tio.Cflag&unix.CSIZE, wantCS)
					}
					wantParity := map[Parity]uint32{
						ParityNone:  0,
						ParityEven:  unix.PARENB,
						ParityOdd:   unix.PARENB | unix.PARODD,
						ParityMark:  unix.PARENB | unix.PARODD | unix.CMSPAR,
						ParitySpace: unix.PARENB | unix.CMSPAR,
					}[parity]
					if tio.Cflag&parityMask != wantParity {
						t.Errorf("%+v: parity bits = %#x, want %#x", cfg, tio.Cflag&parityMask, wantParity)
					}
					wantStop := uint32(0)
					if stop == Stop2 {
						wantStop = unix.CSTOPB
					}
					if tio.Cflag&unix.CSTOPB != wantStop {
						t.Errorf("%+v: CSTOPB = %#x, want %#x", cfg, tio.Cflag&unix.CSTOPB, wantStop)
					}
					wantBaud := baudRates[baud]
					if tio.Cflag&unix.CBAUD != wantBaud || tio.Ispeed != wantBaud || tio.Ospeed != wantBaud {
						t.Errorf("%+v: baud cflag=%#x ispeed=%#x ospeed=%#x, want %#x", cfg, tio.Cflag&unix.CBAUD, tio.Ispeed, tio.Ospeed, wantBaud)
					}
					if tio.Cc[unix.VMIN] != 1 || tio.Cc[unix.VTIME] != 0 {
						t.Errorf("%+v: VMIN=%d VTIME=%d", cfg, tio.Cc[unix.VMIN], tio.Cc[unix.VTIME])
					}
				}
			}
		}
	}
}

func TestPortLinux(t *testing.T) {
	master, slavePath := openPTY(t)

	inspect, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open slave for inspection: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(inspect) })

	tio, err := unix.IoctlGetTermios(inspect, unix.TCGETS)
	if err != nil {
		t.Fatalf("initial TCGETS: %v", err)
	}
	tio.Iflag |= unix.ICRNL | unix.IXON
	tio.Oflag |= unix.OPOST
	tio.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
	tio.Cflag |= unix.CRTSCTS
	if err := unix.IoctlSetTermios(inspect, unix.TCSETSF, tio); err != nil {
		t.Fatalf("preconfigure TCSETSF: %v", err)
	}

	cfg, err := ParseConfig("115200:8E1")
	if err != nil {
		t.Fatal(err)
	}
	port, err := Open(slavePath, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	checkTermios := func(want Config) {
		t.Helper()
		tio, err := unix.IoctlGetTermios(inspect, unix.TCGETS)
		if err != nil {
			t.Fatalf("TCGETS: %v", err)
		}
		const rawI = unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
		if tio.Iflag&rawI != 0 {
			t.Errorf("Iflag not raw: %#x", tio.Iflag)
		}
		if tio.Oflag&unix.OPOST != 0 {
			t.Errorf("Oflag OPOST set: %#x", tio.Oflag)
		}
		if tio.Lflag&(unix.ECHO|unix.ECHONL|unix.ICANON|unix.ISIG|unix.IEXTEN) != 0 {
			t.Errorf("Lflag not raw: %#x", tio.Lflag)
		}
		if tio.Cflag&(unix.CREAD|unix.CLOCAL) != unix.CREAD|unix.CLOCAL {
			t.Errorf("CREAD/CLOCAL not set: %#x", tio.Cflag)
		}
		if tio.Cflag&unix.CRTSCTS != 0 {
			t.Errorf("CRTSCTS still set: %#x", tio.Cflag)
		}
		if tio.Cc[unix.VMIN] != 1 || tio.Cc[unix.VTIME] != 0 {
			t.Errorf("VMIN=%d VTIME=%d, want 1,0", tio.Cc[unix.VMIN], tio.Cc[unix.VTIME])
		}
		// Linux pty forces CSIZE=CS8 and clears PARENB; TestApplyTermios covers those bits.
		wantOdd := want.Parity == ParityOdd || want.Parity == ParityMark
		if (tio.Cflag&unix.PARODD != 0) != wantOdd {
			t.Errorf("PARODD mismatch: cflag=%#x parity=%v", tio.Cflag, want.Parity)
		}
		wantCMSPAR := want.Parity == ParityMark || want.Parity == ParitySpace
		if (tio.Cflag&unix.CMSPAR != 0) != wantCMSPAR {
			t.Errorf("CMSPAR mismatch: cflag=%#x parity=%v", tio.Cflag, want.Parity)
		}
		wantStop := uint32(0)
		if want.StopBits == Stop2 {
			wantStop = unix.CSTOPB
		}
		if tio.Cflag&unix.CSTOPB != wantStop {
			t.Errorf("CSTOPB = %#x, want %#x", tio.Cflag&unix.CSTOPB, wantStop)
		}
		wantBaud := baudRates[want.Baud]
		if tio.Cflag&unix.CBAUD != wantBaud {
			t.Errorf("Cflag baud = %#x, want %#x", tio.Cflag&unix.CBAUD, wantBaud)
		}
	}

	checkTermios(cfg)

	next, err := ParseConfig("9600:7O2")
	if err != nil {
		t.Fatal(err)
	}
	if err := port.SetConfig(next); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	checkTermios(next)

	if _, err := master.Write([]byte("hello")); err != nil {
		t.Fatalf("master write: %v", err)
	}
	got := readDeadline(t, port, 5, 2*time.Second)
	if string(got) != "hello" {
		t.Errorf("port read %q, want %q", got, "hello")
	}

	if _, err := port.Write([]byte("world")); err != nil {
		t.Fatalf("port write: %v", err)
	}
	got = readDeadline(t, master, 5, 2*time.Second)
	if string(got) != "world" {
		t.Errorf("master read %q, want %q", got, "world")
	}

	if err := port.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 8)
	n, err := port.Read(buf)
	if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("timed read = (%d, %v), want (0, deadline exceeded)", n, err)
	}

	if c, ok := port.Counters(); ok {
		t.Errorf("Counters on pty = (%+v, true), want ok=false", c)
	}

	if err := port.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := port.Read(buf); err == nil {
		t.Error("Read after Close succeeded")
	}
	if err := port.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestPortLinuxRawBytes(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg, _ := ParseConfig("115200:8N1")
	port, err := Open(slavePath, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer port.Close()

	payload := []byte{0x00, 0x1b, 0x7f, 0xff, '\r', '\n'}
	if _, err := master.Write(payload); err != nil {
		t.Fatalf("master write: %v", err)
	}
	got := readDeadline(t, port, len(payload), 2*time.Second)
	if !bytes.Equal(got, payload) {
		t.Errorf("port read %x, want %x", got, payload)
	}
}

func TestOpenErrors(t *testing.T) {
	cfg := Config{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: Stop1}
	if _, err := Open("/dev/does-not-exist-ser2net", cfg); err == nil {
		t.Error("Open missing device succeeded")
	}
	bad := Config{Baud: 12345, DataBits: 8, Parity: ParityNone, StopBits: Stop1}
	if _, err := Open("/dev/null", bad); err == nil {
		t.Error("Open with invalid config succeeded")
	}
}

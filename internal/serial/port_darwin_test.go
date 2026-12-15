//go:build darwin

package serial

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY(t *testing.T) (master *os.File, slavePath string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(fd), "ptmx")
	if master == nil {
		_ = unix.Close(fd)
		t.Fatal("os.NewFile returned nil")
	}
	t.Cleanup(func() { _ = master.Close() })
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCPTYGRANT), 0); errno != 0 {
		t.Fatalf("TIOCPTYGRANT: %v", errno)
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCPTYUNLK), 0); errno != 0 {
		t.Fatalf("TIOCPTYUNLK: %v", errno)
	}
	var buf [128]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		t.Fatalf("TIOCPTYGNAME: %v", errno)
	}
	n := bytes.IndexByte(buf[:], 0)
	if n < 0 {
		t.Fatal("TIOCPTYGNAME: unterminated path")
	}
	return master, string(buf[:n])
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

// readMaster reads n bytes with a timeout without relying on file deadlines:
// the Go netpoller does not accept ptmx master fds on macOS, so
// SetReadDeadline is unsupported on that side of a pty.
func readMaster(t *testing.T, master *os.File, n int, timeout time.Duration) []byte {
	t.Helper()
	type result struct {
		buf []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, n)
		_, err := io.ReadFull(master, buf)
		ch <- result{buf, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read %d bytes: %v", n, r.err)
		}
		return r.buf
	case <-time.After(timeout):
		t.Fatalf("read %d bytes: timed out", n)
		return nil
	}
}

func TestApplyTermiosDarwin(t *testing.T) {
	const rawI = unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	const rawL = unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	const parityMask = unix.PARENB | unix.PARODD

	for db := 5; db <= 8; db++ {
		for _, parity := range []Parity{ParityNone, ParityEven, ParityOdd} {
			for _, stop := range []StopBits{Stop1, Stop2} {
				for _, baud := range []int{1200, 115200, 4000000} {
					cfg := Config{Baud: baud, DataBits: db, Parity: parity, StopBits: stop}
					tio := &unix.Termios{
						Iflag: 0xffffffffffffffff,
						Oflag: 0xffffffffffffffff,
						Lflag: 0xffffffffffffffff,
						Cflag: unix.CS5 | unix.PARENB | unix.PARODD | unix.CSTOPB | unix.CRTSCTS,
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
					wantCS := map[int]uint64{5: unix.CS5, 6: unix.CS6, 7: unix.CS7, 8: unix.CS8}[db]
					if tio.Cflag&unix.CSIZE != wantCS {
						t.Errorf("%+v: CSIZE = %#x, want %#x", cfg, tio.Cflag&unix.CSIZE, wantCS)
					}
					wantParity := map[Parity]uint64{
						ParityNone: 0,
						ParityEven: unix.PARENB,
						ParityOdd:  unix.PARENB | unix.PARODD,
					}[parity]
					if tio.Cflag&parityMask != wantParity {
						t.Errorf("%+v: parity bits = %#x, want %#x", cfg, tio.Cflag&parityMask, wantParity)
					}
					wantStop := uint64(0)
					if stop == Stop2 {
						wantStop = unix.CSTOPB
					}
					if tio.Cflag&unix.CSTOPB != wantStop {
						t.Errorf("%+v: CSTOPB = %#x, want %#x", cfg, tio.Cflag&unix.CSTOPB, wantStop)
					}
					if tio.Ispeed != uint64(baud) || tio.Ospeed != uint64(baud) {
						t.Errorf("%+v: ispeed=%d ospeed=%d, want %d", cfg, tio.Ispeed, tio.Ospeed, baud)
					}
					if tio.Cc[unix.VMIN] != 1 || tio.Cc[unix.VTIME] != 0 {
						t.Errorf("%+v: VMIN=%d VTIME=%d", cfg, tio.Cc[unix.VMIN], tio.Cc[unix.VTIME])
					}
				}
			}
		}
	}

	for _, parity := range []Parity{ParityMark, ParitySpace} {
		cfg := Config{Baud: 115200, DataBits: 8, Parity: parity, StopBits: Stop1}
		if err := applyTermios(&unix.Termios{}, cfg); err == nil {
			t.Errorf("applyTermios(%+v) succeeded, want unsupported parity error", cfg)
		}
	}
}

func TestPortDarwin(t *testing.T) {
	master, slavePath := openPTY(t)

	inspect, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open slave for inspection: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(inspect) })

	tio, err := unix.IoctlGetTermios(inspect, unix.TIOCGETA)
	if err != nil {
		t.Fatalf("initial TIOCGETA: %v", err)
	}
	tio.Iflag |= unix.ICRNL | unix.IXON
	tio.Oflag |= unix.OPOST
	tio.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(inspect, unix.TIOCSETAF, tio); err != nil {
		t.Fatalf("preconfigure TIOCSETAF: %v", err)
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
		tio, err := unix.IoctlGetTermios(inspect, unix.TIOCGETA)
		if err != nil {
			t.Fatalf("TIOCGETA: %v", err)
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
		// pty forces CSIZE=CS8 and clears PARENB; TestApplyTermiosDarwin covers those bits.
		wantOdd := want.Parity == ParityOdd
		if (tio.Cflag&unix.PARODD != 0) != wantOdd {
			t.Errorf("PARODD mismatch: cflag=%#x parity=%v", tio.Cflag, want.Parity)
		}
		wantStop := uint64(0)
		if want.StopBits == Stop2 {
			wantStop = unix.CSTOPB
		}
		if tio.Cflag&unix.CSTOPB != wantStop {
			t.Errorf("CSTOPB = %#x, want %#x", tio.Cflag&unix.CSTOPB, wantStop)
		}
		if tio.Ispeed != uint64(want.Baud) || tio.Ospeed != uint64(want.Baud) {
			t.Errorf("ispeed=%d ospeed=%d, want %d", tio.Ispeed, tio.Ospeed, want.Baud)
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
	got = readMaster(t, master, 5, 2*time.Second)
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
		t.Errorf("Counters = (%+v, true), want ok=false on darwin", c)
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

func TestPortDarwinRawBytes(t *testing.T) {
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

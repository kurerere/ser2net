//go:build darwin

package serial

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openDevice opens the port nonblocking. macOS refuses nonblocking opens of
// pty slaves with EAGAIN, so fall back to a blocking open and set nonblocking
// afterwards; cu.* USB serial devices never wait for carrier either way.
func openDevice(path string) (int, error) {
	const flags = unix.O_RDWR | unix.O_NOCTTY | unix.O_CLOEXEC
	fd, err := unix.Open(path, flags|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.EAGAIN) {
		fd, err = unix.Open(path, flags, 0)
		if err == nil {
			if err = unix.SetNonblock(fd, true); err != nil {
				_ = unix.Close(fd)
			}
		}
	}
	return fd, err
}

// IOSSIOSPEED is _IOW('T', 2, speed_t) with speed_t a 64-bit unsigned long;
// it programs baud rates outside the standard termios table on USB serial
// drivers (WCH, FTDI, Silicon Labs, Prolific).
const iossioSpeed = 0x80085402

func standardBaud(baud int) bool {
	switch baud {
	case 1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400:
		return true
	}
	return false
}

func (p *Port) Counters() (Counters, bool) {
	// macOS has no serial error counter interface; autobaud falls back to
	// the printable-byte ratio.
	return Counters{}, false
}

func applyConfig(fd int, cfg Config) error {
	t, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return fmt.Errorf("TIOCGETA: %w", err)
	}
	if err := applyTermios(t, cfg); err != nil {
		return err
	}
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETAF, t); err != nil {
		return fmt.Errorf("TIOCSETAF: %w", err)
	}
	if standardBaud(cfg.Baud) {
		return nil
	}
	speed := uint64(cfg.Baud)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), iossioSpeed, uintptr(unsafe.Pointer(&speed)))
	runtime.KeepAlive(&speed)
	if errno != 0 {
		return fmt.Errorf("IOSSIOSPEED %d: %w", cfg.Baud, errno)
	}
	return nil
}

func applyTermios(t *unix.Termios, cfg Config) error {
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB | unix.PARODD | unix.CSTOPB | unix.CRTSCTS
	t.Cflag |= unix.CREAD | unix.CLOCAL

	switch cfg.DataBits {
	case 5:
		t.Cflag |= unix.CS5
	case 6:
		t.Cflag |= unix.CS6
	case 7:
		t.Cflag |= unix.CS7
	case 8:
		t.Cflag |= unix.CS8
	default:
		return fmt.Errorf("invalid data bits %d", cfg.DataBits)
	}

	switch cfg.Parity {
	case ParityNone:
	case ParityEven:
		t.Cflag |= unix.PARENB
	case ParityOdd:
		t.Cflag |= unix.PARENB | unix.PARODD
	case ParityMark, ParitySpace:
		return fmt.Errorf("parity %s unsupported on darwin", cfg.Parity)
	default:
		return fmt.Errorf("invalid parity %d", cfg.Parity)
	}

	if cfg.StopBits == Stop2 {
		t.Cflag |= unix.CSTOPB
	}

	t.Ispeed = uint64(cfg.Baud)
	t.Ospeed = uint64(cfg.Baud)
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	return nil
}

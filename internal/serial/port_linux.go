package serial

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type Counters struct {
	Frame   uint32
	Parity  uint32
	Overrun uint32
	Break   uint32
}

type Device interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	SetConfig(Config) error
	SetReadDeadline(time.Time) error
	Counters() (Counters, bool)
	Close() error
}

var (
	errPortClosed = errors.New("serial: port closed")

	baudRates = map[int]uint32{
		1200:    unix.B1200,
		2400:    unix.B2400,
		4800:    unix.B4800,
		9600:    unix.B9600,
		19200:   unix.B19200,
		38400:   unix.B38400,
		57600:   unix.B57600,
		115200:  unix.B115200,
		230400:  unix.B230400,
		460800:  unix.B460800,
		500000:  unix.B500000,
		576000:  unix.B576000,
		921600:  unix.B921600,
		1000000: unix.B1000000,
		1152000: unix.B1152000,
		1500000: unix.B1500000,
		2000000: unix.B2000000,
		2500000: unix.B2500000,
		3000000: unix.B3000000,
		3500000: unix.B3500000,
		4000000: unix.B4000000,
	}
)

const writeTimeout = 5 * time.Second

func baudSupported(baud int) bool {
	_, ok := baudRates[baud]
	return ok
}

type Port struct {
	mu     sync.Mutex
	f      *os.File
	closed bool
}

func Open(path string, cfg Config) (*Port, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open %s: invalid file descriptor", path)
	}
	p := &Port{f: f}
	if err := p.SetConfig(cfg); err != nil {
		_ = f.Close()
		return nil, err
	}
	return p, nil
}

func (p *Port) Read(b []byte) (int, error) {
	return p.f.Read(b)
}

func (p *Port) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, errPortClosed
	}
	if err := p.f.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return 0, err
	}
	return p.f.Write(b)
}

func (p *Port) SetConfig(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errPortClosed
	}
	return p.withFD(func(fd int) error {
		return applyConfig(fd, cfg)
	})
}

func (p *Port) SetReadDeadline(t time.Time) error {
	return p.f.SetReadDeadline(t)
}

func (p *Port) Counters() (Counters, bool) {
	var c Counters
	err := p.withFD(func(fd int) error {
		var ic serialICounter
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCGICOUNT), uintptr(unsafe.Pointer(&ic)))
		runtime.KeepAlive(&ic)
		if errno != 0 {
			return errno
		}
		c = Counters{
			Frame:   ic.frame,
			Parity:  ic.parity,
			Overrun: ic.overrun,
			Break:   ic.brk,
		}
		return nil
	})
	if err != nil {
		return Counters{}, false
	}
	return c, true
}

func (p *Port) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.f.Close()
}

func (p *Port) withFD(fn func(fd int) error) error {
	rc, err := p.f.SyscallConn()
	if err != nil {
		return err
	}
	var fnErr error
	if err := rc.Control(func(fd uintptr) {
		fnErr = fn(int(fd))
	}); err != nil {
		return err
	}
	return fnErr
}

type serialICounter struct {
	cts, dsr, rng, dcd, rx, tx  uint32
	frame, overrun, parity, brk uint32
	bufOverrun                  uint32
	reserved                    [9]int32
}

func applyConfig(fd int, cfg Config) error {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return fmt.Errorf("TCGETS: %w", err)
	}
	if err := applyTermios(t, cfg); err != nil {
		return err
	}
	if err := unix.IoctlSetTermios(fd, unix.TCSETSF, t); err != nil {
		return fmt.Errorf("TCSETSF: %w", err)
	}
	return nil
}

func applyTermios(t *unix.Termios, cfg Config) error {
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB | unix.PARODD | unix.CMSPAR | unix.CSTOPB | unix.CRTSCTS | unix.CBAUD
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
	case ParityMark:
		t.Cflag |= unix.PARENB | unix.PARODD | unix.CMSPAR
	case ParitySpace:
		t.Cflag |= unix.PARENB | unix.CMSPAR
	default:
		return fmt.Errorf("invalid parity %d", cfg.Parity)
	}

	if cfg.StopBits == Stop2 {
		t.Cflag |= unix.CSTOPB
	}

	baud, ok := baudRates[cfg.Baud]
	if !ok {
		return fmt.Errorf("unsupported baud rate %d", cfg.Baud)
	}
	t.Cflag |= baud
	t.Ispeed = baud
	t.Ospeed = baud
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	return nil
}

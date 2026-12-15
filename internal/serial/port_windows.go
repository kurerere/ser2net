//go:build windows

package serial

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	writeTimeout     = 5 * time.Second
	zeroReadBackoff  = 5 * time.Millisecond
	commBufferSize   = 4096
	dcbBinary        = 0x0001
	dcbParity        = 0x0002
	ceRXOver         = 0x0001
	ceOverrun        = 0x0002
	ceRXParity       = 0x0004
	ceFrame          = 0x0008
	ceBreak          = 0x0010
	readIntervalLong = 0xFFFFFFFF
)

type Port struct {
	path   string
	handle windows.Handle

	readMu  sync.Mutex
	writeMu sync.Mutex

	readEvent  windows.Handle
	writeEvent windows.Handle

	readDeadline atomic.Int64
	closed       atomic.Bool

	mu       sync.Mutex // protects counters and serializes ClearCommError with CloseHandle
	counters Counters
}

func normalizeDevicePath(path string) string {
	if strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\\?\`) {
		return path
	}
	return `\\.\` + path
}

func windowsParity(p Parity) (uint8, bool) {
	switch p {
	case ParityNone:
		return windows.NOPARITY, true
	case ParityEven:
		return windows.EVENPARITY, true
	case ParityOdd:
		return windows.ODDPARITY, true
	case ParityMark:
		return windows.MARKPARITY, true
	case ParitySpace:
		return windows.SPACEPARITY, true
	default:
		return 0, false
	}
}

func windowsStopBits(s StopBits) (uint8, bool) {
	switch s {
	case Stop1:
		return windows.ONESTOPBIT, true
	case Stop2:
		return windows.TWOSTOPBITS, true
	default:
		return 0, false
	}
}

func applyDCB(dcb *windows.DCB, cfg Config) error {
	if !baudSupported(cfg.Baud) {
		return fmt.Errorf("unsupported baud rate %d", cfg.Baud)
	}
	if cfg.DataBits < 5 || cfg.DataBits > 8 {
		return fmt.Errorf("invalid data bits %d", cfg.DataBits)
	}
	parity, ok := windowsParity(cfg.Parity)
	if !ok {
		return fmt.Errorf("invalid parity %d", cfg.Parity)
	}
	stop, ok := windowsStopBits(cfg.StopBits)
	if !ok {
		return fmt.Errorf("invalid stop bits %d", cfg.StopBits)
	}

	flags := uint32(dcbBinary | windows.DTR_CONTROL_ENABLE | windows.RTS_CONTROL_ENABLE)
	if cfg.Parity != ParityNone {
		flags |= dcbParity
	}

	dcb.DCBlength = uint32(unsafe.Sizeof(*dcb))
	dcb.BaudRate = uint32(cfg.Baud)
	dcb.ByteSize = uint8(cfg.DataBits)
	dcb.Parity = parity
	dcb.StopBits = stop
	dcb.Flags = flags
	return nil
}

func addCommErrorFlags(c *Counters, flags, amount uint32) {
	if flags&ceFrame != 0 {
		c.Frame += amount
	}
	if flags&ceRXParity != 0 {
		c.Parity += amount
	}
	if flags&(ceOverrun|ceRXOver) != 0 {
		c.Overrun += amount
	}
	if flags&ceBreak != 0 {
		c.Break += amount
	}
}

func Open(path string, cfg Config) (*Port, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	name := normalizeDevicePath(path)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	handle, err := windows.CreateFile(
		namePtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := windows.SetupComm(handle, commBufferSize, commBufferSize); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, fmt.Errorf("open %s: SetupComm: %w", path, err)
	}
	readEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return nil, fmt.Errorf("open %s: create read event: %w", path, err)
	}
	writeEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(readEvent)
		_ = windows.CloseHandle(handle)
		return nil, fmt.Errorf("open %s: create write event: %w", path, err)
	}

	p := &Port{
		path:       path,
		handle:     handle,
		readEvent:  readEvent,
		writeEvent: writeEvent,
	}
	if err := p.SetConfig(cfg); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

func (p *Port) SetConfig(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed.Load() {
		return errPortClosed
	}
	return p.applyConfig(cfg)
}

func (p *Port) applyConfig(cfg Config) error {
	var dcb windows.DCB
	if err := windows.GetCommState(p.handle, &dcb); err != nil {
		return fmt.Errorf("configure %s: GetCommState: %w", p.path, err)
	}
	if err := applyDCB(&dcb, cfg); err != nil {
		return fmt.Errorf("configure %s: %w", p.path, err)
	}
	if err := windows.SetCommState(p.handle, &dcb); err != nil {
		return fmt.Errorf("configure %s: SetCommState: %w", p.path, err)
	}
	if err := windows.PurgeComm(p.handle, windows.PURGE_RXCLEAR|windows.PURGE_TXCLEAR); err != nil {
		return fmt.Errorf("configure %s: PurgeComm: %w", p.path, err)
	}
	timeouts := windows.CommTimeouts{
		ReadIntervalTimeout:         readIntervalLong,
		ReadTotalTimeoutMultiplier:  readIntervalLong,
		ReadTotalTimeoutConstant:    0x7FFFFFFE,
		WriteTotalTimeoutMultiplier: 0,
		WriteTotalTimeoutConstant:   0,
	}
	if err := windows.SetCommTimeouts(p.handle, &timeouts); err != nil {
		return fmt.Errorf("configure %s: SetCommTimeouts: %w", p.path, err)
	}
	return nil
}

func (p *Port) SetReadDeadline(t time.Time) error {
	if p.closed.Load() {
		return errPortClosed
	}
	if t.IsZero() {
		p.readDeadline.Store(0)
		return nil
	}
	p.readDeadline.Store(t.UnixNano())
	return nil
}

func (p *Port) deadlineError() error {
	return fmt.Errorf("read %s: %w", p.path, os.ErrDeadlineExceeded)
}

func deadlineWaitMillis(deadline int64) (uint32, bool) {
	if deadline == 0 {
		return windows.INFINITE, true
	}
	remaining := time.Until(time.Unix(0, deadline))
	if remaining <= 0 {
		return 0, false
	}
	ms := remaining / time.Millisecond
	if remaining%time.Millisecond != 0 {
		ms++
	}
	if ms < 1 {
		ms = 1
	}
	if ms >= time.Duration(windows.INFINITE) {
		ms = time.Duration(windows.INFINITE) - 1
	}
	return uint32(ms), true
}

func sleepZeroRead(deadline int64) {
	delay := zeroReadBackoff
	if deadline != 0 {
		remaining := time.Until(time.Unix(0, deadline))
		if remaining <= 0 {
			return
		}
		if remaining < delay {
			delay = remaining
		}
	}
	time.Sleep(delay)
}

func (p *Port) recordReadErrorFlags(n uint32) {
	amount := n
	if amount < 1 {
		amount = 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return
	}
	var flags uint32
	var stat windows.ComStat
	if err := windows.ClearCommError(p.handle, &flags, &stat); err != nil {
		return
	}
	addCommErrorFlags(&p.counters, flags, amount)
}

func (p *Port) Read(b []byte) (int, error) {
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if p.closed.Load() {
		return 0, errPortClosed
	}
	if len(b) == 0 {
		return 0, nil
	}

	for {
		if p.closed.Load() {
			return 0, errPortClosed
		}
		deadline := p.readDeadline.Load()
		if deadline != 0 && !time.Now().Before(time.Unix(0, deadline)) {
			return 0, p.deadlineError()
		}
		if err := windows.ResetEvent(p.readEvent); err != nil {
			return 0, fmt.Errorf("read %s: ResetEvent: %w", p.path, err)
		}

		ov := windows.Overlapped{HEvent: p.readEvent}
		var n uint32
		err := windows.ReadFile(p.handle, b, &n, &ov)
		switch {
		case err == nil:
			if n > 0 {
				p.recordReadErrorFlags(n)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				return int(n), nil
			}
			runtime.KeepAlive(&ov)
			runtime.KeepAlive(b)
			sleepZeroRead(deadline)
		case errors.Is(err, windows.ERROR_IO_PENDING):
			waitMs, ok := deadlineWaitMillis(deadline)
			if !ok {
				_ = windows.CancelIoEx(p.handle, &ov)
				var got uint32
				_ = windows.GetOverlappedResult(p.handle, &ov, &got, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				if got > 0 {
					p.recordReadErrorFlags(got)
					return int(got), nil
				}
				return 0, p.deadlineError()
			}
			ev, werr := windows.WaitForSingleObject(p.readEvent, waitMs)
			if werr != nil {
				_ = windows.CancelIoEx(p.handle, &ov)
				_ = windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				return 0, fmt.Errorf("read %s: wait: %w", p.path, werr)
			}
			switch ev {
			case windows.WAIT_OBJECT_0:
				gerr := windows.GetOverlappedResult(p.handle, &ov, &n, false)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				if gerr == nil {
					if n > 0 {
						p.recordReadErrorFlags(n)
						return int(n), nil
					}
					sleepZeroRead(deadline)
					continue
				}
				if p.closed.Load() && errors.Is(gerr, windows.ERROR_OPERATION_ABORTED) {
					return 0, errPortClosed
				}
				return 0, fmt.Errorf("read %s: %w", p.path, gerr)
			case uint32(windows.WAIT_TIMEOUT):
				_ = windows.CancelIoEx(p.handle, &ov)
				gerr := windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				if n > 0 {
					p.recordReadErrorFlags(n)
					return int(n), nil
				}
				if gerr != nil && !errors.Is(gerr, windows.ERROR_OPERATION_ABORTED) && !errors.Is(gerr, windows.ERROR_NOT_FOUND) {
					return 0, fmt.Errorf("read %s: %w", p.path, gerr)
				}
				return 0, p.deadlineError()
			default:
				_ = windows.CancelIoEx(p.handle, &ov)
				_ = windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(b)
				return 0, fmt.Errorf("read %s: wait returned %d", p.path, ev)
			}
		default:
			runtime.KeepAlive(&ov)
			runtime.KeepAlive(b)
			if p.closed.Load() && errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
				return 0, errPortClosed
			}
			return 0, fmt.Errorf("read %s: %w", p.path, err)
		}
	}
}

func (p *Port) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed.Load() {
		return 0, errPortClosed
	}
	if len(b) == 0 {
		return 0, nil
	}

	deadline := time.Now().Add(writeTimeout).UnixNano()
	written := 0
	for written < len(b) {
		if p.closed.Load() {
			return written, errPortClosed
		}
		waitMs, ok := deadlineWaitMillis(deadline)
		if !ok {
			return written, fmt.Errorf("write %s: %w", p.path, os.ErrDeadlineExceeded)
		}
		if err := windows.ResetEvent(p.writeEvent); err != nil {
			return written, fmt.Errorf("write %s: ResetEvent: %w", p.path, err)
		}

		ov := windows.Overlapped{HEvent: p.writeEvent}
		chunk := b[written:]
		var n uint32
		err := windows.WriteFile(p.handle, chunk, &n, &ov)
		switch {
		case err == nil:
			runtime.KeepAlive(&ov)
			runtime.KeepAlive(chunk)
		case errors.Is(err, windows.ERROR_IO_PENDING):
			ev, werr := windows.WaitForSingleObject(p.writeEvent, waitMs)
			if werr != nil {
				_ = windows.CancelIoEx(p.handle, &ov)
				_ = windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(chunk)
				return written, fmt.Errorf("write %s: wait: %w", p.path, werr)
			}
			switch ev {
			case windows.WAIT_OBJECT_0:
				gerr := windows.GetOverlappedResult(p.handle, &ov, &n, false)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(chunk)
				if gerr != nil {
					if p.closed.Load() && errors.Is(gerr, windows.ERROR_OPERATION_ABORTED) {
						return written, errPortClosed
					}
					return written, fmt.Errorf("write %s: %w", p.path, gerr)
				}
			case uint32(windows.WAIT_TIMEOUT):
				_ = windows.CancelIoEx(p.handle, &ov)
				gerr := windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(chunk)
				written += int(n)
				if p.closed.Load() {
					return written, errPortClosed
				}
				if gerr != nil && !errors.Is(gerr, windows.ERROR_OPERATION_ABORTED) && !errors.Is(gerr, windows.ERROR_NOT_FOUND) {
					return written, fmt.Errorf("write %s: %w", p.path, gerr)
				}
				return written, fmt.Errorf("write %s: %w", p.path, os.ErrDeadlineExceeded)
			default:
				_ = windows.CancelIoEx(p.handle, &ov)
				_ = windows.GetOverlappedResult(p.handle, &ov, &n, true)
				runtime.KeepAlive(&ov)
				runtime.KeepAlive(chunk)
				return written, fmt.Errorf("write %s: wait returned %d", p.path, ev)
			}
		default:
			runtime.KeepAlive(&ov)
			runtime.KeepAlive(chunk)
			if p.closed.Load() && errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
				return written, errPortClosed
			}
			return written, fmt.Errorf("write %s: %w", p.path, err)
		}
		if n == 0 {
			return written, fmt.Errorf("write %s: %w", p.path, io.ErrShortWrite)
		}
		written += int(n)
	}
	return written, nil
}

func (p *Port) Counters() (Counters, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	snapshot := p.counters
	if p.closed.Load() {
		return snapshot, false
	}
	var flags uint32
	var stat windows.ComStat
	if err := windows.ClearCommError(p.handle, &flags, &stat); err != nil {
		return snapshot, false
	}
	addCommErrorFlags(&p.counters, flags, 1)
	return p.counters, true
}

func (p *Port) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	_ = windows.CancelIoEx(p.handle, nil)

	p.readMu.Lock()
	p.writeMu.Lock()
	p.mu.Lock()
	handleErr := windows.CloseHandle(p.handle)
	readEventErr := windows.CloseHandle(p.readEvent)
	writeEventErr := windows.CloseHandle(p.writeEvent)
	p.mu.Unlock()
	p.writeMu.Unlock()
	p.readMu.Unlock()
	return errors.Join(handleErr, readEventErr, writeEventErr)
}

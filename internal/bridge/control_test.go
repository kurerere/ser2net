//go:build linux

package bridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kurerere/ser2net/internal/serial"
)

func waitStatus(t *testing.T, srv *Server, cond func(Status) bool) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := srv.Status()
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for status; last = %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func setConfigTimeout(t *testing.T, srv *Server, cfg serial.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.SetConfig(ctx, cfg); err != nil {
		t.Fatalf("SetConfig(%v): %v", cfg, err)
	}
}

func setAutoTimeout(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.SetAuto(ctx); err != nil {
		t.Fatalf("SetAuto: %v", err)
	}
}

func ptyTermios(t *testing.T, path string) *unix.Termios {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer unix.Close(fd)
	tio, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS: %v", err)
	}
	return tio
}

func TestSetAutoRejectedInFixedMode(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	var opens atomic.Int32
	open := func(path string, cfg serial.Config) (serial.Device, error) {
		dev, err := serial.Open(path, cfg)
		if err == nil {
			opens.Add(1)
		}
		return dev, err
	}
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Candidates: nil,
		Dwell:      0,
		Open:       open,
		RetryDelay: 20 * time.Millisecond,
	})

	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Mode != "manual" || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("initial status = %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err := rs.srv.SetAuto(ctx)
	cancel()
	if err == nil {
		t.Fatal("SetAuto succeeded in fixed mode")
	}
	st = rs.srv.Status()
	if st.Mode != "manual" || !st.Connected || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("status after rejected SetAuto = %+v", st)
	}

	c := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, master, []byte("OUT1"))
	if got := readExact(t, c, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("client read = %q", got)
	}
	writeAll(t, c, []byte("IN1"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "IN1" {
		t.Fatalf("master read = %q", got)
	}

	time.Sleep(200 * time.Millisecond)
	st = rs.srv.Status()
	if st.Mode != "manual" || !st.Connected || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("status drifted after rejected SetAuto = %+v", st)
	}
	if n := opens.Load(); n != 1 {
		t.Fatalf("device opened %d times, want 1", n)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestRuntimeModeSwitch(t *testing.T) {
	master, slavePath := openPTY(t)
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	const dwell = 500 * time.Millisecond
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Candidates: cands,
		Dwell:      dwell,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "\r\n" {
		t.Fatalf("initial probe = %q, want CRLF", got)
	}

	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Mode != "auto" || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("initial status = %+v", st)
	}

	// Manual switch while auto session is scanning.
	manualCfg := mustCfg(t, "57600:7E2")
	setConfigTimeout(t, rs.srv, manualCfg)
	st = rs.srv.Status()
	if st.Mode != "manual" || st.Config != "57600:7E2" || st.Locked || !st.Connected {
		t.Fatalf("status after SetConfig = %+v", st)
	}

	c := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, master, []byte("OUT1"))
	if got := readExact(t, c, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("client read = %q", got)
	}
	writeAll(t, c, []byte("IN1"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "IN1" {
		t.Fatalf("master read = %q", got)
	}

	// Switch back to auto, lock on printable output, then force a rescan.
	setAutoTimeout(t, rs.srv)
	st = rs.srv.Status()
	if st.Mode != "auto" || st.Config != "115200:8N1" || st.Locked || !st.Connected {
		t.Fatalf("status after SetAuto = %+v", st)
	}
	writeAll(t, master, []byte("hello123"))
	if got := readExact(t, c, 8, 2*time.Second); string(got) != "hello123" {
		t.Fatalf("lock output = %q", got)
	}
	st = waitStatus(t, rs.srv, func(st Status) bool { return st.Locked })
	if st.Mode != "auto" || st.Config != "115200:8N1" || !st.Connected {
		t.Fatalf("locked status = %+v", st)
	}

	setAutoTimeout(t, rs.srv)
	st = rs.srv.Status()
	if st.Mode != "auto" || st.Config != "115200:8N1" || st.Locked || !st.Connected {
		t.Fatalf("status after locked SetAuto = %+v", st)
	}
	writeAll(t, master, []byte("rescan99"))
	if got := readExact(t, c, 8, 2*time.Second); string(got) != "rescan99" {
		t.Fatalf("relock output = %q", got)
	}
	st = waitStatus(t, rs.srv, func(st Status) bool { return st.Locked })

	// Manual switch from locked auto stays manual and never rescans.
	manualCfg2 := mustCfg(t, "19200:8N1")
	setConfigTimeout(t, rs.srv, manualCfg2)
	st = rs.srv.Status()
	if st.Mode != "manual" || st.Config != "19200:8N1" || st.Locked || !st.Connected {
		t.Fatalf("status after manual switch from locked = %+v", st)
	}
	if got := ptyTermios(t, slavePath).Cflag & unix.CBAUD; got != unix.B19200 {
		t.Fatalf("termios baud = %#x, want %#x", got, unix.B19200)
	}

	writeAll(t, master, []byte("manual99"))
	if got := readExact(t, c, 8, 2*time.Second); string(got) != "manual99" {
		t.Fatalf("manual output = %q", got)
	}
	time.Sleep(2 * dwell)
	st = rs.srv.Status()
	if st.Mode != "manual" || st.Config != "19200:8N1" || st.Locked || !st.Connected {
		t.Fatalf("status drifted after manual switch = %+v", st)
	}
	if got := ptyTermios(t, slavePath).Cflag & unix.CBAUD; got != unix.B19200 {
		t.Fatalf("termios baud drifted = %#x, want %#x", got, unix.B19200)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestSetAutoFromManualProbesSilentDevice(t *testing.T) {
	master, slavePath := openPTY(t)
	initial := mustCfg(t, "115200:8N1")
	cands := []serial.Config{mustCfg(t, "9600:8N1"), mustCfg(t, "115200:8N1")}
	const dwell = 200 * time.Millisecond
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &initial,
		Candidates: cands,
		Dwell:      dwell,
		RetryDelay: 20 * time.Millisecond,
	})

	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Mode != "manual" || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("initial status = %+v", st)
	}

	setAutoTimeout(t, rs.srv)
	st = rs.srv.Status()
	if st.Mode != "auto" || st.Config != "9600:8N1" || st.Locked || !st.Connected {
		t.Fatalf("status after SetAuto = %+v", st)
	}

	if got := readExact(t, master, 2, 2*time.Second); string(got) != "\r\n" {
		t.Fatalf("initial probe = %q, want CRLF", got)
	}
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "\r\n" {
		t.Fatalf("replayed probe = %q, want CRLF", got)
	}

	writeAll(t, master, []byte("hello123"))
	st = waitStatus(t, rs.srv, func(st Status) bool { return st.Locked })
	if st.Mode != "auto" || st.Config != "115200:8N1" || !st.Connected {
		t.Fatalf("locked status = %+v", st)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestOfflineModeControlAndReconnect(t *testing.T) {
	_, slavePath := openPTY(t)
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	var fail atomic.Bool
	fail.Store(true)
	var mu sync.Mutex
	var attempts []serial.Config
	var once sync.Once
	opened := make(chan struct{})
	open := func(path string, cfg serial.Config) (serial.Device, error) {
		mu.Lock()
		attempts = append(attempts, cfg)
		shouldFail := fail.Load()
		mu.Unlock()
		if shouldFail {
			return nil, errors.New("simulated absent device")
		}
		dev, err := serial.Open(path, cfg)
		if err == nil {
			once.Do(func() { close(opened) })
		}
		return dev, err
	}
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Candidates: cands,
		Dwell:      200 * time.Millisecond,
		Open:       open,
		RetryDelay: 20 * time.Millisecond,
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(attempts)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for open attempt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	firstCfg := attempts[0]
	mu.Unlock()
	if firstCfg != cands[0] {
		t.Fatalf("first open config = %v, want %v", firstCfg, cands[0])
	}
	st := rs.srv.Status()
	if st.Connected || st.Mode != "auto" || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("offline initial status = %+v", st)
	}

	manualCfg := mustCfg(t, "19200:8N1")
	setConfigTimeout(t, rs.srv, manualCfg)
	st = rs.srv.Status()
	if st.Mode != "manual" || st.Config != "19200:8N1" || st.Connected || st.Locked {
		t.Fatalf("offline manual status = %+v", st)
	}

	setAutoTimeout(t, rs.srv)
	st = rs.srv.Status()
	if st.Mode != "auto" || st.Config != "115200:8N1" || st.Connected || st.Locked {
		t.Fatalf("offline auto status = %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err := rs.srv.SetConfig(ctx, serial.Config{Baud: 12345, DataBits: 8})
	cancel()
	if err == nil {
		t.Fatal("SetConfig accepted invalid config")
	}
	st = rs.srv.Status()
	if st.Mode != "auto" || st.Config != "115200:8N1" {
		t.Fatalf("status changed after invalid config = %+v", st)
	}

	setConfigTimeout(t, rs.srv, manualCfg)
	fail.Store(false)
	waitClosed(t, opened, "device open after offline manual config")
	st = waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Mode != "manual" || st.Config != "19200:8N1" || st.Locked {
		t.Fatalf("reconnected status = %+v", st)
	}
	mu.Lock()
	lastCfg := attempts[len(attempts)-1]
	mu.Unlock()
	if lastCfg != manualCfg {
		t.Fatalf("reconnect open config = %v, want %v", lastCfg, manualCfg)
	}
	if got := ptyTermios(t, slavePath).Cflag & unix.CBAUD; got != unix.B19200 {
		t.Fatalf("termios baud = %#x, want %#x", got, unix.B19200)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

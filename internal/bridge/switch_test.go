package bridge

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kurerere/ser2net/internal/serial"
)

type switchDevice struct {
	closed           atomic.Bool
	writes           atomic.Int32
	writesAfterClose atomic.Int32
}

func (d *switchDevice) Read([]byte) (int, error) {
	time.Sleep(5 * time.Millisecond)
	return 0, os.ErrDeadlineExceeded
}

func (d *switchDevice) Write(p []byte) (int, error) {
	if d.closed.Load() {
		d.writesAfterClose.Add(1)
		return 0, os.ErrClosed
	}
	d.writes.Add(int32(len(p)))
	return len(p), nil
}

func (*switchDevice) SetConfig(serial.Config) error     { return nil }
func (*switchDevice) SetReadDeadline(time.Time) error   { return nil }
func (*switchDevice) Counters() (serial.Counters, bool) { return serial.Counters{}, false }
func (d *switchDevice) Close() error {
	d.closed.Store(true)
	return nil
}

func mustSwitchCfg(t *testing.T, s string) serial.Config {
	t.Helper()
	cfg, err := serial.ParseConfig(s)
	if err != nil {
		t.Fatalf("ParseConfig(%q): %v", s, err)
	}
	return cfg
}

func startSwitchTestServer(t *testing.T, fixed *serial.Config, candidates []serial.Config, dwell time.Duration, open func(string, serial.Config) (serial.Device, error)) *Server {
	t.Helper()
	srv, err := New(Settings{
		DevicePath: "/dev/null",
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      fixed,
		Candidates: candidates,
		Dwell:      dwell,
		Open:       open,
		Logger:     slog.New(slog.DiscardHandler),
		RetryDelay: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return srv
}

func waitSwitchStatus(t *testing.T, srv *Server, cond func(Status) bool) Status {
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

func setEnabledTimeout(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.SetEnabled(ctx, enabled); err != nil {
		t.Fatalf("SetEnabled(%v): %v", enabled, err)
	}
}

func expectSwitchConnClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 16)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			t.Fatalf("unexpected data on closed connection: %q", buf[:n])
		}
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("connection still open after disabling service")
		}
		return
	}
}

func expectSwitchRejected(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	var buf [1]byte
	n, err := conn.Read(buf[:])
	if n > 0 {
		t.Fatalf("rejected connection received %q", buf[:n])
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection was accepted while service disabled")
	}
}

func TestServiceEnabledLifecycle(t *testing.T) {
	cfg := mustSwitchCfg(t, "115200:8N1")
	var mu sync.Mutex
	var devices []*switchDevice
	open := func(string, serial.Config) (serial.Device, error) {
		dev := &switchDevice{}
		mu.Lock()
		devices = append(devices, dev)
		mu.Unlock()
		return dev, nil
	}
	srv := startSwitchTestServer(t, &cfg, nil, 0, open)

	st := waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	if !st.Enabled {
		t.Fatalf("initial status = %+v", st)
	}
	conn := dialStatusClient(t, srv.Addr().String())
	waitStatusClients(t, srv, 1)

	setEnabledTimeout(t, srv, false)
	waitSwitchStatus(t, srv, func(st Status) bool {
		return !st.Enabled && !st.Connected && len(st.Clients) == 0
	})
	expectSwitchConnClosed(t, conn)
	expectSwitchRejected(t, srv.Addr().String())

	mu.Lock()
	first := devices[0]
	devCount := len(devices)
	mu.Unlock()
	if devCount != 1 {
		t.Fatalf("devices opened = %d, want 1", devCount)
	}
	if !first.closed.Load() {
		t.Fatal("serial device still open after disabling service")
	}

	// 停用期间不重试打开设备，也不产生写入。
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	devCount = len(devices)
	mu.Unlock()
	if devCount != 1 {
		t.Fatalf("devices opened while disabled = %d, want 1", devCount)
	}
	if w := first.writes.Load(); w != 0 {
		t.Fatalf("serial writes while disabled = %d, want 0", w)
	}

	setEnabledTimeout(t, srv, true)
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	mu.Lock()
	devCount = len(devices)
	second := devices[devCount-1]
	mu.Unlock()
	if devCount != 2 {
		t.Fatalf("devices opened after re-enable = %d, want 2", devCount)
	}
	if first.writesAfterClose.Load() != 0 || second.writesAfterClose.Load() != 0 {
		t.Fatal("write attempted on closed serial device")
	}

	setEnabledTimeout(t, srv, true)
	st = srv.Status()
	if !st.Enabled || !st.Connected {
		t.Fatalf("status after repeated enable = %+v", st)
	}
	mu.Lock()
	devCount = len(devices)
	mu.Unlock()
	if devCount != 2 {
		t.Fatalf("repeated enable reopened device: %d", devCount)
	}

	conn2 := dialStatusClient(t, srv.Addr().String())
	waitStatusClients(t, srv, 1)
	if _, err := conn2.Write([]byte("ping")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for second.writes.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatalf("serial writes = %d, want 4", second.writes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServiceSwitchWhileOffline(t *testing.T) {
	base := mustSwitchCfg(t, "115200:8N1")
	slow := mustSwitchCfg(t, "9600:8N1")
	manual := mustSwitchCfg(t, "19200:8N1")

	var fail atomic.Bool
	fail.Store(true)
	var mu sync.Mutex
	var attempts int
	var opened []serial.Config
	var devices []*switchDevice
	open := func(_ string, cfg serial.Config) (serial.Device, error) {
		mu.Lock()
		attempts++
		mu.Unlock()
		if fail.Load() {
			return nil, errors.New("simulated absent device")
		}
		dev := &switchDevice{}
		mu.Lock()
		opened = append(opened, cfg)
		devices = append(devices, dev)
		mu.Unlock()
		return dev, nil
	}
	srv := startSwitchTestServer(t, nil, []serial.Config{base, slow}, 200*time.Millisecond, open)

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := attempts
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for open attempt")
		}
		time.Sleep(5 * time.Millisecond)
	}

	setEnabledTimeout(t, srv, false)
	st := waitSwitchStatus(t, srv, func(st Status) bool { return !st.Enabled })
	if st.Connected {
		t.Fatalf("status after disable = %+v", st)
	}
	mu.Lock()
	attemptsAtDisable := attempts
	mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	attemptsLater := attempts
	mu.Unlock()
	if attemptsLater != attemptsAtDisable {
		t.Fatalf("open attempts while disabled = %d, want %d", attemptsLater, attemptsAtDisable)
	}
	expectSwitchRejected(t, srv.Addr().String())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err := srv.SetConfig(ctx, manual)
	cancel()
	if err != nil {
		t.Fatalf("SetConfig while disabled: %v", err)
	}
	st = srv.Status()
	if st.Enabled || st.Mode != "manual" || st.Config != "19200:8N1" || st.Connected {
		t.Fatalf("status after offline config = %+v", st)
	}

	fail.Store(false)
	setEnabledTimeout(t, srv, true)
	st = waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	if st.Mode != "manual" || st.Config != "19200:8N1" {
		t.Fatalf("status after re-enable = %+v", st)
	}
	mu.Lock()
	openedCfg := opened[len(opened)-1]
	devCount := len(devices)
	mu.Unlock()
	if devCount != 1 || openedCfg != manual {
		t.Fatalf("opened cfg = %+v, devices = %d; want %+v, 1", openedCfg, devCount, manual)
	}
}

func TestServiceSwitchInAutoMode(t *testing.T) {
	base := mustSwitchCfg(t, "115200:8N1")
	alt := mustSwitchCfg(t, "9600:8N1")
	var mu sync.Mutex
	var devices []*switchDevice
	open := func(string, serial.Config) (serial.Device, error) {
		dev := &switchDevice{}
		mu.Lock()
		devices = append(devices, dev)
		mu.Unlock()
		return dev, nil
	}
	srv := startSwitchTestServer(t, nil, []serial.Config{base, alt}, 10*time.Second, open)

	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	mu.Lock()
	first := devices[0]
	mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for first.writes.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probe writes = %d, want at least 2", first.writes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	setEnabledTimeout(t, srv, false)
	st := waitSwitchStatus(t, srv, func(st Status) bool { return !st.Enabled && !st.Connected })
	if len(st.Clients) != 0 {
		t.Fatalf("status after disable = %+v", st)
	}
	if !first.closed.Load() {
		t.Fatal("serial device still open after disabling service")
	}
	probeWrites := first.writes.Load()
	time.Sleep(150 * time.Millisecond)
	if got := first.writes.Load(); got != probeWrites {
		t.Fatalf("writes grew while disabled: %d -> %d", probeWrites, got)
	}

	setEnabledTimeout(t, srv, true)
	st = waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	mu.Lock()
	devCount := len(devices)
	second := devices[devCount-1]
	mu.Unlock()
	if devCount != 2 {
		t.Fatalf("devices opened = %d, want 2", devCount)
	}
	if st.Mode != "auto" || st.Config != "115200:8N1" || st.Locked {
		t.Fatalf("status after re-enable = %+v", st)
	}
	deadline = time.Now().Add(2 * time.Second)
	for second.writes.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probe writes = %d, want at least 2", second.writes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServiceSwitchConcurrentClients(t *testing.T) {
	cfg := mustSwitchCfg(t, "115200:8N1")
	open := func(string, serial.Config) (serial.Device, error) {
		return &switchDevice{}, nil
	}
	srv := startSwitchTestServer(t, &cfg, nil, 0, open)
	addr := srv.Addr().String()
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				conn, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					continue
				}
				_ = conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
				var buf [1]byte
				_, _ = conn.Read(buf[:])
				_ = conn.Close()
			}
		}()
	}

	for range 8 {
		setEnabledTimeout(t, srv, false)
		st := srv.Status()
		if st.Enabled || st.Connected || st.Locked || len(st.Clients) != 0 {
			t.Fatalf("status right after disable = %+v", st)
		}
		setEnabledTimeout(t, srv, true)
		waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	}
	close(stop)
	wg.Wait()

	setEnabledTimeout(t, srv, false)
	waitSwitchStatus(t, srv, func(st Status) bool {
		return !st.Enabled && !st.Connected && len(st.Clients) == 0
	})
	expectSwitchRejected(t, addr)
}

func TestServiceSwitchServeStopsWhileDisabled(t *testing.T) {
	cfg := mustSwitchCfg(t, "115200:8N1")
	open := func(string, serial.Config) (serial.Device, error) {
		return &switchDevice{}, nil
	}
	srv, err := New(Settings{
		DevicePath: "/dev/null",
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Open:       open,
		Logger:     slog.New(slog.DiscardHandler),
		RetryDelay: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })

	setEnabledTimeout(t, srv, false)
	waitSwitchStatus(t, srv, func(st Status) bool { return !st.Enabled && !st.Connected })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return while disabled")
	}
}

func TestServiceDisableClosesClientsAndRejects(t *testing.T) {
	cfg := mustSwitchCfg(t, "115200:8N1")
	var mu sync.Mutex
	var devices []*switchDevice
	open := func(string, serial.Config) (serial.Device, error) {
		dev := &switchDevice{}
		mu.Lock()
		devices = append(devices, dev)
		mu.Unlock()
		return dev, nil
	}
	srv := startSwitchTestServer(t, &cfg, nil, 0, open)
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	conns := make([]net.Conn, 3)
	for i := range conns {
		conns[i] = dialStatusClient(t, srv.Addr().String())
	}
	waitStatusClients(t, srv, len(conns))

	setEnabledTimeout(t, srv, false)
	st := srv.Status()
	if st.Enabled || st.Connected || st.Locked || len(st.Clients) != 0 {
		t.Fatalf("status when disable returned = %+v", st)
	}
	for _, conn := range conns {
		expectSwitchConnClosed(t, conn)
	}
	expectSwitchRejected(t, srv.Addr().String())
	mu.Lock()
	dev := devices[0]
	devCount := len(devices)
	mu.Unlock()
	if devCount != 1 {
		t.Fatalf("devices opened = %d, want 1", devCount)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !dev.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("serial device still open after disable")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type gatedSwitchDevice struct {
	switchDevice
	writeStarted chan struct{}
	writeRelease chan struct{}
}

func (d *gatedSwitchDevice) Write(p []byte) (int, error) {
	select {
	case d.writeStarted <- struct{}{}:
	default:
	}
	<-d.writeRelease
	return d.switchDevice.Write(p)
}

func TestServiceDisableDoesNotWaitForInFlightWrite(t *testing.T) {
	cfg := mustSwitchCfg(t, "115200:8N1")
	gate := &gatedSwitchDevice{
		writeStarted: make(chan struct{}, 1),
		writeRelease: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.writeRelease) }) }
	defer release()

	var mu sync.Mutex
	var devices []serial.Device
	var plain []*switchDevice
	open := func(string, serial.Config) (serial.Device, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(devices) == 0 {
			devices = append(devices, gate)
			return gate, nil
		}
		dev := &switchDevice{}
		devices = append(devices, dev)
		plain = append(plain, dev)
		return dev, nil
	}
	srv := startSwitchTestServer(t, &cfg, nil, 0, open)
	addr := srv.Addr().String()
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })

	conn := dialStatusClient(t, addr)
	waitStatusClients(t, srv, 1)
	if _, err := conn.Write([]byte("old")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	select {
	case <-gate.writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("serial write did not start")
	}

	lateConn := dialStatusClient(t, addr)
	waitStatusClients(t, srv, 2)
	if _, err := lateConn.Write([]byte("late")); err != nil {
		t.Fatalf("late client write: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	err := srv.SetEnabled(ctx, false)
	cancel()
	if err != nil {
		t.Fatalf("SetEnabled(false) blocked on in-flight write: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("SetEnabled(false) took %v while serial write was blocked", elapsed)
	}
	st := srv.Status()
	if st.Enabled || st.Connected || st.Locked || len(st.Clients) != 0 {
		t.Fatalf("status after disable = %+v", st)
	}
	expectSwitchConnClosed(t, conn)
	expectSwitchConnClosed(t, lateConn)
	expectSwitchRejected(t, addr)

	release()
	deadline := time.Now().Add(2 * time.Second)
	for !gate.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("serial device still open after in-flight write completed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := gate.writes.Load(); got != int32(len("old")) {
		t.Fatalf("old device writes = %d, want %d", got, len("old"))
	}

	setEnabledTimeout(t, srv, true)
	waitSwitchStatus(t, srv, func(st Status) bool { return st.Enabled && st.Connected })
	mu.Lock()
	if len(plain) != 1 {
		t.Fatalf("devices opened after re-enable = %d, want 1", len(plain))
	}
	next := plain[0]
	mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if got := next.writes.Load(); got != 0 {
		t.Fatalf("new session received %d stale bytes", got)
	}
	nextConn := dialStatusClient(t, addr)
	waitStatusClients(t, srv, 1)
	if _, err := nextConn.Write([]byte("new")); err != nil {
		t.Fatalf("new client write: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for next.writes.Load() < int32(len("new")) {
		if time.Now().After(deadline) {
			t.Fatalf("new device writes = %d, want %d", next.writes.Load(), len("new"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := next.writes.Load(); got != int32(len("new")) {
		t.Fatalf("new device writes = %d, want %d", got, len("new"))
	}
}

//go:build linux

package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kurerere/ser2net/internal/serial"
	"github.com/kurerere/ser2net/internal/telnet"
)

type deadlineReader interface {
	io.Reader
	SetReadDeadline(time.Time) error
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

func mustCfg(t *testing.T, s string) serial.Config {
	t.Helper()
	cfg, err := serial.ParseConfig(s)
	if err != nil {
		t.Fatalf("ParseConfig(%q): %v", s, err)
	}
	return cfg
}

func readExact(t *testing.T, r deadlineReader, n int, timeout time.Duration) []byte {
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

func readUntilCount(t *testing.T, r deadlineReader, target byte, want int, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got []byte
	count := 0
	buf := make([]byte, 64)
	for count < want {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timeout waiting for %d copies of %q; got %q", want, target, got)
		}
		if err := r.SetReadDeadline(time.Now().Add(remaining)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		n, err := r.Read(buf)
		if n > 0 {
			got = append(got, buf[:n]...)
			count += bytes.Count(buf[:n], []byte{target})
		}
		if count > want {
			t.Fatalf("got %d copies of %q, want %d; data %q", count, target, want, got)
		}
		if count == want {
			return got
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("timeout waiting for %d copies of %q; got %q", want, target, got)
			}
			t.Fatalf("read: %v", err)
		}
	}
	return got
}

func drainAvailable(t *testing.T, r deadlineReader, wait time.Duration) {
	t.Helper()
	buf := make([]byte, 64)
	for {
		if err := r.SetReadDeadline(time.Now().Add(wait)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		n, err := r.Read(buf)
		if n > 0 {
			continue
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return
		}
		if err != nil {
			t.Fatalf("drain read: %v", err)
		}
	}
}

func expectNoRead(t *testing.T, r deadlineReader, wait time.Duration) {
	t.Helper()
	if err := r.SetReadDeadline(time.Now().Add(wait)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 64)
	n, err := r.Read(buf)
	if n > 0 {
		t.Fatalf("unexpected read %q", buf[:n])
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read err = %v, want timeout", err)
	}
}

func writeAll(t *testing.T, w io.Writer, p []byte) {
	t.Helper()
	if _, err := w.Write(p); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
	}
}

func expectClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 16)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("connection still open after Serve returned")
		}
		return
	}
}

type runningServer struct {
	srv    *Server
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
}

func startServer(t *testing.T, settings Settings) *runningServer {
	t.Helper()
	if settings.Logger == nil {
		settings.Logger = slog.New(slog.DiscardHandler)
	}
	srv, err := New(settings)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runningServer{srv: srv, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		if err := r.stop(); err != nil {
			t.Errorf("Serve returned error: %v", err)
		}
	})
	return r
}

func (r *runningServer) stop() error {
	r.once.Do(func() {
		r.cancel()
		select {
		case r.err = <-r.done:
		case <-time.After(3 * time.Second):
			r.err = errors.New("Serve did not return")
		}
	})
	return r.err
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func signalOnOpen(opened chan<- struct{}) func(string, serial.Config) (serial.Device, error) {
	var once sync.Once
	return func(path string, cfg serial.Config) (serial.Device, error) {
		dev, err := serial.Open(path, cfg)
		if err == nil {
			once.Do(func() { close(opened) })
		}
		return dev, err
	}
}

func TestFixedRawMultiClient(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")
	addr := rs.srv.Addr().String()

	c1 := dial(t, addr)
	c2 := dial(t, addr)

	// Client input handshake also proves each client is registered in the hub.
	writeAll(t, c1, []byte("h1"))
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "h1" {
		t.Fatalf("master read %q, want h1", got)
	}
	writeAll(t, c2, []byte("h2"))
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "h2" {
		t.Fatalf("master read %q, want h2", got)
	}

	writeAll(t, c1, []byte("hello"))
	writeAll(t, c2, []byte("world"))
	combined := readExact(t, master, 10, 2*time.Second)
	wantSorted := []byte("helloworld")
	gotSorted := slices.Clone(combined)
	slices.Sort(gotSorted)
	slices.Sort(wantSorted)
	if !bytes.Equal(gotSorted, wantSorted) {
		t.Fatalf("combined client input = %q", combined)
	}

	writeAll(t, master, []byte("OUT1"))
	if got := readExact(t, c1, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("c1 broadcast = %q", got)
	}
	if got := readExact(t, c2, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("c2 broadcast = %q", got)
	}

	if err := c1.Close(); err != nil {
		t.Fatalf("close c1: %v", err)
	}
	writeAll(t, master, []byte("OUT2"))
	if got := readExact(t, c2, 4, 2*time.Second); string(got) != "OUT2" {
		t.Fatalf("c2 broadcast after c1 close = %q", got)
	}
	writeAll(t, c2, []byte("IN2"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "IN2" {
		t.Fatalf("master read after c1 close = %q", got)
	}

	c3 := dial(t, addr)
	writeAll(t, c3, []byte("h3"))
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "h3" {
		t.Fatalf("master read from c3 = %q", got)
	}
	writeAll(t, master, []byte("OUT3"))
	if got := readExact(t, c2, 4, 2*time.Second); string(got) != "OUT3" {
		t.Fatalf("c2 broadcast out3 = %q", got)
	}
	if got := readExact(t, c3, 4, 2*time.Second); string(got) != "OUT3" {
		t.Fatalf("c3 broadcast out3 = %q", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c2)
	expectClosed(t, c3)
}

func TestTelnetMode(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "9600:8N1")
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeTelnet,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c := dial(t, rs.srv.Addr().String())
	greeting := readExact(t, c, len(telnet.Greeting()), 2*time.Second)
	if !bytes.Equal(greeting, telnet.Greeting()) {
		t.Fatalf("greeting = %v, want %v", greeting, telnet.Greeting())
	}

	writeAll(t, c, []byte{telnet.IAC, telnet.DO, telnet.SGA})
	reply := readExact(t, c, 3, 2*time.Second)
	wantReply := []byte{telnet.IAC, telnet.WILL, telnet.SGA}
	if !bytes.Equal(reply, wantReply) {
		t.Fatalf("negotiation reply = %v, want %v", reply, wantReply)
	}

	writeAll(t, master, []byte{'A', 0xFF, 'B'})
	if got := readExact(t, c, 4, 2*time.Second); !bytes.Equal(got, []byte{'A', 0xFF, 0xFF, 'B'}) {
		t.Fatalf("encoded serial output = %v", got)
	}

	writeAll(t, c, []byte{'x', 0xFF, 0xFF, 'y'})
	if got := readExact(t, master, 3, 2*time.Second); !bytes.Equal(got, []byte{'x', 0xFF, 'y'}) {
		t.Fatalf("decoded client input = %v", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c)
}

func TestAutoModeLockAndBroadcast(t *testing.T) {
	master, slavePath := openPTY(t)
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeTelnet,
		Candidates: cands,
		Dwell:      100 * time.Millisecond,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c := dial(t, rs.srv.Addr().String())
	greeting := readExact(t, c, len(telnet.Greeting()), 2*time.Second)
	if !bytes.Equal(greeting, telnet.Greeting()) {
		t.Fatalf("greeting mismatch: %v", greeting)
	}

	writeAll(t, master, []byte("hello"))
	writeAll(t, master, []byte("123"))
	if got := readExact(t, c, 8, 3*time.Second); string(got) != "hello123" {
		t.Fatalf("pending broadcast = %q, want hello123", got)
	}

	// Auto startup and candidate switches may leave probe bytes on the master side.
	waitStatus(t, rs.srv, func(st Status) bool { return st.Locked })
	drainAvailable(t, master, 20*time.Millisecond)

	// After locking the link becomes ready and client input reaches the serial side.
	var gotCmd []byte
	deadline := time.Now().Add(3 * time.Second)
	for len(gotCmd) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for client input to reach serial device")
		}
		writeAll(t, c, []byte("cmd"))
		_ = master.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 3)
		n, err := master.Read(buf)
		if n > 0 {
			gotCmd = append(gotCmd, buf[:n]...)
			break
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("master read: %v", err)
		}
	}
	if len(gotCmd) < 3 {
		gotCmd = append(gotCmd, readExact(t, master, 3-len(gotCmd), 2*time.Second)...)
	}
	if string(gotCmd) != "cmd" {
		t.Fatalf("serial input after lock = %q, want cmd", gotCmd)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestAutoModeSilentDeviceReplaysInput(t *testing.T) {
	master, slavePath := openPTY(t)
	cands := []serial.Config{
		mustCfg(t, "115200:8N1"),
		mustCfg(t, "9600:8N1"),
		mustCfg(t, "57600:8N1"),
	}
	const dwell = 60 * time.Millisecond
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeTelnet,
		Candidates: cands,
		Dwell:      dwell,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c := dial(t, rs.srv.Addr().String())
	greeting := readExact(t, c, len(telnet.Greeting()), 2*time.Second)
	if !bytes.Equal(greeting, telnet.Greeting()) {
		t.Fatalf("greeting mismatch: %v", greeting)
	}

	// Silent device: input reaches the current candidate immediately and is
	// replayed on candidate switches. Startup probes also share the master
	// stream, so count a client byte that never appears in probe data.
	writeAll(t, c, []byte("Z"))
	got := readUntilCount(t, master, 'Z', 3, 4*time.Second)
	if got[len(got)-1] != 'Z' {
		t.Fatalf("probe stream tail = %q, want trailing Z", got)
	}

	// One attempt per candidate exhausts the probe: no fourth write.
	expectNoRead(t, master, 2*dwell)

	// Device output after replays triggers lock and is broadcast to the client.
	const banner = "READY123"
	writeAll(t, master, []byte(banner))
	if got := readExact(t, c, len(banner), 2*time.Second); string(got) != banner {
		t.Fatalf("client banner = %q, want %q", got, banner)
	}

	// Drain any replays written before the lock took effect.
	drainAvailable(t, master, 20*time.Millisecond)

	// After locking, client input is written once and never replayed.
	writeAll(t, c, []byte("cmd"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "cmd" {
		t.Fatalf("post-lock input = %q, want cmd", got)
	}
	expectNoRead(t, master, 3*dwell)

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestAutoModeStartupProbeReplaysAndLocks(t *testing.T) {
	master, slavePath := openPTY(t)
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	const dwell = 300 * time.Millisecond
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

	c := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })

	// The startup probe is written first; the candidate switch replays it in order.
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "\r\n" {
		t.Fatalf("initial probe = %q, want CRLF", got)
	}
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "\r\n" {
		t.Fatalf("replayed probe = %q, want CRLF", got)
	}

	const banner = "READY123"
	writeAll(t, master, []byte(banner))
	if got := readExact(t, c, len(banner), 2*time.Second); string(got) != banner {
		t.Fatalf("client banner = %q, want %q", got, banner)
	}
	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Locked })
	if st.Mode != "auto" || !st.Connected {
		t.Fatalf("locked status = %+v", st)
	}
	expectNoRead(t, master, dwell)

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

type failingDevice struct{}

func (*failingDevice) Read([]byte) (int, error)          { return 0, errors.New("simulated disconnect") }
func (*failingDevice) Write(p []byte) (int, error)       { return len(p), nil }
func (*failingDevice) SetConfig(serial.Config) error     { return nil }
func (*failingDevice) SetReadDeadline(time.Time) error   { return nil }
func (*failingDevice) Counters() (serial.Counters, bool) { return serial.Counters{}, false }
func (*failingDevice) Close() error                      { return nil }

func TestOpenRetryAndReconnect(t *testing.T) {
	t.Run("open retry", func(t *testing.T) {
		master, slavePath := openPTY(t)
		cfg := mustCfg(t, "115200:8N1")
		var attempts atomic.Int32
		opened := make(chan struct{})
		open := func(path string, c serial.Config) (serial.Device, error) {
			if attempts.Add(1) == 1 {
				return nil, errors.New("transient open failure")
			}
			dev, err := serial.Open(path, c)
			if err == nil {
				select {
				case <-opened:
				default:
					close(opened)
				}
			}
			return dev, err
		}
		rs := startServer(t, Settings{
			DevicePath: slavePath,
			ListenAddr: "127.0.0.1:0",
			Mode:       ModeRaw,
			Fixed:      &cfg,
			Open:       open,
			RetryDelay: 20 * time.Millisecond,
		})
		waitClosed(t, opened, "device open after retry")
		if attempts.Load() < 2 {
			t.Fatalf("open attempts = %d, want >= 2", attempts.Load())
		}
		c := dial(t, rs.srv.Addr().String())
		writeAll(t, c, []byte("ping"))
		if got := readExact(t, master, 4, 2*time.Second); string(got) != "ping" {
			t.Fatalf("master read = %q", got)
		}
		writeAll(t, master, []byte("pong"))
		if got := readExact(t, c, 4, 2*time.Second); string(got) != "pong" {
			t.Fatalf("client read = %q", got)
		}
		if err := rs.stop(); err != nil {
			t.Fatalf("Serve: %v", err)
		}
	})

	t.Run("device lost and reconnect", func(t *testing.T) {
		master, slavePath := openPTY(t)
		cfg := mustCfg(t, "9600:8N1")
		firstOpened := make(chan struct{})
		allowSecond := make(chan struct{})
		secondOpened := make(chan struct{})
		var attempts atomic.Int32
		open := func(path string, c serial.Config) (serial.Device, error) {
			switch attempts.Add(1) {
			case 1:
				close(firstOpened)
				return &failingDevice{}, nil
			case 2:
				<-allowSecond
				dev, err := serial.Open(slavePath, c)
				if err == nil {
					close(secondOpened)
				}
				return dev, err
			default:
				return serial.Open(slavePath, c)
			}
		}
		rs := startServer(t, Settings{
			DevicePath: slavePath,
			ListenAddr: "127.0.0.1:0",
			Mode:       ModeTelnet,
			Fixed:      &cfg,
			Open:       open,
			RetryDelay: 10 * time.Millisecond,
		})
		waitClosed(t, firstOpened, "first open")

		c := dial(t, rs.srv.Addr().String())
		greeting := readExact(t, c, len(telnet.Greeting()), 2*time.Second)
		if !bytes.Equal(greeting, telnet.Greeting()) {
			t.Fatalf("greeting mismatch: %v", greeting)
		}

		close(allowSecond)
		waitClosed(t, secondOpened, "second open")
		if attempts.Load() < 2 {
			t.Fatalf("open attempts = %d, want >= 2", attempts.Load())
		}

		writeAll(t, master, []byte("back"))
		if got := readExact(t, c, 4, 3*time.Second); string(got) != "back" {
			t.Fatalf("client read after reconnect = %q", got)
		}
		writeAll(t, c, []byte("in"))
		if got := readExact(t, master, 2, 3*time.Second); string(got) != "in" {
			t.Fatalf("master read after reconnect = %q", got)
		}

		if err := rs.stop(); err != nil {
			t.Fatalf("Serve: %v", err)
		}
		expectClosed(t, c)
	})
}

func TestNewRejectsInvalidCandidate(t *testing.T) {
	valid := mustCfg(t, "115200:8N1")
	_, err := New(Settings{
		DevicePath: "/dev/null",
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Candidates: []serial.Config{valid, {Baud: 12345, DataBits: 8}},
		Dwell:      time.Second,
	})
	if err == nil {
		t.Fatal("New accepted invalid candidate")
	}
	if !strings.Contains(err.Error(), "bridge: invalid candidate 1") {
		t.Fatalf("error = %v", err)
	}
}

func TestAutoScanDelayedDevice(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")

	var mu sync.Mutex
	var candidates []string
	var scans atomic.Int32
	scan := func() []string {
		scans.Add(1)
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(candidates)
	}
	setCandidates := func(paths ...string) {
		mu.Lock()
		candidates = paths
		mu.Unlock()
	}
	setCandidates("", "/dev/ser2net-does-not-exist")

	rs := startServer(t, Settings{
		DevicePath: DeviceAuto,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Scan:       scan,
		RetryDelay: 10 * time.Millisecond,
	})

	st := rs.srv.Status()
	if st.Device != DeviceAuto || st.Connected {
		t.Fatalf("initial status = %+v", st)
	}
	deadline := time.Now().Add(3 * time.Second)
	for scans.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("scan calls = %d, want retries", scans.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	st = rs.srv.Status()
	if st.Device != DeviceAuto || st.Connected {
		t.Fatalf("status while no device = %+v", st)
	}

	setCandidates(slavePath)
	st = waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Device != slavePath {
		t.Fatalf("device = %q, want %q", st.Device, slavePath)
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

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c)
}

type disconnectableDevice struct {
	serial.Device
	fail *atomic.Bool
}

func (d *disconnectableDevice) Read(p []byte) (int, error) {
	if d.fail.Load() {
		return 0, errors.New("simulated disconnect")
	}
	return d.Device.Read(p)
}

func TestAutoScanReconnectSwitchesDevice(t *testing.T) {
	master1, slave1 := openPTY(t)
	master2, slave2 := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")

	var scanPath atomic.Pointer[string]
	setPath := func(path string) {
		scanPath.Store(&path)
	}
	setPath(slave1)
	scan := func() []string {
		path := scanPath.Load()
		if path == nil {
			return nil
		}
		return []string{*path}
	}

	var failFirst atomic.Bool
	open := func(path string, c serial.Config) (serial.Device, error) {
		dev, err := serial.Open(path, c)
		if err != nil {
			return nil, err
		}
		if path == slave1 {
			return &disconnectableDevice{Device: dev, fail: &failFirst}, nil
		}
		return dev, nil
	}

	rs := startServer(t, Settings{
		DevicePath: DeviceAuto,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Scan:       scan,
		Open:       open,
		RetryDelay: 10 * time.Millisecond,
	})
	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Device != slave1 {
		t.Fatalf("initial device = %q, want %q", st.Device, slave1)
	}

	c := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, master1, []byte("OUT1"))
	if got := readExact(t, c, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("client read from first device = %q", got)
	}
	writeAll(t, c, []byte("IN1"))
	if got := readExact(t, master1, 3, 2*time.Second); string(got) != "IN1" {
		t.Fatalf("master1 read = %q", got)
	}

	setPath(slave2)
	failFirst.Store(true)
	st = waitStatus(t, rs.srv, func(st Status) bool {
		return st.Connected && st.Device == slave2
	})
	if len(st.Clients) != 1 {
		t.Fatalf("clients after reconnect = %d, want 1", len(st.Clients))
	}

	writeAll(t, master2, []byte("OUT2"))
	if got := readExact(t, c, 4, 2*time.Second); string(got) != "OUT2" {
		t.Fatalf("client read from second device = %q", got)
	}
	writeAll(t, c, []byte("IN2"))
	if got := readExact(t, master2, 3, 2*time.Second); string(got) != "IN2" {
		t.Fatalf("master2 read = %q", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c)
}

func TestExplicitDeviceDoesNotScan(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	var scans atomic.Int32
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		Scan: func() []string {
			scans.Add(1)
			return []string{slavePath}
		},
		RetryDelay: 10 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")
	st := waitStatus(t, rs.srv, func(st Status) bool { return st.Connected })
	if st.Device != slavePath {
		t.Fatalf("device = %q, want %q", st.Device, slavePath)
	}

	c := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, master, []byte("OUT1"))
	if got := readExact(t, c, 4, 2*time.Second); string(got) != "OUT1" {
		t.Fatalf("client read = %q", got)
	}
	time.Sleep(100 * time.Millisecond)
	if n := scans.Load(); n != 0 {
		t.Fatalf("scan called %d times in explicit mode, want 0", n)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c)
}

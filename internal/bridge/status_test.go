package bridge

import (
	"context"
	"log/slog"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/kurerere/ser2net/internal/serial"
)

type statusTestDevice struct{}

func (*statusTestDevice) Read([]byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	return 0, os.ErrDeadlineExceeded
}

func (*statusTestDevice) Write(p []byte) (int, error)       { return len(p), nil }
func (*statusTestDevice) SetConfig(serial.Config) error     { return nil }
func (*statusTestDevice) SetReadDeadline(time.Time) error   { return nil }
func (*statusTestDevice) Counters() (serial.Counters, bool) { return serial.Counters{}, false }
func (*statusTestDevice) Close() error                      { return nil }

func startStatusTestServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := serial.ParseConfig("115200:8N1")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	srv, err := New(Settings{
		DevicePath: "/dev/null",
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		Fixed:      &cfg,
		Open: func(string, serial.Config) (serial.Device, error) {
			return &statusTestDevice{}, nil
		},
		Logger:     slog.New(slog.DiscardHandler),
		RetryDelay: 10 * time.Millisecond,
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

func dialStatusClient(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func waitStatusClients(t *testing.T, srv *Server, n int) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := srv.Status()
		if len(st.Clients) == n {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %d clients; last status = %+v", n, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func clientLocalPort(t *testing.T, conn net.Conn) int {
	t.Helper()
	addr, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("local address type = %T, want *net.TCPAddr", conn.LocalAddr())
	}
	return addr.Port
}

func TestStatusReportsConnectedClient(t *testing.T) {
	srv := startStatusTestServer(t)
	before := time.Now()
	conn := dialStatusClient(t, srv.Addr().String())
	st := waitStatusClients(t, srv, 1)
	after := time.Now()

	info := st.Clients[0]
	if info.Address != "127.0.0.1" {
		t.Errorf("Address = %q, want 127.0.0.1", info.Address)
	}
	if want := clientLocalPort(t, conn); info.Port != want {
		t.Errorf("Port = %d, want %d", info.Port, want)
	}
	if info.ConnectedAt.Before(before) || info.ConnectedAt.After(after) {
		t.Errorf("ConnectedAt = %v, want within [%v, %v]", info.ConnectedAt, before, after)
	}
}

func TestStatusListsClientsInStableOrder(t *testing.T) {
	srv := startStatusTestServer(t)
	addr := srv.Addr().String()

	first := dialStatusClient(t, addr)
	waitStatusClients(t, srv, 1)
	time.Sleep(2 * time.Millisecond)
	second := dialStatusClient(t, addr)
	st := waitStatusClients(t, srv, 2)

	wantPorts := []int{clientLocalPort(t, first), clientLocalPort(t, second)}
	gotPorts := []int{st.Clients[0].Port, st.Clients[1].Port}
	if !slices.Equal(gotPorts, wantPorts) {
		t.Fatalf("client ports = %v, want %v (clients = %+v)", gotPorts, wantPorts, st.Clients)
	}
	for i, info := range st.Clients {
		if info.Address != "127.0.0.1" {
			t.Errorf("clients[%d].Address = %q, want 127.0.0.1", i, info.Address)
		}
		if info.ConnectedAt.IsZero() {
			t.Errorf("clients[%d].ConnectedAt is zero", i)
		}
	}
	if st.Clients[1].ConnectedAt.Before(st.Clients[0].ConnectedAt) {
		t.Errorf("clients not ordered by ConnectedAt: %v", st.Clients)
	}

	for range 5 {
		again := srv.Status()
		if !slices.Equal(again.Clients, st.Clients) {
			t.Fatalf("client order changed between polls: %+v -> %+v", st.Clients, again.Clients)
		}
	}
}

func TestStatusRemovesDisconnectedClient(t *testing.T) {
	srv := startStatusTestServer(t)
	conn := dialStatusClient(t, srv.Addr().String())
	waitStatusClients(t, srv, 1)

	if err := conn.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	st := waitStatusClients(t, srv, 0)
	if st.Clients == nil {
		t.Fatal("Clients = nil, want non-nil empty slice")
	}
}

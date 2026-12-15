//go:build linux

package bridge

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/kurerere/ser2net/internal/telnet"
)

func TestInputGuardRawExitAndCtrlD(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		InputGuard: true,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c1 := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, c1, []byte("ok\rexit\r\n"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "ok\r" {
		t.Fatalf("serial data before exit = %q, want ok CR", got)
	}
	expectNoRead(t, master, 150*time.Millisecond)
	expectClosed(t, c1)
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 0 })

	c2 := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, c2, []byte("hi\x04"))
	if got := readExact(t, master, 2, 2*time.Second); string(got) != "hi" {
		t.Fatalf("serial data before Ctrl-D = %q, want hi", got)
	}
	expectNoRead(t, master, 150*time.Millisecond)
	expectClosed(t, c2)
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 0 })

	// The server stays alive after guard-triggered disconnects.
	c3 := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })
	writeAll(t, c3, []byte("ok\r"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "ok\r" {
		t.Fatalf("serial input after guard close = %q, want ok CR", got)
	}
	writeAll(t, master, []byte("OUT"))
	if got := readExact(t, c3, 3, 2*time.Second); string(got) != "OUT" {
		t.Fatalf("broadcast after guard close = %q, want OUT", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c3)
}

func TestInputGuardPerClientState(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeRaw,
		InputGuard: true,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c1 := dial(t, rs.srv.Addr().String())
	c2 := dial(t, rs.srv.Addr().String())
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 2 })

	// c1 starts an ambiguous exit line; c2's identical-looking suffix is independent.
	writeAll(t, c1, []byte("ex"))
	expectNoRead(t, master, 100*time.Millisecond)
	writeAll(t, c2, []byte("it\r"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "it\r" {
		t.Fatalf("c2 input = %q, want it CR", got)
	}

	// Completing exit on c1 closes only c1 and sends nothing to the serial side.
	writeAll(t, c1, []byte("it\r"))
	expectClosed(t, c1)
	expectNoRead(t, master, 150*time.Millisecond)
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })

	writeAll(t, c2, []byte("still\r"))
	if got := readExact(t, master, 6, 2*time.Second); string(got) != "still\r" {
		t.Fatalf("c2 input after c1 close = %q, want still CR", got)
	}
	writeAll(t, master, []byte("OUT"))
	if got := readExact(t, c2, 3, 2*time.Second); string(got) != "OUT" {
		t.Fatalf("c2 broadcast after c1 close = %q, want OUT", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c2)
}

func TestInputGuardTelnetNoticeAndClose(t *testing.T) {
	master, slavePath := openPTY(t)
	cfg := mustCfg(t, "115200:8N1")
	opened := make(chan struct{})
	rs := startServer(t, Settings{
		DevicePath: slavePath,
		ListenAddr: "127.0.0.1:0",
		Mode:       ModeTelnet,
		InputGuard: true,
		Fixed:      &cfg,
		Open:       signalOnOpen(opened),
		RetryDelay: 20 * time.Millisecond,
	})
	waitClosed(t, opened, "device open")

	c1 := dial(t, rs.srv.Addr().String())
	c2 := dial(t, rs.srv.Addr().String())
	for _, c := range []net.Conn{c1, c2} {
		greeting := readExact(t, c, len(telnet.Greeting()), 2*time.Second)
		if !bytes.Equal(greeting, telnet.Greeting()) {
			t.Fatalf("greeting mismatch: %v", greeting)
		}
	}
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 2 })

	// The discard notice goes only to the client that triggered it.
	writeAll(t, c1, []byte("  \x01"))
	if got := readExact(t, c1, len(noticeDiscarded), 2*time.Second); string(got) != noticeDiscarded {
		t.Fatalf("client notice = %q, want %q", got, noticeDiscarded)
	}
	expectNoRead(t, c2, 150*time.Millisecond)
	expectNoRead(t, master, 150*time.Millisecond)

	// Enter resets the discarded line without writing anything.
	writeAll(t, c1, []byte("\r"))
	expectNoRead(t, master, 100*time.Millisecond)

	// Allowed data in the same batch reaches the serial side before exit closes c1.
	writeAll(t, c1, []byte("bye\rexit\r\n"))
	if got := readExact(t, master, 4, 2*time.Second); string(got) != "bye\r" {
		t.Fatalf("serial data before exit = %q, want bye CR", got)
	}
	expectNoRead(t, master, 150*time.Millisecond)
	expectClosed(t, c1)
	waitStatus(t, rs.srv, func(st Status) bool { return len(st.Clients) == 1 })

	writeAll(t, c2, []byte("ok\r"))
	if got := readExact(t, master, 3, 2*time.Second); string(got) != "ok\r" {
		t.Fatalf("c2 input after c1 close = %q, want ok CR", got)
	}
	writeAll(t, master, []byte("OUT"))
	if got := readExact(t, c2, 3, 2*time.Second); string(got) != "OUT" {
		t.Fatalf("c2 broadcast after c1 close = %q, want OUT", got)
	}

	if err := rs.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	expectClosed(t, c2)
}

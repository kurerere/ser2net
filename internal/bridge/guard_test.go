package bridge

import (
	"bytes"
	"strings"
	"testing"
)

func TestGuardExitVariants(t *testing.T) {
	closing := []string{
		"exit\r",
		"exit\n",
		"exit\r\n",
		"EXIT\r",
		"ExIt\n",
		"  \texit\r",
		"exit \r",
		"exit\targ\r",
		"exit;\r",
		"exit&\r",
		"exit|\r",
		"exit<\r",
		"exit>\r",
		"exit foo\r\n",
	}
	for _, input := range closing {
		g := NewGuard()
		forward, notices, closed := g.Feed([]byte(input))
		if !closed {
			t.Errorf("Feed(%q) closed = false, want true", input)
		}
		if len(forward) != 0 || len(notices) != 0 {
			t.Errorf("Feed(%q) = %q, notices %q; want empty", input, forward, notices)
		}
	}

	passing := []string{
		"exit-x\r",
		"exiting\r",
		"exitx\r",
		"exit_1\r",
		"exit.abc\r",
		" exit.abc\r",
		"xexit\r",
		"a exit\r",
		"\texit-now\r",
	}
	for _, input := range passing {
		g := NewGuard()
		forward, notices, closed := g.Feed([]byte(input))
		if closed {
			t.Errorf("Feed(%q) closed = true, want false", input)
		}
		if string(forward) != input || len(notices) != 0 {
			t.Errorf("Feed(%q) = %q, notices %q; want input", input, forward, notices)
		}
	}

	// A line starting with exit stays buffered until its boundary byte arrives.
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte("exitx")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(exitx) = %q, %q, %v; want buffered", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("\r")); closed || string(forward) != "exitx\r" || len(notices) != 0 {
		t.Fatalf("Feed(\\r) = %q, %q, %v; want exitx\\r", forward, notices, closed)
	}

	// Split chunks and leading whitespace keep the same line state.
	g = NewGuard()
	for _, chunk := range []string{" ", "ex", "it"} {
		if forward, notices, closed := g.Feed([]byte(chunk)); closed || len(forward) != 0 || len(notices) != 0 {
			t.Fatalf("Feed(%q) = %q, %q, %v; want buffered", chunk, forward, notices, closed)
		}
	}
	if forward, notices, closed := g.Feed([]byte(";\r")); !closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(;\\r) = %q, %q, %v; want close", forward, notices, closed)
	}
}

func TestGuardCtrlD(t *testing.T) {
	g := NewGuard()
	forward, notices, closed := g.Feed([]byte("abc\x04"))
	if !closed || string(forward) != "abc" || len(notices) != 0 {
		t.Fatalf("Feed(abc^D) = %q, %q, %v; want abc and close", forward, notices, closed)
	}

	g = NewGuard()
	forward, notices, closed = g.Feed([]byte("exit\x04"))
	if !closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(exit^D) = %q, %q, %v; want empty close", forward, notices, closed)
	}

	g = NewGuard()
	forward, notices, closed = g.Feed([]byte("\x04"))
	if !closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(^D) = %q, %q, %v; want empty close", forward, notices, closed)
	}

	g = NewGuard()
	forward, notices, closed = g.Feed([]byte("ok\r\x04"))
	if !closed || string(forward) != "ok\r" || len(notices) != 0 {
		t.Fatalf("Feed(ok CR ^D) = %q, %q, %v; want ok CR and close", forward, notices, closed)
	}
}

func TestGuardCrLfHandling(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"hello\r\n", "hello\r"},
		{"hello\n", "hello\n"},
		{"a\r\x00b", "a\rb"},
		{"a\rb", "a\rb"},
		{"a\r\rb", "a\r\rb"},
		{"hello\r\nworld\r", "hello\rworld\r"},
	}
	for _, tc := range cases {
		g := NewGuard()
		forward, notices, closed := g.Feed([]byte(tc.in))
		if closed || string(forward) != tc.want || len(notices) != 0 {
			t.Errorf("Feed(%q) = %q, %q, %v; want %q", tc.in, forward, notices, closed, tc.want)
		}
	}
}

func TestGuardOrdinaryInput(t *testing.T) {
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte("hello")); closed || string(forward) != "hello" || len(notices) != 0 {
		t.Fatalf("Feed(hello) = %q, %q, %v; want immediate pass-through", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("echo hi\r")); closed || string(forward) != "echo hi\r" || len(notices) != 0 {
		t.Fatalf("Feed(echo hi CR) = %q, %q, %v", forward, notices, closed)
	}

	// Only the ambiguous exit prefix is held; a following non-prefix byte flushes it.
	g = NewGuard()
	if forward, _, _ := g.Feed([]byte("e")); len(forward) != 0 {
		t.Fatalf("Feed(e) = %q, want buffered", forward)
	}
	if forward, _, _ := g.Feed([]byte("x")); len(forward) != 0 {
		t.Fatalf("Feed(ex) = %q, want buffered", forward)
	}
	if forward, _, _ := g.Feed([]byte("a")); string(forward) != "exa" {
		t.Fatalf("Feed(exa) = %q, want exa", forward)
	}
}

func TestGuardBackspaceEditing(t *testing.T) {
	// Backspacing out a character and retyping it can still form exit.
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte("exi\x7fit")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(exi BS it) = %q, %q, %v; want buffered", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("\r")); !closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(CR) = %q, %q, %v; want close", forward, notices, closed)
	}

	// Backspace in pending state removes the edited byte without forwarding it.
	g = NewGuard()
	if forward, _, _ := g.Feed([]byte("exi\x7f")); len(forward) != 0 {
		t.Fatalf("Feed(exi BS) = %q, want empty", forward)
	}
	if forward, notices, closed := g.Feed([]byte("t\r")); closed || string(forward) != "ext\r" || len(notices) != 0 {
		t.Fatalf("Feed(t CR) = %q, %q, %v; want ext CR", forward, notices, closed)
	}

	// Backspacing all the way back into a released line restores the prefix.
	g = NewGuard()
	forward, notices, closed := g.Feed([]byte("exiz"))
	if closed || string(forward) != "exiz" || len(notices) != 0 {
		t.Fatalf("Feed(exiz) = %q, %q, %v", forward, notices, closed)
	}
	forward, notices, closed = g.Feed([]byte("\x7f"))
	if closed || !bytes.Equal(forward, bytes.Repeat([]byte{0x7f}, 4)) || len(notices) != 0 {
		t.Fatalf("Feed(BS) = %x, %q, %v; want four DELs", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("t\r")); !closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(t CR after restore) = %q, %q, %v; want close", forward, notices, closed)
	}
}

func TestGuardCtrlWEditing(t *testing.T) {
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte("   exi\x17")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(spaces exi ^W) = %q, %q, %v; want buffered", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("ok\r")); closed || string(forward) != "   ok\r" || len(notices) != 0 {
		t.Fatalf("Feed(ok CR) = %q, %q, %v; want spaces ok CR", forward, notices, closed)
	}

	g = NewGuard()
	if forward, _, _ := g.Feed([]byte(" exit\x17")); len(forward) != 0 {
		t.Fatalf("Feed(space exit ^W) = %q, want empty", forward)
	}
	if forward, notices, closed := g.Feed([]byte("\r")); closed || string(forward) != " \r" || len(notices) != 0 {
		t.Fatalf("Feed(CR) = %q, %q, %v; want space CR", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("   \x17")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(spaces ^W) = %q, %q, %v; want empty", forward, notices, closed)
	}
	if forward, _, _ := g.Feed([]byte("ok\r")); string(forward) != "ok\r" {
		t.Fatalf("Feed(ok CR) = %q, want ok CR", forward)
	}

	// With no pending ambiguous line, Ctrl-W is forwarded like other controls.
	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("abc\x17")); closed || string(forward) != "abc\x17" || len(notices) != 0 {
		t.Fatalf("Feed(abc ^W) = %q, %q, %v", forward, notices, closed)
	}
}

func TestGuardControlCharacters(t *testing.T) {
	g := NewGuard()
	forward, notices, closed := g.Feed([]byte("  \x01rest\r"))
	if closed || len(forward) != 0 || string(notices) != noticeDiscarded {
		t.Fatalf("Feed(control) = %q, %q, %v; want discard notice", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("ok\r")); closed || string(forward) != "ok\r" || len(notices) != 0 {
		t.Fatalf("Feed after discard = %q, %q, %v; want ok CR", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("  \x01\r  \x02\r")); closed || len(forward) != 0 || string(notices) != noticeDiscarded+noticeDiscarded {
		t.Fatalf("Feed(two discards) = %q, %q, %v", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("\x01")); closed || !bytes.Equal(forward, []byte{1}) || len(notices) != 0 {
		t.Fatalf("Feed(^A at line start) = %q, %q, %v", forward, notices, closed)
	}

	// Once a line has been released live, control bytes pass through.
	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("hello\x01")); closed || string(forward) != "hello\x01" || len(notices) != 0 {
		t.Fatalf("Feed(hello ^A) = %q, %q, %v", forward, notices, closed)
	}
}

func TestGuardLineTooLong(t *testing.T) {
	g := NewGuard()
	line := "exit" + strings.Repeat("x", maxGuardLine-4)
	forward, notices, closed := g.Feed([]byte(line))
	if closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(%d bytes) = %q, %q, %v; want buffered", len(line), forward, notices, closed)
	}
	forward, notices, closed = g.Feed([]byte("xy"))
	if closed || len(forward) != 0 || string(notices) != noticeTooLong {
		t.Fatalf("Feed(overflow) = %q, %q, %v; want line-too-long notice", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("\r")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(CR after overflow) = %q, %q, %v; want empty", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("ok\r")); closed || string(forward) != "ok\r" || len(notices) != 0 {
		t.Fatalf("Feed(ok CR) = %q, %q, %v; want ok CR", forward, notices, closed)
	}
}

func TestGuardBracketedPaste(t *testing.T) {
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte(pasteStart)); closed || string(forward) != pasteStart || len(notices) != 0 {
		t.Fatalf("Feed(paste start) = %q, %q, %v", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("exit\r")); !closed || string(forward) != pasteEnd || len(notices) != 0 {
		t.Fatalf("Feed(exit CR in paste) = %q, %q, %v; want paste end and close", forward, notices, closed)
	}

	g = NewGuard()
	if forward, _, _ := g.Feed([]byte(pasteStart)); string(forward) != pasteStart {
		t.Fatalf("Feed(paste start) = %q", forward)
	}
	forward, notices, closed := g.Feed([]byte("ab\x04"))
	if !closed || string(forward) != "ab"+pasteEnd || len(notices) != 0 {
		t.Fatalf("Feed(ab ^D in paste) = %q, %q, %v", forward, notices, closed)
	}

	g = NewGuard()
	if forward, _, _ := g.Feed([]byte(pasteStart)); string(forward) != pasteStart {
		t.Fatalf("Feed(paste start) = %q", forward)
	}
	if forward, notices, closed := g.Feed([]byte("abc" + pasteEnd)); closed || string(forward) != "abc"+pasteEnd || len(notices) != 0 {
		t.Fatalf("Feed(abc paste end) = %q, %q, %v", forward, notices, closed)
	}

	// Paste end with a buffered pending line emits the terminator once.
	g = NewGuard()
	if forward, _, _ := g.Feed([]byte(pasteStart)); string(forward) != pasteStart {
		t.Fatalf("Feed(paste start) = %q", forward)
	}
	if forward, _, _ := g.Feed([]byte("exi")); len(forward) != 0 {
		t.Fatalf("Feed(exi) = %q, want buffered", forward)
	}
	if forward, notices, closed := g.Feed([]byte(pasteEnd)); closed || string(forward) != pasteEnd || len(notices) != 0 {
		t.Fatalf("Feed(paste end with pending) = %q, %q, %v", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("\r")); closed || string(forward) != "exi\r" || len(notices) != 0 {
		t.Fatalf("Feed(CR) = %q, %q, %v; want exi CR", forward, notices, closed)
	}

	// Paste start on a buffered line is treated as an escape sequence and discards it.
	g = NewGuard()
	if forward, _, _ := g.Feed([]byte("ex")); len(forward) != 0 {
		t.Fatalf("Feed(ex) = %q, want buffered", forward)
	}
	if forward, notices, closed := g.Feed([]byte(pasteStart)); closed || len(forward) != 0 || string(notices) != noticeDiscarded {
		t.Fatalf("Feed(paste start on pending) = %q, %q, %v; want discard notice", forward, notices, closed)
	}
}

func TestGuardEscapeSequences(t *testing.T) {
	cases := []string{"\x1b[A", "\x1b[12;34m", "\x1bOA", "\x1bq"}
	for _, input := range cases {
		g := NewGuard()
		forward, notices, closed := g.Feed([]byte(input))
		if closed || string(forward) != input || len(notices) != 0 {
			t.Errorf("Feed(%q) = %q, %q, %v; want pass-through", input, forward, notices, closed)
		}
	}

	g := NewGuard()
	if forward, _, _ := g.Feed([]byte("ex")); len(forward) != 0 {
		t.Fatalf("Feed(ex) = %q, want buffered", forward)
	}
	forward, notices, closed := g.Feed([]byte("\x1b[A"))
	if closed || len(forward) != 0 || string(notices) != noticeDiscarded {
		t.Fatalf("Feed(CSI on pending) = %q, %q, %v; want discard notice", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("ignored\r")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(ignored CR) = %q, %q, %v; want empty", forward, notices, closed)
	}
	if forward, _, _ := g.Feed([]byte("ok\r")); string(forward) != "ok\r" {
		t.Fatalf("Feed(ok CR) = %q, want ok CR", forward)
	}

	g = NewGuard()
	if forward, _, _ := g.Feed([]byte("ex")); len(forward) != 0 {
		t.Fatalf("Feed(ex) = %q, want buffered", forward)
	}
	if forward, notices, closed := g.Feed([]byte("\x1bq")); closed || len(forward) != 0 || string(notices) != noticeDiscarded {
		t.Fatalf("Feed(ESC q on pending) = %q, %q, %v; want discard notice", forward, notices, closed)
	}
}

func TestGuardCtrlCAndCtrlU(t *testing.T) {
	g := NewGuard()
	if forward, notices, closed := g.Feed([]byte("ex\x03")); closed || string(forward) != "\x03" || len(notices) != 0 {
		t.Fatalf("Feed(ex ^C) = %q, %q, %v; want ^C", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("it\r")); closed || string(forward) != "it\r" || len(notices) != 0 {
		t.Fatalf("Feed(it CR) = %q, %q, %v; want it CR", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("  \x01\x03")); closed || string(forward) != "\x03" || string(notices) != noticeDiscarded {
		t.Fatalf("Feed(discard ^C) = %q, %q, %v; want ^C and notice", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("ex\x15")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(ex ^U) = %q, %q, %v; want empty", forward, notices, closed)
	}
	if forward, _, _ := g.Feed([]byte("it\r")); string(forward) != "it\r" {
		t.Fatalf("Feed(it CR) = %q, want it CR", forward)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("hello\x15")); closed || string(forward) != "hello\x15" || len(notices) != 0 {
		t.Fatalf("Feed(hello ^U) = %q, %q, %v; want hello ^U", forward, notices, closed)
	}

	g = NewGuard()
	if forward, notices, closed := g.Feed([]byte("\x15")); closed || len(forward) != 0 || len(notices) != 0 {
		t.Fatalf("Feed(^U at line start) = %q, %q, %v; want empty", forward, notices, closed)
	}
	if forward, notices, closed := g.Feed([]byte("\x03")); closed || string(forward) != "\x03" || len(notices) != 0 {
		t.Fatalf("Feed(^C at line start) = %q, %q, %v; want ^C", forward, notices, closed)
	}
}

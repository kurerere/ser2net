package bridge

import "bytes"

const (
	noticeDiscarded = "\r\n[input discarded; press Enter for a new line]\r\n"
	noticeTooLong   = "\r\n[line too long; press Enter for a new line]\r\n"
	pasteStart      = "\x1b[200~"
	pasteEnd        = "\x1b[201~"
	maxGuardLine    = 16384
)

// Guard filters one client's decoded input before it reaches the serial device.
// It intercepts an exit command at the start of a line and Ctrl-D, and drops
// discarded or overlong input until Enter.
type Guard struct {
	pending []byte
	prefix  []byte
	live    int
	discard bool
	afterCR bool
	escape  []byte
	pasting bool
}

func NewGuard() *Guard {
	return &Guard{}
}

func (g *Guard) reset() {
	g.pending = g.pending[:0]
	g.prefix = g.prefix[:0]
	g.live = 0
	g.discard = false
}

// Feed processes a chunk of decoded client input. It returns bytes to forward
// to the serial device, notice text for this client, and whether the client
// connection should be closed after forwarding.
func (g *Guard) Feed(data []byte) (forward, notices []byte, closed bool) {
	for _, c := range data {
		if g.afterCR {
			g.afterCR = false
			if c == 0 || c == '\n' {
				continue
			}
		}
		switch {
		case c == '\n' || c == '\r':
			if isExitLine(g.pending) && !g.discard {
				if g.pasting {
					forward = append(forward, pasteEnd...)
				}
				return forward, notices, true
			}
			if !g.discard {
				forward = append(forward, g.pending...)
				forward = append(forward, c)
			}
			g.reset()
			g.escape = g.escape[:0]
			g.afterCR = c == '\r'
		case c == 4:
			if g.pasting {
				forward = append(forward, pasteEnd...)
			}
			return forward, notices, true
		case c == 3 || c == 21:
			if c == 3 || g.live > 0 {
				forward = append(forward, c)
			}
			g.reset()
			g.escape = g.escape[:0]
		case g.discard:
			continue
		case len(g.escape) > 0 || c == 27:
			forward, notices = g.handleEscape(c, forward, notices)
		case c == 8 || c == 127:
			if g.live > 0 {
				forward = append(forward, c)
				g.live--
				if g.live == 0 {
					// The edit made a once-safe line ambiguous again.
					for range len(g.prefix) {
						forward = append(forward, c)
					}
					g.pending = append(g.pending, g.prefix...)
					g.prefix = g.prefix[:0]
				}
			} else if len(g.pending) > 0 {
				g.pending = g.pending[:len(g.pending)-1]
			} else {
				forward = append(forward, c)
			}
		case c == 23 && len(g.pending) > 0:
			g.pending = bytes.TrimRight(g.pending, " \t")
			cut := max(bytes.LastIndexByte(g.pending, ' '), bytes.LastIndexByte(g.pending, '\t'))
			g.pending = g.pending[:cut+1]
		case c < 32 && c != 9:
			if len(g.pending) > 0 {
				g.discard = true
				notices = append(notices, noticeDiscarded...)
			} else {
				forward = append(forward, c)
				g.reset()
			}
		case g.live > 0:
			g.live++
			forward = append(forward, c)
		default:
			g.pending = append(g.pending, c)
			if len(g.pending) > maxGuardLine {
				g.discard = true
				notices = append(notices, noticeTooLong...)
			} else if !g.possibleExit() {
				g.prefix = append(g.prefix[:0], g.pending[:len(g.pending)-1]...)
				forward = append(forward, g.pending...)
				g.pending = g.pending[:0]
				g.live = 1
			}
		}
	}
	return forward, notices, false
}

func (g *Guard) possibleExit() bool {
	head := bytes.TrimLeft(g.pending, " \t")
	if len(head) > 4 {
		head = head[:4]
	}
	for i, b := range head {
		if asciiLower(b) != "exit"[i] {
			return false
		}
	}
	return true
}

func (g *Guard) handleEscape(c byte, forward, notices []byte) ([]byte, []byte) {
	g.escape = append(g.escape, c)
	if len(g.pending) == 0 {
		forward = append(forward, c)
	}
	if len(g.escape) == 1 {
		return forward, notices
	}
	if (g.escape[1] == '[' || g.escape[1] == 'O') &&
		(len(g.escape) == 2 || (len(g.escape) < 32 && !(c >= 0x40 && c <= 0x7e))) {
		return forward, notices
	}
	switch {
	case bytes.Equal(g.escape, []byte(pasteEnd)):
		if g.pasting && len(g.pending) > 0 {
			forward = append(forward, pasteEnd...)
		}
		g.pasting = false
	case len(g.pending) > 0:
		g.discard = true
		notices = append(notices, noticeDiscarded...)
	case bytes.Equal(g.escape, []byte(pasteStart)):
		g.pasting = true
	default:
		g.reset()
	}
	g.escape = g.escape[:0]
	return forward, notices
}

func isExitLine(p []byte) bool {
	i := 0
	for i < len(p) && (p[i] == ' ' || p[i] == '\t') {
		i++
	}
	if i+4 > len(p) {
		return false
	}
	for j := range 4 {
		if asciiLower(p[i+j]) != "exit"[j] {
			return false
		}
	}
	i += 4
	if i == len(p) {
		return true
	}
	switch p[i] {
	case ' ', '\t', ';', '&', '|', '<', '>':
		return true
	}
	return false
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

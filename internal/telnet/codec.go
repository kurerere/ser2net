package telnet

const (
	IAC    = 255
	DONT   = 254
	DO     = 253
	WONT   = 252
	WILL   = 251
	SB     = 250
	SE     = 240
	ECHO   = 1
	SGA    = 3
	BINARY = 0
)

type decodeState uint8

const (
	stateData decodeState = iota
	stateIAC
	stateOption
	stateSB
	stateSBData
)

type Decoder struct {
	state       decodeState
	cmd         byte
	repliedDO   [256]bool
	repliedWILL [256]bool
}

func (d *Decoder) Decode(p []byte) (data []byte, reply []byte) {
	for _, b := range p {
		switch d.state {
		case stateData:
			if b == IAC {
				d.state = stateIAC
				continue
			}
			if data == nil {
				data = make([]byte, 0, len(p))
			}
			data = append(data, b)
		case stateIAC:
			switch b {
			case IAC:
				if data == nil {
					data = make([]byte, 0, len(p))
				}
				data = append(data, 0xFF)
				d.state = stateData
			case WILL, WONT, DO, DONT:
				d.cmd = b
				d.state = stateOption
			case SB:
				d.state = stateSB
			default:
				d.state = stateData
			}
		case stateOption:
			d.handleOption(b, &reply)
			d.state = stateData
		case stateSB:
			if b == IAC {
				d.state = stateSBData
			}
		case stateSBData:
			if b == SE {
				d.state = stateData
			} else {
				d.state = stateSB
			}
		}
	}
	return data, reply
}

func (d *Decoder) handleOption(opt byte, reply *[]byte) {
	switch d.cmd {
	case DO:
		if d.repliedDO[opt] {
			return
		}
		d.repliedDO[opt] = true
		if opt == ECHO || opt == SGA || opt == BINARY {
			*reply = append(*reply, IAC, WILL, opt)
		} else {
			*reply = append(*reply, IAC, WONT, opt)
		}
	case WILL:
		if d.repliedWILL[opt] {
			return
		}
		d.repliedWILL[opt] = true
		if opt == SGA || opt == BINARY {
			*reply = append(*reply, IAC, DO, opt)
		} else {
			*reply = append(*reply, IAC, DONT, opt)
		}
	case DONT:
		d.repliedDO[opt] = false
	case WONT:
		d.repliedWILL[opt] = false
	}
}

func EncodeData(p []byte) []byte {
	out := make([]byte, 0, len(p))
	for _, b := range p {
		out = append(out, b)
		if b == 0xFF {
			out = append(out, 0xFF)
		}
	}
	return out
}

func Greeting() []byte {
	return []byte{
		IAC, WILL, ECHO,
		IAC, WILL, SGA,
		IAC, DO, SGA,
		IAC, WILL, BINARY,
		IAC, DO, BINARY,
	}
}

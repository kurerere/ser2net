package serial

import (
	"errors"
	"time"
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

var errPortClosed = errors.New("serial: port closed")

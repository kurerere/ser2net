package autobaud

import (
	"fmt"
	"slices"
	"time"

	"github.com/kurerere/ser2net/internal/serial"
)

const (
	lockWindow = 500 * time.Millisecond
	maxPending = 4096
)

type Decision struct {
	Emit        []byte
	Switch      *serial.Config
	Locked      bool
	NewlyLocked bool
	LostLock    bool
}

type Detector struct {
	candidates []serial.Config
	dwell      time.Duration

	idx    int
	locked bool

	since time.Time
	total uint64
	good  uint64
	errs  uint64

	pending []byte

	lastCounters serial.Counters
	haveLast     bool
	haveCounters bool
}

func New(candidates []serial.Config, dwell time.Duration) (*Detector, error) {
	if len(candidates) == 0 {
		return nil, fmt.Errorf("autobaud: no candidates")
	}
	if dwell <= 0 {
		return nil, fmt.Errorf("autobaud: dwell must be positive")
	}
	return &Detector{
		candidates: slices.Clone(candidates),
		dwell:      dwell,
	}, nil
}

func (d *Detector) Config() serial.Config {
	return d.candidates[d.idx]
}

func (d *Detector) Locked() bool {
	return d.locked
}

func (d *Detector) Applied(now time.Time, counters serial.Counters, have bool) {
	d.since = now
	d.total = 0
	d.good = 0
	d.errs = 0
	d.pending = nil
	d.lastCounters = counters
	d.haveLast = have
	d.haveCounters = have
}

func (d *Detector) OnData(now time.Time, data []byte, counters serial.Counters, have bool) Decision {
	d.accumulateCounters(counters, have)

	if d.locked {
		d.addData(data)
		if now.Sub(d.since) >= lockWindow {
			if d.bad() {
				d.locked = false
				return Decision{Switch: d.nextSwitch(), LostLock: true}
			}
			d.resetWindow(now)
		}
		return Decision{Emit: data, Locked: true}
	}

	d.addData(data)
	d.addPending(data)
	if d.canLock() {
		return d.lockPending()
	}
	return Decision{}
}

func (d *Detector) OnTick(now time.Time, counters serial.Counters, have bool) Decision {
	d.accumulateCounters(counters, have)

	if d.locked {
		if now.Sub(d.since) >= lockWindow {
			if d.bad() {
				d.locked = false
				return Decision{Switch: d.nextSwitch(), LostLock: true}
			}
			d.resetWindow(now)
		}
		return Decision{Locked: true}
	}

	if now.Sub(d.since) >= d.dwell {
		if d.canLock() {
			return d.lockPending()
		}
		return Decision{Switch: d.nextSwitch()}
	}
	return Decision{}
}

func (d *Detector) accumulateCounters(counters serial.Counters, have bool) {
	if have && d.haveLast {
		d.errs += uint64(sub32(counters.Frame, d.lastCounters.Frame)) +
			uint64(sub32(counters.Parity, d.lastCounters.Parity))
	}
	d.lastCounters = counters
	d.haveLast = have
	d.haveCounters = have
}

func (d *Detector) addData(data []byte) {
	d.total += uint64(len(data))
	for _, b := range data {
		if goodByte(b) {
			d.good++
		}
	}
}

func (d *Detector) addPending(data []byte) {
	if len(data) == 0 {
		return
	}
	if len(data) >= maxPending {
		d.pending = append(d.pending[:0], data[len(data)-maxPending:]...)
		return
	}
	d.pending = append(d.pending, data...)
	if over := len(d.pending) - maxPending; over > 0 {
		tail := d.pending[over:]
		copy(d.pending, tail)
		d.pending = d.pending[:len(tail)]
	}
}

func (d *Detector) canLock() bool {
	if d.haveCounters {
		return d.total >= 4 && d.good*10 >= d.total*9 && d.errs*16 <= d.total
	}
	return d.total >= 8 && d.good*100 >= d.total*95
}

func (d *Detector) bad() bool {
	if d.haveCounters {
		return d.errs >= 2 && (d.total == 0 || d.errs*4 >= d.total)
	}
	return d.total >= 16 && d.good*2 < d.total
}

func (d *Detector) lockPending() Decision {
	emit := d.pending
	d.pending = nil
	d.locked = true
	return Decision{Emit: emit, Locked: true, NewlyLocked: true}
}

func (d *Detector) nextSwitch() *serial.Config {
	d.idx = (d.idx + 1) % len(d.candidates)
	cfg := d.candidates[d.idx]
	return &cfg
}

func (d *Detector) resetWindow(now time.Time) {
	d.since = now
	d.total = 0
	d.good = 0
	d.errs = 0
}

func sub32(cur, prev uint32) uint32 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

func goodByte(b byte) bool {
	return (b >= 0x20 && b <= 0x7e) || b == '\r' || b == '\n' || b == '\t' || b == '\b' || b == 0x07 || b == 0x1b
}

package autobaud

import (
	"bytes"
	"testing"
	"time"

	"github.com/kurerere/ser2net/internal/serial"
)

func mustCfg(t *testing.T, s string) serial.Config {
	t.Helper()
	cfg, err := serial.ParseConfig(s)
	if err != nil {
		t.Fatalf("ParseConfig(%q): %v", s, err)
	}
	return cfg
}

func TestNewValidation(t *testing.T) {
	cfg := mustCfg(t, "115200:8N1")
	if _, err := New(nil, time.Second); err == nil {
		t.Error("New(nil) succeeded")
	}
	if _, err := New([]serial.Config{cfg}, 0); err == nil {
		t.Error("New(dwell=0) succeeded")
	}
	if _, err := New([]serial.Config{cfg}, -time.Second); err == nil {
		t.Error("New(dwell<0) succeeded")
	}
	if _, err := New([]serial.Config{cfg}, time.Second); err != nil {
		t.Errorf("New valid: %v", err)
	}
}

func TestScanCycleAndWrap(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1"), mustCfg(t, "57600:8N1")}
	d, err := New(cands, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1000, 0)
	d.Applied(t0, serial.Counters{}, false)

	if d.Locked() || d.Config() != cands[0] {
		t.Fatalf("initial state locked=%v config=%v", d.Locked(), d.Config())
	}
	if dec := d.OnTick(t0.Add(50*time.Millisecond), serial.Counters{}, false); dec.Switch != nil || dec.Locked || dec.NewlyLocked || dec.LostLock || len(dec.Emit) != 0 {
		t.Fatalf("tick before dwell: %+v", dec)
	}

	d.OnData(t0.Add(10*time.Millisecond), []byte("ab"), serial.Counters{}, false)

	for i, want := range []int{1, 2, 0} {
		now := t0.Add(time.Duration(100*(i+1)) * time.Millisecond)
		dec := d.OnTick(now, serial.Counters{}, false)
		if dec.Switch == nil {
			t.Fatalf("tick %d: no switch", i)
		}
		if *dec.Switch != cands[want] {
			t.Fatalf("tick %d: switch to %v, want %v", i, *dec.Switch, cands[want])
		}
		if d.Config() != cands[want] {
			t.Fatalf("tick %d: Config() = %v, want %v", i, d.Config(), cands[want])
		}
		if dec.Locked || dec.NewlyLocked || dec.LostLock || len(dec.Emit) != 0 {
			t.Fatalf("tick %d: unexpected decision %+v", i, dec)
		}
		d.Applied(now, serial.Counters{}, false)
	}

	// Applied cleared pending bytes from the abandoned candidate.
	dec := d.OnData(t0.Add(500*time.Millisecond), []byte("abcdefgh"), serial.Counters{}, false)
	if !dec.NewlyLocked || !dec.Locked || string(dec.Emit) != "abcdefgh" {
		t.Fatalf("lock after wrap: %+v", dec)
	}
}

func TestLockWithCountersAndPending(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, err := New(cands, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(2000, 0)
	d.Applied(t0, serial.Counters{}, true)

	dec := d.OnData(t0.Add(10*time.Millisecond), []byte("ab"), serial.Counters{}, true)
	if dec.Locked || len(dec.Emit) != 0 || dec.NewlyLocked || dec.Switch != nil {
		t.Fatalf("first chunk locked early: %+v", dec)
	}
	dec = d.OnData(t0.Add(20*time.Millisecond), []byte("cd"), serial.Counters{}, true)
	if !dec.Locked || !dec.NewlyLocked || dec.LostLock || dec.Switch != nil || string(dec.Emit) != "abcd" {
		t.Fatalf("lock decision: %+v", dec)
	}
	if !d.Locked() || d.Config() != cands[0] {
		t.Fatalf("locked=%v config=%v", d.Locked(), d.Config())
	}
	dec = d.OnData(t0.Add(30*time.Millisecond), []byte("ef"), serial.Counters{}, true)
	if !dec.Locked || dec.NewlyLocked || dec.LostLock || string(dec.Emit) != "ef" {
		t.Fatalf("locked data decision: %+v", dec)
	}
}

func TestErrorsPreventLock(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1")}
	t0 := time.Unix(3000, 0)

	t.Run("frame counter", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{}, true)
		dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{Frame: 1}, true)
		if dec.Locked || len(dec.Emit) != 0 || d.Locked() {
			t.Fatalf("locked despite frame error: %+v", dec)
		}
		dec = d.OnData(t0.Add(20*time.Millisecond), []byte("efgh"), serial.Counters{Frame: 1}, true)
		if dec.Locked {
			t.Fatalf("locked at total=8 with errs=1: %+v", dec)
		}
		dec = d.OnData(t0.Add(30*time.Millisecond), []byte("ijklmnop"), serial.Counters{Frame: 1}, true)
		if !dec.Locked || !dec.NewlyLocked || string(dec.Emit) != "abcdefghijklmnop" {
			t.Fatalf("expected lock at total=16 errs=1: %+v", dec)
		}
	})

	t.Run("parity counter", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{}, true)
		dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{Parity: 1}, true)
		if dec.Locked || d.Locked() {
			t.Fatalf("locked despite parity error: %+v", dec)
		}
	})

	t.Run("counter reset treated as zero delta", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{Frame: 100}, true)
		dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{Frame: 5}, true)
		if !dec.Locked || string(dec.Emit) != "abcd" {
			t.Fatalf("counter wrap blocked lock: %+v", dec)
		}
	})

	t.Run("break and overrun ignored", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{}, true)
		dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{Break: 5, Overrun: 3}, true)
		if !dec.Locked || string(dec.Emit) != "abcd" {
			t.Fatalf("break/overrun blocked lock: %+v", dec)
		}
	})
}

func TestNoCountersTextRatio(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1")}
	t0 := time.Unix(4000, 0)

	t.Run("prints lock at eight bytes", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{}, false)
		dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcdefg"), serial.Counters{}, false)
		if dec.Locked || d.Locked() {
			t.Fatalf("locked at 7 bytes: %+v", dec)
		}
		dec = d.OnData(t0.Add(20*time.Millisecond), []byte("h"), serial.Counters{}, false)
		if !dec.Locked || !dec.NewlyLocked || string(dec.Emit) != "abcdefgh" {
			t.Fatalf("expected lock at 8 bytes: %+v", dec)
		}
	})

	t.Run("95 percent threshold", func(t *testing.T) {
		d, _ := New(cands, time.Second)
		d.Applied(t0, serial.Counters{}, false)
		first := []byte{'a', 'b', 'c', 'd', 'e', 'f', 'g', 0x00}
		dec := d.OnData(t0.Add(10*time.Millisecond), first, serial.Counters{}, false)
		if dec.Locked || d.Locked() {
			t.Fatalf("locked below 95%%: %+v", dec)
		}
		second := bytes.Repeat([]byte{'z'}, 12)
		dec = d.OnData(t0.Add(20*time.Millisecond), second, serial.Counters{}, false)
		if !dec.Locked || !dec.NewlyLocked {
			t.Fatalf("expected lock at exactly 95%%: %+v", dec)
		}
		want := append(append([]byte{}, first...), second...)
		if !bytes.Equal(dec.Emit, want) {
			t.Fatalf("emitted %q, want %q", dec.Emit, want)
		}
	})
}

func TestLostLockAndRelock(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, err := New(cands, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(5000, 0)
	d.Applied(t0, serial.Counters{}, true)

	if dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{}, true); !dec.Locked {
		t.Fatalf("initial lock failed: %+v", dec)
	}
	if dec := d.OnData(t0.Add(20*time.Millisecond), []byte("ef"), serial.Counters{}, true); string(dec.Emit) != "ef" {
		t.Fatalf("locked emit: %+v", dec)
	}
	dec := d.OnData(t0.Add(100*time.Millisecond), []byte("g"), serial.Counters{Frame: 2}, true)
	if !dec.Locked || string(dec.Emit) != "g" {
		t.Fatalf("data before window end: %+v", dec)
	}
	dec = d.OnTick(t0.Add(500*time.Millisecond), serial.Counters{Frame: 2}, true)
	if !dec.LostLock || dec.Switch == nil || *dec.Switch != cands[1] || dec.Locked || len(dec.Emit) != 0 {
		t.Fatalf("lost lock decision: %+v", dec)
	}
	if d.Locked() || d.Config() != cands[1] {
		t.Fatalf("after lost lock locked=%v config=%v", d.Locked(), d.Config())
	}

	d.Applied(t0.Add(500*time.Millisecond), serial.Counters{Frame: 2}, true)
	if dec := d.OnData(t0.Add(510*time.Millisecond), []byte("xy"), serial.Counters{Frame: 2}, true); dec.Locked {
		t.Fatalf("locked too early: %+v", dec)
	}
	dec = d.OnData(t0.Add(520*time.Millisecond), []byte("zw"), serial.Counters{Frame: 2}, true)
	if !dec.Locked || !dec.NewlyLocked || dec.LostLock || string(dec.Emit) != "xyzw" {
		t.Fatalf("relock decision: %+v", dec)
	}
	if d.Config() != cands[1] {
		t.Fatalf("relocked on %v, want %v", d.Config(), cands[1])
	}
}

func TestOnDataChecksWindowExpiry(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, _ := New(cands, 100*time.Millisecond)
	t0 := time.Unix(6000, 0)
	d.Applied(t0, serial.Counters{}, true)
	if dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{}, true); !dec.Locked {
		t.Fatalf("initial lock failed: %+v", dec)
	}
	dec := d.OnData(t0.Add(600*time.Millisecond), []byte("zz"), serial.Counters{Frame: 2}, true)
	if !dec.LostLock || dec.Switch == nil || *dec.Switch != cands[1] || dec.Locked || len(dec.Emit) != 0 {
		t.Fatalf("expired OnData decision: %+v", dec)
	}
}

func TestBreakDoesNotLoseLock(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, _ := New(cands, 100*time.Millisecond)
	t0 := time.Unix(7000, 0)
	d.Applied(t0, serial.Counters{}, true)
	if dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{}, true); !dec.Locked {
		t.Fatalf("initial lock failed: %+v", dec)
	}
	dec := d.OnTick(t0.Add(500*time.Millisecond), serial.Counters{Break: 4, Overrun: 2}, true)
	if dec.LostLock || dec.Switch != nil || !dec.Locked {
		t.Fatalf("break caused lost lock: %+v", dec)
	}
	if !d.Locked() || d.Config() != cands[0] {
		t.Fatalf("after break tick locked=%v config=%v", d.Locked(), d.Config())
	}
}

func TestLockedWindowReset(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, _ := New(cands, 100*time.Millisecond)
	t0 := time.Unix(8000, 0)
	d.Applied(t0, serial.Counters{}, true)
	if dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcd"), serial.Counters{}, true); !dec.Locked {
		t.Fatalf("initial lock failed: %+v", dec)
	}

	// First window ends with one error, below the loss threshold: window resets.
	if dec := d.OnData(t0.Add(100*time.Millisecond), nil, serial.Counters{Frame: 1}, true); dec.LostLock {
		t.Fatalf("lost lock early: %+v", dec)
	}
	dec := d.OnTick(t0.Add(500*time.Millisecond), serial.Counters{Frame: 1}, true)
	if dec.LostLock || dec.Switch != nil || !dec.Locked {
		t.Fatalf("one error ended lock: %+v", dec)
	}

	// One more error in the fresh window must not combine with the old one.
	dec = d.OnData(t0.Add(600*time.Millisecond), []byte("efgh"), serial.Counters{Frame: 2}, true)
	if !dec.Locked || string(dec.Emit) != "efgh" {
		t.Fatalf("data in second window: %+v", dec)
	}
	dec = d.OnTick(t0.Add(1000*time.Millisecond), serial.Counters{Frame: 2}, true)
	if dec.LostLock || dec.Switch != nil || !dec.Locked {
		t.Fatalf("window was not reset: %+v", dec)
	}
}

func TestNoCountersLostLock(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1"), mustCfg(t, "9600:8N1")}
	d, _ := New(cands, 100*time.Millisecond)
	t0 := time.Unix(9000, 0)
	d.Applied(t0, serial.Counters{}, false)
	if dec := d.OnData(t0.Add(10*time.Millisecond), []byte("abcdefgh"), serial.Counters{}, false); !dec.Locked {
		t.Fatalf("initial lock failed: %+v", dec)
	}
	bad := bytes.Repeat([]byte{0x00}, 16)
	dec := d.OnData(t0.Add(100*time.Millisecond), bad, serial.Counters{}, false)
	if !dec.Locked || dec.LostLock {
		t.Fatalf("unexpected decision before window end: %+v", dec)
	}
	dec = d.OnTick(t0.Add(500*time.Millisecond), serial.Counters{}, false)
	if !dec.LostLock || dec.Switch == nil || *dec.Switch != cands[1] || dec.Locked {
		t.Fatalf("expected lost lock: %+v", dec)
	}
}

func TestPendingCap(t *testing.T) {
	cands := []serial.Config{mustCfg(t, "115200:8N1")}
	d, _ := New(cands, time.Second)
	t0 := time.Unix(10000, 0)
	d.Applied(t0, serial.Counters{}, false)
	big := bytes.Repeat([]byte{'a'}, 5000)
	dec := d.OnData(t0.Add(10*time.Millisecond), big, serial.Counters{}, false)
	if !dec.Locked || !dec.NewlyLocked {
		t.Fatalf("expected lock: %+v", dec)
	}
	if len(dec.Emit) != 4096 {
		t.Fatalf("emitted %d bytes, want 4096", len(dec.Emit))
	}
	if !bytes.Equal(dec.Emit, big[len(big)-4096:]) {
		t.Fatal("emitted pending does not contain the newest bytes")
	}
}

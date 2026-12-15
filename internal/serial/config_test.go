package serial

import (
	"strconv"
	"testing"
)

func TestParseConfig(t *testing.T) {
	valid := []struct{ in, want string }{
		{"115200", "115200:8N1"},
		{"9600:7O2", "9600:7O2"},
		{" 115200:8E1 ", "115200:8E1"},
		{"4800:5M1", "4800:5M1"},
		{"19200:6S2", "19200:6S2"},
		{"4000000:8N1", "4000000:8N1"},
	}
	for _, tc := range valid {
		cfg, err := ParseConfig(tc.in)
		if err != nil {
			t.Errorf("ParseConfig(%q) error: %v", tc.in, err)
			continue
		}
		if got := cfg.String(); got != tc.want {
			t.Errorf("ParseConfig(%q).String() = %q, want %q", tc.in, got, tc.want)
		}
		again, err := ParseConfig(cfg.String())
		if err != nil || again != cfg {
			t.Errorf("roundtrip %q: got %+v, err %v", cfg.String(), again, err)
		}
	}

	bauds := []int{1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400, 460800, 500000, 576000, 921600, 1000000, 1152000, 1500000, 2000000, 2500000, 3000000, 3500000, 4000000}
	for _, baud := range bauds {
		cfg, err := ParseConfig(strconv.Itoa(baud))
		if err != nil {
			t.Errorf("baud %d rejected: %v", baud, err)
			continue
		}
		if cfg.Baud != baud || cfg.DataBits != 8 || cfg.Parity != ParityNone || cfg.StopBits != Stop1 {
			t.Errorf("baud %d parsed as %+v", baud, cfg)
		}
	}

	invalid := []string{
		"", "   ", "115200:", ":8N1", "abc", "12345", "115200:8N", "115200:8N12",
		"115200:9N1", "115200:4N1", "115200:8X1", "115200:8N3", "115200:8n1",
		"115200:8N1:extra",
	}
	for _, in := range invalid {
		if cfg, err := ParseConfig(in); err == nil {
			t.Errorf("ParseConfig(%q) = %+v, want error", in, cfg)
		}
	}
}

func TestParseConfigs(t *testing.T) {
	cfgs, err := ParseConfigs("9600:8N1, 115200 , 57600:7E2")
	if err != nil {
		t.Fatalf("ParseConfigs: %v", err)
	}
	want := []string{"9600:8N1", "115200:8N1", "57600:7E2"}
	if len(cfgs) != len(want) {
		t.Fatalf("got %d configs, want %d", len(cfgs), len(want))
	}
	for i := range want {
		if cfgs[i].String() != want[i] {
			t.Errorf("config %d = %q, want %q", i, cfgs[i].String(), want[i])
		}
	}

	for _, in := range []string{"", " ", "9600:8N1,", ",9600", "9600:8N1,,19200", "9600,12345"} {
		if got, err := ParseConfigs(in); err == nil {
			t.Errorf("ParseConfigs(%q) = %+v, want error", in, got)
		}
	}
}

func TestConfigValidateAndString(t *testing.T) {
	if err := (Config{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: Stop1}).Validate(); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	bad := []Config{
		{Baud: 12345, DataBits: 8, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 4, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 9, Parity: ParityNone, StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: Parity(9), StopBits: Stop1},
		{Baud: 115200, DataBits: 8, Parity: ParityNone, StopBits: StopBits(3)},
	}
	for _, cfg := range bad {
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded, want error", cfg)
		}
	}
	if got := (Config{115200, 8, ParityMark, Stop2}).String(); got != "115200:8M2" {
		t.Errorf("String() = %q", got)
	}
	for p, want := range map[Parity]string{
		ParityNone: "N", ParityEven: "E", ParityOdd: "O", ParityMark: "M", ParitySpace: "S",
	} {
		if p.String() != want {
			t.Errorf("Parity(%d).String() = %q, want %q", p, p.String(), want)
		}
	}
	if Stop1.String() != "1" || Stop2.String() != "2" {
		t.Errorf("StopBits strings = %q, %q", Stop1, Stop2)
	}
}

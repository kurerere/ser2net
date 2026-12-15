package serial

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type Parity uint8

const (
	ParityNone Parity = iota
	ParityEven
	ParityOdd
	ParityMark
	ParitySpace
)

func (p Parity) String() string {
	switch p {
	case ParityNone:
		return "N"
	case ParityEven:
		return "E"
	case ParityOdd:
		return "O"
	case ParityMark:
		return "M"
	case ParitySpace:
		return "S"
	default:
		return "?"
	}
}

type StopBits uint8

const (
	Stop1 StopBits = iota
	Stop2
)

func (s StopBits) String() string {
	switch s {
	case Stop1:
		return "1"
	case Stop2:
		return "2"
	default:
		return "?"
	}
}

type Config struct {
	Baud     int
	DataBits int
	Parity   Parity
	StopBits StopBits
}

var supportedBauds = map[int]struct{}{
	1200: {}, 2400: {}, 4800: {}, 9600: {}, 19200: {}, 38400: {}, 57600: {},
	115200: {}, 230400: {}, 460800: {}, 500000: {}, 576000: {}, 921600: {},
	1000000: {}, 1152000: {}, 1500000: {}, 2000000: {}, 2500000: {},
	3000000: {}, 3500000: {}, 4000000: {},
}

func baudSupported(baud int) bool {
	_, ok := supportedBauds[baud]
	return ok
}

func (c Config) Validate() error {
	if !baudSupported(c.Baud) {
		return fmt.Errorf("unsupported baud rate %d", c.Baud)
	}
	if c.DataBits < 5 || c.DataBits > 8 {
		return fmt.Errorf("invalid data bits %d: want 5-8", c.DataBits)
	}
	if c.Parity > ParitySpace {
		return fmt.Errorf("invalid parity %d", c.Parity)
	}
	if c.StopBits > Stop2 {
		return fmt.Errorf("invalid stop bits %d", c.StopBits)
	}
	return nil
}

func (c Config) String() string {
	return fmt.Sprintf("%d:%d%s%s", c.Baud, c.DataBits, c.Parity, c.StopBits)
}

func ParseConfig(s string) (Config, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Config{}, errors.New("empty serial config")
	}
	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return Config{}, fmt.Errorf("invalid serial config %q: too many ':'", s)
	}
	baud, err := strconv.Atoi(parts[0])
	if err != nil {
		return Config{}, fmt.Errorf("invalid baud rate %q", parts[0])
	}
	cfg := Config{Baud: baud, DataBits: 8, Parity: ParityNone, StopBits: Stop1}
	if len(parts) == 2 {
		format := parts[1]
		if len(format) != 3 {
			return Config{}, fmt.Errorf("invalid serial format %q: want <data bits><parity><stop bits>, e.g. 8N1", format)
		}
		switch format[0] {
		case '5':
			cfg.DataBits = 5
		case '6':
			cfg.DataBits = 6
		case '7':
			cfg.DataBits = 7
		case '8':
			cfg.DataBits = 8
		default:
			return Config{}, fmt.Errorf("invalid data bits %q in %q", format[0], format)
		}
		switch format[1] {
		case 'N':
			cfg.Parity = ParityNone
		case 'E':
			cfg.Parity = ParityEven
		case 'O':
			cfg.Parity = ParityOdd
		case 'M':
			cfg.Parity = ParityMark
		case 'S':
			cfg.Parity = ParitySpace
		default:
			return Config{}, fmt.Errorf("invalid parity %q in %q", format[1], format)
		}
		switch format[2] {
		case '1':
			cfg.StopBits = Stop1
		case '2':
			cfg.StopBits = Stop2
		default:
			return Config{}, fmt.Errorf("invalid stop bits %q in %q", format[2], format)
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func ParseConfigs(s string) ([]Config, error) {
	items := strings.Split(s, ",")
	cfgs := make([]Config, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("empty serial config in list %q", s)
		}
		cfg, err := ParseConfig(item)
		if err != nil {
			return nil, fmt.Errorf("%w (item %q)", err, item)
		}
		cfgs = append(cfgs, cfg)
	}
	return cfgs, nil
}

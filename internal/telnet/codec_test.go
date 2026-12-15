package telnet

import (
	"bytes"
	"testing"
)

func TestGreeting(t *testing.T) {
	want := []byte{
		IAC, WILL, ECHO,
		IAC, WILL, SGA,
		IAC, DO, SGA,
		IAC, WILL, BINARY,
		IAC, DO, BINARY,
	}
	got := Greeting()
	if !bytes.Equal(got, want) {
		t.Fatalf("Greeting() = %v, want %v", got, want)
	}
	got[0] = 0
	if !bytes.Equal(Greeting(), want) {
		t.Fatal("Greeting() does not return a fresh slice")
	}
}

func TestEncodeData(t *testing.T) {
	in := []byte{'A', 0xFF, 'B', 0xFF, 0xFF}
	got := EncodeData(in)
	want := []byte{'A', 0xFF, 0xFF, 'B', 0xFF, 0xFF, 0xFF, 0xFF}
	if !bytes.Equal(got, want) {
		t.Fatalf("EncodeData = %v, want %v", got, want)
	}
	in[0] = 'X'
	if got[0] != 'A' {
		t.Fatal("EncodeData aliases input")
	}
	clean := []byte("abc")
	out := EncodeData(clean)
	if !bytes.Equal(out, clean) {
		t.Fatalf("EncodeData(clean) = %v", out)
	}
	clean[0] = 'Z'
	if out[0] != 'a' {
		t.Fatal("EncodeData aliases input for data without 0xFF")
	}
}

func TestDecoderDataAndEscapes(t *testing.T) {
	var d Decoder
	data, reply := d.Decode([]byte("hello"))
	if string(data) != "hello" || len(reply) != 0 {
		t.Fatalf("Decode = (%q, %v)", data, reply)
	}

	data, reply = d.Decode([]byte{0x41, IAC})
	if string(data) != "A" || len(reply) != 0 {
		t.Fatalf("partial IAC = (%v, %v)", data, reply)
	}
	data, reply = d.Decode([]byte{IAC, 0x42})
	if !bytes.Equal(data, []byte{0xFF, 0x42}) || len(reply) != 0 {
		t.Fatalf("IAC IAC across chunks = (%v, %v)", data, reply)
	}
}

func TestDecoderDataReturnedIsNewSlice(t *testing.T) {
	var d Decoder
	in := []byte("abc")
	data, _ := d.Decode(in)
	in[0] = 'X'
	if string(data) != "abc" {
		t.Fatalf("Decode aliases input: %q", data)
	}
}

func TestDecoderSubnegotiation(t *testing.T) {
	var d Decoder
	stream := []byte{
		'X',
		IAC, SB, 24, 1, 'l', 'i', 'n', 'e', IAC, SE,
		'Y',
		IAC, SB, 1, 2, IAC, IAC, 3, IAC, SE,
		'Z',
	}
	var data []byte
	for _, b := range stream {
		chunk, reply := d.Decode([]byte{b})
		data = append(data, chunk...)
		if len(reply) != 0 {
			t.Fatalf("unexpected reply %v", reply)
		}
	}
	if string(data) != "XYZ" {
		t.Fatalf("data = %q, want XYZ", data)
	}
}

func TestDecoderNegotiation(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		want []byte
	}{
		{"DO ECHO", []byte{IAC, DO, ECHO}, []byte{IAC, WILL, ECHO}},
		{"DO SGA", []byte{IAC, DO, SGA}, []byte{IAC, WILL, SGA}},
		{"DO BINARY", []byte{IAC, DO, BINARY}, []byte{IAC, WILL, BINARY}},
		{"DO unsupported", []byte{IAC, DO, 24}, []byte{IAC, WONT, 24}},
		{"WILL SGA", []byte{IAC, WILL, SGA}, []byte{IAC, DO, SGA}},
		{"WILL BINARY", []byte{IAC, WILL, BINARY}, []byte{IAC, DO, BINARY}},
		{"WILL ECHO rejected", []byte{IAC, WILL, ECHO}, []byte{IAC, DONT, ECHO}},
		{"WILL unsupported", []byte{IAC, WILL, 31}, []byte{IAC, DONT, 31}},
		{"DONT no reply", []byte{IAC, DONT, SGA}, nil},
		{"WONT no reply", []byte{IAC, WONT, SGA}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var d Decoder
			data, reply := d.Decode(tc.in)
			if len(data) != 0 {
				t.Errorf("data = %v, want none", data)
			}
			if !bytes.Equal(reply, tc.want) {
				t.Errorf("reply = %v, want %v", reply, tc.want)
			}
		})
	}
}

func TestDecoderRepeatedNegotiation(t *testing.T) {
	var d Decoder
	stream := []byte{
		IAC, DO, SGA,
		IAC, DO, SGA,
		IAC, DO, 24,
		IAC, DO, 24,
		IAC, WILL, BINARY,
		IAC, WILL, BINARY,
		IAC, WILL, ECHO,
		IAC, WILL, ECHO,
	}
	data, reply := d.Decode(stream)
	if len(data) != 0 {
		t.Fatalf("data = %v, want none", data)
	}
	want := []byte{
		IAC, WILL, SGA,
		IAC, WONT, 24,
		IAC, DO, BINARY,
		IAC, DONT, ECHO,
	}
	if !bytes.Equal(reply, want) {
		t.Fatalf("reply = %v, want %v", reply, want)
	}
}

func TestDecoderSplitNegotiationAndCommands(t *testing.T) {
	var d Decoder
	data, reply := d.Decode([]byte{IAC})
	if len(data) != 0 || len(reply) != 0 {
		t.Fatalf("partial IAC gave data=%v reply=%v", data, reply)
	}
	data, reply = d.Decode([]byte{DO})
	if len(data) != 0 || len(reply) != 0 {
		t.Fatalf("partial DO gave data=%v reply=%v", data, reply)
	}
	data, reply = d.Decode([]byte{ECHO, 'a'})
	if string(data) != "a" || !bytes.Equal(reply, []byte{IAC, WILL, ECHO}) {
		t.Fatalf("completed DO gave data=%q reply=%v", data, reply)
	}

	// Single-byte commands are discarded.
	for _, cmd := range []byte{241, 242, 243, 244, 245, 246, 247, 248, 249} {
		data, reply = d.Decode([]byte{'q', IAC, cmd, 'r'})
		if string(data) != "qr" || len(reply) != 0 {
			t.Fatalf("command %d gave data=%q reply=%v", cmd, data, reply)
		}
	}

	// Negotiation in the middle of data.
	data, reply = d.Decode([]byte{'a', IAC, DO, SGA, 'b'})
	if string(data) != "ab" || !bytes.Equal(reply, []byte{IAC, WILL, SGA}) {
		t.Fatalf("mixed gave data=%q reply=%v", data, reply)
	}
}

func TestDecoderRenegotiationAfterDisable(t *testing.T) {
	var d Decoder
	// DONT clears the DO reply state so a later DO gets a fresh reply.
	_, reply := d.Decode([]byte{IAC, DO, SGA})
	if !bytes.Equal(reply, []byte{IAC, WILL, SGA}) {
		t.Fatalf("first DO reply = %v", reply)
	}
	_, reply = d.Decode([]byte{IAC, DONT, SGA})
	if len(reply) != 0 {
		t.Fatalf("DONT reply = %v, want none", reply)
	}
	_, reply = d.Decode([]byte{IAC, DO, SGA})
	if !bytes.Equal(reply, []byte{IAC, WILL, SGA}) {
		t.Fatalf("DO after DONT reply = %v, want WILL SGA", reply)
	}

	// WONT clears the WILL reply state so a later WILL gets a fresh reply.
	_, reply = d.Decode([]byte{IAC, WILL, SGA})
	if !bytes.Equal(reply, []byte{IAC, DO, SGA}) {
		t.Fatalf("first WILL reply = %v", reply)
	}
	_, reply = d.Decode([]byte{IAC, WONT, SGA})
	if len(reply) != 0 {
		t.Fatalf("WONT reply = %v, want none", reply)
	}
	_, reply = d.Decode([]byte{IAC, WILL, SGA})
	if !bytes.Equal(reply, []byte{IAC, DO, SGA}) {
		t.Fatalf("WILL after WONT reply = %v, want DO SGA", reply)
	}
}

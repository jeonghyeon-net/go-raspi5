package midi

import (
	"bytes"
	"testing"
)

func TestMessages(t *testing.T) {
	var wire bytes.Buffer
	p := &Port{in: &wire, out: &wire, buf: make([]byte, 64)}
	long := append(append([]byte{0xf0}, bytes.Repeat([]byte{1, 2}, 100)...), 0xf7)
	messages := [][]byte{
		{0x90, 60, 100}, {0x80, 60, 0}, {0xc1, 5}, {0xd2, 99}, {0xef, 0, 64}, {0xb0, 7, 127},
		{0xf0, 0xf7}, {0xf0, 1, 0xf7}, {0xf0, 1, 2, 0xf7}, {0xf0, 1, 2, 3, 0xf7}, long,
		{0xf8}, {0xfe}, {0xf1, 3}, {0xf2, 1, 2}, {0xf3, 9}, {0xf6}}
	for i, m := range messages {
		if err := p.Send(i%16, m); err != nil {
			t.Errorf("% x: %v", m, err)
		}
	}
	if wire.Len()%4 != 0 {
		t.Errorf("%d bytes", wire.Len())
	}
	for i, m := range messages {
		cable, got, err := p.Receive()
		if cable != i%16 || !bytes.Equal(got, m) || err != nil {
			t.Errorf("cable %d: % x %v, want % x", cable, got, err, m)
		}
	}
	for _, m := range [][]byte{nil, {60, 100}, {0x90, 60}, {0xf0, 1}, {0xf7}, {0xc0, 1, 2}} {
		if p.Send(0, m) == nil {
			t.Errorf("% x sent", m)
		}
	}
}

func TestInterleaved(t *testing.T) {
	// a clock tick inside a system exclusive message, and two cables
	p := &Port{in: bytes.NewReader([]byte{
		0x04, 0xf0, 1, 2, 0x14, 0xf0, 9, 9, 0x0f, 0xf8, 0, 0, 0, 0, 0, 0, 0x05, 0xf7, 0, 0, 0x16, 8, 0xf7, 0}),
		buf: make([]byte, 64)}
	for _, want := range []struct {
		cable int
		m     []byte
	}{{0, []byte{0xf8}}, {0, []byte{0xf0, 1, 2, 0xf7}}, {1, []byte{0xf0, 9, 9, 8, 0xf7}}} {
		if cable, m, err := p.Receive(); cable != want.cable || !bytes.Equal(m, want.m) || err != nil {
			t.Errorf("cable %d: % x %v, want %v", cable, m, err, want)
		}
	}
	if _, _, err := p.Receive(); err == nil {
		t.Error("message after the end")
	}
}

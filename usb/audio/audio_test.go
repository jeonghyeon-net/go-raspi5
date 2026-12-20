package audio

import (
	"fmt"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func TestFormat1(t *testing.T) {
	d := &usb.Device{}
	i := &usb.Interface{Device: d, Number: 1, Class: 1, SubClass: 2}
	alt := func(n uint8, format []byte) *usb.Interface {
		return &usb.Interface{Device: d, Number: 1, Alternate: n, Class: 1, SubClass: 2,
			Endpoints: []*usb.Endpoint{{Address: 1, Type: usb.Isochronous, MaxPacket: 200}},
			Extra:     append([]byte{7, csIface, 1, 1, 0, 1, 0}, format...)}
	}
	d.Interfaces = []*usb.Interface{i,
		alt(1, []byte{14, csIface, 2, 1, 2, 2, 16, 2, 0x44, 0xac, 0, 0x80, 0xbb, 0}),
		alt(2, []byte{14, csIface, 2, 1, 1, 3, 24, 0, 0x40, 0x1f, 0, 0x80, 0x3e, 0})}
	f, err := open(i)
	if err != nil || len(f) != 1 {
		t.Fatal(f, err)
	}
	got := ""
	for _, f := range f[0].(*Stream).Formats {
		got += fmt.Sprint(f.Rate, f.Channels, f.Bits, f.Size, f.alt.Alternate, " ")
	}
	if want := "44100 2 16 2 1 48000 2 16 2 1 8000 1 24 3 2 11025 1 24 3 2 16000 1 24 3 2 "; got != want || !f[0].(*Stream).Output {
		t.Errorf("formats %q, want %q", got, want)
	}
}

func TestClock(t *testing.T) {
	d := &usb.Device{}
	i := &usb.Interface{Device: d, Number: 1, Class: 1, SubClass: 2}
	d.Interfaces = []*usb.Interface{{Class: 1, SubClass: 1, Extra: append(append(append(
		[]byte{17, csIface, 2, 1, 1, 1, 0, 40}, make([]byte, 9)...), // input terminal 1, clock 40
		8, csIface, 0xb, 40, 1, 41, 0, 0),
		8, csIface, 0xa, 41, 3, 7, 0, 0)}, i}
	if c := (&Stream{Interface: i}).clock(1); c != 41 {
		t.Errorf("clock %d, want 41", c)
	}
}

func TestPackets(t *testing.T) {
	s := &Stream{frame: 4}
	s.step.Store(uint32(44100 << 16 / 1000))
	total := 0
	for range 10000 {
		n := s.packet()
		if n != 44*4 && n != 45*4 {
			t.Fatalf("packet of %d bytes", n)
		}
		total += n / 4
	}
	if total < 440999 || total > 441000 {
		t.Errorf("%d samples in 10 s", total)
	}
	// 48 samples per millisecond in both formats
	if v := fixedPoint([]byte{0, 0, 12}, time.Millisecond); v != 48<<16 {
		t.Errorf("full speed feedback %#x", v)
	}
	if v := fixedPoint([]byte{0, 0, 6, 0}, time.Millisecond); v != 48<<16 {
		t.Errorf("high speed feedback %#x", v)
	}
}

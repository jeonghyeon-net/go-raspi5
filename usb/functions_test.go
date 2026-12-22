package usb_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/usb"
	"github.com/jeonghyeon-net/go-raspi5/usb/audio"
	"github.com/jeonghyeon-net/go-raspi5/usb/serial"
)

// device records what a driver asks for.
type device struct {
	mu       sync.Mutex
	requests []string // class and vendor requests, and settings selected
	refuse   byte     // a request to stall
	answer   []byte   // to requests for data
	in       [][]byte // packets to send
	out      [][]byte // packets received
}

func (d *device) control(setup [8]byte, data []byte) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if setup[0]&0x60 == 0 && setup[1] != 11 {
		return nil, false // standard
	}
	if setup[0]&usb.In != 0 {
		return d.answer, true
	}
	d.requests = append(d.requests, strings.TrimSpace(fmt.Sprintf("%x %x", setup[:6], data)))
	return nil, d.refuse == 0 || setup[1] != d.refuse
}

func (d *device) send(b []byte) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.in) == 0 {
		return -2
	}
	n := copy(b, d.in[0])
	d.in = d.in[1:]
	return n
}

func (d *device) receive(b []byte) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out = append(d.out, slices.Clone(b))
	return len(b)
}

// took returns the requests since the last call.
func (d *device) took() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer func() { d.requests = nil }()
	return strings.Join(d.requests, ", ")
}

func descriptor(class byte, vendor, release uint16) []byte {
	return []byte{18, 1, 0, 2, class, 0, 0, 64, byte(vendor), byte(vendor >> 8), 1, 0, byte(release), byte(release >> 8), 1, 2, 3, 1}
}

func function[T any](t *testing.T, d *usb.Device) T {
	t.Helper()
	for _, f := range d.Functions {
		if f, ok := f.(T); ok {
			return f
		}
	}
	t.Fatalf("no driver: %v", d.Functions)
	panic("unreachable")
}

func TestFTDI(t *testing.T) {
	for _, tt := range []struct {
		release            uint16
		open, faster, name string
	}{
		{0x600, "400000000000, 400408000000, 400103030000, 40031a000000", "400303800000", "FT232R"},
		{0x700, "400000000100, 400408000100, 400103030100, 40031a000100", "400303800100", "FT2232H"},
	} {
		d := &device{in: [][]byte{{1, 0x60}, {1, 0x60, 'h', 'e', 'l', 'l', 'o'}, {1}, {1, 0x60, '!'}}}
		p := function[*serial.Port](t, usb.Plug(t, usb.High, descriptor(0, 0x0403, tt.release),
			[]byte{9, 4, 0, 0, 2, 0xff, 0xff, 0xff, 0, 7, 5, 0x81, 2, 0, 2, 0, 7, 5, 0x02, 2, 0, 2, 0},
			d.control, map[uint32]func([]byte) int{3: d.send, 4: d.receive}))
		if got := d.took(); got != tt.open {
			t.Errorf("%s: opened with %s", tt.name, got)
		}
		if err := p.SetBaud(921600); err != nil || d.took() != tt.faster {
			t.Errorf("%s: wrong divisor, %v", tt.name, err)
		}
		if err := p.SetBaud(1); err == nil || d.took() != "" {
			t.Errorf("%s: 1 baud: %v", tt.name, err)
		}
		got := make([]byte, 6) // without the two bytes of status in each packet
		if _, err := io.ReadFull(p, got); err != nil || string(got) != "hello!" {
			t.Errorf("%s: read %q, %v", tt.name, got, err)
		}
	}
}

func TestCDC(t *testing.T) {
	control := []byte{9, 4, 0, 0, 1, 2, 2, 1, 0, 5, 0x24, 6, 0, 2, 7, 5, 0x83, 3, 8, 0, 9}
	bulk := []byte{7, 5, 0x81, 2, 0, 2, 0, 7, 5, 0x02, 2, 0, 2, 0}
	const baud = "212000000000 00c20100000008"
	for _, tt := range []struct {
		name   string
		data   []byte // its interface
		refuse byte
		want   string
	}{
		{"usual", append([]byte{9, 4, 2, 0, 2, 10, 0, 0, 0}, bulk...), 0, "212203000000, " + baud},
		{"other setting", append([]byte{9, 4, 2, 0, 0, 10, 0, 0, 0, 9, 4, 2, 1, 2, 10, 0, 0, 0}, bulk...), 0, "010b01000200, 212203000000, " + baud},
		{"no speed", append([]byte{9, 4, 2, 0, 2, 10, 0, 0, 0}, bulk...), 0x20, "212203000000, " + baud},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := &device{refuse: tt.refuse, in: [][]byte{[]byte("hello")}}
			p := function[*serial.Port](t, usb.Plug(t, usb.High, descriptor(2, 0x2e8a, 0x100), append(slices.Clone(control), tt.data...),
				d.control, map[uint32]func([]byte) int{3: d.send, 4: d.receive}))
			if got := d.took(); got != tt.want {
				t.Errorf("opened with %s", got)
			}
			a, b := make([]byte, 2), make([]byte, 10)
			if n, err := p.Read(a); string(a[:n]) != "he" || err != nil {
				t.Errorf("%q, %v", a[:n], err)
			}
			if n, err := p.Read(b); string(b[:n]) != "llo" || err != nil {
				t.Errorf("%q, %v", b[:n], err)
			}
			for _, n := range []int{0, 5, 1024} {
				if k, err := p.Write(make([]byte, n)); k != n || err != nil {
					t.Error(k, err)
				}
			}
			var sizes []int
			for _, b := range d.out {
				sizes = append(sizes, len(b))
			}
			if !slices.Equal(sizes, []int{5, 1024, 0}) { // an empty packet ends full ones
				t.Errorf("sent %v", sizes)
			}
		})
	}
}

// ramp returns different samples of 4 bytes.
func ramp(samples int) []byte {
	b := make([]byte, samples*4)
	for i := range b {
		b[i] = byte(i / 4 >> (i % 4 * 8))
	}
	return b
}

func TestAudio1(t *testing.T) {
	d := &device{}
	s := function[*audio.Stream](t, usb.Plug(t, usb.Full, descriptor(0, 1, 1), []byte{
		9, 4, 0, 0, 0, 1, 1, 0, 0, // control
		9, 0x24, 6, 2, 1, 1, 3, 0, 0, // feature unit 2
		9, 4, 1, 0, 0, 1, 2, 0, 0,
		9, 4, 1, 1, 1, 1, 2, 0, 0,
		7, 0x24, 1, 1, 0, 1, 0,
		14, 0x24, 2, 1, 2, 2, 16, 2, 0x44, 0xac, 0, 0x80, 0xbb, 0, // 44.1 and 48 kHz
		9, 5, 0x01, 9, 200, 0, 1, 0, 0,
		7, 0x25, 1, 1, 0, 0, 0}, // the rate can be set
		d.control, map[uint32]func([]byte) int{2: d.receive}))
	if !s.Output || len(s.Formats) != 2 || s.Formats[0].Rate != 44100 {
		t.Fatalf("%+v", s.Formats)
	}
	if _, err := s.Write(ramp(1)); err == nil {
		t.Error("wrote before Start")
	}
	if err := s.Start(audio.Format{Rate: 44100}); err == nil {
		t.Error("started with a format of its own")
	}
	if err := s.Start(s.Formats[0]); err != nil {
		t.Fatal(err)
	}
	// the setting, 44100 Hz, not mute
	if got, want := d.took(), "010b01000100, 220100010100 44ac00, 210100010002 00"; got != want {
		t.Errorf("started with %s, want %s", got, want)
	}
	want := ramp(4410)
	for p := range slices.Chunk(want, 1000) {
		if n, err := s.Write(p); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
	}
	if _, err := s.Read(make([]byte, 4)); err == nil {
		t.Error("recorded from an output")
	}
	if err := s.Stop(); err != nil || s.Stop() != nil {
		t.Error(err)
	}
	if got := d.took(); got != "010b00000100" {
		t.Errorf("stopped with %s", got)
	}
	if got := bytes.Join(d.out, nil); !bytes.Equal(got, want) {
		t.Errorf("played %d bytes that differ, want %d", len(got), len(want))
	}
	for i, p := range d.out[:len(d.out)-1] {
		if len(p) != 44*4 && len(p) != 45*4 {
			t.Fatalf("packet %d has %d bytes", i, len(p))
		}
	}
}

func TestAudio2(t *testing.T) {
	d := &device{
		answer: []byte{1, 0, 0x80, 0xbb, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0, 0}, // 48 kHz
		in:     [][]byte{{0, 0x80, 6, 0}, {0, 0x80, 6, 0}},                   // asks for 6.5 samples each 125 µs
	}
	s := function[*audio.Stream](t, usb.Plug(t, usb.High, descriptor(0, 1, 1), []byte{
		9, 4, 0, 0, 0, 1, 1, 0x20, 0,
		8, 0x24, 0xa, 9, 3, 7, 0, 0, // clock 9
		17, 0x24, 2, 1, 1, 1, 0, 9, 2, 0, 0, 0, 0, 0, 0, 0, 0, // terminal 1
		9, 4, 1, 0, 0, 1, 2, 0x20, 0,
		9, 4, 1, 1, 2, 1, 2, 0x20, 0,
		16, 0x24, 1, 1, 0, 1, 1, 0, 0, 0, 2, 0, 0, 0, 0, 0,
		6, 0x24, 2, 1, 2, 16,
		7, 5, 0x01, 5, 64, 0, 1,
		7, 5, 0x82, 0x11, 4, 0, 1},
		d.control, map[uint32]func([]byte) int{2: d.receive, 5: d.send}))
	if len(s.Formats) != 1 || s.Formats[0].Rate != 48000 || s.Formats[0].Channels != 2 {
		t.Fatalf("%+v", s.Formats)
	}
	if err := s.Start(s.Formats[0]); err != nil {
		t.Fatal(err)
	}
	if got, want := d.took(), "210100010009 80bb0000, 010b01000100"; got != want {
		t.Errorf("started with %s, want %s", got, want)
	}
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		d.mu.Lock()
		left := len(d.in)
		d.mu.Unlock()
		if left == 0 {
			break
		} else if time.Since(start) > 5*time.Second {
			t.Fatal("nobody reads the feedback")
		}
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := s.Write(ramp(6500)); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if n := len(d.out); n < 999 || n > 1001 {
		t.Errorf("%d packets for 6500 samples", n)
	}
}

func TestRecord(t *testing.T) {
	want := ramp(96)
	d := &device{in: [][]byte{want[:192], {}, want[192:]}}
	s := function[*audio.Stream](t, usb.Plug(t, usb.Full, descriptor(0, 1, 1), []byte{
		9, 4, 0, 0, 0, 1, 1, 0, 0,
		9, 4, 1, 0, 0, 1, 2, 0, 0,
		9, 4, 1, 1, 1, 1, 2, 0, 0,
		11, 0x24, 2, 1, 2, 2, 16, 1, 0x80, 0xbb, 0,
		9, 5, 0x81, 5, 200, 0, 1, 0, 0},
		d.control, map[uint32]func([]byte) int{3: d.send}))
	if err := s.Start(s.Formats[0]); err != nil || s.Output {
		t.Fatal(s.Output, err)
	}
	got := make([]byte, len(want))
	for p := got; len(p) > 0; {
		n, err := s.Read(p[:min(len(p), 100)])
		if err != nil {
			t.Fatal(err)
		}
		p = p[n:]
	}
	if !bytes.Equal(got, want) {
		t.Error("recorded something else")
	}
	if err := s.Stop(); err != nil {
		t.Error(err)
	}
	if _, err := s.Read(got); err == nil || errors.Is(err, os.ErrClosed) {
		t.Errorf("read after Stop: %v", err)
	}
}

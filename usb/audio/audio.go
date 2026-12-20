// Package audio plays to and records from USB sound cards, headsets and
// microphones (USB Audio Class 1 and 2). Importing it makes them appear in
// usb.Device.Functions, as a *Stream for each direction.
package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func init() { usb.Register(1, open) }

// Format is how samples are sent: little-endian integers of Size bytes, of
// which the upper Bits count, the channels in turn.
type Format struct {
	Rate, Channels, Bits, Size int

	alt   *usb.Interface
	clock uint8
}

// Stream is one direction of a sound card. Start it, then Write (Output) or
// Read (else) samples in the format chosen.
type Stream struct {
	*usb.Interface
	Output  bool
	Formats []Format

	mu       sync.Mutex
	data     *usb.Endpoint // nil when stopped
	frame    int           // bytes per sample of all channels
	step     atomic.Uint32 // samples per packet, 16.16 fixed point
	fraction uint32
	buf      []byte
}

// Class-specific requests and descriptor types.
const (
	setCur  = 1
	csIface = 0x24
	csEP    = 0x25
)

func open(i *usb.Interface) ([]any, error) {
	if i.SubClass != 2 {
		return nil, nil
	}
	s := &Stream{Interface: i}
	var errs error
	for _, alt := range i.Device.Interfaces {
		if alt.Number != i.Number || len(alt.Endpoints) == 0 {
			continue
		}
		f, rates, err := s.parse(alt)
		errs = errors.Join(errs, err)
		for _, f.Rate = range rates {
			s.Formats = append(s.Formats, f)
		}
		s.Output = s.Output || dataEndpoint(alt).Address&usb.In == 0
	}
	if len(s.Formats) == 0 {
		return nil, errs
	}
	return []any{s}, nil
}

// dataEndpoint is the one for samples, the other one gives feedback.
func dataEndpoint(alt *usb.Interface) *usb.Endpoint {
	for _, e := range alt.Endpoints {
		if e.Address&usb.In == 0 {
			return e
		}
	}
	return alt.Endpoints[0]
}

var usualRates = []int{8000, 11025, 16000, 22050, 24000, 32000, 44100, 48000, 88200, 96000, 176400, 192000, 352800, 384000}

func between(low, high int) []int {
	if low == high {
		return []int{low}
	}
	return slices.DeleteFunc(slices.Clone(usualRates), func(r int) bool { return r < low || r > high })
}

// parse returns the format of an alternate setting and its sample rates.
func (s *Stream) parse(alt *usb.Interface) (f Format, rates []int, err error) {
	f.alt = alt
	link := uint8(0)
	rate := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	for _, b := range usb.Descriptors(alt.Extra) {
		switch two := alt.Protocol == 0x20; {
		case b[1] != csIface:
		case two && b[2] == 1 && len(b) >= 11: // general
			link, f.Channels = b[3], int(b[10])
		case two && b[2] == 2 && len(b) >= 6 && b[3] == 1: // format type I
			f.Size, f.Bits = int(b[4]), int(b[5])
		case !two && b[2] == 2 && len(b) >= 8 && b[3] == 1:
			f.Channels, f.Size, f.Bits = int(b[4]), int(b[5]), int(b[6])
			if b[7] == 0 && len(b) >= 14 {
				rates = between(rate(b[8:]), rate(b[11:]))
			}
			for n := 8; n+3 <= len(b) && b[7] > 0; n += 3 {
				rates = append(rates, rate(b[n:]))
			}
		}
	}
	if f.Channels == 0 || f.Size == 0 {
		return f, nil, nil // compressed
	}
	if alt.Protocol == 0x20 {
		f.clock = s.clock(link)
		var b [2 + 12*32]byte // GET RANGE of the clock's sampling frequency
		n, err := s.Device.Control(usb.In|usb.Class|usb.ToInterface, 2, 0x100, uint16(f.clock)<<8|uint16(s.controls().Number), b[:])
		if err != nil {
			return f, nil, fmt.Errorf("audio: sample rates: %w", err)
		}
		for r := b[2:max(n, 2)]; len(r) >= 12; r = r[12:] {
			rates = append(rates, between(int(binary.LittleEndian.Uint32(r)), int(binary.LittleEndian.Uint32(r[4:])))...)
		}
	}
	return f, rates, nil
}

// controls returns the audio control interface before the streaming one.
func (s *Stream) controls() *usb.Interface {
	control := s.Interface
	for _, i := range s.Device.Interfaces {
		if i.Class == 1 && i.SubClass == 1 && i.Number <= s.Number {
			control = i
		}
	}
	return control
}

// clock follows a terminal to its clock source (class 2).
func (s *Stream) clock(id uint8) uint8 {
	units := usb.Descriptors(s.controls().Extra)
	for range units {
		for _, b := range units {
			if len(b) < 8 || b[1] != csIface || b[3] != id {
				continue
			}
			switch {
			case b[2] == 2: // input terminal
				id = b[7]
			case b[2] == 3 && len(b) >= 9: // output terminal
				id = b[8]
			case b[2] == 0xb: // selector: its first input
				id = b[5]
			case b[2] == 0xc: // multiplier
				id = b[4]
			}
			break
		}
	}
	return id
}

// Start sets the stream's format, one of Formats, and starts it.
func (s *Stream) Start(f Format) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.alt == nil {
		return errors.New("audio: not one of the stream's formats")
	}
	e, d := dataEndpoint(f.alt), s.Device
	two := f.alt.Protocol == 0x20
	rate := binary.LittleEndian.AppendUint32(nil, uint32(f.Rate))
	if two {
		if _, err := d.Control(usb.Class|usb.ToInterface, setCur, 0x100, uint16(f.clock)<<8|uint16(s.controls().Number), rate); err != nil {
			return fmt.Errorf("audio: %d Hz: %w", f.Rate, err)
		}
	}
	if err := f.alt.Select(); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	for _, b := range usb.Descriptors(e.Extra) {
		if !two && b[1] == csEP && len(b) >= 4 && b[3]&1 != 0 { // the rate can be set
			if _, err := d.Control(usb.Class|usb.ToEndpoint, setCur, 0x100, uint16(e.Address), rate[:3]); err != nil {
				return fmt.Errorf("audio: %d Hz: %w", f.Rate, err)
			}
		}
	}
	for _, b := range usb.Descriptors(s.controls().Extra) {
		if b[1] == csIface && b[2] == 6 && len(b) >= 4 { // feature unit: mute off, if it can
			off := make([]byte, 1)
			d.Control(usb.Class|usb.ToInterface, setCur, 0x100, uint16(b[3])<<8|uint16(s.controls().Number), off)
		}
	}
	s.data, s.frame, s.buf, s.fraction = e, f.Channels*f.Size, nil, 0
	s.step.Store(uint32(uint64(f.Rate) << 16 * uint64(e.Interval()) / uint64(time.Second)))
	for _, fb := range f.alt.Endpoints {
		if s.Output && fb != e && fb.Type == usb.Isochronous && fb.Address&usb.In != 0 {
			go s.follow(fb, e)
		}
	}
	return nil
}

// follow takes the number of samples that the device's own clock asks for.
func (s *Stream) follow(feedback, data *usb.Endpoint) {
	b := make([]byte, 4)
	for {
		n, err := feedback.Read(b)
		if err != nil {
			return
		}
		if step := fixedPoint(b[:n], data.Interval()); step > 0 {
			s.step.Store(step)
		}
	}
}

// fixedPoint converts feedback, samples per millisecond in 10.14 or per 125 µs
// in 16.16 fixed point, to samples per packet.
func fixedPoint(b []byte, interval time.Duration) uint32 {
	switch len(b) {
	case 3:
		return (uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16) << 2 * uint32(interval/time.Millisecond)
	case 4:
		return binary.LittleEndian.Uint32(b) * uint32(interval/(125*time.Microsecond))
	}
	return 0
}

// packet returns the size of the next packet.
func (s *Stream) packet() int {
	s.fraction += s.step.Load()
	n := int(s.fraction>>16) * s.frame
	s.fraction &= 0xffff
	return n
}

var errStopped = errors.New("audio: stream is not started")

// Write plays samples. It returns when all but the last few milliseconds were
// played.
func (s *Stream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil || !s.Output {
		return 0, errStopped
	}
	s.buf = append(s.buf, p...)
	for {
		before := s.fraction
		n := s.packet()
		if n > len(s.buf) { // later
			s.fraction = before
			return len(p), nil
		}
		if _, err := s.data.Write(s.buf[:n]); err != nil {
			return 0, fmt.Errorf("audio: %w", err)
		}
		s.buf = s.buf[n:]
	}
}

// Read waits for recorded samples.
func (s *Stream) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil || s.Output {
		return 0, errStopped
	}
	for len(s.buf) == 0 && len(p) > 0 {
		b := make([]byte, 3*1024)
		n, err := s.data.Read(b)
		if err != nil {
			return 0, fmt.Errorf("audio: %w", err)
		}
		s.buf = b[:n]
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

// Stop ends the stream after what was written is played.
func (s *Stream) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		return nil
	}
	if s.Output {
		s.data.Write(s.buf)
		s.data.Flush()
		time.Sleep(20 * time.Millisecond) // the device's own buffer
	}
	s.data = nil
	return s.Select() // the setting without endpoints
}

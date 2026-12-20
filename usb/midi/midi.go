// Package midi drives USB MIDI devices: keyboards, synthesizers, interfaces.
// Importing it makes them appear in usb.Device.Functions, as a *Port.
package midi

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func init() { usb.Register(1, open) }

// Port is a MIDI device. Each of its sockets has a cable number, from 0.
type Port struct {
	*usb.Interface

	in     io.Reader
	out    io.Writer
	mu     sync.Mutex
	buf    []byte
	events []byte     // received, four bytes each
	sysex  [16][]byte // unfinished, by cable
}

func open(i *usb.Interface) ([]any, error) {
	if i.SubClass != 3 {
		return nil, nil
	}
	p := &Port{Interface: i}
	for _, e := range i.Endpoints {
		if e.Address&usb.In != 0 {
			p.in, p.buf = e, make([]byte, e.MaxPacket)
		} else {
			p.out = e
		}
	}
	return []any{p}, nil
}

// Receive waits for a message: a status byte and its data, or a complete
// system exclusive message.
func (p *Port) Receive() (cable int, message []byte, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in == nil {
		return 0, nil, errors.ErrUnsupported
	}
	for {
		for len(p.events) >= 4 {
			e := p.events[:4]
			p.events = p.events[4:]
			if m := p.decode(e); m != nil {
				return int(e[0] >> 4), m, nil
			}
		}
		n, err := p.in.Read(p.buf)
		if err != nil {
			return 0, nil, fmt.Errorf("midi: %w", err)
		}
		p.events = p.buf[:n]
	}
}

// decode returns the message that an event completes, if any. The event's
// first byte is the cable and a code for its kind.
func (p *Port) decode(e []byte) []byte {
	cable, code := e[0]>>4, e[0]&15
	m := append([]byte(nil), e[1:1+[16]int{0, 0, 2, 3, 3, 1, 2, 3, 3, 3, 3, 3, 2, 2, 3, 1}[code]]...)
	switch {
	case len(m) == 0:
		return nil
	case code < 4 || code > 7 || code == 5 && m[0] >= 0xf0 && m[0] != 0xf7:
		return m
	}
	p.sysex[cable] = append(p.sysex[cable], m...)
	if code == 4 {
		if len(p.sysex[cable]) > 1<<20 { // without an end
			p.sysex[cable] = nil
		}
		return nil
	}
	m, p.sysex[cable] = p.sysex[cable], nil
	return m
}

// Send sends one message, with its status byte.
func (p *Port) Send(cable int, message []byte) error {
	events, err := encode(cable, message)
	if err == nil && p.out == nil {
		err = errors.ErrUnsupported
	}
	if err == nil {
		_, err = p.out.Write(events)
	}
	if err != nil {
		return fmt.Errorf("midi: %w", err)
	}
	return nil
}

func encode(cable int, m []byte) ([]byte, error) {
	if cable < 0 || cable > 15 || len(m) == 0 {
		return nil, errors.New("bad cable or empty message")
	}
	head, status := byte(cable<<4), m[0]
	if status == 0xf0 {
		if m[len(m)-1] != 0xf7 {
			return nil, errors.New("system exclusive message without an end")
		}
		var events []byte
		for len(m) > 3 {
			events = append(events, head|4, m[0], m[1], m[2])
			m = m[3:]
		}
		last := [4]byte{head | byte(4+len(m))}
		copy(last[1:], m)
		return append(events, last[:]...), nil
	}
	code, size := status>>4, 3
	switch {
	case status < 0x80 || status == 0xf7:
		return nil, errors.New("message without a status byte")
	case status >= 0xf8:
		size = 1
	case status == 0xf1 || status == 0xf3:
		code, size = 2, 2
	case status == 0xf2:
		code = 3
	case status >= 0xf4:
		code, size = 5, 1
	case code == 0xc || code == 0xd:
		size = 2
	}
	if len(m) != size {
		return nil, fmt.Errorf("message %#x needs %d bytes, not %d", status, size, len(m))
	}
	e := make([]byte, 4)
	e[0] = head | code
	copy(e[1:], m)
	return e, nil
}

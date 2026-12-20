// Package serial drives serial adapters: devices of the Communications Device
// Class (CDC-ACM), as most microcontroller boards are, and FTDI's chips.
// Importing it makes them appear in usb.Device.Functions, as a *Port.
package serial

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func init() {
	usb.Register(2, openCDC)
	usb.Register(0xff, openFTDI)
}

// Port is a serial port, an io.ReadWriter. It starts with 115200 baud, 8 data
// bits, no parity, one stop bit, DTR and RTS on.
type Port struct {
	*usb.Interface

	in, out *usb.Endpoint
	setBaud func(baud int) error
	header  int // bytes of status before the data of a packet

	mu   sync.Mutex
	buf  []byte
	rest []byte
}

func open(p *Port, data *usb.Interface) ([]any, error) {
	for _, e := range data.Endpoints {
		if e.Type == usb.Bulk && e.Address&usb.In != 0 {
			p.in, p.buf = e, make([]byte, e.MaxPacket)
		} else if e.Type == usb.Bulk {
			p.out = e
		}
	}
	if p.in == nil || p.out == nil {
		return nil, errors.New("serial: no endpoints")
	}
	if err := p.SetBaud(115200); err != nil {
		return nil, err
	}
	return []any{p}, nil
}

// SetBaud changes the speed.
func (p *Port) SetBaud(baud int) error {
	if err := p.setBaud(baud); err != nil {
		return fmt.Errorf("serial: %d baud: %w", baud, err)
	}
	return nil
}

// Read waits for data.
func (p *Port) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.rest) == 0 && len(b) > 0 {
		n, err := p.in.Read(p.buf) // one packet: more would wait for more
		if err != nil {
			return 0, fmt.Errorf("serial: %w", err)
		}
		p.rest = p.buf[min(p.header, n):n]
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

// Write sends b.
func (p *Port) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n, err := p.out.Write(b)
	if err == nil && n%p.out.MaxPacket == 0 { // an empty packet ends the transfer
		_, err = p.out.Write(nil)
	}
	if err != nil {
		return n, fmt.Errorf("serial: %w", err)
	}
	return n, nil
}

func openCDC(i *usb.Interface) ([]any, error) {
	if i.SubClass != 2 { // Abstract Control Model
		return nil, nil
	}
	number := i.Number + 1 // of the data interface, if no union descriptor tells
	for _, b := range usb.Descriptors(i.Extra) {
		if b[1] == 0x24 && b[2] == 6 && len(b) >= 5 {
			number = b[4]
		}
	}
	p := &Port{Interface: i}
	p.setBaud = func(baud int) error {
		line := append(binary.LittleEndian.AppendUint32(nil, uint32(baud)), 0, 0, 8)
		_, err := i.Device.Control(usb.Class|usb.ToInterface, 0x20, 0, uint16(i.Number), line) // SET_LINE_CODING
		if errors.Is(err, usb.ErrStall) {                                                      // optional, devices without a real line have no speed
			err = nil
		}
		return err
	}
	for _, data := range i.Device.Interfaces {
		if data.Number == number && len(data.Endpoints) >= 2 {
			if data.Alternate != 0 {
				if err := data.Select(); err != nil {
					return nil, err
				}
			}
			i.Device.Control(usb.Class|usb.ToInterface, 0x22, 3, uint16(i.Number), nil) // SET_CONTROL_LINE_STATE
			return open(p, data)
		}
	}
	return nil, errors.New("serial: no data interface")
}

func openFTDI(i *usb.Interface) ([]any, error) {
	if i.Device.Vendor != 0x0403 {
		return nil, nil
	}
	port := uint16(0)
	switch i.Device.Release >> 8 {
	case 5, 7, 8: // chips with several ports
		port = uint16(i.Number) + 1
	}
	request := func(request uint8, value, index uint16) error {
		_, err := i.Device.Control(usb.Vendor, request, value, index, nil)
		return err
	}
	p := &Port{Interface: i, header: 2}
	p.setBaud = func(baud int) error {
		value, index, err := ftdiDivisor(baud)
		if err != nil {
			return err
		}
		if port != 0 {
			index = index<<8 | port
		}
		return request(3, value, index)
	}
	err := errors.Join(
		request(0, 0, port),      // reset
		request(4, 8, port),      // 8N1
		request(1, 0x0303, port)) // DTR and RTS on
	if err != nil {
		return nil, fmt.Errorf("serial: %w", err)
	}
	return open(p, i)
}

// ftdiDivisor encodes the divisor of the chip's 3 MHz clock, in eighths.
func ftdiDivisor(baud int) (value, index uint16, err error) {
	if baud < 184 || baud > 3000000 {
		return 0, 0, errors.New("not possible")
	}
	d := (24000000 + baud/2) / baud
	code := uint32(d>>3) | [8]uint32{0, 3, 2, 4, 1, 5, 6, 7}[d&7]<<14
	switch {
	case d < 12: // 3 MHz
		code = 0
	case d < 16: // 2 MHz
		code = 1
	}
	return uint16(code), uint16(code >> 16), nil
}

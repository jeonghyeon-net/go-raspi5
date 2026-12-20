package usb

import (
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

// Descriptor types.
const (
	descDevice    = 1
	descConfig    = 2
	descString    = 3
	descInterface = 4
	descEndpoint  = 5
	descHub       = 0x29
	descSSHub     = 0x2a
	descCompanion = 0x30
)

var errDescriptor = errors.New("usb: bad descriptor")

// parseConfig returns the interfaces of a configuration descriptor, each
// alternate setting on its own.
func parseConfig(b []byte) ([]*Interface, error) {
	var all []*Interface
	var i *Interface
	var e *Endpoint
	for len(b) > 0 {
		if len(b) < 2 || b[0] < 2 || int(b[0]) > len(b) {
			return nil, errDescriptor
		}
		d := b[:b[0]]
		b = b[b[0]:]
		switch {
		case d[1] == descInterface && len(d) >= 9:
			i = &Interface{Number: d[2], Alternate: d[3], Class: d[5], SubClass: d[6], Protocol: d[7]}
			e = nil
			all = append(all, i)
		case d[1] == descEndpoint && len(d) >= 7 && i != nil:
			size := int(binary.LittleEndian.Uint16(d[4:]))
			e = &Endpoint{Address: d[2], Type: Type(d[3] & 3), MaxPacket: size & 0x7ff, burst: size >> 11 & 3, interval: d[6]}
			if e.MaxPacket == 0 || d[2]&15 == 0 {
				return nil, errDescriptor
			}
			i.Endpoints = append(i.Endpoints, e)
		case d[1] == descCompanion && len(d) >= 6 && e != nil:
			e.burst = int(d[2])
			if e.Type == Isochronous {
				e.mult = int(d[3] & 3)
			}
		case e != nil:
			e.Extra = append(e.Extra, d...)
		case i != nil:
			i.Extra = append(i.Extra, d...)
		}
	}
	return all, nil
}

// Descriptors splits class-specific descriptors, such as Interface.Extra.
func Descriptors(b []byte) [][]byte {
	var all [][]byte
	for len(b) >= 3 && b[0] >= 3 && int(b[0]) <= len(b) {
		all = append(all, b[:b[0]])
		b = b[b[0]:]
	}
	return all
}

// descriptor reads up to size and at least least bytes of a descriptor.
func (d *Device) descriptor(kind, index uint8, lang uint16, size, least int) ([]byte, error) {
	b := make([]byte, size)
	n, err := d.Control(In, 6, uint16(kind)<<8|uint16(index), lang, b)
	if err == nil && (n < least || b[1] != kind) {
		err = errDescriptor
	}
	return b[:n], err
}

// text returns a string descriptor in the device's first language.
func (d *Device) text(index uint8) string {
	if index == 0 {
		return ""
	}
	if d.lang == 0 {
		b, err := d.descriptor(descString, 0, 0, 255, 4)
		if err != nil {
			return ""
		}
		d.lang = binary.LittleEndian.Uint16(b[2:])
	}
	b, err := d.descriptor(descString, index, d.lang, 255, 2)
	if err != nil {
		return ""
	}
	u := make([]uint16, 0, 127)
	for b = b[2:]; len(b) >= 2; b = b[2:] {
		u = append(u, binary.LittleEndian.Uint16(b))
	}
	return string(utf16.Decode(u))
}

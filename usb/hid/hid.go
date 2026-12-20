// Package hid reads keyboards, mice, tablets and game controllers. Importing
// it makes them appear in usb.Device.Functions, as a *Keyboard or a *Device.
package hid

import (
	"errors"
	"fmt"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func init() { usb.Register(3, open) }

// Device is an input device.
type Device struct {
	*usb.Interface
	Kind Usage // such as Mouse or Gamepad

	in     *usb.Endpoint
	mu     sync.Mutex
	layout layout
	events []Event
}

// Keyboard is a Device whose Read returns the text typed.
type Keyboard struct {
	*Device
	typist
}

func open(i *usb.Interface) ([]any, error) {
	d := &Device{Interface: i}
	for _, e := range i.Endpoints {
		if e.Address&usb.In != 0 {
			d.in = e
		}
	}
	size := 0
	for _, b := range usb.Descriptors(i.Extra) {
		if b[1] == 0x21 && len(b) >= 9 { // HID descriptor
			size = int(b[7]) | int(b[8])<<8
		}
	}
	if d.in == nil || size == 0 {
		return nil, errors.New("hid: no endpoint or no report descriptor")
	}
	b := make([]byte, size)
	n, err := i.Device.Control(usb.In|usb.ToInterface, 6, 0x2200, uint16(i.Number), b)
	if err != nil {
		return nil, fmt.Errorf("hid: report descriptor: %w", err)
	}
	d.layout = parse(b[:n])
	d.Kind = d.layout.kind
	// reports only on changes; devices may refuse
	i.Device.Control(usb.Class|usb.ToInterface, 10, 0, uint16(i.Number), nil)
	if d.Kind == Keys {
		return []any{&Keyboard{Device: d}}, nil
	}
	return []any{d}, nil
}

// Next waits for the next event.
func (d *Device) Next() (Event, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(d.events) == 0 {
		b := make([]byte, max(d.layout.size, 1))
		n, err := d.in.Read(b)
		if err != nil {
			return Event{}, fmt.Errorf("hid: %w", err)
		}
		d.events = d.layout.decode(b[:n])
	}
	e := d.events[0]
	d.events = d.events[1:]
	return e, nil
}

// Read waits for keys and returns their characters on a US keyboard. It takes
// the events that Next would return.
func (k *Keyboard) Read(p []byte) (int, error) {
	for len(k.text) == 0 && len(p) > 0 {
		e, err := k.Next()
		if err != nil {
			return 0, err
		}
		if leds := k.leds; k.typed(e) != leds {
			// SET_REPORT, output report 0
			k.Device.Device.Control(usb.Class|usb.ToInterface, 9, 0x200, uint16(k.Number), []byte{k.leds})
		}
	}
	n := copy(p, k.text)
	k.text = k.text[n:]
	return n, nil
}

// Package usb runs the four USB ports. Devices arrive on a channel as they
// are plugged in, also behind hubs:
//
//	devices, err := usb.Open()
//	for d := range devices {
//		fmt.Println(d)
//		for _, f := range d.Functions {
//			switch f := f.(type) {
//			case *storage.Disk: // an io.ReaderAt and io.WriterAt
//			case *hid.Keyboard: // an io.Reader of the text typed
//			}
//		}
//	}
//
// A program imports the class drivers it wants, usb/hid, usb/storage,
// usb/serial, usb/midi and usb/audio. Devices without one are used through
// Control and their Endpoints.
package usb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Speed is the speed of a device's connection.
type Speed uint8

const (
	Full  Speed = iota + 1 // 12 Mbit/s
	Low                    // 1.5 Mbit/s
	High                   // 480 Mbit/s
	Super                  // 5 Gbit/s
)

func (s Speed) String() string {
	if s >= Full && s <= Super {
		return [...]string{"full", "low", "high", "super"}[s-1] + " speed"
	}
	return "unknown speed"
}

// Device is a connected device.
type Device struct {
	Path                      string // controller, its port and the ports of hubs, like "0-1.4"
	Speed                     Speed
	Vendor, Product, Release  uint16
	Class, SubClass, Protocol uint8
	Manufacturer, Name        string
	Serial                    string
	Interfaces                []*Interface
	Functions                 []any // what the class drivers made of the interfaces
	Err                       error // what went wrong when the device was set up

	c       *controller
	parent  *Device   // the hub, nil at a root port
	port    int       // on parent
	root    int       // root port
	route   uint32    // ports of the hubs, 4 bits each
	depth   int       // number of hubs
	tt, mtt uint32    // slot and port of the hub that translates for a slower device
	hubInfo [3]uint32 // slot context bits if this is a hub

	selecting sync.Mutex

	mu     sync.Mutex // for contexts
	slot   uint32
	out    mem           // device context, written by the controller
	in     mem           // input context
	active [32]*Endpoint // configured endpoints by context index; c.mu
	ep0    *Endpoint
	config uint8
	lang   uint16
	gone   chan struct{}
	up     chan struct{} // closed after set-up, successful or not
}

// Interface is one alternate setting of one function of a device.
type Interface struct {
	Device                    *Device
	Number, Alternate         uint8
	Class, SubClass, Protocol uint8
	Endpoints                 []*Endpoint
	Extra                     []byte // class-specific descriptors
}

func (d *Device) String() string {
	return fmt.Sprintf("%s: %04x:%04x %s %s (%v)", d.Path, d.Vendor, d.Product, d.Manufacturer, d.Name, d.Speed)
}

// Gone is closed when the device is unplugged.
func (d *Device) Gone() <-chan struct{} { return d.gone }

func (d *Device) isGone() bool {
	select {
	case <-d.gone:
		return true
	case <-d.c.dead:
		return true
	default:
		return false
	}
}

// Request types for Control: direction, kind and recipient.
const (
	In          = 0x80
	Class       = 0x20
	Vendor      = 0x40
	ToInterface = 1
	ToEndpoint  = 2
)

const (
	bufferSize     = 256 << 10 // longest bulk transfer
	controlTimeout = 5 * time.Second
)

// Control makes a control transfer. With In in requestType it fills data and
// returns how much the device sent, else it sends data.
func (d *Device) Control(requestType, request uint8, value, index uint16, data []byte) (int, error) {
	e := d.ep0
	if e == nil { // Err says why
		return 0, ErrGone
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(data) > 0xffff {
		return 0, errors.New("usb: control transfer too long")
	}
	var setup [8]byte
	setup[0], setup[1] = requestType, request
	binary.LittleEndian.PutUint16(setup[2:], value)
	binary.LittleEndian.PutUint16(setup[4:], index)
	binary.LittleEndian.PutUint16(setup[6:], uint16(len(data)))
	td := []trb{{binary.LittleEndian.Uint64(setup[:]), 8, trbSetup<<10 | trbIDT}}
	status := trb{control: trbStatus<<10 | trbIOC | trbIn}
	if len(data) > 0 {
		if err := e.grow(len(data)); err != nil {
			return 0, err
		}
		t := trb{e.buf.addr, uint32(len(data)), trbData << 10}
		if requestType&In != 0 {
			td[0].control |= 3 << 16
			t.control |= trbIn | trbISP
			status.control &^= trbIn
		} else {
			copy(e.buf.b, data)
			td[0].control |= 2 << 16
		}
		td = append(td, t)
	}
	err := e.start(append(td, status))
	if err != nil {
		return 0, err
	}
	n := len(data)
	for {
		ev, err := e.event(controlTimeout)
		if err == nil && ev.code() != success && ev.code() != shortPacket {
			err = ev.code()
		}
		if err != nil {
			e.reset()
			return 0, fmt.Errorf("request %#x %#x: %w", requestType, request, err)
		}
		if i := e.index(ev); i == 1 && len(td) == 2 {
			n -= int(ev.status & 0xffffff)
		} else if i == len(td) {
			break
		}
	}
	if requestType&In != 0 {
		copy(data, e.buf.b[:n])
	}
	return n, nil
}

// driver opens an interface and returns its functions, nil if it does not
// know the device.
type driver struct {
	class uint8
	open  func(*Interface) ([]any, error)
}

var drivers []driver

// Register makes open handle the interfaces of a class, from an init function.
// It returns what Device.Functions gets.
func Register(class uint8, open func(*Interface) ([]any, error)) {
	drivers = append(drivers, driver{class, open})
}

// Package bluetooth runs the Raspberry Pi 5's Bluetooth chip. An Adapter can
// scan, advertise services that phones read, write and subscribe to, and
// connect to other devices' services:
//
//	a, err := bluetooth.Open(bluetooth.Config{Name: "Amplifier"})
//	volume := &bluetooth.Characteristic{
//		UUID:    bluetooth.MustUUID("7a1f0002-5b0c-4d4e-9a57-3f1c2b6d8e90"),
//		Flags:   bluetooth.Read | bluetooth.Write | bluetooth.Notify,
//		OnWrite: func(v []byte) error { return setVolume(v) },
//	}
//	err = a.AddService(service, volume)
//	err = a.Advertise(bluetooth.Advertisement{Services: []bluetooth.UUID{service}})
//
// That is Bluetooth LE. Classic gives access to the other kind of Bluetooth, and
// package audio plays to headphones and receives a phone's music with it. Both
// kinds work at the same time.
//
// The protocols are those of tinygo.org/x/bluetooth.
//
// Bluetooth LE connections are not encrypted: the library has no LE pairing.
package bluetooth

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/classic"
	"tinygo.org/x/bluetooth/classic/hcihost"
	"tinygo.org/x/bluetooth/hci"
)

// UUID names a service or a characteristic.
type UUID = ble.UUID

// Address is a device's address. Random ones change from time to time.
type Address = ble.MACAddress

// UUID16 returns a UUID assigned by the Bluetooth SIG, such as 0x180f.
func UUID16(n uint16) UUID { return ble.New16BitUUID(n) }

// MustUUID parses a UUID like 7a1f0001-5b0c-4d4e-9a57-3f1c2b6d8e90 and panics
// if it is none.
func MustUUID(s string) UUID {
	u, err := ble.ParseUUID(s)
	if err != nil {
		panic(fmt.Sprintf("bluetooth: UUID %q: %v", s, err))
	}
	return u
}

// Config is what Open needs to know. The zero value works.
type Config struct {
	// Name is what other devices show, "Raspberry Pi" if empty.
	Name string

	// Firmware is the content of BCM4345C0.hcd, the manufacturer's update for
	// the program in the chip's ROM, which is used without it. The file is in
	// https://github.com/RPi-Distro/bluez-firmware.
	Firmware []byte

	// Address replaces the address all chips start with. The default is the
	// one the board got in the factory.
	Address ble.MAC
}

// Adapter is the Bluetooth chip. Its methods may be called from any goroutine.
type Adapter struct {
	// Chip is the chip's name and firmware version.
	Chip string

	// HCI is the link to the chip.
	HCI *hci.HCI

	att  *hci.ATT
	name string

	scanMu    sync.Mutex
	reports   chan hci.AdvertisementReport
	connectMu sync.Mutex
	connected chan *Device // the result of the pending Connect

	mu          sync.Mutex
	advertising bool
	dialing     bool
	devices     map[uint16]*Device
	services    []hci.Service
	chars       map[uint16]*Characteristic // by the handle of their CCCD
	commands    map[uint16]*Characteristic // with WriteCommand, by the handle of their value
	onConnect   func(*Device)
}

func newAdapter(p port, cfg Config) (*Adapter, error) {
	a := &Adapter{
		name:      cfg.Name,
		reports:   make(chan hci.AdvertisementReport, 64),
		connected: make(chan *Device, 1),
		devices:   map[uint16]*Device{},
		chars:     map[uint16]*Characteristic{},
		commands:  map[uint16]*Characteristic{},
	}
	if a.name == "" {
		a.name = "Raspberry Pi"
	}
	t := newTransport(p, a.filter)
	stack := hci.NewStack(t)
	a.HCI, a.att = stack.HCI, stack.ATT
	go t.receive()
	if err := a.start(p, cfg); err != nil {
		return nil, err
	}
	if err := errors.Join(
		a.HCI.SetEventMask(0x3fffffffffffffff),
		a.HCI.SetLEEventMask(hci.DefaultLEEventMask),
		a.HCI.ReadLEBufferSize(),
	); err != nil {
		return nil, err
	}
	err := a.AddService(UUID16(0x1800), // generic access
		&Characteristic{UUID: UUID16(0x2a00), Flags: Read, value: []byte(a.name)},
		&Characteristic{UUID: UUID16(0x2a01), Flags: Read, value: []byte{0, 0}}) // appearance: unknown
	if err != nil {
		return nil, err
	}
	go a.events(t.wake)
	go a.notifications()
	return a, nil
}

// Classic returns the Bluetooth Classic side, which finds, pairs and connects
// devices once its Init was called. Call Classic once. It keeps the keys of
// paired devices in keys: classic.MemKeys{} forgets them at power-off, a type of
// yours with the same three methods can store them, for example with package kv.
func (a *Adapter) Classic(keys classic.KeyStore) *hcihost.Host {
	h := hcihost.New(a.HCI, keys)
	h.Name = a.name
	return h
}

// events has hci handle the packets that came and looks at the results.
func (a *Adapter) events(wake <-chan struct{}) {
	for range wake {
		a.HCI.Poll()
		for r := (hci.AdvertisementReport{}); a.HCI.NextAdvertisement(&r); {
			select {
			case a.reports <- r:
			default: // nobody scans
			}
		}
		for {
			e, ok := a.HCI.NextConnectionEvent()
			if !ok {
				break
			}
			if e.Disconnected {
				a.closed(e.Handle, ble.DisconnectReason(e.Reason))
			} else {
				a.opened(e.ConnectionComplete)
			}
		}
	}
}

const central = 0 // our role in connections that Connect made

func (a *Adapter) opened(e hci.ConnectionComplete) {
	d := &Device{Address: ble.NewMACAddress(e.Address, e.AddressType&1 != 0),
		a: a, conn: e.Handle, done: make(chan struct{}), subs: map[uint16]func([]byte){}}
	a.mu.Lock()
	if e.Status == 0 {
		a.devices[e.Handle] = d
	}
	mine, dialing, on, f := e.Status != 0 || e.Role == central, a.dialing, a.advertising, a.onConnect
	if mine {
		a.dialing = false
	}
	a.mu.Unlock()
	switch {
	case !mine:
		go a.faster(e.Handle)
		if f != nil {
			go f(d)
		}
	case !dialing:
		// a connection that nobody waits for any more
		if e.Status == 0 {
			a.HCI.Disconnect(e.Handle)
		}
	case e.Status != 0:
		a.connected <- nil
	default:
		a.connected <- d
	}
	// hci stops advertising for every connection
	if mine && e.Status == 0 && on {
		a.HCI.LESetAdvertiseEnable(true)
	}
}

// faster asks the device that connected to us, which sets the interval of the
// connection, for 15 ms, the shortest that phones of Apple accept.
func (a *Adapter) faster(conn uint16) {
	const request, interval, timeout = 0x12, 12, 500 // units of 1.25 ms and 10 ms
	p := []byte{request, 1, 8, 0}
	for _, v := range []uint16{interval, interval, 0, timeout} {
		p = binary.LittleEndian.AppendUint16(p, v)
	}
	a.HCI.SendACLPacket(conn, hci.CIDSignaling, p)
}

func (a *Adapter) closed(conn uint16, reason ble.DisconnectReason) {
	a.mu.Lock()
	d, on := a.devices[conn], a.advertising
	delete(a.devices, conn)
	if len(a.devices) == 0 {
		for _, c := range a.chars {
			c.subscribe(0)
		}
	}
	a.mu.Unlock()
	if d != nil {
		d.reason = reason
		close(d.done)
	}
	// hci starts advertising after every connection
	if !on {
		a.HCI.LESetAdvertiseEnable(false)
	}
}

// OnConnect has f called, on its own goroutine, when a device connects to us.
// Device.Done tells when it leaves.
func (a *Adapter) OnConnect(f func(*Device)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onConnect = f
}

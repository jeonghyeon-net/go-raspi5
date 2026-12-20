package usb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	classHub = 9
	hubMTT   = 1 << 25 // slot context: the hub has a translator per port
)

// portStatus is the state of a hub's port.
type portStatus struct {
	connected, enabled, resetting bool
	changed                       bool // connected or disconnected since the last ack
	stuck                         bool // a SuperSpeed link that only a warm reset revives
	speed                         Speed
}

// A hub is the root hub or a hub device.
type hub interface {
	wait() error                                   // for a change at any port
	status(port int, ack bool) (portStatus, error) // ack forgets the changes
	reset(port int, warm bool) error
}

// watch attaches and detaches the devices at a hub's ports until it is gone.
func (c *controller) watch(h hub, parent *Device, ports int) {
	devices := make([]*Device, ports+1)
	for {
		for p := 1; p <= ports; p++ {
			s, err := h.status(p, true)
			if err != nil {
				continue
			}
			if s.stuck {
				h.reset(p, true)
			}
			d := devices[p]
			if d != nil && (s.changed || !s.connected || !s.enabled && d.works()) {
				d.detach()
				d = nil
			}
			if d == nil && s.connected {
				d = c.attach(h, parent, p)
			}
			devices[p] = d
		}
		if h.wait() != nil {
			for _, d := range devices {
				if d != nil {
					d.detach()
				}
			}
			return
		}
	}
}

// works returns whether the device was set up.
func (d *Device) works() bool {
	select {
	case <-d.up:
		return d.Err == nil
	default:
		return false
	}
}

// resetPort resets the device's port and returns its speed.
func (d *Device) resetPort(h hub) (Speed, error) {
	s, err := h.status(d.port, false)
	if err != nil {
		return 0, err
	}
	if s.speed < Super || !s.enabled { // a SuperSpeed link trains by itself
		if err := h.reset(d.port, false); err != nil {
			return 0, err
		}
	}
	for range 50 {
		if err := d.sleep(10 * time.Millisecond); err != nil {
			return 0, err
		}
		if s, err = h.status(d.port, false); err != nil {
			return 0, err
		}
		if s.enabled && !s.resetting {
			return s.speed, d.sleep(10 * time.Millisecond) // recovery time
		}
	}
	return 0, errors.New("port does not become enabled")
}

// root is the controller's own hub.
type root struct{ c *controller }

func (r *root) port(n int) uint32 { return r.c.op + portsc + uint32(n-1)*16 }

// What a write to PORTSC must keep: power, indicator and wake-up bits.
const portKeep = 1<<9 | 3<<14 | 7<<25

func (r *root) wait() error {
	select {
	case <-r.c.portEvent:
		return nil
	case <-r.c.dead:
		return ErrGone
	}
}

func (r *root) status(port int, ack bool) (portStatus, error) {
	v := r.c.w.Read(r.port(port))
	if ack {
		power := uint32(1 << 9)
		if v>>3&1 != 0 { // overcurrent
			power = 0
		}
		r.c.w.Write(r.port(port), v&(portKeep|0x7f<<17)|power)
	}
	link := v >> 5 & 15
	return portStatus{
		connected: v&1 != 0,
		enabled:   v>>1&1 != 0,
		resetting: v>>4&1 != 0,
		changed:   v>>17&1 != 0,
		stuck:     r.c.usb3>>port&1 != 0 && (link == 6 || link == 10), // inactive, compliance
		speed:     Speed(v >> 10 & 15),
	}, nil
}

func (r *root) reset(port int, warm bool) error {
	bit := uint32(1 << 4)
	if warm {
		bit = 1 << 31
	}
	r.c.w.Write(r.port(port), r.c.w.Read(r.port(port))&portKeep|bit)
	return nil
}

// external is a hub device.
type external struct {
	*Device
	changes *Endpoint
}

// Hub requests and port features.
const (
	portReset     = 4
	portPower     = 8
	portWarmReset = 28
	toPort        = Class | 3
)

// openHub makes the device a hub and watches its ports.
func (d *Device) openHub() error {
	kind := uint8(descHub)
	if d.Speed >= Super {
		kind = descSSHub
		if _, err := d.Control(Class, 12, uint16(d.depth), 0, nil); err != nil { // SET_HUB_DEPTH
			return err
		}
	}
	var b [12]byte
	n, err := d.Control(In|Class, 6, uint16(kind)<<8, 0, b[:])
	if err != nil {
		return err
	}
	if n < 7 || len(d.Interfaces) == 0 {
		return errDescriptor
	}
	i, ports := d.Interfaces[0], int(b[2])
	d.hubInfo = [3]uint32{1 << 26, uint32(ports) << 24}
	if d.Speed == High {
		d.hubInfo[2] = uint32(b[3]>>5&3) << 16 // think time of the translator
		for _, alt := range d.Interfaces {
			if alt.Protocol == 2 { // one translator per port
				d.hubInfo[0] |= hubMTT
				i = alt
			}
		}
	}
	if len(i.Endpoints) == 0 || i.Endpoints[0].Type != Interrupt {
		return errDescriptor
	}
	if i.Alternate != 0 {
		err = i.Select()
	} else {
		err = d.configure(nil, nil) // tells the controller that it is a hub
	}
	if err != nil {
		return err
	}
	for p := 1; p <= ports; p++ {
		if err := d.feature(3, p, portPower); err != nil {
			return fmt.Errorf("port %d: %w", p, err)
		}
	}
	if err := d.sleep(max(time.Duration(b[5])*2, 100) * time.Millisecond); err != nil {
		return err
	}
	go d.c.watch(&external{d, i.Endpoints[0]}, d, ports)
	return nil
}

// feature sets (3) or clears (1) a feature of a hub's port.
func (d *Device) feature(request uint8, port int, feature uint16) error {
	_, err := d.Control(toPort, request, feature, uint16(port), nil)
	return err
}

func (h *external) wait() error {
	b := make([]byte, h.changes.MaxPacket)
	_, err := h.changes.Read(b)
	if h.isGone() {
		return ErrGone
	}
	if err != nil {
		time.Sleep(100 * time.Millisecond)
	}
	if b[0]&1 != 0 { // the hub's own power and overcurrent
		h.Control(Class, 1, 0, 0, nil)
		h.Control(Class, 1, 1, 0, nil)
	}
	return nil
}

func (h *external) status(port int, ack bool) (portStatus, error) {
	var b [4]byte
	if n, err := h.Control(In|toPort, 0, 0, uint16(port), b[:]); err != nil || n < 4 {
		return portStatus{}, errors.Join(err, errDescriptor)
	}
	v, change := binary.LittleEndian.Uint16(b[:]), binary.LittleEndian.Uint16(b[2:])
	s := portStatus{
		connected: v&1 != 0,
		enabled:   v>>1&1 != 0,
		resetting: v>>4&1 != 0,
		changed:   change&1 != 0,
		speed:     Full,
	}
	// USB 2 hubs report connection, enable, suspend, overcurrent and reset
	// changes in bits 0-4, USB 3 hubs also warm reset, link and configuration
	changes := []uint16{0: 16, 1: 17, 2: 18, 3: 19, 4: 20, 5: 0}
	power := v >> 8 & 1
	if h.Speed >= Super {
		s.speed = Super
		link := v >> 5 & 15
		s.stuck = link == 6 || link == 10
		changes = []uint16{0: 16, 3: 19, 4: 20, 5: 29, 6: 25, 7: 26}
		power = v >> 9 & 1
	} else if v>>9&1 != 0 {
		s.speed = Low
	} else if v>>10&1 != 0 {
		s.speed = High
	}
	if ack {
		for i, f := range changes {
			if f != 0 && change>>i&1 != 0 {
				h.feature(1, port, f)
			}
		}
		if power == 0 && v>>3&1 == 0 {
			h.feature(3, port, portPower)
		}
	}
	return s, nil
}

func (h *external) reset(port int, warm bool) error {
	if warm {
		return h.feature(3, port, portWarmReset)
	}
	return h.feature(3, port, portReset)
}

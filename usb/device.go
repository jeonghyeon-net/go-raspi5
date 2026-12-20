package usb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// attach sets up the device at a hub's port and delivers it, all in its own
// goroutine.
func (c *controller) attach(h hub, parent *Device, port int) *Device {
	d := &Device{c: c, parent: parent, port: port, root: port,
		Path: fmt.Sprintf("%s-%d", c.name, port),
		gone: make(chan struct{}), up: make(chan struct{})}
	if parent != nil {
		d.Path = fmt.Sprintf("%s.%d", parent.Path, port)
		d.root, d.depth = parent.root, parent.depth+1
		d.route = parent.route | uint32(min(port, 15))<<(4*parent.depth)
	}
	go func() {
		for range 3 {
			if d.Err = d.enumerate(h); d.Err == nil || d.isGone() {
				break
			}
			d.release()
			d.ep0, d.Interfaces = nil, nil
		}
		if d.Err == nil {
			d.Err = d.open()
		}
		if d.Err != nil {
			d.Err = fmt.Errorf("usb: device %s: %w", d.Path, d.Err)
		}
		close(d.up)
		select {
		case c.devices <- d:
		case <-d.gone:
		}
	}()
	return d
}

// detach ends all transfers of an unplugged device and recycles its memory.
func (d *Device) detach() {
	close(d.gone)
	go func() {
		<-d.up
		d.release()
	}()
}

// release gives back the device's slot and memory.
func (d *Device) release() {
	c := d.c
	if d.ep0 == nil {
		return
	}
	eps := []*Endpoint{d.ep0}
	for _, i := range d.Interfaces {
		eps = append(eps, i.Endpoints...)
	}
	for _, e := range eps {
		e.mu.Lock() // once transfers have noticed
		defer e.mu.Unlock()
	}
	if _, err := c.command(trb{control: cmdDisableSlot<<10 | d.slot<<24}); err != nil {
		return // the controller may still use the memory
	}
	c.mu.Lock()
	c.slots[d.slot] = nil
	c.dcbaa.words()[d.slot*2] = 0
	c.mu.Unlock()
	for _, e := range eps {
		c.release(e.ring.mem)
		c.release(e.buf)
		e.ring.mem, e.buf = mem{}, mem{}
	}
	c.release(d.in)
	c.release(d.out)
}

// sleep returns ErrGone as soon as the device is unplugged.
func (d *Device) sleep(t time.Duration) error {
	select {
	case <-time.After(t):
		return nil
	case <-d.gone:
		return ErrGone
	}
}

// enumerate brings the device from its first connection to its configuration.
func (d *Device) enumerate(h hub) error {
	if d.depth > 5 {
		return errors.New("too many hubs in a row")
	}
	if err := d.sleep(100 * time.Millisecond); err != nil { // until the plug sits
		return err
	}
	if err := d.address(h); err != nil {
		return err
	}
	if err := d.sleep(10 * time.Millisecond); err != nil {
		return err
	}
	b, err := d.descriptor(descDevice, 0, 0, 8, 8)
	if err != nil {
		return err
	}
	if size := int(b[7]); d.Speed < Super && size != d.ep0.MaxPacket {
		d.ep0.MaxPacket = size
		in := d.input(1 << 1)
		d.ep0.context(in[2*d.c.ctxSize:])
		if _, err := d.c.command(trb{d.in.addr, 0, cmdEvaluate<<10 | d.slot<<24}); err != nil {
			return err
		}
	}
	if b, err = d.descriptor(descDevice, 0, 0, 18, 18); err != nil {
		return err
	}
	le := binary.LittleEndian
	d.Class, d.SubClass, d.Protocol = b[4], b[5], b[6]
	d.Vendor, d.Product, d.Release = le.Uint16(b[8:]), le.Uint16(b[10:]), le.Uint16(b[12:])
	d.Manufacturer, d.Name, d.Serial = d.text(b[14]), d.text(b[15]), d.text(b[16])

	if b, err = d.descriptor(descConfig, 0, 0, 9, 9); err != nil {
		return err
	}
	if b, err = d.descriptor(descConfig, 0, 0, int(le.Uint16(b[2:])), 9); err != nil {
		return err
	}
	all, err := parseConfig(b)
	if err != nil {
		return err
	}
	var add []*Endpoint
	for _, i := range all {
		i.Device = d
		for _, e := range i.Endpoints {
			e.d = d
		}
		if i.Alternate == 0 {
			i.enable()
			add = append(add, i.Endpoints...)
		}
	}
	d.Interfaces = all
	if err := d.configure(nil, add); err != nil {
		return err
	}
	_, err = d.Control(0, 9, uint16(b[5]), 0, nil) // SET_CONFIGURATION
	return err
}

// address resets the device and gives it a slot and an address.
func (d *Device) address(h hub) error {
	c := d.c
	c.address0.Lock()
	defer c.address0.Unlock()
	var err error
	if d.Speed, err = d.resetPort(h); err != nil {
		return err
	}
	if p := d.parent; p != nil && d.Speed < High { // full and low speed
		if d.tt, d.mtt = p.tt, p.mtt; p.Speed == High {
			d.tt, d.mtt = uint32(d.port)<<8|p.slot, p.hubInfo[0]&hubMTT
		}
	}
	ev, err := c.command(trb{control: cmdEnableSlot << 10})
	if err != nil {
		return err
	}
	d.slot = ev.control >> 24
	size := [...]int{Full: 8, Low: 8, High: 64, Super: 512}[min(d.Speed, Super)]
	d.ep0 = &Endpoint{MaxPacket: size, d: d}
	d.in, d.out = c.alloc(33*c.ctxSize*4), c.alloc(32*c.ctxSize*4)
	d.ep0.activate()
	c.mu.Lock()
	d.active = [32]*Endpoint{1: d.ep0}
	c.slots[d.slot] = d
	c.dcbaa.words()[d.slot*2] = uint32(d.out.addr)
	c.mu.Unlock()
	d.ep0.context(d.input(1<<1 | 1)[2*c.ctxSize:])
	_, err = c.command(trb{d.in.addr, 0, cmdAddress<<10 | d.slot<<24})
	return err
}

// input prepares the input context to add the contexts in the bit mask.
func (d *Device) input(add uint32) []uint32 {
	in := d.in.words()
	clear(in)
	in[1] = add
	entries := 1
	for i, e := range d.active {
		if e != nil {
			entries = i
		}
	}
	slot := in[d.c.ctxSize:]
	slot[0] = uint32(entries)<<27 | uint32(d.Speed)<<20 | d.route | d.hubInfo[0] | d.mtt
	slot[1] = uint32(d.root)<<16 | d.hubInfo[1]
	slot[2] = d.hubInfo[2] | d.tt
	return in
}

// configure removes and adds endpoints.
func (d *Device) configure(drop, add []*Endpoint) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var dropped, added uint32
	for _, e := range drop {
		dropped |= 1 << e.id()
	}
	d.c.mu.Lock()
	for _, e := range drop {
		d.active[e.id()] = nil
	}
	d.c.mu.Unlock()
	for _, e := range add {
		added |= 1 << e.id()
		e.activate()
	}
	d.c.mu.Lock()
	for _, e := range add {
		d.active[e.id()] = e
	}
	d.c.mu.Unlock()
	in := d.input(added | 1)
	in[0] = dropped
	for _, e := range add {
		e.context(in[(int(e.id())+1)*d.c.ctxSize:])
	}
	_, err := d.c.command(trb{d.in.addr, 0, cmdConfigure<<10 | d.slot<<24})
	return err
}

func (i *Interface) enable() {
	for _, e := range i.Endpoints {
		e.off = make(chan struct{})
	}
}

// Select makes this alternate setting the current one of its interface. Reads
// and Writes on the endpoints of the one before return os.ErrClosed.
func (i *Interface) Select() error {
	d := i.Device
	d.selecting.Lock()
	defer d.selecting.Unlock()
	var drop []*Endpoint
	for _, other := range d.Interfaces {
		for _, e := range other.Endpoints {
			if other.Number != i.Number {
				continue
			}
			if e.off != nil {
				close(e.off) // ends a Read or Write that holds the lock
				drop = append(drop, e)
			}
			e.mu.Lock()
			defer e.mu.Unlock()
		}
	}
	for _, e := range drop {
		e.off = nil
		d.c.command(trb{control: cmdStopEndpoint<<10 | d.slot<<24 | e.id()<<16})
	}
	err := d.configure(drop, i.Endpoints)
	if err == nil {
		i.enable()
		_, err = d.Control(ToInterface, 11, uint16(i.Alternate), uint16(i.Number), nil)
	}
	if err != nil {
		return fmt.Errorf("usb: interface %d.%d: %w", i.Number, i.Alternate, err)
	}
	return nil
}

// open finds the class drivers for the device's interfaces.
func (d *Device) open() error {
	if d.Class == classHub {
		return d.openHub()
	}
	var errs error
	for _, i := range d.Interfaces {
		for _, drv := range drivers {
			if i.Alternate == 0 && i.Class == drv.class {
				f, err := drv.open(i)
				d.Functions = append(d.Functions, f...)
				errs = errors.Join(errs, err)
			}
		}
	}
	return errs
}

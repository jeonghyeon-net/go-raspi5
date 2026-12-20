package usb

import (
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// DWC3 global registers (Synopsys DesignWare USB 3.0 controller).
const (
	gsbuscfg1    = 0xc104
	gtxthrcfg    = 0xc108
	gctl         = 0xc110
	guctl1       = 0xc11c
	gsnpsid      = 0xc120
	gusb2phycfg  = 0xc200 // one per USB 2 port
	gusb3pipectl = 0xc2c0
)

// xHCI operational and runtime registers.
const (
	usbcmd  = 0x00
	usbsts  = 0x04
	crcr    = 0x18
	dcbaap  = 0x30
	config  = 0x38
	portsc  = 0x400 // 16 bytes per port
	iman    = 0x20
	imod    = 0x24
	erstsz  = 0x28
	erstba  = 0x30
	erdp    = 0x38
	stopped = 1 << 0 // USBSTS: HCHalted
	broken  = 1<<2 | 1<<12
)

// TRB types and flags.
const (
	trbNormal = iota + 1
	trbSetup
	trbData
	trbStatus
	trbIsoch
	trbLink
	_
	_
	cmdEnableSlot
	cmdDisableSlot
	cmdAddress
	cmdConfigure
	cmdEvaluate
	cmdResetEndpoint
	cmdStopEndpoint
	cmdSetDequeue
	cmdNoOp = 23

	evTransfer = 32
	evCommand  = 33
	evPort     = 34

	trbISP   = 1 << 2 // interrupt on short packet
	trbChain = 1 << 4
	trbIOC   = 1 << 5 // interrupt on completion
	trbIDT   = 1 << 6 // immediate data
	trbIn    = 1 << 16
	trbSIA   = 1 << 31 // start isochronous transfer as soon as possible
)

// A trb is a transfer request block: a command, a piece of a transfer or an
// event. Bit 0 of control says whether the controller owns it.
type trb struct {
	ptr             uint64
	status, control uint32
}

func (t trb) kind() uint32 { return t.control >> 10 & 63 }
func (t trb) code() code   { return code(t.status >> 24) }

// code is an xHCI completion code.
type code uint8

const (
	success     code = 1
	shortPacket code = 13
)

func (c code) Error() string {
	switch c {
	case 3:
		return "usb: device sent too much"
	case 4:
		return "usb: no valid answer from the device"
	case 6:
		return "usb: request refused (stall)"
	case 8:
		return "usb: not enough bandwidth"
	}
	return fmt.Sprintf("usb: completion code %d", uint8(c))
}

// ErrStall is a device's answer to a request it does not support, or the
// failure of the last command on a bulk endpoint.
var ErrStall error = code(6)

// ErrGone means that the device was unplugged.
var ErrGone = errors.New("usb: device is gone")

var errTimeout = errors.New("usb: controller does not answer")

// mem is memory shared with the controller.
type mem struct {
	b    []byte
	addr uint64
}

func (m mem) words() []uint32 { return unsafe.Slice((*uint32)(unsafe.Pointer(&m.b[0])), len(m.b)/4) }
func (m mem) trbs() []trb     { return unsafe.Slice((*trb)(unsafe.Pointer(&m.b[0])), len(m.b)/16) }

// ring is a queue of TRBs to the controller. Its last TRB links to the first.
type ring struct {
	mem
	next  int
	cycle uint32
}

func (r *ring) reset() {
	clear(r.b)
	r.next, r.cycle = 0, 1
}

// add queues the TRBs of one transfer and returns the first one's index. The
// controller sees none of them before all are written.
func (r *ring) add(td ...trb) int {
	q, start := r.trbs(), r.next
	own := r.cycle ^ 1
	for _, t := range td {
		q[r.next].ptr, q[r.next].status = t.ptr, t.status
		atomic.StoreUint32(&q[r.next].control, t.control|own)
		own = r.cycle
		if r.next++; r.next == len(q)-1 {
			q[r.next].ptr = r.addr
			atomic.StoreUint32(&q[r.next].control, trbLink<<10|1<<1|t.control&trbChain|r.cycle)
			r.next = 0
			r.cycle ^= 1
			own = r.cycle
		}
	}
	atomic.StoreUint32(&q[start].control, q[start].control^1)
	return start
}

func (r *ring) at(i int) uint64 { return r.addr + uint64(i)*16 }

// controller is one xHCI host controller.
type controller struct {
	name        string
	w           mmio.Window
	line        mmio.Waiter
	dma         mmio.Alloc
	devices     chan<- *Device
	op, run, db uint32 // offsets of the register blocks
	ctxSize     int    // in words
	ports       int
	usb3        uint64 // root ports that are SuperSpeed, by number

	cmdMu   sync.Mutex
	cmds    ring
	cmdDone chan trb
	dcbaa   mem

	events     mem
	eventNext  int
	eventCycle uint32

	portEvent chan struct{}
	dead      chan struct{}
	address0  sync.Mutex // only one device may have address 0

	mu    sync.Mutex
	slots [256]*Device
	free  map[int][]mem
}

// alloc returns zeroed memory of at least size bytes, aligned to its size.
func (c *controller) alloc(size int) mem {
	size = 1 << bits.Len(uint(max(size, 64)-1))
	c.mu.Lock()
	defer c.mu.Unlock()
	if l := c.free[size]; len(l) > 0 {
		m := l[len(l)-1]
		c.free[size] = l[:len(l)-1]
		clear(m.b)
		return m
	}
	b, addr := c.dma(size, size)
	return mem{b, addr}
}

func (c *controller) release(m mem) {
	if m.b != nil {
		c.mu.Lock()
		c.free[len(m.b)] = append(c.free[len(m.b)], m)
		c.mu.Unlock()
	}
}

func (c *controller) write64(off uint32, v uint64) {
	c.w.Write(off, uint32(v))
	c.w.Write(off+4, uint32(v>>32))
}

// start resets the controller and runs it.
func (c *controller) start() error {
	w := c.w
	if id := w.Read(gsnpsid); id>>16 != 0x5533 {
		return fmt.Errorf("usb: %s is not a DWC3 controller (%#x)", c.name, id)
	}
	// host mode, with the settings Raspberry Pi gives for RP1
	mmio.Clear(w, gusb3pipectl, 1<<27|1<<17) // no Ux exit in Px, PHY not suspended
	mmio.Set(w, gusb3pipectl, 1<<28)         // no receiver detection in P3
	for i := range uint32(2) {
		mmio.Clear(w, gusb2phycfg+i*4, 1<<6) // PHY not suspended
		mmio.Set(w, gusb2phycfg+i*4, 1<<8)   // but may sleep
	}
	w.Write(gctl, w.Read(gctl)&^(3<<12|3<<4|1<<3|1)|1<<12) // host, full time scale, scrambling, clock gating
	mmio.Set(w, guctl1, 1<<19|1<<17|1<<15)                 // full speed NAK fix, no park mode for SS, FS and LS
	w.Write(gsbuscfg1, w.Read(gsbuscfg1)&^(15<<8)|7<<8)    // 8 AXI requests in flight
	w.Write(gtxthrcfg, 1<<29|2<<24|8<<16)                  // transmit after 2 packets, bursts of 8

	c.op = w.Read(0) & 0xff
	c.db = w.Read(0x14) &^ 3
	c.run = w.Read(0x18) &^ 31
	params1, params2, hcc := w.Read(0x04), w.Read(0x08), w.Read(0x10)
	c.ports = int(params1 >> 24)
	c.ctxSize = 8 << (hcc >> 2 & 1)
	for off := hcc >> 16 * 4; off != 0; { // extended capabilities
		v := w.Read(off)
		if v&0xff == 2 && v>>24 == 3 { // the ports that speak USB 3
			p := w.Read(off + 8)
			c.usb3 |= (1<<(p>>8&0xff) - 1) << (p & 0xff)
		}
		if v>>8&0xff == 0 {
			break
		}
		off += v >> 8 & 0xff * 4
	}

	mmio.Clear(w, c.op+usbcmd, 1)
	if !mmio.Poll(w, c.op+usbsts, stopped, stopped, 100*time.Millisecond) {
		return errTimeout
	}
	w.Write(c.op+usbcmd, 1<<1) // reset
	if !mmio.Poll(w, c.op+usbcmd, 1<<1, 0, time.Second) ||
		!mmio.Poll(w, c.op+usbsts, 1<<11, 0, time.Second) { // ready
		return errTimeout
	}

	c.free = map[int][]mem{}
	c.cmdDone = make(chan trb, 8)
	c.portEvent = make(chan struct{}, 1)
	c.dead = make(chan struct{})
	c.dcbaa = c.alloc(256 * 8)
	if n := int(params2>>21&31<<5 | params2>>27); n > 0 { // memory for the controller itself
		list := c.alloc(n * 8)
		for i := range n {
			list.words()[i*2] = uint32(c.alloc(4096).addr)
		}
		c.dcbaa.words()[0] = uint32(list.addr)
	}
	c.cmds.mem = c.alloc(1024)
	c.cmds.reset()
	c.events, c.eventCycle = c.alloc(4096), 1
	segments := c.alloc(64)
	copy(segments.words(), []uint32{uint32(c.events.addr), 0, uint32(len(c.events.b) / 16)})

	w.Write(c.op+config, params1&0xff)
	c.write64(c.op+dcbaap, c.dcbaa.addr)
	c.write64(c.op+crcr, c.cmds.addr|1)
	w.Write(c.run+erstsz, 1)
	c.write64(c.run+erdp, c.events.addr|1<<3)
	w.Write(c.run+erstba+4, uint32(segments.addr>>32)) // the DWC3 acts on the low half
	w.Write(c.run+erstba, uint32(segments.addr))
	w.Write(c.run+imod, 0)
	w.Write(c.run+iman, 1<<1|1)
	w.Write(c.op+usbcmd, 1<<2|1) // interrupts, run
	if !mmio.Poll(w, c.op+usbsts, stopped, 0, 100*time.Millisecond) {
		return errTimeout
	}
	go c.serve()
	if _, err := c.command(trb{control: cmdNoOp << 10}); err != nil {
		return fmt.Errorf("usb: testing %s: %w", c.name, err)
	}
	go c.watch(&root{c}, nil, c.ports)
	return nil
}

// serve passes the controller's events on.
func (c *controller) serve() {
	for {
		c.line.Wait(0)
		status := c.w.Read(c.op + usbsts)
		c.w.Write(c.op+usbsts, 1<<3)
		c.w.Write(c.run+iman, 1<<1|1)
		q := c.events.trbs()
		for {
			e := &q[c.eventNext]
			control := atomic.LoadUint32(&e.control)
			if control&1 != c.eventCycle {
				break
			}
			c.dispatch(trb{e.ptr, e.status, control})
			if c.eventNext++; c.eventNext == len(q) {
				c.eventNext = 0
				c.eventCycle ^= 1
			}
		}
		c.write64(c.run+erdp, c.events.addr+uint64(c.eventNext)*16|1<<3)
		if status&broken != 0 {
			close(c.dead)
			return
		}
	}
}

func (c *controller) dispatch(e trb) {
	switch e.kind() {
	case evTransfer:
		if e.code() == 14 || e.code() == 15 { // an isochronous ring ran empty, no transfer ended
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if d := c.slots[e.control>>24]; d != nil {
			if ep := d.active[e.control>>16&31]; ep != nil {
				select {
				case ep.done <- e:
				default: // only a controller that invents events gets here
				}
			}
		}
	case evCommand:
		select {
		case c.cmdDone <- e:
		default:
		}
	case evPort:
		select {
		case c.portEvent <- struct{}{}:
		default:
		}
	}
}

// command runs one command and returns its completion event.
func (c *controller) command(t trb) (trb, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()
	at := c.cmds.at(c.cmds.add(t))
	c.w.Write(c.db, 0)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for aborted := false; ; {
		select {
		case e := <-c.cmdDone:
			if e.ptr != at || e.code() == 24 { // an aborted one, or "ring stopped"
				continue
			}
			if e.code() != success {
				return e, e.code()
			}
			return e, nil
		case <-c.dead:
			return trb{}, errTimeout
		case <-timeout.C:
			if aborted {
				return trb{}, errTimeout
			}
			aborted = true
			c.write64(c.op+crcr, c.cmds.at(c.cmds.next)|1<<2|uint64(c.cmds.cycle))
			timeout.Reset(time.Second)
		}
	}
}

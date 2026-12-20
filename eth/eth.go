// Package eth drives the Ethernet port: the Cadence GEM in RP1 with the
// BCM54213PE PHY, at 10, 100 or 1000 Mbit/s. Its Device is made for package
// network:
//
//	dev, err := eth.Open()
//	n, err := network.Start(dev, network.Config{})
package eth

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// GEM registers.
const (
	ncr    = 0x00 // network control
	ncfgr  = 0x04 // network configuration
	nsr    = 0x08 // network status
	dmacfg = 0x10
	tsr    = 0x14 // transmit status
	rbqp   = 0x18 // receive ring
	tbqp   = 0x1c // transmit ring
	rsr    = 0x20 // receive status
	isr    = 0x24 // interrupt status, cleared by reading
	ier    = 0x28 // interrupt enable
	idr    = 0x2c // interrupt disable
	man    = 0x34 // PHY maintenance
	amp    = 0x54 // AXI pipeline
	sa1b   = 0x88 // own address
	sa1t   = 0x8c
	tbqph  = 0x4c8 // address bits 63-32 of the rings
	rbqph  = 0x4d4
)

// Bits of ncr, ncfgr and the interrupts.
const (
	loopLocal = 1 << 1
	rxEnable  = 1 << 2
	txEnable  = 1 << 3
	mdioOn    = 1 << 4
	txStart   = 1 << 9

	speed100   = 1 << 0
	fullDuplex = 1 << 1
	gigabit    = 1 << 10
	pause      = 1 << 13
	dropFCS    = 1 << 17
	mdcDiv96   = 5 << 18 // 200 MHz / 96: MDC may be 2.5 MHz at most
	bus128     = 2 << 21

	rxDone  = 1 << 1
	rxNone  = 1 << 2 // no free descriptor
	txDone  = 1 << 7
	rxLost  = 1 << 10
	rxIRQs  = rxDone | rxNone | rxLost
	mdioDue = 1 << 2 // nsr: idle
)

// Descriptors: an address and a status word.
const (
	rxUsed = 1 << 0 // of the address: the frame is ours
	rxWrap = 1 << 1
	rxSize = 0x1fff

	txUsed = 1 << 31 // the frame was sent
	txWrap = 1 << 30
	txLast = 1 << 15

	ringSize = 512
	bufSize  = 1536
)

// PHY registers (IEEE 802.3 clause 22) and their bits.
const (
	bmcr      = 0
	bmsr      = 1
	physid1   = 2
	physid2   = 3
	anar      = 4
	anlpar    = 5
	gbcr      = 9
	gbsr      = 10
	auxctl    = 0x18 // Broadcom: shadow registers
	shadow    = 0x1c
	expData   = 0x15
	expSelect = 0x17
	phyID     = 0x600d84a2 // BCM54213PE
	phyAddr   = 1
	anegOn    = 1 << 12
	anegNow   = 1 << 9
	linkUp    = 1 << 2
	anegDone  = 1 << 5
)

// Device is the Ethernet port.
type Device struct {
	w    mmio.Window
	line mmio.Waiter
	mac  net.HardwareAddr
	link chan bool

	mdioMu sync.Mutex
	cfg    uint32 // ncfgr without speed and duplex
	speed  atomic.Int32

	rx, tx ring
	rxWake chan struct{}
	txWake chan struct{}
}

// ring is a descriptor ring with its buffers. next is the descriptor to use
// next.
type ring struct {
	desc []uint32
	buf  []byte
	next int
}

func newRing(alloc mmio.Alloc) (r ring, addr, bufs uint64) {
	d, addr := alloc(ringSize*8, 8)
	r.desc = unsafe.Slice((*uint32)(unsafe.Pointer(&d[0])), ringSize*2)
	r.buf, bufs = alloc(ringSize*bufSize, 64)
	return r, addr, bufs
}

func (r *ring) word(i int) *uint32 { return &r.desc[r.next*2+i] }
func (r *ring) buffer() []byte     { return r.buf[r.next*bufSize:][:bufSize] }
func (r *ring) advance()           { r.next = (r.next + 1) % ringSize }

func open(w mmio.Window, line mmio.Waiter, alloc mmio.Alloc, mac net.HardwareAddr) (*Device, error) {
	d := &Device{
		w: w, line: line, mac: mac,
		link:   make(chan bool, 2),
		rxWake: make(chan struct{}, 1),
		txWake: make(chan struct{}, 1),
		cfg:    pause | dropFCS | mdcDiv96 | bus128,
	}
	w.Write(ncr, 0)
	w.Write(idr, ^uint32(0))
	w.Read(isr)
	w.Write(tsr, ^uint32(0))
	w.Write(rsr, ^uint32(0))
	w.Write(ncfgr, d.cfg)
	w.Write(ncr, mdioOn)
	if err := d.startPHY(); err != nil {
		return nil, err
	}

	rx, rxAddr, rxBufs := newRing(alloc)
	tx, txAddr, txBufs := newRing(alloc)
	for i := range ringSize {
		rx.desc[i*2] = uint32(rxBufs) + uint32(i*bufSize)
		tx.desc[i*2] = uint32(txBufs) + uint32(i*bufSize)
		tx.desc[i*2+1] = txUsed
	}
	rx.desc[ringSize*2-2] |= rxWrap
	tx.desc[ringSize*2-1] |= txWrap
	d.rx, d.tx = rx, tx

	// 16-beat bursts, all of the packet memory, buffers of bufSize
	w.Write(dmacfg, bufSize/64<<16|1<<10|3<<8|16)
	w.Write(amp, 1<<16|8<<8|8) // as in the device tree
	w.Write(rbqp, uint32(rxAddr))
	w.Write(tbqp, uint32(txAddr))
	w.Write(rbqph, uint32(rxAddr>>32))
	w.Write(tbqph, uint32(txAddr>>32))
	w.Write(sa1b, uint32(mac[0])|uint32(mac[1])<<8|uint32(mac[2])<<16|uint32(mac[3])<<24)
	w.Write(sa1t, uint32(mac[4])|uint32(mac[5])<<8)
	w.Write(ncr, mdioOn|rxEnable|txEnable)
	go d.serve()
	go d.watch()
	return d, nil
}

// serve turns interrupts into wake-ups of ReadFrame and WriteFrame, which
// enable them only when they have to wait.
func (d *Device) serve() {
	for {
		d.line.Wait(0)
		s := d.w.Read(isr)
		d.w.Write(idr, s)
		if s&rxIRQs != 0 {
			wake(d.rxWake)
		}
		if s&txDone != 0 {
			wake(d.txWake)
		}
	}
}

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// await waits until bit is set in the descriptor word v, which the interrupts
// irqs announce on c, or returns false after a second if there is a limit.
func (d *Device) await(v *uint32, bit, irqs uint32, c chan struct{}, limit bool) bool {
	var end <-chan time.Time
	for atomic.LoadUint32(v)&bit == 0 {
		d.w.Write(ier, irqs)
		if atomic.LoadUint32(v)&bit != 0 { // since the last look
			break
		}
		if limit && end == nil {
			end = time.After(time.Second)
		}
		select {
		case <-c:
		case <-end:
			return false
		}
	}
	return true
}

// HardwareAddr returns the MAC address the board was made with.
func (d *Device) HardwareAddr() net.HardwareAddr { return d.mac }

// ReadFrame waits for a frame, copies it into buf and returns its length.
func (d *Device) ReadFrame(buf []byte) (int, error) {
	addr := d.rx.word(0)
	d.await(addr, rxUsed, rxIRQs, d.rxWake, false)
	n := copy(buf, d.rx.buffer()[:min(bufSize, *d.rx.word(1)&rxSize)])
	atomic.StoreUint32(addr, *addr&^rxUsed)
	d.rx.advance()
	return n, nil
}

// WriteFrame sends a frame. Without a link it is lost. Like ReadFrame, it is
// for one caller at a time.
func (d *Device) WriteFrame(frame []byte) error {
	if len(frame) > bufSize {
		return fmt.Errorf("eth: frame of %d bytes", len(frame))
	}
	if d.speed.Load() == 0 {
		return errors.New("eth: no link")
	}
	status := d.tx.word(1)
	if !d.await(status, txUsed, txDone, d.txWake, true) {
		return errors.New("eth: the transmitter hangs")
	}
	copy(d.tx.buffer(), frame)
	atomic.StoreUint32(status, uint32(len(frame))|txLast|*status&txWrap)
	d.tx.advance()
	d.w.Write(ncr, mdioOn|rxEnable|txEnable|txStart)
	return nil
}

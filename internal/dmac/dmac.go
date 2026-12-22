// Package dmac drives RP1's DMA controller, a Synopsys DesignWare AXI DMAC.
// It moves blocks between memory and a device's FIFO, round and round.
package dmac

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe" // also for linkname

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// The controller's registers. Channel n has its own from 0x100 + n*0x100.
const (
	config = 0x10
	enable = 0x18 // bits 0-7 enable a channel, if its bit in 8-15 is set too
	abort  = 0x1c // the same, to stop a channel at once
	reset  = 0x58

	chConfig    = 0x20
	chList      = 0x28
	chIntEnable = 0x80
	chIntStatus = 0x88
	chIntSignal = 0x90
	chIntClear  = 0x98

	intBlock   = 1 << 0
	intInvalid = 1 << 13 // came to an item that is not valid

	channels = 8
	devices  = 0xc0_4000_0000 // RP1's devices as the controller sees them
)

// item describes a block to the controller, which clears valid in ctl when it
// has moved the block.
type item struct {
	src, dst uint64
	count    uint64 // words - 1
	next     uint64
	ctl      uint64
	_        [3]uint64 // status
}

const (
	valid  = 1 << 63
	notify = 1 << 58 // interrupt after the block

	// 32-bit words, 4 in a burst on the bus and 4 per request
	words = 2<<8 | 2<<11 | 1<<14 | 1<<18 | 1<<38 | 3<<39 | 1<<47 | 3<<48

	srcFixed, dstFixed = 1 << 4, 1 << 6
)

// items is the length of a channel's list, which leads back to its start. It
// goes through the blocks many times, so that the transfer goes on when the
// program is late.
const items = 64

// Controller is the DMA controller.
type Controller struct {
	// Nap, if set, lets the core sleep for a moment, or returns false if the
	// goroutine shares its core and should wait for the interrupt.
	Nap func() bool

	w  mmio.Window
	mu sync.Mutex // guards the channels, except what update changes
	ch [channels]Channel
}

// New resets the controller and serves its interrupt.
func New(w mmio.Window, irq mmio.Waiter, alloc mmio.Alloc) (*Controller, error) {
	w.Write(reset, 1)
	if !mmio.Poll(w, reset, 1, 0, 100*time.Millisecond) {
		return nil, errors.New("dmac: reset does not end")
	}
	w.Write(config, 3) // enable, with interrupts
	c := &Controller{w: w}
	for n := range c.ch {
		buf, addr := alloc(items*int(unsafe.Sizeof(item{})), 64)
		c.ch[n] = Channel{c: c, n: uint32(n), addr: addr, wake: make(chan struct{}, 1),
			list: (*[items]item)(unsafe.Pointer(&buf[0]))}
	}
	go func() {
		for {
			irq.Wait(0)
			c.serve()
		}
	}()
	return c, nil
}

// Ring is an endless transfer between blocks of memory and a device.
type Ring struct {
	Device   uint32 // offset of the device's data register in RP1
	Request  uint32 // the device's request line
	ToDevice bool
	Mem      uint64 // address of the blocks, one after the other
	Size     int    // bytes in a block, a multiple of 16
	Blocks   int    // 2 to 64

	// Done, if set, is called when a block has been moved. It must not wait.
	Done func(block int)
}

// Channel is a running Ring.
type Channel struct {
	c    *Controller
	n    uint32
	addr uint64 // of list
	list *[items]item
	wake chan struct{}

	busy  bool
	ring  Ring
	ctl   uint64
	size  int // items in use
	timer *time.Timer

	updating atomic.Bool
	moved    uint64 // blocks
}

// Start starts a transfer on a free channel.
func (c *Controller) Start(r Ring) (*Channel, error) {
	if r.Blocks < 2 || r.Blocks > items || r.Size < 16 || r.Size%16 != 0 {
		return nil, errors.New("dmac: bad block size or count")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := channels - 1; n >= 0; n-- { // 0 and 1 are made for long bursts
		if ch := &c.ch[n]; !ch.busy {
			ch.start(r)
			return ch, nil
		}
	}
	return nil, errors.New("dmac: no free channel")
}

func (ch *Channel) start(r Ring) {
	ch.busy, ch.ring, ch.moved = true, r, 0
	ch.size = items / r.Blocks * r.Blocks
	ch.ctl = valid | notify | words | srcFixed
	if r.ToDevice {
		ch.ctl ^= srcFixed | dstFixed
	}
	for i := range ch.size {
		it := &ch.list[i]
		it.src, it.dst = devices+uint64(r.Device), r.Mem+uint64(i%r.Blocks*r.Size)
		if r.ToDevice {
			it.src, it.dst = it.dst, it.src
		}
		it.count = uint64(r.Size/4 - 1)
		it.next = ch.addr + uint64((i+1)%ch.size)*uint64(unsafe.Sizeof(*it))
		atomic.StoreUint64(&it.ctl, ch.ctl)
	}
	cfg, flow := uint32(0xf), uint32(2) // linked lists; device to memory
	if r.ToDevice {
		cfg, flow = cfg|r.Request<<11, 1
	} else {
		cfg |= r.Request << 4
	}
	ch.write(chConfig, cfg)
	ch.write(chConfig+4, flow|ch.n<<20) // priority
	ch.write(chIntClear, ^uint32(0))
	ch.write(chIntEnable, intBlock|intInvalid)
	ch.write(chIntSignal, intBlock|intInvalid)
	ch.run()
}

// run has the controller go on with the next block.
func (ch *Channel) run() {
	a := ch.addr + ch.update()%uint64(ch.size)*uint64(unsafe.Sizeof(item{}))
	ch.write(chList, uint32(a))
	ch.write(chList+4, uint32(a>>32))
	ch.c.w.Write(enable, 0x101<<ch.n)
}

func (ch *Channel) read(off uint32) uint32 { return ch.c.w.Read(0x100 + ch.n*0x100 + off) }
func (ch *Channel) write(off, v uint32)    { ch.c.w.Write(0x100+ch.n*0x100+off, v) }

//go:linkname pin runtime.procPin
func pin() int

//go:linkname unpin runtime.procUnpin
func unpin()

// update accounts for the blocks moved since the last call, makes their items
// valid again and returns the number of all. The goroutine keeps its core
// meanwhile: another one never waits here for a goroutine that does not run.
func (ch *Channel) update() uint64 {
	pin()
	defer unpin()
	for !ch.updating.CompareAndSwap(false, true) {
	}
	defer ch.updating.Store(false)
	for {
		i := int(ch.moved % uint64(ch.size))
		if atomic.LoadUint64(&ch.list[i].ctl)&valid != 0 {
			return ch.moved
		}
		if ch.ring.Done != nil {
			ch.ring.Done(i % ch.ring.Blocks)
		}
		atomic.StoreUint64(&ch.list[i].ctl, ch.ctl)
		ch.moved++
	}
}

func (c *Controller) serve() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := range c.ch {
		ch := &c.ch[n]
		if !ch.busy {
			continue
		}
		status := ch.read(chIntStatus)
		if status == 0 {
			continue
		}
		ch.write(chIntClear, status)
		ch.update()
		if status&intInvalid != 0 { // the program was away for the whole list
			ch.halt()
			ch.run()
		}
		select {
		case ch.wake <- struct{}{}:
		default:
		}
	}
}

// Moved returns the number of blocks moved since Start.
func (ch *Channel) Moved() uint64 { return ch.update() }

// Wait waits until the given number of blocks has been moved since Start, or
// returns false after timeout. Only one goroutine may wait.
func (ch *Channel) Wait(blocks uint64, timeout time.Duration) bool {
	if ch.Moved() >= blocks {
		return true
	}
	if ch.c.Nap != nil {
		for start := time.Now(); ch.c.Nap(); {
			if ch.Moved() >= blocks {
				return true
			} else if time.Since(start) > timeout {
				return false
			}
		}
	}
	if ch.timer == nil {
		ch.timer = time.NewTimer(timeout)
	} else {
		ch.timer.Reset(timeout)
	}
	defer ch.timer.Stop()
	for {
		select {
		case <-ch.wake:
			if ch.Moved() >= blocks {
				return true
			}
		case <-ch.timer.C:
			return ch.Moved() >= blocks
		}
	}
}

// halt stops the controller's work on the channel.
func (ch *Channel) halt() bool {
	w := ch.c.w
	w.Write(enable, 0x100<<ch.n)
	if mmio.Poll(w, enable, 1<<ch.n, 0, time.Millisecond) {
		return true
	}
	w.Write(abort, 0x101<<ch.n)
	return mmio.Poll(w, enable, 1<<ch.n, 0, 10*time.Millisecond)
}

// Stop ends the transfer and frees the channel.
func (ch *Channel) Stop() error {
	ch.c.mu.Lock()
	defer ch.c.mu.Unlock()
	ch.write(chIntSignal, 0)
	if !ch.halt() {
		return errors.New("dmac: channel does not stop")
	}
	ch.busy = false
	return nil
}

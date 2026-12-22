// Package console keeps text for a serial port that is slower than the program.
package console

import "sync/atomic"

// Console passes bytes on to Put, which returns false while the port's FIFO is
// full. What does not fit waits in memory for the next call of Drain. All of it
// is nosplit, for use by the runtime and by interrupts.
type Console struct {
	Put func(c byte) bool

	busy        atomic.Bool
	first, next atomic.Uint32
	buf         [16 << 10]byte
}

// lock gives up after a while: the caller may be an interrupt of the holder,
// and text in the wrong order is better than none.
//
//go:nosplit
func (c *Console) lock() {
	for range 1 << 20 {
		if c.busy.CompareAndSwap(false, true) {
			return
		}
	}
}

// Write adds b to the text. It waits for the port only if the memory is full.
//
//go:nosplit
func (c *Console) Write(b byte) {
	c.lock()
	c.drain()
	n := c.next.Load()
	for n-c.first.Load() == uint32(len(c.buf)) {
		c.drain()
	}
	c.buf[n%uint32(len(c.buf))] = b
	c.next.Store(n + 1)
	c.drain()
	c.busy.Store(false)
}

// Drain passes on what the port takes now.
//
//go:nosplit
func (c *Console) Drain() {
	if c.first.Load() != c.next.Load() && c.busy.CompareAndSwap(false, true) {
		c.drain()
		c.busy.Store(false)
	}
}

// Flush waits until the port has taken everything.
//
//go:nosplit
func (c *Console) Flush() {
	c.lock()
	for c.first.Load() != c.next.Load() {
		c.drain()
	}
	c.busy.Store(false)
}

//go:nosplit
func (c *Console) drain() {
	for n := c.first.Load(); n != c.next.Load() && c.Put(c.buf[n%uint32(len(c.buf))]); n++ {
		c.first.Store(n + 1)
	}
}

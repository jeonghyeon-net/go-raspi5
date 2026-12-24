// Package i2s sends and receives stereo audio on GPIO 18-21, without gaps and
// with low latency. It suits real-time effects:
//
//	s, err := i2s.Open(i2s.Config{Rate: 48000, Block: 64})
//	block := make([]int32, 2*64)
//	for {
//		s.Read(block)
//		effect(block)
//		s.Write(block)
//	}
//
// With blocks of less than 5 ms, call board.Reserve first: the goroutine then
// has a core of its own, and Read and Write return as soon as they can.
//
// GPIO 18 is the bit clock, 19 the word clock (low for left), 20 the input
// and 21 the output. A frame has 64 bit clocks.
package i2s

import (
	"cmp"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/dmac"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Config describes a stream. Zero fields take the default.
type Config struct {
	Rate  int  // frames a second, 8000 to 192000; default 48000
	Bits  int  // 16, 24 or 32 bits of each sample are sent; default 32
	Block int  // frames per block, even, 32 to 2048; default 64
	Slave bool // the other device drives the clocks, at about Rate
}

// MaxBlock is the largest Config.Block.
const MaxBlock = 2048

// Registers of the Synopsys DesignWare I2S, stereo pair 0 only.
const (
	ier, irer, iter = 0x00, 0x04, 0x08 // enable: block, receiver, transmitter
	cer, ccr        = 0x0c, 0x10       // clocks: enable, bits per sample
	rxffr, txffr    = 0x14, 0x18       // flush the FIFOs
	rer, ter        = 0x28, 0x2c       // enable pair; the next pair is at +0x40
	rcr, tcr        = 0x30, 0x34       // bits used of a sample
	imr             = 0x3c
	ror             = 0x40       // receive FIFO overflow, cleared by reading
	rfcr, tfcr      = 0x48, 0x4c // FIFO levels that request DMA
	rxdma, txdma    = 0x1c0, 0x1c8
	dmacr           = 0x200
)

// hardware is what Open finds in RP1.
type hardware struct {
	clocks, regs mmio.Window
	offset       uint32 // of regs in RP1
	rxReq, txReq uint32
	in, out      []int32 // two blocks of MaxBlock frames
	inAt, outAt  uint64
	dma          func(dmac.Ring) (transfer, error)
}

// transfer is a dmac.Channel.
type transfer interface {
	Moved() uint64
	Wait(blocks uint64, timeout time.Duration) bool
	Stop() error
}

// Stream is a running input and output. One goroutine may read while another
// one writes.
type Stream struct {
	regs    mmio.Window
	size    int // samples in a block
	shift   int // unused bits of a sample
	in, out half
	close   func()

	read    atomic.Uint64 // blocks of input up to the last one read, or 0
	skipped atomic.Uint64 // those of them that Write does not know yet to be lost
	late    bool          // the last block was dropped as it came too late
	broken  bool          // there is silence before the next block
	surplus uint64        // blocks by which the output is later than it began
	delay   atomic.Int64
}

// half is one direction: two blocks of which DMA moves one while the program
// has the other.
type half struct {
	transfer
	mem  []int32
	used bool
	next uint64 // the block to read or write next
	lost atomic.Uint64
}

func (h *half) block(n uint64) []int32 {
	size := uint64(len(h.mem) / 2)
	return h.mem[n%2*size:][:size]
}

func open(c Config, hw hardware) (*Stream, error) {
	c.Rate, c.Bits, c.Block = cmp.Or(c.Rate, 48000), cmp.Or(c.Bits, 32), cmp.Or(c.Block, 64)
	code, ok := map[int]uint32{16: 2, 24: 4, 32: 5}[c.Bits]
	if !ok || c.Rate < 8000 || c.Rate > 192000 || c.Block < 32 || c.Block > MaxBlock || c.Block%2 != 0 {
		return nil, fmt.Errorf("i2s: bad config %+v", c)
	}
	w := hw.regs
	s := &Stream{regs: w, size: 2 * c.Block, shift: 32 - c.Bits}
	s.stop()
	if !c.Slave {
		if err := startClock(hw.clocks, 64*c.Rate); err != nil {
			return nil, err
		}
	}
	w.Write(ccr, 2<<3) // 32 clocks per sample
	w.Write(rcr, code)
	w.Write(tcr, code)
	// DMA moves 2 frames at a time. The output FIFO, of 16 frames, keeps what
	// lasts for 50 µs or more: less time for DMA, but more for the program.
	w.Write(rfcr, 2-1)
	w.Write(tfcr, uint32(2+2*c.Rate/48000))
	w.Write(imr, 0x33) // no interrupts, DMA has its own
	w.Write(rxffr, 1)
	w.Write(txffr, 1)
	w.Write(rer, 1)
	w.Write(ter, 1)

	s.in.mem, s.out.mem = hw.in[:2*s.size], hw.out[:2*s.size]
	clear(s.out.mem)
	ring := dmac.Ring{Device: hw.offset + rxdma, Request: hw.rxReq, Mem: hw.inAt, Size: 4 * s.size, Blocks: 2}
	var err error
	if s.in.transfer, err = hw.dma(ring); err != nil {
		return nil, fmt.Errorf("i2s: %w", err)
	}
	ring.Device, ring.Request, ring.Mem, ring.ToDevice = hw.offset+txdma, hw.txReq, hw.outAt, true
	ring.Done = func(n int) { fade(s.out.block(uint64(n)), s.out.block(uint64(n+1))) } // for when Write is late
	if s.out.transfer, err = hw.dma(ring); err != nil {
		s.in.Stop()
		return nil, fmt.Errorf("i2s: %w", err)
	}
	w.Write(dmacr, 1<<16|1<<17|1<<0|1<<8) // receive, transmit, pair 0 of both
	w.Write(ier, 1)
	w.Write(irer, 1)
	w.Write(iter, 1)
	w.Write(cer, 1)
	return s, nil
}

func (s *Stream) stop() {
	for _, r := range []uint32{cer, iter, irer, ier, dmacr} {
		s.regs.Write(r, 0)
	}
	for pair := range uint32(4) {
		s.regs.Write(rer+pair*0x40, 0)
		s.regs.Write(ter+pair*0x40, 0)
	}
}

// timeout is longer than a block ever takes.
const timeout = time.Second

// ErrClock means that no audio moves: in slave mode, the other device gives no
// clock.
var ErrClock = errors.New("i2s: no clock")

// Read waits for the next block of input and copies it to b: left and right
// samples in turn, of full scale 32 bits whatever Config.Bits is.
func (s *Stream) Read(b []int32) error {
	h := &s.in
	if len(b) != s.size {
		return fmt.Errorf("i2s: read of %d samples, a block has %d", len(b), s.size)
	}
	if !h.used {
		h.used, h.next = true, h.Moved()
	}
	if !h.Wait(h.next+1, timeout) {
		return ErrClock
	}
	if newest := h.Moved() - 1; newest > h.next {
		h.lost.Add(newest - h.next)
		s.skipped.Add(newest - h.next)
		h.next = newest
	}
	copy(b, h.block(h.next))
	if h.next++; h.Moved() > h.next { // overwritten meanwhile
		h.lost.Add(1)
	}
	s.read.Store(h.next)
	if s.shift > 0 {
		for i := range b {
			b[i] <<= s.shift
		}
	}
	return nil
}

// Write waits for room and copies b, a block like those of Read, to the
// output. What comes in goes out two blocks later if it is read, changed and
// written within a block's time less 8 frames (14 at 192 kHz). A block that
// comes later is dropped, and silence is sent in its place. When the next one is
// late too, the output waits for it, and catches up by dropping a block as soon
// as there is time. Without Read, late blocks are sent as soon as possible. The
// sound fades into the silence and out of it, each within a block.
func (s *Stream) Write(b []int32) error {
	h := &s.out
	if len(b) != s.size {
		return fmt.Errorf("i2s: write of %d samples, a block has %d", len(b), s.size)
	}
	read, skipped := s.read.Load(), s.skipped.Swap(0)
	switch {
	case h.used:
		made := min(skipped, s.surplus)
		s.surplus -= made
		h.next += skipped - made
		s.broken = s.broken || skipped > made
		h.lost.Add(skipped - made)
	case read > 0:
		h.used, h.next = true, read+1
	default:
		h.used, h.next = true, h.Moved()+1
	}
	if s.surplus > 0 && h.Moved()+1 < h.next {
		s.surplus--
		h.lost.Add(1)
		return nil
	}
	if !h.Wait(h.next-1, timeout) {
		return ErrClock
	}
	playing := h.Moved()
	if playing >= h.next && read > 0 && !s.late {
		s.late, s.broken = true, true
		h.lost.Add(1)
		h.next++
		return nil
	}
	s.late = false
	if playing >= h.next {
		if read > 0 {
			s.surplus += playing + 1 - h.next
		}
		h.lost.Add(playing + 1 - h.next)
		h.next = playing + 1
		s.broken = true
	}
	mem := h.block(h.next)
	if s.broken {
		s.broken = false
		for i, v := range b {
			mem[i] = int32(int64(v)*int64(i/2+1)/int64(len(b)/2)) >> s.shift
		}
	} else {
		for i, v := range b {
			mem[i] = v >> s.shift
		}
	}
	if h.Moved() >= h.next { // it began to play meanwhile
		h.lost.Add(1)
	}
	if h.next++; read > 0 {
		s.delay.Store(int64(h.next - read))
	}
	return nil
}

// fade fills a block with the way from the end of the one before to silence.
func fade(block, before []int32) {
	frames := int32(len(block) / 2)
	left, right := before[len(before)-2]/frames, before[len(before)-1]/frames
	for i := range frames {
		block[2*i], block[2*i+1] = left*(frames-1-i), right*(frames-1-i)
	}
}

// Delay returns how many blocks after the last one read the last one written goes
// out: 2, or more after blocks that were late, until the program catches up. It is
// 0 before both.
func (s *Stream) Delay() int { return int(s.delay.Load()) }

// Overruns returns how many blocks of input were lost since the first Read
// because the program read too late.
func (s *Stream) Overruns() uint64 {
	if s.regs.Read(ror)&1 != 0 { // DMA was too late
		s.in.lost.Add(1)
	}
	return s.in.lost.Load()
}

// Underruns returns how many blocks of silence, or cut short, were sent since
// the first Write because the program wrote too late, and how many were dropped
// to catch up.
func (s *Stream) Underruns() uint64 { return s.out.lost.Load() }

// Close stops the stream and its clocks.
func (s *Stream) Close() error {
	s.stop()
	err := errors.Join(s.in.Stop(), s.out.Stop())
	s.close()
	return err
}

// Package uart drives serial ports with 8 data bits, no parity and 1 stop bit.
//
//	port, err := uart.Open(0, 115200) // TX is GPIO 14, RX is GPIO 15
//	fmt.Fprintln(port, "hello")
//	line, err := bufio.NewReader(port).ReadString('\n')
package uart

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// ErrOverrun is what Read returns once, where received bytes are missing,
// after the program did not read for too long. Reading can go on.
var ErrOverrun = errors.New("uart: received bytes were lost")

const (
	bufSize = 1 << 16                // received bytes kept for Read, a power of two
	tick    = 100 * time.Millisecond // how often a port is served without an interrupt
	stall   = 3 * time.Second        // how long Write waits for a receiver that holds CTS
)

// chip is one kind of UART.
type chip interface {
	setup(clock, baud int, flow, loop bool) error // also empties the FIFOs
	receive() (b byte, ok, lost bool)
	send(b byte) bool // false if the transmit FIFO is full
	interrupts(rx, tx bool)
	idle() bool // the last bit is sent
}

// Port is a serial port, an io.ReadWriteCloser. Its methods may be called from
// any goroutine.
type Port struct {
	chip  chip
	line  mmio.Waiter
	clock int
	flow  bool
	done  chan struct{}

	writing sync.Mutex // one Write at a time

	mu       sync.Mutex // guards the chip and the fields below
	served   sync.Cond  // after every service
	baud     int
	loop     bool
	closed   bool
	tx       []byte // what Write still has to send
	rx       [bufSize]byte
	in, out  uint // bytes put into and taken from rx, ever
	lost     bool // bytes are missing at position lostAt
	lostAt   uint
	deadline time.Time
	timer    *time.Timer // wakes Read at the deadline
}

// New returns a port on an Arm PL011 with an input clock in Hz; with flow it
// uses RTS and CTS. It is for other packages of this module, programs call
// Open.
func New(w mmio.Window, line mmio.Waiter, clock, baud int, flow bool) (*Port, error) {
	return start(&pl011{w: w}, line, clock, baud, flow)
}

// New16550 is New for a 16550 with 32-bit registers, such as the BCM2712's
// UARTA, which the Bluetooth chip is connected to.
func New16550(w mmio.Window, line mmio.Waiter, clock, baud int, flow bool) (*Port, error) {
	return start(&ns16550{w: w}, line, clock, baud, flow)
}

func start(c chip, line mmio.Waiter, clock, baud int, flow bool) (*Port, error) {
	if err := c.setup(clock, baud, flow, false); err != nil {
		return nil, err
	}
	p := &Port{chip: c, line: line, clock: clock, baud: baud, flow: flow, done: make(chan struct{})}
	p.served.L = &p.mu
	go func() {
		defer close(p.done)
		for p.service() {
			line.Wait(tick)
		}
	}()
	return p, nil
}

func (p *Port) service() (open bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.move()
	}
	return !p.closed
}

// move moves bytes between the FIFOs and memory. It sends at most 16, half a
// FIFO and all that the emulator's holds, so that receiving never waits long.
func (p *Port) move() {
	p.receive()
	for n := 0; n < 16 && len(p.tx) > 0 && p.chip.send(p.tx[0]); n++ {
		p.tx = p.tx[1:]
	}
	p.chip.interrupts(!p.flow || p.in-p.out < bufSize, len(p.tx) > 0)
	p.served.Broadcast()
}

// receive empties the receive FIFO. When rx is full the bytes are lost, or
// with flow control stay in the FIFO, which stops the sender.
func (p *Port) receive() {
	for !p.flow || p.in-p.out < bufSize {
		b, ok, lost := p.chip.receive()
		if !ok {
			return
		}
		full := p.in-p.out == bufSize
		if (lost || full) && !p.lost {
			p.lost, p.lostAt = true, p.in
		}
		if !full {
			p.rx[p.in%bufSize] = b
			p.in++
		}
	}
}

// Read waits until there is something to read, then returns what there is.
func (p *Port) Read(b []byte) (n int, err error) {
	if len(b) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.in == p.out && !p.lost {
		if p.closed {
			return 0, os.ErrClosed
		}
		if !p.deadline.IsZero() && !time.Now().Before(p.deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		p.served.Wait()
	}
	if p.lost && p.out == p.lostAt {
		p.lost = false
		return 0, ErrOverrun
	}
	full := p.in-p.out == bufSize
	for n < len(b) && p.out != p.in && !(p.lost && p.out == p.lostAt) {
		b[n] = p.rx[p.out%bufSize]
		n++
		p.out++
	}
	if full && p.flow && !p.closed {
		p.move() // the sender may go on
	}
	return n, nil
}

// SetReadDeadline makes Read return os.ErrDeadlineExceeded from t on if there
// is nothing to read. The zero time, as at first, lets Read wait forever.
func (p *Port) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	p.deadline = t
	if !t.IsZero() {
		p.timer = time.AfterFunc(time.Until(t), func() {
			p.mu.Lock()
			p.served.Broadcast()
			p.mu.Unlock()
		})
	}
	return nil
}

// Write returns when the last bytes of b are in the transmit FIFO. With flow
// control it fails with os.ErrDeadlineExceeded when the receiver takes nothing
// for 3 seconds.
func (p *Port) Write(b []byte) (n int, err error) {
	p.writing.Lock()
	defer p.writing.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, os.ErrClosed
	}
	p.tx = b
	p.move()
	for left, since := len(p.tx), time.Now(); len(p.tx) > 0; {
		p.served.Wait()
		switch {
		case p.closed:
			err = os.ErrClosed
		case len(p.tx) < left:
			left, since = len(p.tx), time.Now()
		case time.Since(since) > stall:
			err = os.ErrDeadlineExceeded
		}
		if err != nil {
			break
		}
	}
	n = len(b) - len(p.tx)
	p.tx = nil
	return n, err
}

// SetBaud changes the speed after everything written is sent.
func (p *Port) SetBaud(baud int) error {
	return p.change(func() { p.baud = baud })
}

// Loopback connects the port to itself inside the chip, for tests: Read
// returns what Write sent.
func (p *Port) Loopback(on bool) error {
	return p.change(func() { p.loop = on })
}

func (p *Port) change(set func()) error {
	p.writing.Lock()
	defer p.writing.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	p.drain()
	oldBaud, oldLoop := p.baud, p.loop
	set()
	if err := p.chip.setup(p.clock, p.baud, p.flow, p.loop); err != nil {
		p.baud, p.loop = oldBaud, oldLoop
		return err
	}
	p.move()
	return nil
}

// drain waits until the transmit FIFO is sent, and receives meanwhile.
func (p *Port) drain() {
	for end := time.Now().Add(stall); !p.chip.idle() && time.Now().Before(end); {
		p.mu.Unlock()
		time.Sleep(50 * time.Microsecond)
		p.mu.Lock()
	}
	p.move()
}

// Close sends what is left in the transmit FIFO and stops the port.
func (p *Port) Close() error {
	p.writing.Lock()
	defer p.writing.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return os.ErrClosed
	}
	p.drain()
	p.chip.interrupts(false, false)
	p.closed = true
	p.served.Broadcast()
	p.mu.Unlock()
	<-p.done // the next port on this line must be its only waiter
	return nil
}

// divisor returns clock/(rate*16) in units of 1/scale.
func divisor(clock, baud, scale int) (int, error) {
	if baud <= 0 {
		return 0, fmt.Errorf("uart: invalid speed %d", baud)
	}
	d := (clock*scale/8/baud + 1) / 2
	if off := clock*scale/16 - d*baud; d < scale || d > 0xffff*scale || max(off, -off) > clock*scale/16/33 {
		return 0, fmt.Errorf("uart: no %d baud from a %d Hz clock", baud, clock)
	}
	return d, nil
}

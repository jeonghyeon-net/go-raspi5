package usb

import (
	"errors"
	"math/bits"
	"os"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Type is an endpoint's way to transfer.
type Type uint8

const (
	control Type = iota
	Isochronous
	Bulk
	Interrupt
)

// Endpoint is one data stream of an interface. One whose address has the In
// bit is read, the others are written. On an isochronous endpoint a Read or
// Write is one packet. Methods may be called from any goroutine.
type Endpoint struct {
	Address   uint8
	Type      Type
	MaxPacket int
	Extra     []byte // class-specific descriptors

	// Timeout limits each Read and Write if it is not 0. They then return
	// os.ErrDeadlineExceeded; data that arrives later is for the next Read.
	Timeout time.Duration

	burst, mult int // additional packets per burst, bursts per interval
	interval    uint8

	d       *Device
	off     chan struct{} // closed, then nil when another setting is selected
	mu      sync.Mutex
	ring    ring
	done    chan trb
	buf     mem
	rest    []byte // received, not yet read
	first   int    // ring index of the transfer in flight
	pending int    // its size in TRBs; isochronous: packets in flight
	packet  int    // isochronous: number of the next packet
}

// id is the endpoint's index in a device context.
func (e *Endpoint) id() uint32 {
	n := uint32(e.Address&15) * 2
	if e.Address&In != 0 || n == 0 {
		n++
	}
	return n
}

// exponent returns the service interval, as a power of two of 125 µs.
func (e *Endpoint) exponent() int {
	n := max(int(e.interval), 1)
	switch {
	case e.Type != Isochronous && e.Type != Interrupt:
		return 0
	case e.d.Speed >= High:
		return min(n-1, 15)
	case e.Type == Isochronous:
		return min(n+2, 15)
	}
	return min(max(bits.Len(uint(n*8))-1, 3), 10)
}

// Interval returns how often an isochronous or interrupt endpoint may transfer.
func (e *Endpoint) Interval() time.Duration { return 125 * time.Microsecond << e.exponent() }

// perInterval is the most an isochronous or interrupt endpoint transfers in
// one service interval.
func (e *Endpoint) perInterval() int { return e.MaxPacket * (e.burst + 1) * (e.mult + 1) }

// context fills in an endpoint context.
func (e *Endpoint) context(w []uint32) {
	kind, retries, average := uint32(e.Type), uint32(3), uint32(e.MaxPacket)
	if e.Address&In != 0 || e.Type == control {
		kind += 4
	}
	esit := uint32(0)
	switch e.Type {
	case control:
		average = 8
	case Isochronous:
		retries = 0
		fallthrough
	case Interrupt:
		esit = uint32(e.perInterval())
		average = esit
	case Bulk:
		average = 4096
	}
	w[0] = esit>>16<<24 | uint32(e.exponent())<<16 | uint32(e.mult)<<8
	w[1] = uint32(e.MaxPacket)<<16 | uint32(e.burst)<<8 | kind<<3 | retries<<1
	w[2], w[3] = uint32(e.ring.addr)|1, 0
	w[4] = esit<<16 | average
}

// activate gives the endpoint a fresh ring.
func (e *Endpoint) activate() {
	if e.ring.b == nil {
		e.ring.mem = e.d.c.alloc(4096)
		e.done = make(chan trb, 256)
	}
	e.ring.reset()
	e.rest, e.pending, e.packet = nil, 0, 0
	for len(e.done) > 0 {
		<-e.done
	}
}

// usable returns why the endpoint cannot transfer.
func (e *Endpoint) usable() error {
	if e.d.isGone() {
		return ErrGone
	}
	if e.off == nil && e != e.d.ep0 {
		return os.ErrClosed
	}
	return nil
}

// grow makes the buffer hold at least n bytes.
func (e *Endpoint) grow(n int) error {
	if err := e.usable(); err != nil {
		return err
	}
	if len(e.buf.b) < n {
		e.d.c.release(e.buf)
		e.buf = e.d.c.alloc(n)
	}
	return nil
}

// start queues a transfer and tells the controller.
func (e *Endpoint) start(td []trb) error {
	if err := e.usable(); err != nil {
		return err
	}
	e.first, e.pending = e.ring.add(td...), len(td)
	e.d.c.w.Write(e.d.c.db+e.d.slot*4, e.id())
	return nil
}

// index returns which of the TRBs in flight an event is about, or -1.
func (e *Endpoint) index(ev trb) int {
	size := len(e.ring.b) / 16
	i := int(ev.ptr-e.ring.addr) / 16
	if ev.ptr < e.ring.addr || i >= size {
		return -1
	}
	if e.Type == Isochronous {
		return i
	}
	if i < e.first {
		i += size - 1 // the link is not one of them
	}
	if i -= e.first; i >= e.pending {
		return -1
	}
	return i
}

// event waits for the next event of the transfer in flight.
func (e *Endpoint) event(timeout time.Duration) (trb, error) {
	var after <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		after = t.C
	}
	for {
		select {
		case ev := <-e.done:
			if e.index(ev) >= 0 {
				return ev, nil
			}
		case <-after:
			return trb{}, os.ErrDeadlineExceeded
		case <-e.off:
			return trb{}, os.ErrClosed
		case <-e.d.gone:
			return trb{}, ErrGone
		case <-e.d.c.dead:
			return trb{}, ErrGone
		}
	}
}

// transfer moves n bytes, at most bufferSize, through the buffer, or goes on
// waiting for a Read that timed out.
func (e *Endpoint) transfer(n int) (int, error) {
	if e.pending == 0 {
		var td []trb
		for at := 0; at < n || at == 0; at += 64 << 10 {
			size := min(n-at, 64<<10)
			left := min((n-at-size+e.MaxPacket-1)/e.MaxPacket, 31) // packets after this TRB
			t := trb{e.buf.addr + uint64(at), uint32(size | left<<17), trbNormal<<10 | trbISP | trbChain}
			if at+size == n {
				t.control ^= trbChain | trbIOC
			}
			td = append(td, t)
		}
		if err := e.start(td); err != nil {
			return 0, err
		}
	}
	ev, err := e.event(e.Timeout)
	if err == os.ErrDeadlineExceeded && e.Address&In != 0 {
		return 0, err
	}
	if err == nil && ev.code() != success && ev.code() != shortPacket {
		err = ev.code()
	}
	if err != nil {
		e.reset()
		return 0, err
	}
	e.pending = 0
	return e.moved(ev), nil
}

// moved returns how many bytes the TRB of an event transferred, together with
// those before it.
func (e *Endpoint) moved(ev trb) int {
	t := e.ring.trbs()[int(ev.ptr-e.ring.addr)/16]
	before := 0
	if e.Type != Isochronous {
		before = int(t.ptr - e.buf.addr)
	}
	return before + int(t.status&0x1ffff) - int(ev.status&0xffffff)
}

// Read waits until the device has sent len(p) bytes, rounded up to whole
// packets, or ended its transfer with a shorter packet. Bytes that do not fit
// in p are for the next Read. It returns 0 bytes only for an empty packet.
func (e *Endpoint) Read(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Address&In == 0 {
		return 0, errors.ErrUnsupported
	}
	if e.Type == Isochronous {
		return e.readPacket(p)
	}
	if len(e.rest) == 0 && len(p) > 0 {
		// whole packets: the device does not know how much was asked for
		size := min((len(p)+e.MaxPacket-1)/e.MaxPacket*e.MaxPacket, bufferSize)
		if e.pending == 0 {
			if err := e.grow(size); err != nil {
				return 0, err
			}
		}
		n, err := e.transfer(size)
		if err != nil {
			return 0, err
		}
		e.rest = e.buf.b[:n]
	}
	n := mmio.Copy(p, e.rest)
	e.rest = e.rest[n:]
	return n, nil
}

// Write sends p. An empty p is an empty packet.
func (e *Endpoint) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Address&In != 0 {
		return 0, errors.ErrUnsupported
	}
	if e.Type == Isochronous {
		return e.writePacket(p)
	}
	for sent := 0; ; {
		size := min(len(p)-sent, bufferSize)
		if err := e.grow(size); err != nil {
			return sent, err
		}
		mmio.Copy(e.buf.b, p[sent:sent+size])
		n, err := e.transfer(size)
		sent += n
		if err != nil || sent == len(p) {
			return sent, err
		}
	}
}

// Reset ends a transfer that timed out and clears the endpoint's halt, on both
// sides. Read and Write do so by themselves after other errors.
func (e *Endpoint) Reset() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reset()
}

func (e *Endpoint) reset() error {
	if err := e.usable(); err != nil {
		return err
	}
	d, at := e.d, e.d.slot<<24|e.id()<<16
	// one of these fits the state the endpoint is in
	d.c.command(trb{control: cmdStopEndpoint<<10 | at})
	d.c.command(trb{control: cmdResetEndpoint<<10 | at})
	if e == d.ep0 {
		e.activate()
		_, err := d.c.command(trb{ptr: e.ring.addr | 1, control: cmdSetDequeue<<10 | at})
		return err
	}
	// configured anew, the controller starts with data toggle 0 like the device
	if err := d.configure([]*Endpoint{e}, []*Endpoint{e}); err != nil {
		return err
	}
	_, err := d.Control(ToEndpoint, 1, 0, uint16(e.Address), nil) // clear ENDPOINT_HALT
	return err
}

// Isochronous endpoints keep a queue of about 16 ms of packets.

func (e *Endpoint) depth() int { return max(128>>e.exponent(), 4) }

// slotSize is the room for a packet in the buffer.
func (e *Endpoint) slotSize() int { return 1 << bits.Len(uint(e.perInterval()-1)) }

// queue hands packet number e.packet to the controller.
func (e *Endpoint) queue(size int) {
	// the number of bursts, and of packets in the last one, less one
	packets := max((size+e.MaxPacket-1)/e.MaxPacket, 1)
	bursts := uint32((packets - 1) / (e.burst + 1))
	last := uint32((packets - 1) % (e.burst + 1))
	at := e.packet % e.depth() * e.slotSize()
	e.ring.add(trb{e.buf.addr + uint64(at), uint32(size),
		trbSIA | last<<16 | trbIsoch<<10 | bursts<<7 | trbIOC | trbISP})
	e.packet++
	e.pending++
	e.d.c.w.Write(e.d.c.db+e.d.slot*4, e.id())
}

// finished waits for the oldest packet in flight and returns its size.
func (e *Endpoint) finished() (int, error) {
	ev, err := e.event(e.Timeout)
	if err != nil {
		return 0, err
	}
	e.pending--
	if ev.code() != success && ev.code() != shortPacket {
		return 0, nil // lost: isochronous packets are not repeated
	}
	return e.moved(ev), nil
}

func (e *Endpoint) writePacket(p []byte) (int, error) {
	if len(p) > e.perInterval() {
		return 0, errors.New("usb: packet too long")
	}
	if err := e.grow(e.depth() * e.slotSize()); err != nil {
		return 0, err
	}
	for e.pending == e.depth() || len(e.done) > 0 {
		if _, err := e.finished(); err != nil {
			return 0, err
		}
	}
	copy(e.buf.b[e.packet%e.depth()*e.slotSize():], p)
	e.queue(len(p))
	return len(p), nil
}

// Flush waits until the packets written to an isochronous endpoint are sent.
func (e *Endpoint) Flush() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.Type == Isochronous && e.Address&In == 0 && e.pending > 0 {
		if _, err := e.finished(); err != nil {
			return err
		}
	}
	return nil
}

func (e *Endpoint) readPacket(p []byte) (int, error) {
	if err := e.grow(e.depth() * e.slotSize()); err != nil {
		return 0, err
	}
	for e.pending < e.depth() {
		e.queue(e.perInterval())
	}
	oldest := e.packet % e.depth() * e.slotSize()
	n, err := e.finished()
	return copy(p, e.buf.b[oldest:][:n]), err
}

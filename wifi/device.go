package wifi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Every message to or from the firmware has a header of 12 bytes (SDPCM):
// length, its complement, sequence number, channel, length of the next
// message in 16-byte units, offset of the data, flow control and the last
// sequence number the other side has room for.
const (
	headerSize = 12
	peekSize   = 64 // read first, to learn the length
	bufferSize = 16 << 10

	controlChannel = 0
	eventChannel   = 1
	dataChannel    = 2

	// the data of the last two start with a header of 4 bytes (BDC):
	// version, priority, interface and extra length in words
	bdcSize = 4

	// credits that only commands may use, so that data cannot lock them out
	reserved = 2

	maxGroup = 10 // messages in one transfer, which fit into bufferSize
)

const frameSize = 1518 + 4 // Ethernet, with a VLAN tag

var (
	errTimeout = errors.New("the firmware does not answer")
	errCrashed = errors.New("the firmware crashed")
	errClosed  = errors.New("the device is closed")
)

// Device is the Wi-Fi chip, and an Ethernet device for the network package.
type Device struct {
	mac net.HardwareAddr

	bus      sync.Mutex // guards chip, tx, seq and credit
	chip     chip
	tx       []byte
	rx       []byte // only for run
	next     int    // length of the next message, if known
	seq      uint8
	credit   uint8
	credited chan struct{}
	groups   bool // the firmware takes groups of messages
	closing  atomic.Bool
	dead     chan struct{} // closed after err is set
	err      error

	commands sync.Mutex // one command at a time
	id       uint16
	replies  chan []byte

	received chan []byte // Ethernet frames
	free     stack
	eapol    chan []byte // frames for the supplicant
	queue    chan []byte // frames to send
	spare    chan []byte

	turns    turns // guards scans; one Scan, Join or Leave at a time
	scans    uint16
	listener atomic.Pointer[chan event]
	up       atomic.Bool
	links    chan bool
	lost     chan struct{}
	wanted   atomic.Pointer[credentials]

	supplicant atomic.Pointer[supplicant]
}

// stack keeps free buffers. The one that was used last, which is still in the
// CPU's caches, is the next.
type stack struct {
	mu   sync.Mutex
	list [][]byte
}

func (s *stack) push(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, b)
}

func (s *stack) pop() (b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.list); n > 0 {
		b, s.list = s.list[n-1], s.list[:n-1]
	}
	return b
}

func newDevice(h host) *Device {
	d := &Device{
		chip:     chip{host: h},
		tx:       make([]byte, bufferSize),
		rx:       make([]byte, bufferSize),
		credit:   4,
		credited: make(chan struct{}, 1),
		dead:     make(chan struct{}),
		replies:  make(chan []byte, 1),
		received: make(chan []byte, 128),
		turns:    turns{busy: make(chan struct{}, 1)},
		eapol:    make(chan []byte, 8),
		queue:    make(chan []byte, 4*maxGroup),
		spare:    make(chan []byte, 4*maxGroup),
		links:    make(chan bool, 16),
		lost:     make(chan struct{}, 1),
	}
	for range cap(d.received) {
		d.free.push(make([]byte, frameSize))
	}
	for range cap(d.spare) {
		d.spare <- make([]byte, 0, frameSize)
	}
	return d
}

// run handles the chip's interrupts, for as long as the chip works.
func (d *Device) run() {
	for failures := 0; failures < 10; {
		if failures == 0 {
			d.chip.WaitCard(time.Second) // look now and then without one, too
		}
		if err := d.service(); err != nil {
			d.err = err
			if failures++; err == errCrashed || err == errClosed {
				break
			}
			continue
		}
		failures = 0
	}
	close(d.dead)
	d.setLink(false)
}

// service does what the chip asks for.
func (d *Device) service() error {
	if d.closing.Load() {
		return errClosed
	}
	d.bus.Lock()
	status := d.chip.read(intStatus) & signals
	if status != 0 {
		d.chip.write(intStatus, status)
	}
	if status&mailboxSignal != 0 {
		if data := d.chip.read(toHostData); data&0x10 != 0 {
			d.chip.err = errCrashed
		}
		d.chip.write(toChip, 2) // acknowledge
	}
	err := d.chip.failed()
	d.bus.Unlock()
	for err == nil {
		var m []byte
		if m, err = d.receive(); m == nil {
			break
		}
		d.dispatch(m)
	}
	return err
}

// receive reads the next message, or nil if there is none.
func (d *Device) receive() ([]byte, error) {
	d.bus.Lock()
	defer d.bus.Unlock()
	c := &d.chip
	n := max(d.next, peekSize)
	d.next = 0
	c.transfer(frames, 0, d.rx[:n], false)
	size := int(binary.LittleEndian.Uint16(d.rx))
	if c.err == nil && size == 0 {
		return nil, nil
	}
	if c.err == nil && (size^int(binary.LittleEndian.Uint16(d.rx[2:])) != 0xffff ||
		size < headerSize || size > len(d.rx)-blockSize[frames] || int(d.rx[7]) > size) {
		c.err = fmt.Errorf("bad message header % x", d.rx[:headerSize])
	}
	if c.err == nil && size > n {
		c.transfer(frames, 0, d.rx[n:n+padded(size-n)], false)
	}
	if err := c.failed(); err != nil {
		c.abort(1, writeCountLow+2)
		return nil, errors.Join(err, c.failed())
	}
	d.next = padded(int(d.rx[6]) * 16)
	if credit := d.rx[9]; credit-d.seq <= 0x40 {
		d.credit = credit
		notify(d.credited)
	}
	return d.rx[:size], nil
}

// padded rounds a length up to one that takes a single transfer.
func padded(n int) int {
	if n > blockSize[frames] {
		return (n + blockSize[frames] - 1) &^ (blockSize[frames] - 1)
	}
	return (n + 3) &^ 3
}

// abort ends a broken transfer of a message. The chip then counts the rest of
// its bytes down to zero.
func (c *chip) abort(direction byte, count uint32) {
	c.writeByte(card, ioAbort, frames)
	c.writeByte(backplane, frameControl, direction)
	c.until("abort", 100*time.Millisecond, func() bool {
		return c.readByte(backplane, count)|c.readByte(backplane, count+1) == 0
	})
}

func (d *Device) dispatch(m []byte) {
	channel, m := m[5]&0xf, m[m[7]:]
	if channel == controlChannel {
		select {
		case d.replies <- bytes.Clone(m):
		default: // nobody waits for it any more
		}
		return
	}
	if len(m) < bdcSize || len(m) < bdcSize+int(m[3])*4 {
		return // only a header: news about credits
	}
	m = m[bdcSize+int(m[3])*4:]
	switch {
	case channel == eventChannel:
		if e, ok := parseEvent(m); ok {
			d.handle(e)
		}
	case channel != dataChannel || len(m) < 14 || len(m) > frameSize:
	case binary.BigEndian.Uint16(m[12:]) == etherEAPOL:
		select {
		case d.eapol <- bytes.Clone(m):
		default:
		}
	default:
		if b := d.free.pop(); b != nil { // or else nobody reads them: lost
			d.received <- b[:copy(b[:frameSize], m)]
		}
	}
}

// send sends messages on a channel as soon as the firmware has room, several in
// one transfer if it can take them apart.
func (d *Device) send(channel byte, reserve int8, messages ...[]byte) error {
	for len(messages) > 0 {
		n, err := d.sendSome(channel, reserve, messages)
		if err != nil {
			return err
		}
		messages = messages[n:]
	}
	return nil
}

// sendSome sends at least the first message and returns how many it sent.
func (d *Device) sendSome(channel byte, reserve int8, messages [][]byte) (int, error) {
	d.bus.Lock()
	for start := time.Now(); int8(d.credit-d.seq) <= reserve; d.bus.Lock() {
		d.bus.Unlock()
		select {
		case <-d.dead:
			return 0, d.err
		case <-d.credited:
		case <-time.After(10 * time.Millisecond):
			if time.Since(start) > time.Second {
				return 0, errTimeout
			}
		}
	}
	defer d.bus.Unlock()
	count := 1
	if d.groups {
		count = min(len(messages), maxGroup, int(int8(d.credit-d.seq)-reserve))
	}
	size := 0
	for i, m := range messages[:count] {
		size += d.pack(size, channel, m, i == count-1)
	}
	end := padded(size)
	clear(d.tx[size:end])
	putLength(d.tx, size) // the first one has that of the whole group
	d.chip.transfer(frames, 0, d.tx[:end], true)
	if err := d.chip.failed(); err != nil {
		d.chip.abort(2, writeCountLow)
		return 0, errors.Join(err, d.chip.failed())
	}
	return count, nil
}

// pack puts a message into d.tx and returns its length with the padding. In a
// group the first header has 8 more bytes after the lengths: the length of this
// message less 4, 1 for the last one, and the length of the padding.
func (d *Device) pack(at int, channel byte, m []byte, last bool) int {
	b, h := d.tx[at:], 4
	if d.groups {
		h += 8
	}
	n := h + copy(b[h:], []byte{d.seq, channel, 0, byte(h + 8), 0, 0, 0, 0})
	d.seq++
	if channel == dataChannel {
		n += copy(b[n:], []byte{2 << 4, 0, 0, 0})
	}
	n += copy(b[n:], m)
	pad := 0
	if !last {
		pad = -n & 3
	} else if at > 0 {
		pad = padded(at+n) - at - n
	}
	clear(b[n : n+pad])
	putLength(b, n)
	if d.groups {
		binary.LittleEndian.PutUint32(b[4:], uint32(n-4))
		if last {
			b[7] = 1
		}
		binary.LittleEndian.PutUint32(b[8:], uint32(pad)<<16)
	}
	return n + pad
}

// putLength starts a header with the length and its complement.
func putLength(b []byte, n int) {
	binary.LittleEndian.PutUint16(b, uint16(n))
	binary.LittleEndian.PutUint16(b[2:], ^uint16(n))
}

// transmit sends the frames of WriteFrame, together those that came while the
// bus was busy.
func (d *Device) transmit() {
	group := make([][]byte, 0, maxGroup)
	for {
		select {
		case <-d.dead:
			return
		case f := <-d.queue:
			group = append(group[:0], f)
		}
		for more := true; more && len(group) < maxGroup; {
			select {
			case f := <-d.queue:
				group = append(group, f)
			default:
				more = false
			}
		}
		d.send(dataChannel, reserved, group...) // a lost frame is for TCP to notice
		for _, f := range group {
			d.spare <- f[:0]
		}
	}
}

// Commands to the firmware. Most settings are variables with a name.
const (
	cmdUp           = 2
	cmdSetInfra     = 20
	cmdSetAuth      = 22
	cmdSetSSID      = 26
	cmdDisassociate = 52
	cmdSetPM        = 86
	cmdAuthorize    = 121
	cmdGetVar       = 262
	cmdSetVar       = 263
)

const commandSize = 16 // of the header: command, length, flags and id, status

// firmwareError is the reason why the firmware refused a command.
type firmwareError int32

func (e firmwareError) Error() string { return fmt.Sprintf("firmware error %d", int32(e)) }

// command sends a command and returns the answer, which is as long as data.
func (d *Device) command(cmd uint32, set bool, data []byte) ([]byte, error) {
	d.commands.Lock()
	defer d.commands.Unlock()
	select { // an answer that came too late
	case <-d.replies:
	default:
	}
	d.id++
	flags := uint32(d.id) << 16
	if set {
		flags |= 2
	}
	le := binary.LittleEndian
	h := le.AppendUint32(le.AppendUint32(nil, cmd), uint32(len(data)))
	h = le.AppendUint32(le.AppendUint32(h, flags), 0)
	if err := d.send(controlChannel, 0, append(h, data...)); err != nil {
		return nil, err
	}
	timeout := time.After(3 * time.Second)
	for {
		select {
		case <-d.dead:
			return nil, d.err
		case <-timeout:
			return nil, errTimeout
		case r := <-d.replies:
			if len(r) < commandSize || le.Uint16(r[10:]) != d.id {
				continue
			}
			if status := int32(le.Uint32(r[12:])); status != 0 {
				return nil, firmwareError(status)
			}
			return r[commandSize:], nil
		}
	}
}

func (d *Device) set(cmd, v uint32) error {
	_, err := d.command(cmd, true, binary.LittleEndian.AppendUint32(nil, v))
	return err
}

// setVar sets a variable to the bytes of value, see binary.Append.
func (d *Device) setVar(name string, value any) error {
	b, err := binary.Append(append([]byte(name), 0), binary.LittleEndian, value)
	if err == nil {
		_, err = d.command(cmdSetVar, true, b)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// getVar returns the first size bytes of a variable.
func (d *Device) getVar(name string, size int) ([]byte, error) {
	b := make([]byte, max(size, len(name)+1))
	copy(b, name)
	r, err := d.command(cmdGetVar, false, b)
	if err == nil && len(r) < size {
		err = errors.New("short answer")
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return r[:size], nil
}

// HardwareAddr returns the MAC address.
func (d *Device) HardwareAddr() net.HardwareAddr { return d.mac }

// ReadFrame waits for an Ethernet frame and copies it into buf.
func (d *Device) ReadFrame(buf []byte) (int, error) {
	select {
	case b := <-d.received:
		n := copy(buf, b)
		d.free.push(b)
		return n, nil
	case <-d.dead:
		return 0, fmt.Errorf("wifi: %w", d.err)
	}
}

// WriteFrame sends an Ethernet frame, soon. Without a link it is lost.
func (d *Device) WriteFrame(frame []byte) error {
	if !d.up.Load() {
		return nil
	}
	if len(frame) > frameSize {
		return fmt.Errorf("wifi: frame of %d bytes", len(frame))
	}
	select {
	case b := <-d.spare:
		d.queue <- append(b, frame...) // as many fit as there are
		return nil
	case <-d.dead:
		return fmt.Errorf("wifi: %w", d.err)
	}
}

// Link returns the channel that receives true when the chip has joined a
// network and false when it has lost it.
func (d *Device) Link() <-chan bool { return d.links }

func (d *Device) setLink(up bool) {
	if d.up.Swap(up) == up {
		return
	}
	for {
		select {
		case d.links <- up:
			return
		default:
		}
		select { // nobody reads: forget the oldest
		case <-d.links:
		default:
		}
	}
}

func notify(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

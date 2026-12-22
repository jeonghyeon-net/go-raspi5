// Package sdhci drives the BCM2712's two SD host controllers (SDHCI 3.0): one
// has the SD card slot, the other the Wi-Fi chip.
package sdhci

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Base addresses and interrupts of the controllers.
const (
	Card, CardSPI = 0x10_00ff_f000, 273
	WiFi, WiFiSPI = 0x10_0110_0000, 274
)

// The registers, as 32-bit words.
const (
	blocks   = 0x04 // block size, block count
	argument = 0x08
	command  = 0x0c // transfer mode, command
	response = 0x10
	state    = 0x24 // present state
	control  = 0x28 // host control 1, power
	clock    = 0x2c // clock, data timeout, software reset
	status   = 0x30 // interrupts: normal, error
	statusEn = 0x34
	signalEn = 0x38
	control2 = 0x3c // auto CMD status, host control 2
	capsReg  = 0x40
	admaAddr = 0x58

	cfgCtrl   = 0x400 // Broadcom's own registers
	cfgPinSel = 0x444
	cfgMax50  = 0x5ac
)

const (
	cmdDone    = 1 << 0
	dataDone   = 1 << 1
	readReady  = 1 << 5
	cardInt    = 1 << 8
	noResponse = 1 << 16
	errorBits  = 0x7ff << 16

	resetAll  = 1 << 24
	resetCmd  = 1 << 25
	resetData = 1 << 26

	signal18  = 1 << 19
	tuning    = 1 << 22
	tuned     = 1 << 23
	highSpeed = 1 << 2
	wide      = 1 << 1
)

// Response is the kind of answer a command has.
type Response uint32

const (
	None Response = 0
	R1   Response = 0x1a // also R5, R6 and R7
	R1b  Response = 0x1b // R1, then the card may be busy
	R2   Response = 0x09 // 128 bits, word 3 first
	R3   Response = 0x02 // also R4: no checksum
)

// Timing is a bus mode. SDR50 and faster work at 1.8 V only.
type Timing uint32

const (
	SDR12  Timing = iota // up to 25 MHz, the default
	SDR25                // high speed, up to 50 MHz
	SDR50                // up to 100 MHz
	SDR104               // up to 200 MHz
	DDR50                // up to 50 MHz, both clock edges
)

// ErrNoResponse means that no card answered a command.
var ErrNoResponse = errors.New("sdhci: no response")

// Host is one controller. Its methods may be called from any goroutine.
type Host struct {
	w    mmio.Window
	line mmio.Waiter
	buf  []byte // DMA memory: the data of one transfer,
	addr uint64
	desc []byte // and the descriptors for it
	list uint64
	done chan struct{}
	card chan struct{}

	mu  sync.Mutex // one command at a time
	irq sync.Mutex // statusEn and signalEn
}

// New returns the controller behind w, reset. A transfer can have up to
// maxTransfer bytes.
func New(w mmio.Window, line mmio.Waiter, alloc mmio.Alloc, maxTransfer int) (*Host, error) {
	h := &Host{w: w, line: line, done: make(chan struct{}, 1), card: make(chan struct{}, 1)}
	h.buf, h.addr = alloc(maxTransfer, 64)
	h.desc, h.list = alloc((maxTransfer>>16+1)*8, 64)
	w.Write(cfgPinSel, w.Read(cfgPinSel)&^3|2)       // SD, not eMMC
	w.Write(cfgCtrl, w.Read(cfgCtrl)&^(1<<30)|1<<31) // card present
	if err := h.Reset(); err != nil {
		return nil, err
	}
	go h.serve()
	return h, nil
}

// Reset brings the controller to its initial state: 1 bit at 3.3 V, no clock.
func (h *Host) Reset() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.irq.Lock()
	defer h.irq.Unlock()
	if err := h.reset(resetAll); err != nil {
		return err
	}
	h.w.Write(control2, 0)
	h.w.Write(control, 0xf<<8|2<<3) // 3.3 V on, 32-bit ADMA2
	h.w.Write(statusEn, errorBits|cmdDone|dataDone|readReady)
	return nil
}

func (h *Host) reset(bits uint32) error {
	h.w.Write(clock, h.w.Read(clock)|bits)
	if !mmio.Poll(h.w, clock, bits, 0, 100*time.Millisecond) {
		return errors.New("sdhci: reset timed out")
	}
	return nil
}

// SetClock sets the fastest clock up to hz; 0 stops it.
func (h *Host) SetClock(hz int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	const longest = 0xe << 16 // data timeout
	h.w.Write(clock, longest)
	if hz == 0 {
		return nil
	}
	base := int(h.w.Read(capsReg)>>8&0xff) * 1e6
	div := 0 // 0 is undivided, n divides by 2n
	if hz < base {
		div = min((base+2*hz-1)/(2*hz), 0x3ff)
	}
	v := uint32(longest | div&0xff<<8 | div>>8<<6 | 1)
	h.w.Write(clock, v)
	if !mmio.Poll(h.w, clock, 2, 2, 100*time.Millisecond) {
		return errors.New("sdhci: clock is not stable")
	}
	h.w.Write(clock, v|4) // to the card
	return nil
}

// SetBusWidth uses 1 or 4 data lines.
func (h *Host) SetBusWidth(bits int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mmio.Clear(h.w, control, wide)
	if bits == 4 {
		mmio.Set(h.w, control, wide)
	}
}

// SetTiming sets the bus mode, to be followed by SetClock.
func (h *Host) SetTiming(t Timing) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mmio.Clear(h.w, clock, 4)
	if t == SDR50 || t == SDR104 { // clock the pins from the delay line
		h.w.Write(cfgMax50, h.w.Read(cfgMax50)&^1|1<<31)
	}
	mmio.Clear(h.w, control, highSpeed)
	if t != SDR12 {
		mmio.Set(h.w, control, highSpeed)
	}
	h.w.Write(control2, h.w.Read(control2)&^(7<<16|tuning|tuned)|uint32(t)<<16)
}

// SetVoltage18 switches the signals between 3.3 V and 1.8 V.
func (h *Host) SetVoltage18(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mmio.Clear(h.w, control2, signal18)
	if on {
		mmio.Set(h.w, control2, signal18)
	}
}

// DataLines returns the levels of DAT3-DAT0.
func (h *Host) DataLines() uint32 { return h.w.Read(state) >> 20 & 0xf }

// Command sends a command without data and returns the response, bit 0 of the
// card's register in bit 0 of word 0.
func (h *Host) Command(index int, arg uint32, resp Response) ([4]uint32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.send(index, arg, uint32(resp), 0); err != nil {
		return [4]uint32{}, err
	}
	r := h.response(resp)
	if resp == R1b {
		h.arm()
		defer h.disarm()
		return r, h.finish(index)
	}
	return r, nil
}

// Transfer sends a command and reads or writes len(data) bytes, in blocks of
// blockSize, by DMA.
func (h *Host) Transfer(index int, arg uint32, resp Response, blockSize int, data []byte, write bool) ([4]uint32, error) {
	if len(data) == 0 || len(data) > len(h.buf) || len(data)%blockSize != 0 {
		return [4]uint32{}, fmt.Errorf("sdhci: CMD%d: bad length %d", index, len(data))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for d, off := h.desc, 0; off < len(data); d, off = d[8:], off+1<<16 {
		n := min(len(data)-off, 1<<16)
		attr := uint32(0x21) // transfer, valid
		if off+n == len(data) {
			attr |= 2 // end
		}
		binary.LittleEndian.PutUint32(d, uint32(n)<<16|attr) // 64 KiB is 0
		binary.LittleEndian.PutUint32(d[4:], uint32(h.addr)+uint32(off))
	}
	mode := uint32(1) // DMA
	if write {
		mmio.Copy(h.buf, data)
	} else {
		mode |= 1 << 4
	}
	if len(data) > blockSize {
		mode |= 1<<5 | 1<<1 // several blocks, counted
	}
	h.w.Write(admaAddr, uint32(h.list))
	h.w.Write(admaAddr+4, uint32(h.list>>32))
	h.w.Write(blocks, uint32(len(data)/blockSize)<<16|uint32(blockSize))
	if err := h.send(index, arg, uint32(resp)|1<<5, mode); err != nil {
		return [4]uint32{}, err
	}
	if len(data) > 256 || !h.soon() {
		h.arm()
		defer h.disarm()
	}
	r := h.response(resp)
	if err := h.finish(index); err != nil {
		return r, err
	}
	if !write {
		mmio.Copy(data, h.buf)
	}
	return r, nil
}

// Tune finds the moment to sample the data lines, for SDR50 and SDR104, with
// the card's tuning command (19).
func (h *Host) Tune(index int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tune(index, 100*time.Microsecond) == nil {
		return nil
	}
	return h.tune(index, time.Millisecond)
}

func (h *Host) tune(index int, pause time.Duration) error {
	h.w.Write(control2, h.w.Read(control2)&^tuned|tuning)
	for i := range 64 {
		h.w.Write(blocks, 1<<16|64)
		h.w.Write(status, ^uint32(0))
		h.w.Write(argument, 0)
		h.w.Write(command, uint32(index)<<24|uint32(R1|1<<5)<<16|1<<4)
		if !mmio.Poll(h.w, status, readReady, readReady, 150*time.Millisecond) {
			break
		}
		if i >= 38 { // the BCM2712 needs 40, and then time for the result
			pause = time.Millisecond
		}
		time.Sleep(pause)
		if c := h.w.Read(control2); c&tuning == 0 {
			if c&tuned == 0 {
				break
			}
			h.w.Write(status, ^uint32(0))
			return nil
		}
	}
	mmio.Clear(h.w, control2, tuning|tuned)
	return errors.Join(errors.New("sdhci: tuning failed"), h.reset(resetCmd|resetData))
}

// send issues a command and waits for the response.
func (h *Host) send(index int, arg, flags, mode uint32) error {
	inhibit := uint32(1)
	if index == 12 {
		flags |= 3 << 6 // abort
	} else if flags&(1<<5) != 0 || flags&3 == 3 {
		inhibit |= 2 // needs the data lines
	}
	if !mmio.Poll(h.w, state, inhibit, 0, time.Second) {
		return errors.Join(fmt.Errorf("sdhci: CMD%d: bus is busy", index), h.reset(resetCmd|resetData))
	}
	h.w.Write(status, ^uint32(0))
	h.w.Write(argument, arg)
	h.w.Write(command, uint32(index)<<24|flags<<16|mode)
	for start := time.Now(); h.w.Read(status)&(cmdDone|errorBits) == 0; {
		if d := time.Since(start); d > time.Second {
			break
		} else if d > 50*time.Microsecond {
			time.Sleep(20 * time.Microsecond)
		}
	}
	return h.check(index, cmdDone)
}

func (h *Host) response(resp Response) (r [4]uint32) {
	for i := range r {
		r[i] = h.w.Read(response + uint32(i)*4)
	}
	if resp == R2 { // the controller leaves the checksum, 8 bits, out
		r = [4]uint32{r[0] << 8, r[1]<<8 | r[0]>>24, r[2]<<8 | r[1]>>24, r[3]<<8 | r[2]>>24}
	}
	return r
}

// soon waits for the end of a short transfer, which takes less time than an
// interrupt and the goroutines behind it, or returns false.
func (h *Host) soon() bool {
	for start := time.Now(); h.w.Read(status)&(dataDone|errorBits) == 0; {
		if time.Since(start) > 20*time.Microsecond {
			return false
		}
	}
	return true
}

// finish waits for the end of the data or of the busy signal.
func (h *Host) finish(index int) error {
	for start := time.Now(); h.w.Read(status)&(dataDone|errorBits) == 0 && time.Since(start) < 5*time.Second; {
		wait(h.done, time.Second) // h.done may still tell of the last command
	}
	return h.check(index, dataDone)
}

// check returns the error of the last command, if it has one or want is not
// set, and makes the controller ready for the next.
func (h *Host) check(index int, want uint32) error {
	s := h.w.Read(status)
	if s&errorBits == 0 && s&want != 0 {
		return nil
	}
	err := fmt.Errorf("sdhci: CMD%d: error status %#x", index, s>>16)
	if s&noResponse != 0 {
		err = fmt.Errorf("%w to CMD%d", ErrNoResponse, index)
	} else if s&errorBits == 0 {
		err = fmt.Errorf("sdhci: CMD%d timed out", index)
	}
	if e := h.reset(resetCmd | resetData); e != nil {
		return errors.Join(err, e)
	}
	return err
}

// WaitCard waits for the interrupt of an SDIO card, or returns false after
// timeout (0: never). The card must be told to clear it before the next call.
func (h *Host) WaitCard(timeout time.Duration) bool {
	drain(h.card)
	h.enable(statusEn, cardInt, true)
	h.enable(signalEn, cardInt, true)
	ok := wait(h.card, timeout)
	if !ok {
		h.enable(signalEn, cardInt, false)
		h.enable(statusEn, cardInt, false)
	}
	return ok
}

// arm turns on the interrupt for the end of the command that was sent last. If
// it has ended already, the interrupt comes at once.
func (h *Host) arm() {
	drain(h.done)
	h.enable(signalEn, dataDone|errorBits, true)
}

func (h *Host) disarm() { h.enable(signalEn, dataDone|errorBits, false) }

func (h *Host) enable(reg, bits uint32, on bool) {
	h.irq.Lock()
	defer h.irq.Unlock()
	if on {
		mmio.Set(h.w, reg, bits)
	} else {
		mmio.Clear(h.w, reg, bits)
	}
}

// serve passes interrupts on. Each stays off until it is asked for again.
func (h *Host) serve() {
	for {
		h.line.Wait(0)
		h.irq.Lock()
		s := h.w.Read(status) & h.w.Read(signalEn)
		mmio.Clear(h.w, signalEn, s)
		mmio.Clear(h.w, statusEn, s&cardInt)
		h.irq.Unlock()
		if s&cardInt != 0 {
			notify(h.card)
		}
		if s&^cardInt != 0 {
			notify(h.done)
		}
	}
}

func notify(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func drain(c chan struct{}) {
	select {
	case <-c:
	default:
	}
}

func wait(c chan struct{}, timeout time.Duration) bool {
	if timeout == 0 {
		<-c
		return true
	}
	select {
	case <-c:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Package i2c talks to the devices on an I2C bus.
//
//	bus, err := i2c.Open(1, 400_000) // SDA is GPIO 2, SCL is GPIO 3
//	id := make([]byte, 1)
//	err = bus.Tx(0x76, []byte{0xd0}, id) // read register 0xd0
package i2c

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/gpio"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// ErrNACK means that no device acknowledged the address, or that the device
// refused a byte.
var ErrNACK = errors.New("not acknowledged")

// Registers of the DesignWare I2C controller.
const (
	regCON          = 0x00
	regTAR          = 0x04
	regDATACMD      = 0x10
	regHCNT         = 0x1c // fast mode SCL high and low time
	regLCNT         = 0x20
	regINTRMASK     = 0x30
	regINTR         = 0x34
	regRXTL         = 0x38
	regTXTL         = 0x3c
	regCLRINTR      = 0x40
	regENABLE       = 0x6c
	regSTATUS       = 0x70
	regTXFLR        = 0x74
	regRXFLR        = 0x78
	regSDAHOLD      = 0x7c
	regABRTSOURCE   = 0x80
	regENABLESTATUS = 0x9c
	regSPKLEN       = 0xa0

	cmdREAD, cmdSTOP, cmdRESTART = 1 << 8, 1 << 9, 1 << 10

	intRXFULL, intTXEMPTY, intTXABRT, intSTOP = 1 << 2, 1 << 4, 1 << 6, 1 << 9

	statusMASTER = 1 << 5 // a transfer is going on

	clockHz  = 200_000_000            // RP1's system clock
	depth    = 16                     // FIFO entries used
	patience = 250 * time.Millisecond // for a device that holds SCL low
)

// pin is a *gpio.Pin.
type pin interface {
	Alt(function int, pull gpio.Pull)
	Input(pull gpio.Pull)
	Output()
	Set(high bool)
	Get() bool
}

// Bus is an I2C bus. Its methods may be called from any goroutine.
type Bus struct {
	mu       sync.Mutex
	w        mmio.Window
	line     mmio.Waiter
	sda, scl pin
}

func (b *Bus) setSpeed(hz int) error {
	if hz < 2000 || hz > 1_000_000 {
		return fmt.Errorf("i2c: %d Hz is not between 2 kHz and 1 MHz", hz)
	}
	const spike = 50 * clockHz / 1e9 // ns, shorter pulses are ignored
	period := uint32((clockHz + hz - 1) / hz)
	low := period * 3 / 5 // this ratio meets the limits of every mode
	b.mu.Lock()
	defer b.mu.Unlock()
	b.disable()
	b.w.Write(regSPKLEN, spike)
	b.w.Write(regLCNT, low-1)
	b.w.Write(regHCNT, period-low-spike-7)
	b.w.Write(regSDAHOLD, 300*clockHz/1e9) // ns
	b.w.Write(regTXTL, depth/2)
	b.connect()
	return nil
}

// connect gives the pins to the controller.
func (b *Bus) connect() {
	const function = 3 // I2C, on every pin that has it
	b.sda.Alt(function, gpio.PullUp)
	b.scl.Alt(function, gpio.PullUp)
}

// Tx writes w to the device at addr, then reads len(r) bytes, with a repeated
// start in between. Addresses above 0x7f are sent as 10-bit addresses. If w
// and r are empty it sends only the address: the error is ErrNACK if there is
// no such device.
func (b *Bus) Tx(addr uint16, w, r []byte) error {
	if addr > 0x3ff {
		return fmt.Errorf("i2c: no address %#x", addr)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	err := b.tx(addr, w, r)
	if err != nil {
		if !errors.Is(err, ErrNACK) {
			b.recover()
		}
		return fmt.Errorf("i2c: device %#02x: %w", addr, err)
	}
	return nil
}

func (b *Bus) tx(addr uint16, w, r []byte) error {
	con := uint32(1<<6 | 1<<5 | 2<<1 | 1) // no slave, repeated start, fast, master
	tar := uint32(addr)
	if addr > 0x7f {
		con |= 1 << 4
		tar |= 1 << 12
	}
	if len(w)+len(r) == 0 {
		tar |= 1<<16 | 1<<11 // SMBus quick command,
		w = []byte{0}        // started by a byte that is not sent
	}
	b.w.Write(regCON, con)
	b.w.Write(regTAR, tar)
	b.w.Write(regENABLE, 1)
	b.w.Read(regCLRINTR)
	defer b.disable()

	sent, got, total := 0, 0, len(w)+len(r)
	for {
		status := b.w.Read(regINTR)
		for n := b.w.Read(regRXFLR); n > 0 && got < len(r); n-- {
			r[got] = byte(b.w.Read(regDATACMD))
			got++
		}
		switch {
		case status&intTXABRT != 0:
			return b.aborted()
		case status&intSTOP != 0 && sent == total && got == len(r):
			return nil
		case status&intSTOP != 0:
			return errors.New("transfer ended early")
		}
		// as many commands as fit, and reads as their answers fit
		for room := depth - b.w.Read(regTXFLR); room > 0 && sent < total && sent-len(w)-got < depth; room-- {
			cmd := uint32(cmdREAD)
			if sent < len(w) {
				cmd = uint32(w[sent])
			} else if sent == len(w) && sent > 0 {
				cmd |= cmdRESTART
			}
			if sent++; sent == total {
				cmd |= cmdSTOP
			}
			b.w.Write(regDATACMD, cmd)
		}
		mask := uint32(intTXABRT | intSTOP)
		if left := len(r) - got; left > 0 {
			b.w.Write(regRXTL, uint32(min(left, depth/2)-1))
			mask |= intRXFULL
		}
		if sent < total && sent-len(w)-got < depth {
			mask |= intTXEMPTY
		}
		b.w.Write(regINTRMASK, mask)
		if !b.line.Wait(patience) {
			return os.ErrDeadlineExceeded
		}
	}
}

// aborted returns why the controller gave up, after its stop condition.
func (b *Bus) aborted() error {
	source := b.w.Read(regABRTSOURCE)
	mmio.Poll(b.w, regSTATUS, statusMASTER, 0, 10*time.Millisecond)
	if source&0x1f != 0 { // address, 10-bit address, data or general call
		return ErrNACK
	}
	return fmt.Errorf("transfer aborted, reason %#x", source&0x1ffff)
}

func (b *Bus) disable() {
	b.w.Write(regINTRMASK, 0)
	b.w.Write(regENABLE, 0)
	mmio.Poll(b.w, regENABLESTATUS, 1, 0, 10*time.Millisecond)
}

// recover frees the bus from a device that waits for the rest of a transfer
// and holds SDA low: clock pulses until it lets go, then a stop condition.
func (b *Bus) recover() {
	const half = 5 * time.Microsecond
	set := func(p pin, high bool) { // open drain
		if high {
			p.Input(gpio.PullUp)
		} else {
			p.Set(false)
			p.Output()
		}
		for start := time.Now(); time.Since(start) < half; {
		}
	}
	set(b.sda, true)
	set(b.scl, true)
	for i := 0; i < 9 && !b.sda.Get(); i++ {
		set(b.scl, false)
		set(b.scl, true)
	}
	set(b.scl, false)
	set(b.sda, false)
	set(b.scl, true)
	set(b.sda, true)
	b.connect()
}

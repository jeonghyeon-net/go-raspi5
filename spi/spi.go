// Package spi talks to the devices on an SPI bus.
//
//	dev, err := spi.Open(0, 0, 10_000_000, spi.Mode0) // chip select GPIO 8
//	id := make([]byte, 4)
//	err = dev.Tx([]byte{0x9f, 0, 0, 0}, id) // a flash memory's id in id[1:]
package spi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Mode is the clock's polarity and phase.
type Mode uint32

const (
	Mode0 Mode = 0             // clock idles low, data is read at the rising edge
	Mode1 Mode = 1 << 6        // idles low, falling edge (CTRLR0: SCPH)
	Mode2 Mode = 1 << 7        // idles high, falling edge (CTRLR0: SCPOL)
	Mode3 Mode = Mode1 | Mode2 // idles high, rising edge

	// Loopback, added to a mode, connects the output to the input inside the
	// chip, for tests.
	Loopback Mode = 1 << 11 // CTRLR0: SRL
)

// Registers of the DesignWare SSI controller.
const (
	regCTRLR0 = 0x00
	regSSIENR = 0x08
	regSER    = 0x10
	regBAUDR  = 0x14
	regTXFTLR = 0x18
	regRXFTLR = 0x1c
	regTXFLR  = 0x20
	regRXFLR  = 0x24
	regSR     = 0x28
	regIMR    = 0x2c
	regDR     = 0x60 // and the 35 registers after it

	ctrlr0TxOnly = 1 << 8
	srBUSY       = 1 << 0
	srTFE        = 1 << 2 // the transmit FIFO is empty
	intTXE       = 1 << 0
	intRXF       = 1 << 4

	clockHz = 200_000_000 // RP1's system clock
	depth   = 64          // frames in each FIFO
)

// bus is a controller, shared by the devices on it.
type bus struct {
	mu   sync.Mutex
	w    mmio.Window
	line mmio.Waiter
	pop4 func() [4]uint32 // takes 4 frames out of the receive FIFO

	patience time.Duration // more than a full FIFO takes
}

// Device is a device on an SPI bus. Its methods may be called from any
// goroutine.
type Device struct {
	bus     *bus
	cs      interface{ Set(high bool) } // a *gpio.Pin
	mode    Mode
	divider uint32
}

func (b *bus) device(cs interface{ Set(bool) }, hz int, mode Mode) (*Device, error) {
	if hz <= 0 || clockHz/hz > 0xfffe {
		return nil, fmt.Errorf("spi: no %d Hz clock", hz)
	}
	if mode&^(Mode3|Loopback) != 0 {
		return nil, fmt.Errorf("spi: no mode %#x", uint32(mode))
	}
	divider := max(uint32((clockHz+hz-1)/hz), 2)
	return &Device{b, cs, mode, divider + divider&1}, nil
}

// Tx selects the device, sends w and at the same time receives r, which has
// the same length. One of them may be nil, to send zeros or to ignore what is
// received.
func (d *Device) Tx(w, r []byte) error {
	n := max(len(w), len(r))
	if len(w) != n && len(w) != 0 || len(r) != n && len(r) != 0 {
		return errors.New("spi: Tx with different lengths")
	}
	if n == 0 {
		return nil
	}
	b := d.bus
	b.mu.Lock()
	defer b.mu.Unlock()
	// 4 bytes a frame, since an access takes RP1 as long for 1 byte, and the
	// rest one by one
	frame, rest := 4, n&^3
	if rest == 0 {
		frame, rest = 1, n
	}
	b.setup(d, frame, len(r) == 0)
	defer b.w.Write(regSSIENR, 0)
	d.cs.Set(false)
	defer d.cs.Set(true)
	if err := b.transfer(frame, part(w, 0, rest), part(r, 0, rest)); err != nil || rest == n {
		return err
	}
	b.setup(d, 1, len(r) == 0)
	return b.transfer(1, part(w, rest, n), part(r, rest, n))
}

func part(b []byte, from, to int) []byte {
	if len(b) == 0 {
		return nil
	}
	return b[from:to]
}

// setup prepares the controller for frames of size bytes.
func (b *bus) setup(d *Device, size int, txOnly bool) {
	ctrl := uint32(d.mode) | uint32(size*8-1)<<16
	if txOnly {
		ctrl |= ctrlr0TxOnly
	}
	b.w.Write(regSSIENR, 0)
	b.w.Write(regIMR, 0)
	b.w.Write(regSER, 0)
	b.w.Write(regTXFTLR, depth/2)
	b.w.Write(regBAUDR, d.divider)
	b.w.Write(regCTRLR0, ctrl)
	b.w.Write(regSSIENR, 1)
	b.patience = 100*time.Millisecond + 2*time.Second*time.Duration(depth*size*8)*time.Duration(d.divider)/clockHz
}

// transfer moves w and r in frames of size bytes. The chip select is a GPIO,
// so nothing is lost but time when the FIFO runs empty.
func (b *bus) transfer(size int, w, r []byte) error {
	total := max(len(w), len(r)) / size
	for sent, got := 0, 0; ; {
		room := depth
		if len(r) > 0 {
			got += b.receive(r[got*size:], size)
			room -= sent - got // what is on its way has to fit into the receive FIFO
		} else {
			room -= int(b.w.Read(regTXFLR))
		}
		if sent == total && (got == total || len(r) == 0) {
			break
		}
		for ; room > 0 && sent < total; room-- {
			b.w.Write(regDR, load(w, sent, size))
			sent++
		}
		b.w.Write(regSER, 1) // start now that the FIFO is full
		if len(r) > 0 {
			b.w.Write(regRXFTLR, uint32(min(sent-got, depth/2)-1))
			b.w.Write(regIMR, intRXF)
		} else {
			b.w.Write(regIMR, intTXE)
		}
		if !b.line.Wait(b.patience) {
			return fmt.Errorf("spi: %w", os.ErrDeadlineExceeded)
		}
	}
	if !mmio.Poll(b.w, regSR, srTFE|srBUSY, srTFE, b.patience) {
		return fmt.Errorf("spi: %w", os.ErrDeadlineExceeded)
	}
	return nil
}

// load returns the frame with number i in w, zeros if there is no w.
func load(w []byte, i, size int) uint32 {
	switch {
	case len(w) == 0:
		return 0
	case size == 4:
		return binary.BigEndian.Uint32(w[i*4:])
	}
	return uint32(w[i])
}

// receive empties the receive FIFO into r and returns the number of frames.
func (b *bus) receive(r []byte, size int) int {
	n := int(b.w.Read(regRXFLR))
	for i := 0; i < n; {
		if n-i >= 4 {
			for _, v := range b.pop4() {
				store(r, i, size, v)
				i++
			}
		} else {
			store(r, i, size, b.w.Read(regDR))
			i++
		}
	}
	return n
}

func store(r []byte, i, size int, v uint32) {
	if size == 4 {
		binary.BigEndian.PutUint32(r[i*4:], v)
	} else {
		r[i] = byte(v)
	}
}

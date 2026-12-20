package wifi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

// host is the SD host controller the chip is wired to, see sdhci.Host.
type host interface {
	SetClock(hz int) error
	SetBusWidth(bits int)
	SetTiming(t sdhci.Timing)
	SetVoltage18(on bool)
	DataLines() uint32
	Command(index int, arg uint32, resp sdhci.Response) ([4]uint32, error)
	Transfer(index int, arg uint32, resp sdhci.Response, blockSize int, data []byte, write bool) ([4]uint32, error)
	WaitCard(timeout time.Duration) bool
}

// The SDIO functions of the chip.
const (
	card      = 0 // registers of the SDIO standard (CCCR, FBR)
	backplane = 1 // the chip's memory and registers
	frames    = 2 // a FIFO of messages to and from the firmware
)

var blockSize = [...]int{card: 0, backplane: 64, frames: 512}

// Registers of function 0.
const (
	ioEnable   = 0x02
	ioReady    = 0x03
	intEnable  = 0x04
	ioAbort    = 0x06
	busControl = 0x07
	busSpeed   = 0x13
	blockSizes = 0x10 // at 0x100 * function
)

// Registers of function 1. Addresses below show 32 KiB of the backplane.
const (
	windowSize = 0x8000
	word       = 0x8000 // flag: access by 32 bits

	watermark     = 0x10008
	deviceControl = 0x10009
	windowLow     = 0x1000a
	frameControl  = 0x1000d
	clockControl  = 0x1000e
	pullUps       = 0x1000f
	writeCountLow = 0x10019
	busyControl   = 0x1001d
	sleepControl  = 0x1001f

	askCrystal, crystalOn = 0x08, 0x40
	askFast, fastOn       = 0x10, 0x80
)

// The backplane of the CYW43455. A core's wrapper has its clock and reset.
const (
	chipCommon = 0x18000000
	radioCore  = 0x18001000
	armCore    = 0x18002000
	sdioCore   = 0x18004000
	wrapper    = 0x100000

	coreControl = 0x408
	coreReset   = 0x800

	chipID, chipIDMask = 0x64345, 0xfffff // revision 6

	ramStart = 0x198000
	ramSize  = 0xc8000
)

// Registers of the SDIO core.
const (
	intStatus     = sdioCore + 0x20
	intMask       = sdioCore + 0x24
	toChip        = sdioCore + 0x40
	toChipData    = sdioCore + 0x48
	toHostData    = sdioCore + 0x4c
	mailboxSignal = 1 << 7
	signals       = 0xf0 // frames, mailbox and flow control
)

// chip gives access to the chip's memory and registers. After the first error
// it does nothing more and keeps the error in err.
type chip struct {
	host
	window uint32 // the backplane address function 1 shows
	err    error
}

// failed returns the error since the last call.
func (c *chip) failed() error {
	err := c.err
	c.err = nil
	return err
}

func (c *chip) command(index int, arg uint32, resp sdhci.Response) uint32 {
	if c.err != nil {
		return 0
	}
	r, err := c.Command(index, arg, resp)
	c.err = err
	return r[0]
}

// check looks at the error flags of an SDIO response (R5).
func (c *chip) check(function int, addr, resp uint32) {
	if c.err == nil && resp>>8&0xcb != 0 {
		c.err = fmt.Errorf("SDIO function %d, address %#x: error %#x", function, addr, resp>>8&0xff)
	}
}

func (c *chip) readByte(function int, addr uint32) byte {
	r := c.command(52, uint32(function)<<28|addr<<9, sdhci.R1)
	c.check(function, addr, r)
	return byte(r)
}

func (c *chip) writeByte(function int, addr uint32, v byte) {
	c.check(function, addr, c.command(52, 1<<31|uint32(function)<<28|addr<<9|uint32(v), sdhci.R1))
}

// transfer moves whole blocks, then the rest.
func (c *chip) transfer(function int, addr uint32, p []byte, write bool) {
	for len(p) > 0 && c.err == nil {
		size := blockSize[function]
		n, count, flags := len(p), uint32(len(p)), uint32(function)<<28|1<<26
		if n >= size {
			n = min(n/size, 511) * size
			count = 1<<27 | uint32(n/size)
		} else {
			size = n
		}
		if write {
			flags |= 1 << 31
		}
		r, err := c.Transfer(53, flags|addr<<9|count, sdhci.R1, size, p[:n], write)
		c.err = err
		c.check(function, addr, r[0])
		if function == backplane {
			addr += uint32(n)
		}
		p = p[n:]
	}
}

// memory reads or writes the backplane.
func (c *chip) memory(addr uint32, p []byte, write bool) {
	for len(p) > 0 && c.err == nil {
		if w := addr &^ (windowSize - 1); w != c.window {
			for i := range uint32(3) {
				c.writeByte(backplane, windowLow+i, byte(w>>(8+8*i)))
			}
			c.window = w
		}
		n := min(len(p), int(windowSize-addr%windowSize))
		c.transfer(backplane, addr%windowSize|word, p[:n], write)
		addr += uint32(n)
		p = p[n:]
	}
}

func (c *chip) read(addr uint32) uint32 {
	var b [4]byte
	c.memory(addr, b[:], false)
	return binary.LittleEndian.Uint32(b[:])
}

func (c *chip) write(addr, v uint32) {
	c.memory(addr, binary.LittleEndian.AppendUint32(nil, v), true)
}

// until waits for at most a timeout until cond is true.
func (c *chip) until(what string, timeout time.Duration, cond func() bool) {
	for start := time.Now(); c.err == nil && !cond(); time.Sleep(100 * time.Microsecond) {
		if c.err == nil && time.Since(start) > timeout {
			c.err = fmt.Errorf("%s: no answer after %v", what, timeout)
		}
	}
}

// connect finds the chip on the bus and brings the bus to full speed: 4 bits
// at 50 MHz, both edges, as Linux uses on this board.
func (c *chip) connect() {
	const volts33, volts18 = 0xff8000, 1 << 24
	c.err = c.SetClock(400_000)
	time.Sleep(time.Millisecond)
	c.Command(52, 1<<31|ioAbort<<9|8, sdhci.R1) // reset, if it still runs
	var ocr uint32
	c.command(5, 0, sdhci.R3)
	c.until("chip", time.Second, func() bool {
		ocr = c.command(5, volts33|volts18, sdhci.R3)
		return ocr>>31 != 0
	})
	if c.err == nil && ocr&volts18 != 0 {
		c.command(11, 0, sdhci.R1)
		c.SetClock(0)
		c.SetVoltage18(true)
		time.Sleep(5 * time.Millisecond)
		c.SetClock(400_000)
		c.until("1.8 V", 10*time.Millisecond, func() bool { return c.DataLines() == 0xf })
	}
	rca := c.command(3, 0, sdhci.R1) &^ 0xffff
	c.command(7, rca, sdhci.R1b)
	c.writeByte(card, busControl, 2) // 4 bits
	c.writeByte(card, busSpeed, byte(sdhci.DDR50)<<1)
	for f := backplane; f <= frames; f++ {
		c.writeByte(card, uint32(f)<<8+blockSizes, byte(blockSize[f]))
		c.writeByte(card, uint32(f)<<8+blockSizes+1, byte(blockSize[f]>>8))
	}
	if c.err == nil {
		c.SetBusWidth(4)
		c.SetTiming(sdhci.DDR50)
		c.err = c.SetClock(50_000_000)
	}
}

// enable starts SDIO function f.
func (c *chip) enable(f int, timeout time.Duration) {
	c.writeByte(card, ioEnable, 2<<f-2)
	c.until(fmt.Sprint("SDIO function ", f), timeout, func() bool { return c.readByte(card, ioReady)>>f&1 != 0 })
}

// clock asks for a clock and waits for it.
func (c *chip) clock(ask, on byte) {
	c.writeByte(backplane, clockControl, ask)
	c.until("chip clock", time.Second, func() bool { return c.readByte(backplane, clockControl)&on != 0 })
}

// reset restarts a core. The flags are its control bits before, during and
// after the reset.
func (c *chip) reset(core, before, during, after uint32) {
	const clock, force = 1, 2
	core += wrapper
	set := func(flags uint32) {
		c.write(core+coreControl, flags)
		c.read(core + coreControl)
		time.Sleep(10 * time.Microsecond)
	}
	if c.read(core+coreReset)&1 == 0 {
		set(before | clock | force)
		c.write(core+coreReset, 1)
		c.until("core reset", time.Millisecond, func() bool { return c.read(core+coreReset)&1 != 0 })
	}
	set(during | clock | force)
	c.until("core start", 10*time.Millisecond, func() bool {
		c.write(core+coreReset, 0)
		return c.read(core+coreReset)&1 == 0
	})
	set(after | clock)
}

// boot loads the firmware into the chip and starts it.
func (c *chip) boot(firmware, nvram []byte) error {
	const halt, phyClock, phyReset = 0x20, 4, 8
	if len(firmware) < 4 || len(firmware)+len(nvram) > ramSize {
		return errors.New("bad firmware size")
	}
	c.connect()
	c.enable(backplane, time.Second)
	c.clock(0x20|askCrystal, crystalOn)
	c.writeByte(backplane, clockControl, 0x21) // crystal only
	time.Sleep(100 * time.Microsecond)
	c.writeByte(backplane, pullUps, 0)
	if id := c.read(chipCommon); c.err == nil && id&chipIDMask != chipID {
		return fmt.Errorf("unknown chip %#x", id)
	}
	c.writeByte(backplane, sleepControl, 1) // keep awake

	c.reset(armCore, halt, halt, halt)
	c.reset(radioCore, phyReset|phyClock, phyClock, phyClock)
	c.clock(askCrystal, crystalOn)
	c.load(ramStart, firmware)
	c.load(ramStart+ramSize-uint32(len(nvram)), nvram)
	c.write(intStatus, ^uint32(0))
	c.memory(0, firmware[:4], true) // reset vector
	c.reset(armCore, halt, 0, 0)

	c.clock(askFast, fastOn)
	c.writeByte(backplane, clockControl, askFast|2)
	c.write(toChipData, 4<<16) // version of the frame protocol
	c.enable(frames, 3*time.Second)
	c.write(intMask, signals)
	c.writeByte(backplane, watermark, 0x60)
	c.writeByte(backplane, deviceControl, c.readByte(backplane, deviceControl)|0x10)
	c.writeByte(backplane, busyControl, 0x80|0x50)
	c.writeByte(backplane, clockControl, askFast)
	c.writeByte(card, intEnable, 1|1<<backplane|1<<frames)
	return c.failed()
}

// load writes to the chip's memory and reads it back, in whole words: with
// data on both clock edges no odd number of bytes can be sent.
func (c *chip) load(addr uint32, p []byte) {
	p = append(bytes.Clone(p), make([]byte, -len(p)&3)...)
	c.memory(addr, p, true)
	got := make([]byte, len(p))
	c.memory(addr, got, false)
	if c.err == nil && !bytes.Equal(got, p) {
		c.err = errors.New("firmware arrived damaged")
	}
}

// packNVRAM turns the board's calibration text into what the firmware reads:
// "key=value" strings with zero bytes after them and their length at the end.
func packNVRAM(text []byte) []byte {
	var b []byte
	for line := range bytes.Lines(text) {
		line, _, _ = bytes.Cut(line, []byte("#"))
		if line = bytes.TrimSpace(line); bytes.IndexByte(line, '=') > 0 {
			b = append(append(b, line...), 0)
		}
	}
	b = append(b, make([]byte, 4-len(b)%4)...)
	words := uint32(len(b) / 4)
	return binary.LittleEndian.AppendUint32(b, ^words<<16|words)
}

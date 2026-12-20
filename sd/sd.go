// Package sd reads and writes the card in the microSD slot, as a plain
// io.ReaderAt and io.WriterAt. Package disk has the files on it.
//
//	card, err := sd.Open()
//	fsys, err := disk.Open(card)
package sd

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

var (
	ErrNoCard   = errors.New("sd: no card in the slot")
	ErrReadOnly = errors.New("sd: card was opened read-only")
)

const (
	block       = 512
	maxTransfer = 512 << 10
)

// bus is what a card needs of sdhci.Host.
type bus interface {
	Reset() error
	SetClock(hz int) error
	SetBusWidth(bits int)
	SetTiming(t sdhci.Timing)
	SetVoltage18(on bool)
	DataLines() uint32
	Tune(index int) error
	Command(index int, arg uint32, resp sdhci.Response) ([4]uint32, error)
	Transfer(index int, arg uint32, resp sdhci.Response, blockSize int, data []byte, write bool) ([4]uint32, error)
}

// readOnly is the bus of a card that must not change. It passes on only the
// commands listed here, none of which touches anything the card stores.
type readOnly struct {
	bus
	app bool // the last command was 55: the next is an application command
}

const (
	harmless    = 1<<0 | 1<<2 | 1<<3 | 1<<6 | 1<<7 | 1<<8 | 1<<9 | 1<<11 | 1<<12 | 1<<13 | 1<<16 | 1<<17 | 1<<18 | 1<<23 | 1<<55
	harmlessApp = 1<<6 | 1<<41 | 1<<51
)

func (r *readOnly) allow(index int, arg uint32) bool {
	list := uint64(harmless)
	if r.app {
		list = harmlessApp
	} else if index == 6 && arg&0xfffff0 != 0xfffff0 {
		return false // CMD6 may change the bus speed only
	}
	if list>>index&1 == 0 {
		return false
	}
	r.app = index == 55
	return true
}

func (r *readOnly) Command(index int, arg uint32, resp sdhci.Response) ([4]uint32, error) {
	if !r.allow(index, arg) {
		return [4]uint32{}, ErrReadOnly
	}
	return r.bus.Command(index, arg, resp)
}

func (r *readOnly) Transfer(index int, arg uint32, resp sdhci.Response, blockSize int, data []byte, write bool) ([4]uint32, error) {
	if write || !r.allow(index, arg) {
		return [4]uint32{}, ErrReadOnly
	}
	return r.bus.Transfer(index, arg, resp, blockSize, data, write)
}

// slot is the card slot's part of the SoC's always-on GPIO block.
type slot struct{ mmio.Window }

const (
	gpioData, gpioInput = 0x4, 0x8

	signal18 = 1 << 3 // the data lines' supply is 1.8 V, not 3.3 V
	power    = 1 << 4
	empty    = 1 << 5
)

func (s slot) set(pin uint32, on bool) {
	if on {
		mmio.Set(s, gpioData, pin)
	} else {
		mmio.Clear(s, gpioData, pin)
	}
	mmio.Clear(s, gpioInput, pin)
}

// Card is an SD card. Its methods may be called from any goroutine.
type Card struct {
	mu       sync.Mutex
	bus      bus
	slot     slot
	readOnly bool

	rca      uint32 // the card's address on the bus
	size     int64
	byteAddr bool // up to 2 GB, commands count bytes
	counted  bool // has command 23
	mode     mode
}

type mode struct {
	name     string
	function uint32 // for command 6
	timing   sdhci.Timing
	hz       int
	tune     bool
}

var (
	defaultSpeed = mode{"default speed", 0, sdhci.SDR12, 25e6, false}
	highSpeed    = []mode{{"high speed", 1, sdhci.SDR25, 50e6, false}}
	uhs          = []mode{ // fastest first
		{"SDR104", 3, sdhci.SDR104, 200e6, true},
		{"SDR50", 2, sdhci.SDR50, 100e6, true},
		{"DDR50", 4, sdhci.DDR50, 50e6, false},
		{"SDR25", 1, sdhci.SDR25, 50e6, false},
	}
)

func newCard(b bus, s slot, ro bool) (*Card, error) {
	if ro {
		b = &readOnly{bus: b}
	}
	c := &Card{bus: b, slot: s, readOnly: ro}
	err := c.start(true)
	if err != nil && !errors.Is(err, ErrNoCard) {
		if e := c.start(false); e != nil {
			return nil, errors.Join(err, e)
		}
	} else if err != nil {
		return nil, err
	}
	return c, nil
}

// start powers the card up and brings it to its fastest mode, one at 1.8 V if
// fast is set.
func (c *Card) start(fast bool) error {
	mmio.Set(c.slot, gpioInput, empty)
	if c.slot.Read(gpioData)&empty != 0 {
		return ErrNoCard
	}
	c.rca = 0
	// only a power cycle brings a card back to 3.3 V
	if err := c.bus.Reset(); err != nil {
		return fmt.Errorf("sd: %w", err)
	}
	c.slot.set(power, false)
	c.slot.set(signal18, false)
	time.Sleep(20 * time.Millisecond)
	c.slot.set(power, true)
	time.Sleep(10 * time.Millisecond)
	if err := c.bus.SetClock(400e3); err != nil {
		return fmt.Errorf("sd: %w", err)
	}
	time.Sleep(time.Millisecond)

	at18, err := c.identify(fast)
	if err != nil {
		return fmt.Errorf("sd: identifying the card: %w", err)
	}
	if err := c.speedUp(at18); err != nil {
		return fmt.Errorf("sd: setting the bus speed: %w", err)
	}
	return nil
}

// identify takes the card from power-up to the transfer state.
func (c *Card) identify(fast bool) (at18 bool, err error) {
	if _, err := c.bus.Command(0, 0, sdhci.None); err != nil {
		return false, err
	}
	want := uint32(0xff8000) // 2.7-3.6 V
	switch r, err := c.bus.Command(8, 0x1aa, sdhci.R1); {
	case err == nil && r[0]&0xfff == 0x1aa:
		want |= 1<<30 | 1<<28 // more than 2 GB, full power
		if fast {
			want |= 1 << 24 // 1.8 V
		}
	case err != nil && !errors.Is(err, sdhci.ErrNoResponse):
		return false, err
	}
	var ocr uint32
	for start := time.Now(); ocr>>31 == 0; time.Sleep(5 * time.Millisecond) {
		r, err := c.app(41, want, sdhci.R3)
		if errors.Is(err, sdhci.ErrNoResponse) {
			return false, ErrNoCard
		} else if err != nil {
			return false, err
		}
		if ocr = r[0]; time.Since(start) > 2*time.Second {
			return false, errors.New("the card does not become ready")
		}
	}
	c.byteAddr = ocr>>30&1 == 0
	if at18 = fast && ocr>>24&1 != 0; at18 {
		if err := c.to18(); err != nil {
			return false, err
		}
	}

	if _, err := c.bus.Command(2, 0, sdhci.R2); err != nil {
		return false, err
	}
	r, err := c.bus.Command(3, 0, sdhci.R1)
	if err != nil {
		return false, err
	}
	c.rca = r[0] &^ 0xffff
	csd, err := c.bus.Command(9, c.rca, sdhci.R2)
	if err != nil {
		return false, err
	}
	c.size = capacity(csd)
	_, err = c.bus.Command(7, c.rca, sdhci.R1b)
	return at18, err
}

// to18 switches the data lines to 1.8 V. The card holds them low meanwhile.
func (c *Card) to18() error {
	if _, err := c.bus.Command(11, 0, sdhci.R1); err != nil {
		return err
	}
	if err := c.bus.SetClock(0); err != nil {
		return err
	}
	low := c.bus.DataLines() == 0
	c.slot.set(signal18, true)
	c.bus.SetVoltage18(true)
	time.Sleep(10 * time.Millisecond)
	if err := c.bus.SetClock(400e3); err != nil {
		return err
	}
	time.Sleep(2 * time.Millisecond)
	if !low || c.bus.DataLines() != 0xf {
		return errors.New("the card did not switch to 1.8 V")
	}
	return nil
}

func (c *Card) speedUp(at18 bool) error {
	c.mode = defaultSpeed
	if err := c.bus.SetClock(c.mode.hz); err != nil {
		return err
	}
	if c.byteAddr {
		if _, err := c.bus.Command(16, block, sdhci.R1); err != nil {
			return err
		}
	}
	var scr [8]byte // the card's configuration
	if _, err := c.bus.Command(55, c.rca, sdhci.R1); err != nil {
		return err
	}
	if _, err := c.bus.Transfer(51, 0, sdhci.R1, len(scr), scr[:], false); err != nil {
		return err
	}
	c.counted = scr[3]&2 != 0
	if scr[1]&4 != 0 {
		if _, err := c.app(6, 2, sdhci.R1); err != nil {
			return err
		}
		c.bus.SetBusWidth(4)
	}
	if scr[0]&0xf == 0 {
		return nil // version 1.0 has no command 6
	}
	modes := highSpeed
	if at18 {
		modes = uhs
	}
	var st [64]byte
	if err := c.function(0xf, &st); err != nil {
		return err
	}
	for _, m := range modes {
		if st[13]>>m.function&1 == 0 {
			continue
		}
		if err := c.function(1<<31|m.function, &st); err != nil {
			return err
		}
		if uint32(st[16]&0xf) != m.function {
			continue // the card refused
		}
		c.mode = m
		c.bus.SetTiming(m.timing)
		if err := c.bus.SetClock(m.hz); err != nil {
			return err
		}
		if m.tune {
			return c.bus.Tune(19)
		}
		return nil
	}
	return nil
}

// function asks for (bit 31 clear) or sets a function of group 1, the speed.
func (c *Card) function(arg uint32, st *[64]byte) error {
	_, err := c.bus.Transfer(6, 0xfffff0|arg, sdhci.R1, len(st), st[:], false)
	return err
}

// app sends an application command.
func (c *Card) app(index int, arg uint32, resp sdhci.Response) ([4]uint32, error) {
	if r, err := c.bus.Command(55, c.rca, sdhci.R1); err != nil {
		return r, err
	}
	return c.bus.Command(index, arg, resp)
}

// capacity is the card's size from its CSD register.
func capacity(csd [4]uint32) int64 {
	bits := func(hi, lo int) int64 {
		var v int64
		for i := hi; i >= lo; i-- {
			v = v<<1 | int64(csd[i/32]>>(i%32)&1)
		}
		return v
	}
	if bits(127, 126) == 0 {
		return (bits(73, 62) + 1) << (bits(49, 47) + 2) << bits(83, 80)
	}
	return (bits(75, 48) + 1) * 512 << 10
}

// Size returns the card's size in bytes.
func (c *Card) Size() int64 { return c.size }

// ReadOnly reports whether the card was opened with OpenReadOnly.
func (c *Card) ReadOnly() bool { return c.readOnly }

// String tells the card's size and bus mode.
func (c *Card) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("%.1f GB SD card, %s", float64(c.size)/1e9, c.mode.name)
}

// ReadAt implements io.ReaderAt. Long reads that start at a multiple of 512
// bytes are the fastest.
func (c *Card) ReadAt(p []byte, off int64) (int, error) { return c.access(p, off, false) }

// WriteAt implements io.WriterAt. The data is on the card when it returns.
func (c *Card) WriteAt(p []byte, off int64) (int, error) { return c.access(p, off, true) }

func (c *Card) access(p []byte, off int64, write bool) (n int, err error) {
	if off < 0 || write && off+int64(len(p)) > c.size {
		return 0, fmt.Errorf("sd: offset %d is outside the card", off)
	} else if left := c.size - off; int64(len(p)) > left {
		p, err = p[:max(left, 0)], io.EOF
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n < len(p) {
		at, part := (off+int64(n))/block, p[n:]
		if skip := int(off+int64(n)) % block; skip != 0 || len(part) < block {
			var buf [block]byte
			if err := c.transfer(buf[:], at, false); err != nil {
				return n, err
			}
			if !write {
				n += copy(part, buf[skip:])
				continue
			}
			k := copy(buf[skip:], part)
			if err := c.transfer(buf[:], at, true); err != nil {
				return n, err
			}
			n += k
			continue
		}
		part = part[:min(len(part)&^(block-1), maxTransfer)]
		if err := c.transfer(part, at, write); err != nil {
			return n, err
		}
		n += len(part)
	}
	return n, err
}

// transfer reads or writes whole blocks. After an error it tunes the bus
// again, then starts the card again at high speed.
func (c *Card) transfer(p []byte, at int64, write bool) error {
	err := c.try(p, at, write)
	if err != nil && !errors.Is(err, ErrReadOnly) {
		c.bus.Command(12, 0, sdhci.R1b) // the card may still be sending
		if !c.mode.tune || c.bus.Tune(19) == nil {
			err = c.try(p, at, write)
		}
		if err != nil {
			if err := c.start(false); err != nil {
				return err
			}
			err = c.try(p, at, write)
		}
	}
	if err != nil {
		return fmt.Errorf("sd: block %d: %w", at, err)
	}
	return nil
}

func (c *Card) try(p []byte, at int64, write bool) error {
	index, n := 17, len(p)/block
	if n > 1 {
		index = 18
	}
	if write {
		index += 7
	}
	if c.byteAddr {
		at *= block
	}
	if n > 1 && c.counted {
		if _, err := c.bus.Command(23, uint32(n), sdhci.R1); err != nil {
			return err
		}
	}
	r, err := c.bus.Transfer(index, uint32(at), sdhci.R1, block, p, write)
	if err != nil {
		return err
	}
	if n > 1 && !c.counted {
		if _, err := c.bus.Command(12, 0, sdhci.R1b); err != nil {
			return err
		}
	}
	if write {
		s, err := c.bus.Command(13, c.rca, sdhci.R1)
		if err != nil {
			return err
		}
		r[0] |= s[0]
	}
	if bad := r[0] & 0xfdf90008; bad != 0 {
		return fmt.Errorf("card status %#x", bad)
	}
	return nil
}

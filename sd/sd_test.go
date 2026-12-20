package sd

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

// card is a model of an SD card, its slot and the bus to it. It answers only
// what a card answers in its present state.
type card struct {
	data []byte
	log  []int // commands; application commands + 100

	old    bool // version 1 card: byte addresses, high speed
	no18   bool // does not switch to 1.8 V
	noTune bool
	gone   bool
	fail   int // data commands that fail

	gpio     map[uint32]uint32
	on       bool
	at18     bool
	app      bool
	state    uint32 // 0 idle, 1 ready, 2 ident, 3 standby, 4 transfer
	function byte
	count    uint32
	clock    int
	width    int
	timing   sdhci.Timing
	tuned    bool
}

const rca = 0xaaaa0000

func newModel() *card {
	c := &card{data: make([]byte, 4<<20), gpio: map[uint32]uint32{}}
	for i := range c.data {
		c.data[i] = byte(i*i>>7 + i)
	}
	return c
}

func (c *card) Read(off uint32) uint32 {
	if off == gpioData && c.gone {
		return c.gpio[off] | empty
	}
	return c.gpio[off]
}

func (c *card) Write(off, v uint32) {
	c.gpio[off] = v
	if off != gpioData {
		return
	}
	if c.on = v&power != 0; !c.on {
		c.at18, c.state, c.function, c.app = false, 0, 0, false
	}
}

func (c *card) Reset() error             { c.width, c.timing, c.tuned, c.clock = 1, 0, false, 0; return nil }
func (c *card) SetClock(hz int) error    { c.clock = hz; return nil }
func (c *card) SetBusWidth(bits int)     { c.width = bits }
func (c *card) SetTiming(t sdhci.Timing) { c.timing = t }
func (c *card) SetVoltage18(on bool)     { c.at18 = on }
func (c *card) supply18() bool           { return c.gpio[gpioData]&signal18 != 0 }
func (c *card) DataLines() uint32 {
	if c.state == 1 && c.log[len(c.log)-1] == 11 && (c.no18 || !c.at18 || !c.supply18() || c.clock == 0) {
		return 0
	}
	return 0xf
}

func (c *card) Tune(index int) error {
	c.log = append(c.log, index)
	if c.noTune || c.timing != sdhci.SDR104 || c.clock != 200e6 || c.function != 3 {
		return errors.New("tuning failed")
	}
	c.tuned = true
	return nil
}

func (c *card) command(index int, arg uint32) (r [4]uint32, err error) {
	if c.app {
		index += 100
	}
	c.app = index == 55
	c.log = append(c.log, index)
	none := r
	if !c.on || c.gone || c.clock == 0 || c.clock > 400e3 && c.state < 3 {
		return none, sdhci.ErrNoResponse
	}
	r[0] = c.state<<9 | 1<<8
	addressed := func(state uint32) {
		if c.state != state || arg>>16 != rca>>16 {
			err = sdhci.ErrNoResponse
		}
	}
	switch index {
	case 0:
		c.state = 0
	case 8:
		if r[0] = arg; c.old {
			return none, sdhci.ErrNoResponse
		}
	case 55:
		if c.state > 2 && arg != rca || c.state < 2 && arg != 0 {
			return none, sdhci.ErrNoResponse
		}
	case 141:
		c.state = 1
		r[0] = 1<<31 | arg&(1<<30|1<<24)
	case 11:
	case 2:
		c.state = 2
	case 3:
		c.state, r[0] = 3, rca|0x500
	case 9:
		addressed(3)
		blocks := uint32(len(c.data))/(512<<10) - 1
		r = [4]uint32{0, blocks << 16, 0, 1 << 30}
		if c.old { // 2 MiB: (511+1) << (1+2) << 9
			r = [4]uint32{0, 1<<15 | 3<<30, 511>>2 | 9<<16, 0}
		}
	case 7:
		addressed(3)
		c.state = 4
	case 13:
		addressed(4)
	case 6, 12, 16, 17, 18, 23, 24, 25, 106, 151:
		if c.state != 4 {
			return none, sdhci.ErrNoResponse
		}
		if index == 23 {
			c.count = arg
		}
	default:
		return none, sdhci.ErrNoResponse
	}
	return r, err
}

func (c *card) Command(index int, arg uint32, resp sdhci.Response) ([4]uint32, error) {
	return c.command(index, arg)
}

func (c *card) Transfer(index int, arg uint32, resp sdhci.Response, blockSize int, data []byte, write bool) ([4]uint32, error) {
	app := c.app
	r, err := c.command(index, arg)
	if err != nil {
		return r, err
	}
	switch {
	case app && index == 51:
		copy(data, []byte{0x02, 0x35, 0x80, 0x03})
		if c.old {
			copy(data, []byte{0x01, 0x25, 0, 0})
		}
	case index == 6:
		clear(data)
		f := byte(arg & 0xf)
		if data[13] = 0x03; c.at18 {
			data[13] = 0x1f
		}
		if arg>>31 != 0 && data[13]>>f&1 != 0 {
			c.function = f
		}
		data[16] = f
	default:
		if c.fail > 0 {
			c.fail--
			return r, errors.New("checksum")
		}
		at := int(arg)
		if !c.old {
			at *= 512
		}
		if len(data) > 512 && !c.old && c.count != uint32(len(data)/512) {
			return r, errors.New("wrong count")
		}
		if write {
			copy(c.data[at:], data)
		} else {
			copy(data, c.data[at:])
		}
	}
	return r, nil
}

func insert(t *testing.T, m *card, ro bool) *Card {
	t.Helper()
	c, err := newCard(m, slot{m}, ro)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestModes(t *testing.T) {
	for _, tt := range []struct {
		name  string
		set   func(*card)
		mode  string
		clock int
		size  int64
	}{
		{"UHS-I", func(*card) {}, "SDR104", 200e6, 4 << 20},
		{"no 1.8 V", func(m *card) { m.no18 = true }, "high speed", 50e6, 4 << 20},
		{"no tuning", func(m *card) { m.noTune = true }, "high speed", 50e6, 4 << 20},
		{"version 1", func(m *card) { m.old = true }, "high speed", 50e6, 2 << 20},
	} {
		m := newModel()
		tt.set(m)
		c := insert(t, m, false)
		if c.mode.name != tt.mode || m.clock != tt.clock || m.width != 4 || c.Size() != tt.size {
			t.Errorf("%s: %v at %d Hz, %d bit, %d bytes", tt.name, c, m.clock, m.width, c.Size())
		}
		if want := tt.mode == "SDR104"; m.at18 != want || m.supply18() != want || m.tuned != want {
			t.Errorf("%s: signals at 1.8 V %v, supply %v, tuned %v", tt.name, m.at18, m.supply18(), m.tuned)
		}
		testIO(t, c, m)
	}
}

func testIO(t *testing.T, c *Card, m *card) {
	t.Helper()
	want := slices.Clone(m.data[:c.Size()])
	for i, r := range []struct{ off, n int }{
		{0, 512}, {512, 4096}, {1, 10}, {500, 24}, {513, 2000}, {1024, 1<<20 + 7}, {511, 1 << 20}, {int(c.Size()) - 9, 9},
	} {
		got := make([]byte, r.n)
		if _, err := c.ReadAt(got, int64(r.off)); err != nil || !bytes.Equal(got, want[r.off:][:r.n]) {
			t.Fatalf("reading %d bytes at %d: wrong data, %v", r.n, r.off, err)
		}
		for j := range got {
			got[j] = byte(i + j*3)
		}
		if n, err := c.WriteAt(got, int64(r.off)); n != r.n || err != nil {
			t.Fatalf("writing %d bytes at %d: %d, %v", r.n, r.off, n, err)
		}
		copy(want[r.off:], got)
		if !bytes.Equal(want, m.data[:c.Size()]) {
			t.Fatalf("writing %d bytes at %d changed something else", r.n, r.off)
		}
	}
	if n, err := c.ReadAt(make([]byte, 10), c.Size()-4); n != 4 || err != io.EOF {
		t.Errorf("reading past the end: %d, %v", n, err)
	}
	if _, err := c.WriteAt(make([]byte, 10), c.Size()-4); err == nil {
		t.Error("wrote past the end")
	}
}

func TestErrors(t *testing.T) {
	m := newModel()
	m.gone = true
	if _, err := newCard(m, slot{m}, false); !errors.Is(err, ErrNoCard) {
		t.Errorf("empty slot: %v", err)
	}
	m.gone = false
	c := insert(t, m, false)
	buf := make([]byte, 1024)
	for fails, mode := range []string{"SDR104", "SDR104", "high speed"} {
		m.fail = fails
		if _, err := c.ReadAt(buf, 0); err != nil || c.mode.name != mode || !bytes.Equal(buf, m.data[:1024]) {
			t.Errorf("after %d errors: %v, %v", fails, c, err)
		}
	}
	m.fail = 1000
	if _, err := c.ReadAt(buf, 0); err == nil {
		t.Error("endless errors are not reported")
	}
	m.fail, m.gone = 0, true
	if _, err := c.ReadAt(buf, 0); !errors.Is(err, ErrNoCard) {
		t.Errorf("card removed: %v", err)
	}
}

// TestReadOnly proves that a card opened read-only gets no command that writes:
// not from the Card's methods, not after errors, and not from any other use of
// its bus.
func TestReadOnly(t *testing.T) {
	m := newModel()
	before := slices.Clone(m.data)
	c := insert(t, m, true)
	if c.mode.name != "SDR104" || !c.ReadOnly() {
		t.Errorf("opened %v, read-only %v", c, c.ReadOnly())
	}
	buf := make([]byte, 2048)
	for _, fails := range []int{0, 1, 2, 5} {
		for _, off := range []int64{0, 512, 3} {
			m.fail = fails
			c.ReadAt(buf, off)
			if n, err := c.WriteAt(buf, off); n != 0 || !errors.Is(err, ErrReadOnly) && fails == 0 {
				t.Errorf("WriteAt: %d, %v", n, err)
			}
		}
	}
	// 106 is ACMD6 (bus width), 141 and 151 are ACMD41 (start) and ACMD51
	// (read SCR); all others read, or select the card and its speed
	allowed := []int{0, 2, 3, 6, 7, 8, 9, 11, 12, 13, 16, 17, 18, 19, 23, 55, 106, 141, 151}
	check := func(what string) {
		t.Helper()
		for _, i := range m.log {
			if !slices.Contains(allowed, i) {
				t.Errorf("%s sent command %d", what, i)
			}
		}
	}
	check("the driver")

	for _, app := range []bool{false, true} {
		for i := range 64 {
			for _, arg := range []uint32{0, 1, ^uint32(0), 0x80fffff1, 0x80ffff1f, 0x80ff1fff} {
				for k := range 3 {
					if c.bus.(*readOnly).app, m.app = false, false; app {
						c.bus.Command(55, rca, sdhci.R1)
					}
					m.log = nil
					switch k {
					case 0:
						c.bus.Command(i, arg, sdhci.R1)
					case 1:
						c.bus.Transfer(i, arg, sdhci.R1, 512, buf[:512], false)
					case 2:
						c.bus.Transfer(i, arg, sdhci.R1, 512, buf[:512], true)
						if len(m.log) > 0 {
							t.Errorf("command %d with data to write was sent", i)
						}
					}
					check("the bus")
					if i == 6 && !app && arg&0xfffff0 != 0xfffff0 && len(m.log) > 0 {
						t.Errorf("CMD6 with argument %#x was sent", arg)
					}
				}
			}
		}
	}
	if !bytes.Equal(before, m.data) {
		t.Error("the card's data changed")
	}
}

func TestConcurrent(t *testing.T) {
	c := insert(t, newModel(), false)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			in, out := bytes.Repeat([]byte{byte(i + 1)}, 100), make([]byte, 100)
			for j := range 200 { // neighbours share blocks
				off := int64(j*800 + i*100)
				c.WriteAt(in, off)
				if c.ReadAt(out, off); !bytes.Equal(in, out) {
					t.Errorf("goroutine %d: lost a write at %d", i, off)
					return
				}
			}
		})
	}
	wg.Wait()
}

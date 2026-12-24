package i2s

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/dmac"
)

type regs map[uint32]uint32

func (r regs) Read(off uint32) uint32 {
	if off == pllStatus && r[pllPower] == 0 {
		return 1 << 31 // locked
	}
	return r[off]
}
func (r regs) Write(off, v uint32) { r[off] = v }

// ring is a DMA transfer of a bench. Waiting for it lets time pass, if there
// is a clock.
type ring struct {
	dmac.Ring
	bench   *bench
	moved   uint64
	stopped bool
}

func (r *ring) Moved() uint64 { return r.moved }
func (r *ring) Stop() error   { r.stopped = true; return nil }
func (r *ring) Wait(n uint64, _ time.Duration) bool {
	for r.bench.clock && r.moved < n {
		r.bench.tick()
	}
	return r.moved >= n
}

// bench is a stream whose output is wired to its input.
type bench struct {
	*Stream
	in, out *ring
	hw      hardware
	clock   bool
	wire    []int32
}

func newBench(t *testing.T, c Config) *bench {
	b := &bench{clock: !c.Slave, hw: hardware{clocks: regs{}, regs: regs{}, offset: 0xa0000, rxReq: 0x1f, txReq: 0x20,
		in: make([]int32, 4*MaxBlock), out: make([]int32, 4*MaxBlock)}}
	b.hw.dma = func(r dmac.Ring) (transfer, error) {
		x := &ring{Ring: r, bench: b}
		if r.ToDevice {
			b.out = x
		} else {
			b.in = x
		}
		return x, nil
	}
	s, err := open(c, b.hw)
	if err != nil {
		t.Fatal(err)
	}
	s.close = func() {}
	b.Stream = s
	return b
}

// tick moves one block out, over the wire and in.
func (b *bench) tick() {
	n := b.out.moved
	b.wire = append(b.wire, b.Stream.out.block(n)...)
	copy(b.Stream.in.block(n), b.Stream.out.block(n))
	b.out.Done(int(n % 2))
	b.out.moved++
	b.in.moved++
}

func block(n, size int) []int32 {
	b := make([]int32, size)
	for i := range b {
		b[i] = int32(n*size+i+1) << 16 // the same in 16, 24 and 32 bits
	}
	return b
}

func TestStream(t *testing.T) {
	for bits, code := range map[int]uint32{16: 2, 24: 4, 32: 5} {
		b := newBench(t, Config{Bits: bits})
		r := b.hw.regs.(regs)
		if r[rcr] != code || r[tcr] != code || r[ccr] != 0x10 || r[dmacr] != 0x30101 || r[cer]&r[ier]&r[irer]&r[iter]&r[rer]&r[ter] != 1 || r[rer+0x40] != 0 {
			t.Errorf("%d bits: registers %#x", bits, r)
		}
		if r[rfcr] != 1 || r[tfcr] != 4 {
			t.Errorf("DMA at FIFO levels %d and %d", r[rfcr], r[tfcr])
		}
		if b.in.Device != 0xa01c0 || b.out.Device != 0xa01c8 || b.in.Size != 64*8 {
			t.Errorf("DMA %+v, %+v", b.in.Ring, b.out.Ring)
		}
		buf := make([]int32, 128)
		for n := range 20 {
			if err := b.Read(buf); err != nil {
				t.Fatal(err)
			}
			// what is written after Read n is sent as block n+2
			if n >= 2 && buf[5] != block(n-2, 128)[5] {
				t.Fatalf("%d bits: read %#x in block %d", bits, buf[5], n)
			}
			if err := b.Write(block(n, 128)); err != nil {
				t.Fatal(err)
			}
		}
		if b.Overruns() != 0 || b.Underruns() != 0 {
			t.Errorf("%d overruns, %d underruns", b.Overruns(), b.Underruns())
		}
		if err := b.Close(); err != nil || !b.in.stopped || !b.out.stopped || r[cer]|r[ier]|r[dmacr] != 0 {
			t.Error("still running after Close")
		}
	}
}

func TestLate(t *testing.T) {
	b := newBench(t, Config{Block: 32})
	b.tick() // nobody reads or writes yet: not an error
	b.tick()
	buf := make([]int32, 64)
	b.Read(buf)           // block 2
	b.Write(block(0, 64)) // block 4
	for range 4 {         // away during blocks 3 to 6
		b.tick()
	}
	b.Read(buf)           // block 6; 3, 4 and 5 are lost
	b.Write(block(1, 64)) // block 8; it is too late for 5, 6 and 7
	if b.Overruns() != 3 || b.Underruns() != 3 {
		t.Errorf("%d overruns, %d underruns, want 3 and 3", b.Overruns(), b.Underruns())
	}
	b.tick()
	b.tick()
	for n := range len(b.wire) / 64 {
		want := map[int]int32{4: 63 << 16, 8: 127 << 16}[n]
		if got := b.wire[n*64+62]; got != want {
			t.Errorf("block %d ends with %#x, want %#x", n, got, want) // silence between
		}
	}
	b.hw.regs.Write(ror, 1)
	if b.Overruns() < 4 {
		t.Error("FIFO overflow not counted")
	}
}

// However late some blocks are, the output soon is two blocks behind the input
// again, and each block that is missing is counted.
func TestLateNow(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for _, long := range []int{1, 2, 7} {
		for _, row := range []int{1, 2, 5} { // blocks that are late one after the other
			b := newBench(t, Config{Block: 32})
			buf := make([]int32, 64)
			last := 0
			for n := range 3000 {
				if err := b.Read(buf); err != nil {
					t.Fatal(err)
				}
				read := b.Stream.in.next - 1
				if n < row || n-last > 10 && n < 2980 && random.IntN(10) == 0 {
					last = n + row - 1
				}
				if n <= last {
					for range 1 + random.IntN(long) {
						b.tick()
					}
				}
				for i := range buf {
					buf[i] = int32(read) + 1
				}
				if err := b.Write(buf); err != nil {
					t.Fatal(err)
				}
				if behind := b.Delay(); n > last+7 && behind != 2 {
					t.Fatalf("%d in a row, up to %d blocks late: block %d goes out %d blocks later, not 2", row, long, n, behind)
				}
			}
			silent, played := uint64(0), map[int32]bool{}
			for n := uint64(2); n < b.out.moved; n++ { // the first can go out in block 2
				if got := b.wire[n*64+62]; got > 0 {
					played[got] = true
				} else {
					silent++
				}
			}
			dropped := b.out.moved - 2 - uint64(len(played))
			if lost := b.Underruns(); lost < max(silent, dropped) || lost > silent+dropped {
				t.Errorf("%d in a row, up to %d blocks late: %d blocks silent, %d of the input missing, %d underruns", row, long, silent, dropped, lost)
			}
		}
	}
}

// Where blocks are missing the sound fades out and in, and nothing is heard twice.
func TestLateSoftly(t *testing.T) {
	for _, late := range []int{1, 2, 5} {
		b := newBench(t, Config{Block: 32})
		buf, loud := make([]int32, 64), make([]int32, 64)
		for i := range loud {
			loud[i] = 1 << 30
		}
		for n := range 40 {
			if err := b.Read(buf); err != nil {
				t.Fatal(err)
			}
			if n == 20 {
				for range late + 1 {
					b.tick()
				}
			}
			if err := b.Write(loud); err != nil {
				t.Fatal(err)
			}
		}
		if b.Underruns() == 0 {
			t.Fatalf("%d late: no block is missing", late)
		}
		sound := b.wire[4*64:]
		least := sound[0]
		for i := 2; i < len(sound); i++ {
			if step := sound[i] - sound[i-2]; max(step, -step) > 1<<30/31 {
				t.Fatalf("%d late: a jump from %#x to %#x", late, sound[i-2], sound[i])
			}
			least = min(least, sound[i])
		}
		if least > 1<<30/31 {
			t.Errorf("%d late: never silent", late)
		}
	}
}

// Work that never ends in time, as when the output runs ahead of the input,
// must not silence it: it goes out a block later.
func TestLateAlways(t *testing.T) {
	b := newBench(t, Config{Block: 32})
	buf := make([]int32, 64)
	b.tick()
	b.out.moved++ // a block that the input never had
	for range 100 {
		if err := b.Read(buf); err != nil {
			t.Fatal(err)
		}
		if err := b.Write(block(1, 64)); err != nil {
			t.Fatal(err)
		}
	}
	if lost := b.Underruns(); lost > 3 {
		t.Errorf("%d of 100 blocks lost", lost)
	}
}

// Without input there is nothing to keep up with: a late block goes out late.
func TestLateOutput(t *testing.T) {
	b := newBench(t, Config{Block: 32})
	for n := range 4 {
		if n == 2 {
			for range 4 {
				b.tick()
			}
		}
		if err := b.Write(block(n, 64)); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		b.tick()
	}
	var sent []int32
	for n := range len(b.wire) / 64 {
		if v := b.wire[n*64+62]; v != 0 {
			sent = append(sent, (v>>16-1)/64)
		}
	}
	if !slices.Equal(sent, []int32{0, 1, 2, 3}) || b.Underruns() == 0 {
		t.Errorf("sent blocks %v, %d underruns", sent, b.Underruns())
	}
}

func TestErrors(t *testing.T) {
	b := newBench(t, Config{Slave: true})
	if len(b.hw.clocks.(regs)) != 0 {
		t.Error("a slave sets clocks")
	}
	if err := b.Read(make([]int32, 128)); !errors.Is(err, ErrClock) {
		t.Errorf("Read without a clock: %v", err)
	}
	if b.Read(make([]int32, 64)) == nil || b.Write(nil) == nil {
		t.Error("wrong block size accepted")
	}
	for _, c := range []Config{{Rate: 7999}, {Rate: 192001}, {Bits: 20}, {Block: 33}, {Block: 16}, {Block: 4096}} {
		if _, err := open(c, b.hw); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestClock(t *testing.T) {
	for _, rate := range []int{8000, 11025, 32000, 44100, 48000, 88200, 96000, 176400, 192000} {
		r := regs{}
		if err := startClock(r, 64*rate); err != nil {
			t.Fatal(err)
		}
		pll := (float64(r[pllMul]) + float64(r[pllMulFrac])/(1<<24)) * crystal
		got := pll / float64(r[pllPost]>>16) / float64(r[pllPost]>>12&7) / float64(r[i2sDiv]) / 64
		if math.Abs(got/float64(rate)-1) > 1e-8 || pll < 1.4e9 || pll > 1.65e9 || r[i2sDiv] > 255 || r[i2sCtrl] != 1<<11|1<<5 {
			t.Errorf("%d Hz: %f Hz from a PLL at %.0f", rate, got, pll)
		}
	}
}

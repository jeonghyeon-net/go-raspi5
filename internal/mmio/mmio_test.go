package mmio

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type reg struct{ v atomic.Uint32 }

func (r *reg) Read(uint32) uint32 { return r.v.Load() }
func (r *reg) Write(_, v uint32)  { r.v.Store(v) }

func TestUpdateFromManyDrivers(t *testing.T) {
	var r reg
	var wg sync.WaitGroup
	for bit := range 32 {
		wg.Go(func() {
			for range 1000 {
				Set(&r, 0, 1<<bit)
				if r.Read(0)&(1<<bit) == 0 {
					t.Errorf("bit %d was lost", bit)
				}
				Clear(&r, 0, 1<<bit)
			}
			Set(&r, 0, 1<<bit)
		})
	}
	wg.Wait()
	if r.Read(0) != 1<<32-1 {
		t.Errorf("%#x", r.Read(0))
	}
	Update(&r, 0, 0xff00, 0x1200)
	if r.Read(0) != 0xffff12ff {
		t.Errorf("Update: %#x", r.Read(0))
	}
}

func TestPoll(t *testing.T) {
	var r reg
	if Poll(&r, 0, 2, 2, time.Millisecond) {
		t.Error("bit that is never set was seen")
	}
	time.AfterFunc(5*time.Millisecond, func() { r.Write(0, 3) })
	if !Poll(&r, 0, 2, 2, 5*time.Second) {
		t.Error("bit was not seen")
	}
}

func TestCopy(t *testing.T) {
	src := make([]byte, 10000)
	for i := range src {
		src[i] = byte(i * 7 >> 3)
	}
	for _, size := range []int{0, 1, 4096, 4097, 9999, 10000, 12000} {
		dst := make([]byte, size)
		n := Copy(dst, src)
		if want := min(size, len(src)); n != want || !bytes.Equal(dst[:n], src[:n]) {
			t.Errorf("%d bytes copied of %d", n, want)
		}
		if n := Copy(src, dst[:n]); n != min(size, len(src)) {
			t.Errorf("%d bytes copied back of %d", n, size)
		}
	}
}

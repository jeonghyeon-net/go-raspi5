//go:build tamago

// Memory checks that a program can use all memory, and that the garbage
// collector leaves time to the last core when there is hardly any left.
package main

import (
	"fmt"
	"log"
	"math"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

func main() {
	limit := debug.SetMemoryLimit(math.MaxInt64)
	fill(int(board.Memory() / 100 * 95))
	runtime.GC()
	debug.SetMemoryLimit(limit)
	fmt.Println("can use 95 % of", board.Memory()>>20, "MB")

	for range 3 {
		ready := make(chan int)
		go func() {
			ready <- board.Reserve()
			for {
				if !board.Nap() {
					runtime.Gosched()
				}
			}
		}()
		if <-ready == 0 {
			log.Fatal("no core")
		}
	}
	longest := crowd(400 << 20)
	fmt.Println("a goroutine waited", longest, "at most")
	if longest > 400*time.Millisecond {
		log.Fatal("the garbage collector kept the last core")
	}
	fmt.Println("memory ok")
}

// fill allocates size bytes and checks that all of them are different memory.
func fill(size int) {
	const block = 1 << 20
	address := func(p *uint64) uint64 { return uint64(uintptr(unsafe.Pointer(p))) }
	var blocks [][]uint64
	for range size / block {
		b := make([]uint64, block/8)
		for i := 0; i < len(b); i += 64 {
			if b[i] != 0 {
				log.Fatalf("new memory at %p is not zero", &b[i])
			}
			b[i] = address(&b[i])
		}
		blocks = append(blocks, b)
	}
	for _, b := range blocks {
		for i := 0; i < len(b); i += 64 {
			if b[i] != address(&b[i]) {
				log.Fatalf("memory at %p was overwritten", &b[i])
			}
		}
	}
}

var garbage []byte

type node struct {
	next *node
	_    [6]uint64
}

// crowd produces garbage while the program needs all that the limit allows, and
// returns the longest time that another goroutine had to wait for the processor.
func crowd(limit int) time.Duration {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(int64(limit)))
	var longest atomic.Int64
	go func() {
		for last := time.Now(); ; last = time.Now() {
			time.Sleep(time.Millisecond)
			longest.Store(max(longest.Load(), int64(time.Since(last))))
		}
	}()
	var list *node
	for range limit / 2 / int(unsafe.Sizeof(node{})) {
		list = &node{next: list}
	}
	var rest [][]byte
	for start := time.Now(); time.Since(start) < 4*time.Second; {
		if time.Since(start) > time.Duration(len(rest))*700*time.Millisecond {
			rest = append(rest, make([]byte, limit/10))
		}
		garbage = make([]byte, 100<<10)
		time.Sleep(100 * time.Microsecond)
	}
	runtime.KeepAlive(list)
	runtime.KeepAlive(rest)
	return time.Duration(longest.Load())
}

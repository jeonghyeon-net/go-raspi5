//go:build tamago

// Interrupts: a software interrupt to each core, then the system timer's.
package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// The BCM2712 system timer counts microseconds; compare 1 is interrupt 65.
const systemTimer = mmio.Mem(0x10_7c00_3000)

func main() {
	var wg sync.WaitGroup // busy goroutines bring up every core
	for range 2 * board.Cores {
		wg.Go(func() {
			for t := time.Now(); time.Since(t) < 20*time.Millisecond; {
			}
		})
	}
	wg.Wait()

	done := make(chan time.Time, 1)
	board.HandleIRQ(1, 0, func() { done <- time.Now() })
	for core := range board.Cores {
		before, sent := board.Interrupts(core), time.Now()
		board.SGI(core, 1)
		select {
		case t := <-done:
			fmt.Printf("core %d: %d interrupt, handled after %v\n", core, board.Interrupts(core)-before, t.Sub(sent))
		case <-time.After(time.Second):
			fmt.Printf("core %d: no interrupt\n", core)
		}
	}

	line := board.SPI(65)
	for range 3 {
		start := time.Now()
		systemTimer.Write(0x10, systemTimer.Read(4)+5000) // C1 = now + 5 ms
		ok := line.Wait(time.Second)
		systemTimer.Write(0, 1<<1) // clear the match
		fmt.Printf("system timer: %v after %v\n", ok, time.Since(start))
	}
	fmt.Println("interrupts ok")
}

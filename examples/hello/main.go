//go:build tamago

// Hello: Go on all four cores, with nothing underneath.
package main

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

func main() {
	fmt.Printf("Hello from %s on a Raspberry Pi 5: %d cores at %d MHz, %.0f GB of memory, %.1f °C\n",
		runtime.Version(), runtime.GOMAXPROCS(0), board.ARMClock()/1e6, float64(board.Memory())/(1<<30), float64(board.Temperature())/1000)

	for cores := 1; cores <= board.Cores; cores *= 2 {
		const mib = 64
		var wg sync.WaitGroup
		start := time.Now()
		for range cores {
			wg.Go(func() {
				h, buf := sha256.New(), make([]byte, 1<<20)
				for range mib {
					h.Write(buf)
				}
			})
		}
		wg.Wait()
		fmt.Printf("SHA-256 on %d cores: %.0f MiB/s\n", cores, float64(mib*cores)/time.Since(start).Seconds())
	}
	fmt.Println("hello ok")
}

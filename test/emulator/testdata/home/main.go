//go:build tamago

// Home checks that goroutines with a core of their own come back to it after each
// collection of garbage: on another core all that they work with is far away.
package main

import (
	"fmt"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

func main() {
	const collections = 1000
	total := int32(0)
	for reserved := 1; reserved <= 3; reserved++ {
		var over atomic.Bool
		var away [3]atomic.Int32
		var ready, ended sync.WaitGroup
		for i := range reserved {
			ready.Add(1)
			ended.Go(func() {
				if board.Reserve() == 0 {
					log.Fatal("no core")
				}
				ready.Done()
				for home := true; !over.Load(); {
					if now := board.Nap(); now != home {
						if home = now; !home {
							away[i].Add(1)
						}
					}
					if !home {
						runtime.Gosched()
					}
				}
				board.Release()
			})
		}
		ready.Wait()
		for range collections {
			runtime.GC()
			time.Sleep(200 * time.Microsecond)
		}
		over.Store(true)
		board.Wake()
		ended.Wait()
		fmt.Printf("%d reserved: %d, %d and %d times away in %d collections\n", reserved, away[0].Load(), away[1].Load(), away[2].Load(), collections)
		total += away[0].Load() + away[1].Load() + away[2].Load()
	}
	if total > collections/20 { // a busy computer may keep a core from waking up in time
		log.Fatal("away ", total, " times")
	}
	fmt.Println("home ok")
}

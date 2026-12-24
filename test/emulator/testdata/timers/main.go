//go:build tamago

// Timers checks that timers are on time when the cores that made them are reserved,
// and the others always have something to do.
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
	const timers = 200
	var over atomic.Bool
	var late, fired atomic.Int64
	var ready, ended, all sync.WaitGroup
	all.Add(3 * timers)
	for range 3 {
		ready.Add(1)
		ended.Go(func() {
			if board.Reserve() == 0 {
				log.Fatal("no core")
			}
			for i := range timers {
				when := time.Now().Add(time.Duration(i) * time.Millisecond)
				time.AfterFunc(time.Until(when), func() {
					late.Store(max(late.Load(), int64(time.Since(when))))
					fired.Add(1)
					all.Done()
				})
			}
			ready.Done()
			for !over.Load() {
				if !board.Nap() {
					runtime.Gosched()
				}
			}
		})
	}
	ready.Wait()
	for range 3 { // core 0 never looks for more work
		go func() {
			for !over.Load() {
				for start := time.Now(); time.Since(start) < time.Millisecond; {
				}
				runtime.Gosched()
			}
		}()
	}
	time.Sleep(3 * time.Second)
	n := fired.Load()
	over.Store(true)
	board.Wake()
	ended.Wait()
	all.Wait()
	fmt.Printf("%d of %d timers in time, the last one %v late\n", n, 3*timers, time.Duration(late.Load()))
	if n < 3*timers || late.Load() > int64(time.Second/2) {
		log.Fatal("too late")
	}
	fmt.Println("timers ok")
}

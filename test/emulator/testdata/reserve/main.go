//go:build tamago

// Reserve checks that goroutines with a core of their own keep it while
// everything else is busy.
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

var keep [4][]*[64]byte

func main() {
	// more work than cores, garbage and interrupts
	for i := range keep {
		go func() {
			for {
				keep[i] = nil
				for range 10000 {
					keep[i] = append(keep[i], new([64]byte))
				}
			}
		}()
	}
	go func() {
		for {
			spin()
		}
	}()

	// a leader hands blocks of work to two helpers
	const blocks, helpers = 3000, 2
	var work [helpers]atomic.Int32
	var done atomic.Int32
	var ready, over sync.WaitGroup
	var cores [helpers + 1]int
	reserve := func(i int) {
		if cores[i] = board.Reserve(); cores[i] == 0 {
			log.Fatal("no core")
		}
	}
	for i := range work {
		ready.Add(1)
		over.Go(func() {
			reserve(i + 1)
			ready.Done()
			for n := int32(1); n <= blocks; n++ {
				for work[i].Load() != n {
					board.Nap()
				}
				done.Add(1)
				board.Wake()
			}
			if got := board.Reserve(); got != cores[i+1] {
				log.Fatal("a second call gave core ", got)
			}
		})
	}
	ready.Wait()
	gcs := collections()
	var took, most time.Duration
	c := make(chan bool)
	over.Go(func() {
		reserve(0)
		before := board.Count()
		spin()
		if n := board.Count().Since(before).Cycles; n == 0 {
			log.Fatal("the cycle counter does not run")
		}
		for n := int32(1); n <= blocks; n++ {
			time.Sleep(100 * time.Microsecond) // the scheduler has to bring it back
			start := time.Now()
			for i := range work {
				work[i].Store(n)
			}
			board.Wake()
			for done.Load() != n*helpers {
				board.Nap()
			}
			d := time.Since(start)
			took += d
			most = max(most, d)
		}
		if board.Reserve() == 0 {
			log.Fatal("lost its core")
		}
		c <- true
	})
	if <-c; board.Nap() {
		log.Fatal("Nap without a core")
	}
	over.Wait()
	gcs = collections() - gcs
	fmt.Printf("%v to wake two cores, at most %v, during %d collections\n", took/blocks, most, gcs)
	fmt.Printf("cores %v were stopped %d, %d and %d times\n", cores, board.Stops(cores[0]), board.Stops(cores[1]), board.Stops(cores[2]))
	for _, core := range cores[1:] {
		if n := board.Stops(core); n > blocks/2 {
			log.Fatal("a helper was stopped ", n, " times")
		}
	}

	// the cores of goroutines that ended are free again
	for range 5 {
		over.Go(func() {
			if board.Reserve() == 0 {
				log.Fatal("a core is still taken")
			}
			board.Release()
		})
		over.Wait()
	}
	fmt.Println("reserve ok")
}

func collections() int {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int(m.NumGC)
}

//go:noinline
func spin() (n uint32) {
	for i := range uint32(1 << 24) {
		n += i * i
	}
	return n
}

//go:build tamago

// I2S: a real-time effect. The input of a codec on GPIO 18-21 goes through a
// tremolo to its output, two blocks later.
package main

import (
	"fmt"
	"log"
	"math"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/i2s"
)

const (
	rate   = 48000
	frames = 256               // 64 for 2.7 ms of delay; the emulator needs more
	blocks = 5 * rate / frames // 5 seconds
)

func main() {
	s, err := i2s.Open(i2s.Config{Rate: rate, Block: frames})
	if err != nil {
		log.Fatal(err)
	}
	board.Reserve()
	block := make([]int32, 2*frames)
	var start time.Time
	var work time.Duration
	for n := range blocks + 1 {
		if err := s.Read(block); err != nil {
			log.Fatal(err)
		}
		now := time.Now()
		if n == 0 {
			start = now
		}
		gain := 0.75 + 0.25*math.Cos(2*math.Pi*4*float64(n)*frames/rate) // 4 Hz
		for i, v := range block {
			block[i] = int32(float64(v) * gain)
		}
		if err := s.Write(block); err != nil {
			log.Fatal(err)
		}
		work += time.Since(now)
	}
	took := time.Since(start)
	over, under := s.Overruns(), s.Underruns()
	if err := s.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%.0f frames/s, %v of work in a block of %v\n",
		blocks*frames/took.Seconds(), work/(blocks+1), time.Second*frames/rate)
	fmt.Printf("%d blocks of input lost, %d of output late\n", over, under)
	if over+under == 0 {
		fmt.Println("i2s ok")
	}
}

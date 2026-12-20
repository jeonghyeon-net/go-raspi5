//go:build tamago

// Receiver: be a Bluetooth speaker for a minute. Pair a phone with go-raspi5 and
// play something; the example shows how loud it is.
package main

import (
	"fmt"
	"log"
	"strings"
	"time"

	"tinygo.org/x/bluetooth/classic"

	"github.com/jeonghyeon-net/go-raspi5/bluetooth"
	"github.com/jeonghyeon-net/go-raspi5/bluetooth/audio"
	_ "github.com/jeonghyeon-net/go-raspi5/board"
)

func main() {
	a, err := bluetooth.Open(bluetooth.Config{Name: "go-raspi5"})
	if err != nil {
		log.Fatal(err)
	}
	if err := audio.Receive(a.Classic(classic.MemKeys{}), show); err != nil {
		log.Fatal(err)
	}
	fmt.Println("waiting for a phone to play to go-raspi5")
	time.Sleep(time.Minute)
	fmt.Println("receiver ok")
}

// show prints the peak of each half second.
func show(in *audio.Input) {
	fmt.Println("playing at", in.Rate, "Hz")
	pcm := make([]int32, 1024)
	var peak int32
	samples := 0
	for {
		n, err := in.Read(pcm)
		if err != nil {
			fmt.Printf("stopped, %d packets lost\n", in.Lost())
			return
		}
		for _, v := range pcm[:n] {
			peak = max(peak, v, -(v + 1))
		}
		if samples += n; samples >= in.Rate { // left and right
			fmt.Println(strings.Repeat("#", int(peak>>25)))
			peak, samples = 0, 0
		}
	}
}

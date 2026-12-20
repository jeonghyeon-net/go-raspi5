//go:build tamago

// GPIO: blink GPIO 22 and see its edges arrive as interrupts. Connect an LED
// with a resistor between GPIO 22 (pin 15) and ground to watch it.
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

func main() {
	pin, err := gpio.Open(22)
	if err != nil {
		log.Fatal(err)
	}
	for _, pull := range []gpio.Pull{gpio.PullUp, gpio.PullDown} {
		pin.Input(pull)
		time.Sleep(time.Millisecond)
		fmt.Printf("input, pull %d: %v\n", pull, pin.Get())
	}

	pin.Set(false)
	pin.Output()
	edges := pin.Watch(gpio.Both)
	seen := 0
	for i := range 6 {
		start := time.Now()
		pin.Set(i%2 == 0)
		select {
		case <-edges:
			seen++
			fmt.Printf("output %v, edge after %v\n", pin.Get(), time.Since(start))
		case <-time.After(time.Second):
			fmt.Println("no edge")
		}
		time.Sleep(100 * time.Millisecond)
	}
	pin.Input(gpio.PullDown)
	if seen == 6 {
		fmt.Println("gpio ok")
	}
}

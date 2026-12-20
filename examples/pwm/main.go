//go:build tamago

// PWM: fade an LED on GPIO 18 (pin 12), then read the pin back to check its
// brightness.
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/gpio"
	"github.com/jeonghyeon-net/go-raspi5/pwm"
)

func main() {
	led, err := pwm.Open(18)
	if err != nil {
		log.Fatal(err)
	}
	period := 2 * time.Millisecond // 500 Hz: no flicker
	for i := range 200 {
		v := time.Duration(100 - max(i-100, 100-i)) // 0 to 100 and back
		if err := led.Set(period, period*v*v/10000); err != nil {
			log.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	period = 20 * time.Millisecond
	ok := true
	pin, _ := gpio.Open(18)
	for _, percent := range []int{0, 25, 75, 100} {
		led.Set(period, period*time.Duration(percent)/100)
		time.Sleep(period)
		high, all := 0, 0
		for start := time.Now(); time.Since(start) < 500*time.Millisecond; all++ {
			if pin.Get() {
				high++
			}
		}
		got := 100 * float64(high) / float64(all)
		fmt.Printf("set to %3d %%, high for %.1f %%\n", percent, got)
		ok = ok && got > float64(percent-3) && got < float64(percent+3)
	}
	led.Off()
	if ok {
		fmt.Println("pwm ok")
	}
}

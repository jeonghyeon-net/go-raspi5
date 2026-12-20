//go:build tamago

// I2C: look for devices on GPIO 2 (SDA, pin 3) and GPIO 3 (SCL, pin 5), and
// read the first bytes of each.
package main

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/i2c"
)

func main() {
	bus, err := i2c.Open(1, 400_000)
	if err != nil {
		log.Fatal(err)
	}
	var found []uint16
	start := time.Now()
	for addr := uint16(0x08); addr < 0x78; addr++ {
		switch err := bus.Tx(addr, nil, nil); {
		case err == nil:
			found = append(found, addr)
		case !errors.Is(err, i2c.ErrNACK):
			log.Fatal(err)
		}
	}
	fmt.Printf("scanned in %v, devices: %#x\n", time.Since(start), found)
	for _, addr := range found {
		regs := make([]byte, 40)
		if err := bus.Tx(addr, []byte{0}, regs); err != nil { // from register 0
			log.Fatal(err)
		}
		fmt.Printf("device %#x: % x\n", addr, regs)
	}
	fmt.Println("i2c ok")
}

//go:build tamago

// SPI: measure the bus with its loopback, then ask a flash memory on SPI0
// (MISO pin 21, MOSI pin 19, SCK pin 23, chip select pin 24) for its id.
package main

import (
	"bytes"
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/spi"
)

func main() {
	sent, got := make([]byte, 100_001), make([]byte, 100_001)
	for i := range sent {
		sent[i] = byte(i * i >> 8)
	}
	for _, hz := range []int{1_000_000, 10_000_000, 50_000_000} {
		dev, err := spi.Open(0, 0, hz, spi.Mode0|spi.Loopback)
		if err != nil {
			log.Fatal(err)
		}
		start := time.Now()
		if err := dev.Tx(sent, got); err != nil {
			log.Fatal(err)
		}
		d := time.Since(start)
		if !bytes.Equal(got, sent) {
			log.Fatal("the loopback changed the data")
		}
		clear(got)
		fmt.Printf("%2d MHz: %d bytes in %v, %.1f Mbit/s\n", hz/1e6, len(sent), d, float64(len(sent)*8)/d.Seconds()/1e6)
	}

	flash, err := spi.Open(0, 0, 10_000_000, spi.Mode0)
	if err != nil {
		log.Fatal(err)
	}
	id := make([]byte, 4)
	if err := flash.Tx([]byte{0x9f, 0, 0, 0}, id); err != nil { // JEDEC id
		log.Fatal(err)
	}
	fmt.Printf("flash id: % x\n", id[1:])
	read := make([]byte, 4+64)
	if err := flash.Tx(append([]byte{0x03}, make([]byte, 67)...), read); err != nil { // from address 0
		log.Fatal(err)
	}
	fmt.Printf("flash data: %q\n", read[4:])
	fmt.Println("spi ok")
}

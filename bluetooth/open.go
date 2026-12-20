//go:build tamago

package bluetooth

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"tinygo.org/x/bluetooth/ble"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
	"github.com/jeonghyeon-net/go-raspi5/uart"
)

const (
	stepping = mmio.Mem(0x10_0150_4004)
	pinctrl  = mmio.Mem(0x10_7d50_4100)
	gio      = mmio.Mem(0x10_7d50_8500) // BCM2712 GPIO: data at 4, inputs at 8
	uarta    = mmio.Mem(0x10_7d50_c000)
	uartaIRQ = 276

	btOn = 1 << 29
)

var opened atomic.Bool

// Open starts the Bluetooth chip. It can be called once.
func Open(cfg Config) (*Adapter, error) {
	if opened.Swap(true) {
		return nil, errors.New("bluetooth: already open")
	}
	// GPIO 24 to 27 are UARTA's RTS, CTS, TXD and RXD, 29 switches the chip on.
	// Chips before stepping D0 have more pins, so the registers differ.
	if stepping.Read(0)&0xff >= 0x30 {
		mux(0x08, 0x4444, 0x14, 12)
	} else {
		mux(0x0c, 0x4443, 0x24, 2)
	}
	mmio.Clear(gio, 4, btOn)
	mmio.Clear(gio, 8, btOn)
	time.Sleep(20 * time.Millisecond)
	mmio.Set(gio, 4, btOn)
	time.Sleep(150 * time.Millisecond)

	if cfg.Address == (ble.MAC{}) {
		cfg.Address = boardAddress()
	}
	p, err := uart.New16550(uarta, board.SPI(uartaIRQ), 96_000_000, bootBaud, true)
	if err != nil {
		return nil, fmt.Errorf("bluetooth: %w", err)
	}
	return newAdapter(p, cfg)
}

// mux sets the functions of GPIO 24 to 27 and 29 (as GPIO), 4 bits each from
// bit 0 of register sel, and the pulls of 24 to 27, 2 bits each: up for our
// inputs CTS and RXD.
func mux(sel, functions, pad, shift uint32) {
	mmio.Update(pinctrl, sel, 0xf0ffff, functions)
	mmio.Update(pinctrl, pad, 0xff<<shift, 0x88<<shift)
}

// boardAddress is the one the board got for Bluetooth.
func boardAddress() (a ble.MAC) {
	r := board.Firmware(0x10003, 0, 0) // GET_BOARD_MAC_ADDRESS: Ethernet's
	if r == nil {
		return a
	}
	n := uint64(r[0]&0xff)<<40 | uint64(r[0]>>8&0xff)<<32 | uint64(r[0]>>16&0xff)<<24 |
		uint64(r[0]>>24)<<16 | uint64(r[1]&0xff)<<8 | uint64(r[1]>>8&0xff)
	n += 2 // Wi-Fi has the next one, then comes Bluetooth
	for i := range a {
		a[i] = byte(n >> (8 * i))
	}
	return a
}

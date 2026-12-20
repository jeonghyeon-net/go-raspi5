//go:build tamago

package wifi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

const (
	pinctrl  = mmio.Mem(0x10_7d50_4100)
	gpio     = mmio.Mem(0x10_7d50_8500) // of the BCM2712, not the header's
	stepping = mmio.Mem(0x10_0150_4004)
	power    = 1 << 28 // WL_ON
)

// Open starts the Wi-Fi chip.
func Open(cfg Config) (*Device, error) {
	if len(cfg.Firmware) == 0 || len(cfg.NVRAM) == 0 || len(cfg.CLM) == 0 {
		return nil, errors.New("wifi: the firmware files are missing")
	}
	mac := board.Firmware(0x10003, 0, 0) // of the Ethernet port
	if mac == nil {
		return nil, errors.New("wifi: no MAC address")
	}
	connectPins()
	mmio.Clear(gpio, 4, power) // off
	mmio.Clear(gpio, 8, power) // an output
	time.Sleep(20 * time.Millisecond)
	mmio.Set(gpio, 4, power)
	time.Sleep(150 * time.Millisecond)
	h, err := controller()
	if err != nil {
		return nil, fmt.Errorf("wifi: %w", err)
	}
	if err := h.Reset(); err != nil {
		return nil, fmt.Errorf("wifi: %w", err)
	}
	return start(h, cfg, nextMAC(mac))
}

var controller = sync.OnceValues(func() (*sdhci.Host, error) {
	return sdhci.New(mmio.Mem(sdhci.WiFi), board.SPI(sdhci.WiFiSPI), board.DMA, windowSize)
})

// nextMAC returns the Wi-Fi address, the one after the Ethernet port's.
func nextMAC(eth []uint32) net.HardwareAddr {
	b, _ := binary.Append(nil, binary.LittleEndian, eth)
	mac := net.HardwareAddr(b[:6])
	for i := 5; i >= 0; i-- {
		if mac[i]++; mac[i] != 0 {
			break
		}
	}
	return mac
}

// connectPins connects GPIO 30-35 to the SD controller, with pull-ups on all
// but the clock, and makes GPIO 28 the power switch.
func connectPins() {
	set := func(off, mask, v uint32) { mmio.Update(pinctrl, off, mask, v) }
	if stepping.Read(0)&0xff >= 0x30 { // BCM2712 D0
		set(0x08, 0xff0f0000, 0x11000000)
		set(0x0c, 0x0000ffff, 0x00001111)
		set(0x14, 0x3f000000, 0x28000000)
		set(0x18, 0x0000003f, 0x0000002a)
	} else { // C1
		set(0x0c, 0xff0f0000, 0x44000000)
		set(0x10, 0x0000ffff, 0x00003434)
		set(0x24, 0x03ffc000, 0x02aa0000)
	}
}

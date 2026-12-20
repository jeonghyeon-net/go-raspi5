//go:build tamago

package eth

import (
	"errors"
	"net"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

// Open starts the Ethernet port. The link comes up some seconds later, see
// Link.
var Open = sync.OnceValues(func() (*Device, error) {
	w, err := board.RP1(0x100000)
	if err != nil {
		return nil, err
	}
	clocks, _ := board.RP1(0x18000)
	clocks.Write(0x68, 1)      // clk_eth: pll_sys_sec, 125 MHz
	clocks.Write(0x64, 1<<11)  // enable
	clocks.Write(0x138, 1)     // clk_eth_tsu: 50 MHz crystal
	clocks.Write(0x134, 1<<11) // enable

	reset, err := gpio.Open(32) // of the PHY, active low
	if err != nil {
		return nil, err
	}
	reset.Set(false)
	reset.Output()
	time.Sleep(5 * time.Millisecond)
	reset.Set(true)
	time.Sleep(50 * time.Millisecond)

	a := board.Firmware(0x10003, 0, 0) // GET_BOARD_MAC_ADDRESS
	if a == nil {
		return nil, errors.New("eth: the firmware has no MAC address")
	}
	mac := net.HardwareAddr{byte(a[0]), byte(a[0] >> 8), byte(a[0] >> 16), byte(a[0] >> 24), byte(a[1]), byte(a[1] >> 8)}
	return open(w, board.RP1Line(6), board.DMA, mac)
})

package i2s

import (
	"errors"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// RP1's clock registers for I2S: the audio PLL multiplies the 50 MHz crystal,
// its post-divider and the divider of clk_i2s give the bit clock.
const (
	i2sCtrl = 0xb4
	i2sDiv  = 0xb8

	pllStatus  = 0xc000
	pllPower   = 0xc004
	pllMul     = 0xc008
	pllMulFrac = 0xc00c // in 1/2^24
	pllPost    = 0xc010

	crystal = 50_000_000
	postDiv = 5 * 4
)

// dividers returns the PLL's multiplier in 1/2^24 and the divider for a bit
// clock. They keep the PLL near the 1.536 GHz it is made for.
func dividers(bitClock int) (mul uint64, div int) {
	div = (1_536_000_000/postDiv + bitClock/2) / bitClock
	pll := uint64(bitClock * postDiv * div)
	return (pll<<24 + crystal/2) / crystal, div
}

func startClock(w mmio.Window, bitClock int) error {
	mul, div := dividers(bitClock)
	w.Write(i2sCtrl, 0)
	w.Write(pllPower, 0x3f) // all off
	w.Write(pllStatus, 1)   // crystal / 1
	w.Write(pllMul, uint32(mul>>24))
	w.Write(pllMulFrac, uint32(mul&0xffffff))
	w.Write(pllPower, 0)
	if !mmio.Poll(w, pllStatus, 1<<31, 1<<31, 100*time.Millisecond) {
		return errors.New("i2s: audio PLL does not lock")
	}
	w.Write(pllPost, 5<<16|4<<12)
	w.Write(i2sDiv, uint32(div))
	w.Write(i2sCtrl, 1<<11|1<<5) // enable, from the audio PLL
	return nil
}

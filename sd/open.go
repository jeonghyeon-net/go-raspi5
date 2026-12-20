//go:build tamago

package sd

import (
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

const gpioAON = 0x10_7d51_7c00

var host = sync.OnceValues(func() (*sdhci.Host, error) {
	return sdhci.New(mmio.Mem(sdhci.Card), board.SPI(sdhci.CardSPI), board.DMA, maxTransfer)
})

func open(ro bool) (*Card, error) {
	h, err := host()
	if err != nil {
		return nil, err
	}
	return newCard(h, slot{mmio.Mem(gpioAON)}, ro)
}

// Open starts the card in the slot. Open it once: a second call, after the
// card was changed, ends the use of the first Card.
func Open() (*Card, error) { return open(false) }

// OpenReadOnly is like Open, but no command that could change the card's
// contents will be sent to it. Writes return ErrReadOnly.
func OpenReadOnly() (*Card, error) { return open(true) }

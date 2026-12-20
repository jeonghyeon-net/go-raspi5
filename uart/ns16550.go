package uart

import "github.com/jeonghyeon-net/go-raspi5/internal/mmio"

// ns16550 is the PC's UART, with 16-byte FIFOs.
type ns16550 struct {
	w    mmio.Window
	room int // bytes that surely fit into the transmit FIFO
}

const (
	regDATA = 0x00 // divisor bits 0-7 while LCR.DLAB is set
	regIER  = 0x04 // divisor bits 8-15 while LCR.DLAB is set
	regFCR  = 0x08
	regLCR  = 0x0c
	regMCR  = 0x10
	regLSR  = 0x14

	lsrDR, lsrOE, lsrBI, lsrTHRE, lsrTEMT = 1 << 0, 1 << 1, 1 << 4, 1 << 5, 1 << 6
)

func (u *ns16550) setup(clock, baud int, flow, loop bool) error {
	d, err := divisor(clock, baud, 1)
	if err != nil {
		return err
	}
	mcr := uint32(1<<1 | 1<<3) // RTS, OUT2
	if flow {
		mcr |= 1 << 5
	}
	if loop {
		mcr |= 1 << 4
	}
	u.w.Write(regIER, 0)
	u.w.Write(regLCR, 1<<7|3) // DLAB, 8 bits
	u.w.Write(regDATA, uint32(d&0xff))
	u.w.Write(regIER, uint32(d>>8))
	u.w.Write(regLCR, 3)
	u.w.Write(regFCR, 1<<6|7) // interrupt at 4 bytes, empty both FIFOs, on
	u.w.Write(regMCR, mcr)
	u.room = 0
	return nil
}

func (u *ns16550) receive() (b byte, ok, lost bool) {
	for {
		lsr := u.w.Read(regLSR)
		if lsr&lsrDR == 0 {
			return 0, false, false
		}
		b = byte(u.w.Read(regDATA))
		if lsr&lsrBI == 0 { // a break is not a byte
			return b, true, lsr&lsrOE != 0
		}
	}
}

func (u *ns16550) send(b byte) bool {
	if u.room == 0 {
		if u.w.Read(regLSR)&lsrTHRE == 0 {
			return false
		}
		u.room = 16
	}
	u.room--
	u.w.Write(regDATA, uint32(b))
	return true
}

func (u *ns16550) interrupts(rx, tx bool) {
	var m uint32
	if rx {
		m = 1
	}
	if tx {
		m |= 2
	}
	u.w.Write(regIER, m)
}

func (u *ns16550) idle() bool { return u.w.Read(regLSR)&lsrTEMT != 0 }

package uart

import "github.com/jeonghyeon-net/go-raspi5/internal/mmio"

// pl011 is the Arm PrimeCell UART, with 32-byte FIFOs. Its transmit interrupt
// comes when the FIFO drains to the level in IFLS, so that level has to be
// below the 16 bytes that Port.move puts into an empty FIFO.
type pl011 struct {
	w    mmio.Window
	room int // bytes that surely fit into the transmit FIFO
}

const (
	uartDR   = 0x00
	uartFR   = 0x18
	uartIBRD = 0x24
	uartFBRD = 0x28
	uartLCRH = 0x2c
	uartCR   = 0x30
	uartIFLS = 0x34
	uartIMSC = 0x38
	uartRIS  = 0x3c
	uartICR  = 0x44

	frBUSY, frRXFE, frTXFF, frTXFE = 1 << 3, 1 << 4, 1 << 5, 1 << 7

	intRX, intTX, intRT = 1 << 4, 1 << 5, 1 << 6

	drBE, drOE = 1 << 10, 1 << 11
)

func (u *pl011) setup(clock, baud int, flow, loop bool) error {
	d, err := divisor(clock, baud, 64)
	if err != nil {
		return err
	}
	cr := uint32(1<<0 | 1<<8 | 1<<9 | 1<<11) // UARTEN, TXE, RXE, RTS
	ifls := uint32(0<<3 | 1)                 // interrupts at 4 received bytes, 8 left to send
	if flow {
		cr |= 1<<14 | 1<<15 // RTSEN, CTSEN
		ifls = 2<<3 | 1     // the sender has to stop at this level, 16 bytes
	}
	if loop {
		cr |= 1 << 7
	}
	u.w.Write(uartCR, 0)
	u.w.Write(uartIMSC, 0)
	u.w.Write(uartLCRH, 0) // FIFOs off empties them
	u.w.Write(uartICR, 0x7ff)
	u.w.Write(uartIBRD, uint32(d>>6))
	u.w.Write(uartFBRD, uint32(d&63))
	u.w.Write(uartLCRH, 3<<5|1<<4) // 8 bits, FIFOs on
	u.w.Write(uartIFLS, ifls)
	u.w.Write(uartCR, cr)
	u.room = 0
	return nil
}

func (u *pl011) receive() (b byte, ok, lost bool) {
	for u.w.Read(uartFR)&frRXFE == 0 {
		if d := u.w.Read(uartDR); d&drBE == 0 { // a break is not a byte
			return byte(d), true, d&drOE != 0
		}
	}
	return 0, false, false
}

func (u *pl011) send(b byte) bool {
	if u.room == 0 {
		switch fr := u.w.Read(uartFR); {
		case fr&frTXFE != 0 || u.w.Read(uartRIS)&intTX != 0:
			u.room = 16 // it has drained to 8
		case fr&frTXFF == 0:
			u.room = 1
		default:
			return false
		}
	}
	u.room--
	u.w.Write(uartDR, uint32(b))
	return true
}

func (u *pl011) interrupts(rx, tx bool) {
	var m uint32
	if rx {
		m = intRX | intRT
	}
	if tx {
		m |= intTX
	}
	u.w.Write(uartIMSC, m)
}

func (u *pl011) idle() bool { return u.w.Read(uartFR)&(frBUSY|frTXFE) == frTXFE }

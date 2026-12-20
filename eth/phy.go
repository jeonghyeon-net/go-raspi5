package eth

import (
	"fmt"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// mdio transfers one PHY register.
func (d *Device) mdio(op, reg uint32, v uint16) uint16 {
	d.mdioMu.Lock()
	defer d.mdioMu.Unlock()
	d.w.Write(man, 1<<30|op<<28|phyAddr<<23|reg<<18|2<<16|uint32(v))
	mmio.Poll(d.w, nsr, mdioDue, mdioDue, 10*time.Millisecond)
	return uint16(d.w.Read(man))
}

func (d *Device) phyRead(reg uint32) uint16     { return d.mdio(2, reg, 0) }
func (d *Device) phyWrite(reg uint32, v uint16) { d.mdio(1, reg, v) }

// Register shadow is a window to 32 others of 10 bits.
func (d *Device) shadowRead(n uint16) uint16 {
	d.phyWrite(shadow, n<<10)
	return d.phyRead(shadow) & 0x3ff
}

func (d *Device) shadowWrite(n, v uint16) { d.phyWrite(shadow, 1<<15|n<<10|v) }

func (d *Device) startPHY() error {
	if id := uint32(d.phyRead(physid1))<<16 | uint32(d.phyRead(physid2)); id != phyID {
		return fmt.Errorf("eth: no BCM54213PE PHY, its ID reads %#x", id)
	}
	// rgmii-id: the PHY delays both clocks against the data
	d.phyWrite(auxctl, 7<<12|7)
	d.phyWrite(auxctl, d.phyRead(auxctl)|1<<15|1<<8|7) // RX: skew enable
	d.shadowWrite(3, d.shadowRead(3)|1<<9)             // TX: GTXCLK delay

	// led-modes of the device tree: one LED shows link and activity, the
	// other the link
	d.shadowWrite(0xd, 0xaa)
	d.shadowWrite(0xe, d.shadowRead(0xe)&^0xf|0xa)
	d.phyWrite(expSelect, 0xf04)
	d.phyWrite(expData, 1<<8|8<<4|0)

	d.phyWrite(anar, 0x0de1) // 10 and 100, full and half duplex, both pauses
	d.phyWrite(gbcr, 1<<9)   // 1000 full duplex
	d.phyWrite(bmcr, anegOn|anegNow)
	return nil
}

// Link returns the channel that receives true when the link has come up and
// false when it has gone down, beginning with the state after Open.
func (d *Device) Link() <-chan bool { return d.link }

// Speed returns the speed of the link in Mbit/s, or 0 without a link.
func (d *Device) Speed() int { return int(d.speed.Load()) }

// watch follows the link. The PHY has no interrupt line on this board.
func (d *Device) watch() {
	for last := int32(-1); ; time.Sleep(250 * time.Millisecond) {
		speed, cfg := d.negotiated()
		if speed == last {
			continue
		}
		if speed != 0 {
			d.w.Write(ncfgr, d.cfg|cfg)
		}
		if last > 0 && speed != 0 { // another network
			d.report(0)
		}
		d.report(speed)
		last = speed
	}
}

// report passes the news on. If nobody takes it, the two latest are kept.
func (d *Device) report(speed int32) {
	d.speed.Store(speed)
	if len(d.link) == cap(d.link) {
		select {
		case <-d.link:
		default:
		}
	}
	d.link <- speed != 0
}

// negotiated returns the speed both ends agreed on and its ncfgr bits.
func (d *Device) negotiated() (speed int32, cfg uint32) {
	d.phyRead(bmsr) // a lost link stays visible for one read
	if s := d.phyRead(bmsr); s&linkUp == 0 || s&anegDone == 0 {
		return 0, 0
	}
	if d.phyRead(gbcr)<<2&d.phyRead(gbsr)&(1<<11) != 0 {
		return 1000, gigabit | fullDuplex
	}
	switch both := d.phyRead(anar) & d.phyRead(anlpar); {
	case both&(1<<8) != 0:
		return 100, speed100 | fullDuplex
	case both&(1<<7) != 0:
		return 100, speed100
	case both&(1<<6) != 0:
		return 10, fullDuplex
	default:
		return 10, 0
	}
}

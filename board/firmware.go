//go:build tamago

package board

import (
	"sync"
	"unsafe"
)

const mbox = 0x10_7c01_3880 // VideoCore mailbox (ARM -> VC is MBOX1)

var (
	mboxMu  sync.Mutex
	mboxMem [64]uint32 // a 128-byte buffer on its own cache lines lies inside
)

// Firmware sends one property tag to the VideoCore firmware and returns
// the response value words, or nil if the firmware refused it.
func Firmware(tag uint32, req ...uint32) []uint32 {
	mboxMu.Lock()
	defer mboxMu.Unlock()
	return append([]uint32(nil), property(tag, req...)...)
}

// property is Firmware without a lock, and the response is valid until the next
// call: findMemory needs it before the runtime starts.
func property(tag uint32, req ...uint32) []uint32 {
	addr := (uintptr(unsafe.Pointer(&mboxMem)) + 63) &^ 63
	b := (*[32]uint32)(unsafe.Pointer(addr))
	n := len(req)
	b[0], b[1], b[2], b[3], b[4] = uint32(6+n)*4, 0, tag, uint32(n)*4, 0
	copy(b[5:], req)
	b[5+n] = 0
	CPU.CleanDataCache(uint(addr), 128)  // the VPU does not snoop our caches
	for *reg(mbox + 0x38)&(1<<31) != 0 { // MBOX1 full
	}
	*reg(mbox + 0x20) = uint32(addr) | 8 // property channel
	for *reg(mbox + 0x18)&(1<<30) != 0 || *reg(mbox) != uint32(addr)|8 {
	}
	CPU.InvalidateDataCache(uint(addr), 128)
	if b[1] != 0x80000000 {
		return nil
	}
	return b[5 : 5+n]
}

// BootClock is the ARM clock (Hz) the firmware started the cores at.
var BootClock uint32

// ARMClock returns the ARM core clock in Hz, as measured: less than the highest
// one if the firmware throttles, see Throttled.
func ARMClock() uint32 {
	if r := Firmware(0x30047, 3, 0); r != nil { // GET_CLOCK_RATE_MEASURED ARM
		return r[1]
	}
	return 0
}

// maxClock runs the cores at the highest clock the firmware allows
// (arm_freq, 2.4 GHz by default); the firmware raises the voltage to match
// and still throttles when hot.
func maxClock() {
	BootClock = ARMClock()
	if r := Firmware(0x30004, 3, 0); r != nil { // GET_MAX_CLOCK_RATE ARM
		Firmware(0x38002, 3, r[1], 0) // SET_CLOCK_RATE ARM
	}
}

// Temperature returns the SoC temperature in m°C (from the firmware).
func Temperature() int {
	if r := Firmware(0x30006, 0, 0); r != nil {
		return int(r[1])
	}
	return 0
}

// Throttled returns the firmware's GET_THROTTLED flags: bit 0 under-
// voltage, 1 ARM clock capped, 2 throttled, 3 soft temperature limit,
// bits 16-19 the same since boot.
func Throttled() uint32 {
	if r := Firmware(0x30046, 0); r != nil {
		return r[0]
	}
	return 0
}

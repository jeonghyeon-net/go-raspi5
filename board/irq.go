//go:build tamago

package board

import (
	"math/bits"
	"os"
	"os/signal"
	"runtime/goos"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/usbarmory/tamago/arm64"
)

// GIC-400: every core takes IRQs (cpuirq) in irq (irq.s), which masks the
// source and wakes the dispatcher goroutine.
const (
	gicd   = 0x10_7fff_9000 // distributor; CPU interface at 0x10_7fff_a000
	numIRQ = 352            // 32 SGIs/PPIs + 320 SPIs

	irqSignal  = arm64.IRQ_SIGNAL
	preemptSGI = 15 // calls safePoint, see preempt.go
)

var (
	handlers   [numIRQ]atomic.Pointer[func()]
	irqPending [(numIRQ + 63) / 64]uint64 // set by irq
	irqStacks  [Cores][128]uint64         // one small stack per core (SP_EL0)
	irqCount   [Cores][8]uint64           // a cache line each: no false sharing
	idling     uint32                     // cores that wait for work
)

func irqAddr() uint64
func cpuirq()

func initIRQ() {
	// take over tamago's IRQ vector (current EL, SP_ELx): its jump target
	*(*uint64)(unsafe.Pointer(uintptr(goos.RamStart + 0x280 + 8))) = irqAddr()
	for i := uintptr(4); i < numIRQ/8; i += 4 {
		*reg(gicd + 0x180 + i) = ^uint32(0) // ICENABLER: SPIs off
	}
	*reg(gicd) = 1 // GICD_CTLR: forward (non-secure) interrupts
	cpuirq()
}

var startDispatcher = sync.OnceFunc(func() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, irqSignal)
	go func() {
		for range c {
			for i := range irqPending {
				for p := atomic.SwapUint64(&irqPending[i], 0); p != 0; p &= p - 1 {
					if f := handlers[i*64+bits.TrailingZeros64(p)].Load(); f != nil {
						(*f)()
					}
				}
			}
		}
	}()
})

// handle has fn run on the dispatcher goroutine when interrupt id fires on
// core cpu. An SPI stays masked until unmask.
func handle(id, cpu int, fn func()) {
	startDispatcher()
	handlers[id].Store(&fn)
	*(*uint8)(unsafe.Pointer(uintptr(gicd + 0x800 + id))) = 1 << cpu // ITARGETSR
}

func unmask(id int) {
	if id >= 32 {
		*reg(gicd + 0x100 + uintptr(id/32*4)) = 1 << (id % 32) // ISENABLER
	}
}

// HandleIRQ runs fn, which must not block, when interrupt id fires: an SGI
// (0-14, see SGI), the timer of a core that called CPU.SetAlarm (30) or an SPI
// (device tree number + 32), which goes to core cpu. fn should clear the
// source. Firings before fn runs are handled by one call.
func HandleIRQ(id, cpu int, fn func()) {
	handle(id, cpu, func() {
		fn()
		unmask(id)
	})
	unmask(id)
}

// SGI sends software interrupt id (0-14) to core cpu.
func SGI(cpu, id int) { *reg(gicd + 0xf00) = 1<<(16+cpu) | uint32(id) }

// Interrupts returns how many interrupts core cpu has taken.
func Interrupts(cpu int) uint64 { return atomic.LoadUint64(&irqCount[cpu][0]) }

// Line is a device's level-triggered interrupt, for one waiting goroutine.
type Line struct {
	arm   func()
	fired chan struct{}
	timer *time.Timer
}

func newLine(arm func()) *Line { return &Line{arm: arm, fired: make(chan struct{}, 1)} }

func (l *Line) fire() {
	select {
	case l.fired <- struct{}{}:
	default:
	}
}

// SPI returns the line of a BCM2712 device (device tree interrupt number).
func SPI(n int) *Line {
	l := newLine(func() { unmask(n + 32) })
	handle(n+32, 0, l.fire)
	return l
}

// Wait waits until the device asserts its interrupt, or returns false after
// timeout (0: never).
func (l *Line) Wait(timeout time.Duration) bool {
	select { // a firing nobody waited for is old news
	case <-l.fired:
	default:
	}
	l.arm()
	if timeout == 0 {
		<-l.fired
		return true
	}
	if l.timer == nil { // one for all waits: they are frequent
		l.timer = time.NewTimer(timeout)
	} else {
		l.timer.Reset(timeout)
	}
	defer l.timer.Stop()
	select {
	case <-l.fired:
		return true
	case <-l.timer.C:
		return false
	}
}

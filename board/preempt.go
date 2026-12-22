//go:build tamago

package board

import (
	"sync/atomic"
	_ "unsafe" // linkname
)

// Preemption. Go stops goroutines that run for long, also in loops without
// function calls, with a Unix signal. Here a timer interrupts each core every
// 250 µs (irq.s), or the runtime does with a software interrupt when it is in a
// hurry, and safePoint decides. If the goroutine should give way and
// is at a point where the runtime allows it, the handler makes it call
// runtime.asyncPreempt, like the runtime's own signal handler does. Elsewhere,
// such as in assembly, it is asked to do so at its next function call.
//
// A goroutine gives way after 10 ms, as everywhere in Go. If an interrupt waits
// to be handled, a timer is due, a goroutine was woken on this core or the
// garbage collector asks for it, it does much sooner, so that drivers keep up
// also when all cores are busy. Those that have just started are left alone:
// they may be the ones that handle it.

func init() { startTick() }

func startTick()

// preempt is in cmd/raspi5/runtime/preempt.go, which the raspi5 command makes a
// part of the runtime. "relocation target not defined" means that the program
// was built without that command.
//
//go:linkname preempt runtime.raspi5Preempt
func preempt(gp, pc, sp, lr uintptr, core uint64, urgent bool) uintptr

// safePoint returns where goroutine gp, interrupted at pc, can resume after a
// preemption, or 0 if it goes on.
func safePoint(gp, pc, sp, lr uintptr) uintptr {
	text.Drain()
	return preempt(gp, pc, sp, lr, procID(), irqWaiting())
}

// irqWaiting tells whether the dispatcher has interrupts to handle.
func irqWaiting() bool {
	for i := range irqPending {
		if atomic.LoadUint64(&irqPending[i]) != 0 {
			return true
		}
	}
	return false
}

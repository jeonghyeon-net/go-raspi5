// Package mmio is how drivers reach their hardware: registers behind Window,
// shared memory from an Alloc and interrupts through a Waiter. Tests
// implement them with a model of the device.
package mmio

import (
	"sync"
	"time"
)

// Window is a block of 32-bit device registers.
type Window interface {
	Read(off uint32) uint32
	Write(off, v uint32)
}

// Alloc returns zeroed memory that the CPU and a device share, and the
// address the device knows it by.
type Alloc func(size, align int) (buf []byte, addr uint64)

// Waiter waits for a device's interrupt. It returns false after timeout; 0
// waits forever. The interrupt is level triggered: if the device still
// asserts it, the next Wait returns at once.
type Waiter interface {
	Wait(timeout time.Duration) bool
}

var update sync.Mutex

// Update replaces the bits of a register under mask. Different drivers may
// update the same register at once, such as a GPIO bank's.
func Update(w Window, off, mask, v uint32) {
	update.Lock()
	defer update.Unlock()
	w.Write(off, w.Read(off)&^mask|v)
}

// Set sets bits in a register, like Update.
func Set(w Window, off, bits uint32) { Update(w, off, 0, bits) }

// Clear clears bits in a register, like Update.
func Clear(w Window, off, bits uint32) { Update(w, off, bits, 0) }

// Poll waits until the bits under mask read as want, for at most timeout.
func Poll(w Window, off, mask, want uint32, timeout time.Duration) bool {
	for start := time.Now(); w.Read(off)&mask != want; {
		if d := time.Since(start); d > timeout {
			return w.Read(off)&mask == want
		} else if d > 50*time.Microsecond {
			time.Sleep(20 * time.Microsecond)
		}
	}
	return true
}

// Copy is copy for long pieces of shared memory. The CPU does not cache it and
// reads it slowly, and cannot give way to another goroutine within one copy.
func Copy(dst, src []byte) (n int) {
	for n < min(len(dst), len(src)) {
		n += piece(dst[n:], src[n:])
	}
	return n
}

// A call is where the goroutine can be stopped.
//
//go:noinline
func piece(dst, src []byte) int { return copy(dst, src[:min(len(src), 4<<10)]) }

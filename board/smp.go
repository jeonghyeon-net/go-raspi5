//go:build tamago

package board

import (
	"runtime"
	"runtime/goos"
	"sync/atomic"
	"unsafe"
)

// Cores is the number of Cortex-A76 cores; all of them run Go.
const Cores = 4

// task is what a secondary core needs to join the runtime: the boot core's
// MMU, vectors and control registers, then the M to run (see apstart).
type task struct {
	mair, tcr, ttbr, vbar, sctlr uint64
	sp, gp, fn                   uint64
}

var (
	tasks   [Cores]task
	started atomic.Uint64
)

func sysregs(t *task)
func cpuOn(mpidr uint64, t *task) uint64
func apstart()
func mpidr() uint64
func wfe()
func sev()

// startM is goos.Task: the runtime binds an M to each P, so GOMAXPROCS(4)
// makes it start three Ms, each on its own core through PSCI CPU_ON.
func startM(sp, _, gp, fn unsafe.Pointer) {
	n := started.Add(1)
	if n >= Cores {
		panic("board: no core left for a new M")
	}
	t := &tasks[n]
	sysregs(t)
	t.sp, t.gp, t.fn = uint64(uintptr(sp)), uint64(uintptr(gp)), uint64(uintptr(fn))
	// the core starts with its MMU and caches off
	CPU.CleanDataCache(uint(uintptr(unsafe.Pointer(t))), int(unsafe.Sizeof(*t)))
	if r := cpuOn(n<<8, t); r != 0 {
		print("board: PSCI CPU_ON core ", n, ": ", int64(r), "\n")
	}
}

// idle sleeps in WFE, woken by sev (goos.Wake) or the timer event stream
// (every ~19 µs, set in cpu.s); deadlines closer than that are spun. until is 0
// if this core has no timer, and -1 if it is reserved: then it does not count as
// one that can take work.
//
//go:nosplit
func idle(until int64) {
	if until < 0 {
		wfe()
	} else if until == 0 || until-nanotime() > 20_000 {
		atomic.AddUint32(&idling, 1)
		wfe()
		atomic.AddUint32(&idling, ^uint32(0))
	}
}

//go:nosplit
func procID() uint64 { return mpidr() >> 8 & 0xff }

//go:nosplit
func wake(uint64) { sev() }

func initSMP() {
	goos.ProcID = procID
	goos.Wake = wake
	goos.Idle = idle
	goos.Task = startM
}

// Before main: the clock is raised to its maximum and every core runs Go.
func init() {
	maxClock()
	runtime.GOMAXPROCS(Cores)
}

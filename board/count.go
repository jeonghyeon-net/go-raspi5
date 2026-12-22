//go:build tamago

package board

// Counters is what happened on one core. All but Cycles start over at 2³², so
// the difference of two is right for a second or so.
type Counters struct {
	Cycles       uint64 // of the core's clock, which stops while the core sleeps
	Instructions uint32
	Stalled      uint32 // cycles without a new instruction, mostly waiting for data
	L1, L2, L3   uint32 // lines of 64 bytes that this level of the data cache did not have
	Walks        uint32 // addresses that the TLB did not have
}

func startCounters()

//go:noescape
func count(c *Counters)

func init() { startCounters() }

// Count returns the counters of the core it runs on. Without Reserve the
// goroutine may be on another core the next time.
func Count() (c Counters) {
	count(&c)
	return c
}

// Since returns what happened since start.
func (c Counters) Since(start Counters) Counters {
	return Counters{
		Cycles:       c.Cycles - start.Cycles,
		Instructions: c.Instructions - start.Instructions,
		Stalled:      c.Stalled - start.Stalled,
		L1:           c.L1 - start.L1,
		L2:           c.L2 - start.L2,
		L3:           c.L3 - start.L3,
		Walks:        c.Walks - start.Walks,
	}
}

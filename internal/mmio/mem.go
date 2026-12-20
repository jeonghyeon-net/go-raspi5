//go:build tamago

package mmio

// Mem is the Window at a physical address. Accesses are ordered with the
// memory shared with devices, like Linux's readl and writel.
type Mem uintptr

func (m Mem) Read(off uint32) uint32 { return load(uintptr(m) + uintptr(off)) }
func (m Mem) Write(off, v uint32)    { store(uintptr(m)+uintptr(off), v) }

func load(addr uintptr) uint32
func store(addr uintptr, v uint32)

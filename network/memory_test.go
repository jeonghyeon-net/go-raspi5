//go:build !race

package network

import (
	"io"
	"runtime"
	"runtime/debug"
	"testing"
)

// The memory of packets is used again, also without a garbage collection. With
// the race detector sync.Pool forgets some of it on purpose.
func TestMemory(t *testing.T) {
	const size = 32 << 20
	server, client := pair(t)
	l := server.listen(t, 9)
	go func() {
		c, err := client.dial(t.Context(), "tcp", "10.0.0.1:9")
		if err != nil {
			t.Error(err)
			return
		}
		buf := make([]byte, 64<<10)
		for range 2 * size / len(buf) {
			c.Write(buf)
		}
		c.Close()
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	buf := make([]byte, 32<<10)
	receive := func() uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for n := 0; n < size; n += len(buf) {
			if _, err := io.ReadFull(c, buf); err != nil {
				t.Fatal(err)
			}
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	receive() // what is on its way at a time gets its memory
	if used := receive(); used > size/2 {
		t.Errorf("%d KB of new memory for %d KB received", used>>10, size>>10)
	}
}

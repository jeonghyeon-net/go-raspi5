//go:build tamago

package board

import (
	"encoding/binary"
	"math/rand/v2"
	_ "unsafe" // linkname
)

const rng200 = 0x10_7d20_8000 // hardware random number generator

// rng is the source of crypto/rand, which serialises the calls, and of the
// runtime's own random numbers.
var (
	rng       rand.ChaCha8
	rngSeeded bool
)

//go:linkname initRNG runtime/goos.InitRNG
func initRNG() {
	if *reg(rng200)&1 == 0 { // RNG_CTRL: RBG enable
		*reg(rng200 + 0x10) = 0x40000 // TOTAL_BIT_COUNT_THRESHOLD: warm-up
		*reg(rng200) = 3<<13 | 1      // sample rate 1x
	}
}

// getRandomData first runs before there is a heap or a clock.
//
//go:linkname getRandomData runtime/goos.GetRandomData
func getRandomData(b []byte) {
	if !rngSeeded {
		for start := CPU.Counter(); !reseed(); {
			if CPU.Counter()-start > 54e6 { // a second
				panic("board: no random numbers from the hardware")
			}
		}
		rngSeeded = true
	}
	rng.Read(b)
	reseed()
}

// reseed replaces the key, so that the numbers given out cannot be recomputed
// from it, and mixes in 256 bits from the hardware if it has them ready.
func reseed() (mixed bool) {
	var key [32]byte
	rng.Read(key[:])
	if mixed = *reg(rng200 + 0x24)&0xff >= 8; mixed { // FIFO_COUNT
		for i := 0; i < len(key); i += 4 {
			word := binary.LittleEndian.Uint32(key[i:]) ^ *reg(rng200 + 0x20) // FIFO_DATA
			binary.LittleEndian.PutUint32(key[i:], word)
		}
	}
	rng.Seed(key)
	return mixed
}

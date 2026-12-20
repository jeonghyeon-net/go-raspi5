package main

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
)

const base = 0x200000 // where the firmware loads the image

// image turns an ELF program into a flat arm64 Linux Image: the firmware and
// QEMU load it at base and jump to its first instruction, a branch to the
// program's entry point. BSS is included, as zeros.
func image(path string) ([]byte, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var end uint64
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD {
			if p.Vaddr < base+64 {
				return nil, fmt.Errorf("%s: segment at %#x overlaps the image header", path, p.Vaddr)
			}
			end = max(end, p.Vaddr+p.Memsz)
		}
	}
	if end == 0 {
		return nil, fmt.Errorf("%s: nothing to load", path)
	}
	img := make([]byte, end-base)
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Filesz > 0 {
			if _, err := p.ReadAt(img[p.Vaddr-base:][:p.Filesz], 0); err != nil {
				return nil, err
			}
		}
	}
	le := binary.LittleEndian
	le.PutUint32(img[0:], 0x14000000|uint32((f.Entry-base)/4)) // b entry
	le.PutUint64(img[16:], uint64(len(img)))                   // image_size
	le.PutUint64(img[24:], 2)                                  // little endian, 4 KiB pages
	copy(img[56:], "ARM\x64")
	return img, nil
}

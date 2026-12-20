package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The tool installs the toolchain that fits the tamago module.
func TestToolchainVersion(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mod), "github.com/usbarmory/tamago "+tamago+"\n") {
		t.Errorf("go.mod does not require tamago %s", tamago)
	}
}

// The first build installs TamaGo, which writes about it to standard output.
func TestFirstBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	dir := t.TempDir()
	goCmd := filepath.Join(dir, "go")
	script := "#!/bin/sh\necho tamago: installing...\necho /tamago\n"
	if err := os.WriteFile(goCmd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	overlay, err := addToRuntime(goCmd, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(overlay)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"/tamago/src/runtime/raspi5.go"`) {
		t.Errorf("overlay: %s", b)
	}
}

// writeELF writes a program with one segment of data at vaddr, followed by
// bss zero bytes.
func writeELF(t *testing.T, vaddr, entry uint64, data string, bss uint64) string {
	t.Helper()
	var b bytes.Buffer
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_AARCH64), Version: 1,
		Entry: entry, Phoff: 64, Ehsize: 64, Phentsize: 56, Phnum: 1}
	copy(h.Ident[:], elf.ELFMAG)
	h.Ident[elf.EI_CLASS], h.Ident[elf.EI_DATA], h.Ident[elf.EI_VERSION] = 2, 1, 1
	binary.Write(&b, binary.LittleEndian, h)
	binary.Write(&b, binary.LittleEndian, elf.Prog64{Type: uint32(elf.PT_LOAD), Off: 120,
		Vaddr: vaddr, Filesz: uint64(len(data)), Memsz: uint64(len(data)) + bss})
	b.WriteString(data)
	p := filepath.Join(t.TempDir(), "app.elf")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestImage(t *testing.T) {
	img, err := image(writeELF(t, 0x210000, 0x210004, "program", 9))
	if err != nil {
		t.Fatal(err)
	}
	if want := 0x10000 + len("program") + 9; len(img) != want {
		t.Errorf("%d bytes, want %d", len(img), want)
	}
	if b := binary.LittleEndian.Uint32(img); b != 0x14000000|0x10004/4 {
		t.Errorf("first instruction %#x does not branch to the entry point", b)
	}
	if size := binary.LittleEndian.Uint64(img[16:]); size != uint64(len(img)) {
		t.Errorf("image size in the header: %d", size)
	}
	if string(img[56:60]) != "ARM\x64" || string(img[0x10000:0x10007]) != "program" {
		t.Error("magic number or program is missing")
	}
	if _, err := image(writeELF(t, base, base, "program", 0)); err == nil {
		t.Error("a program over the image header was accepted")
	}
}

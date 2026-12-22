package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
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
func TestChangeRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	dir, root := t.TempDir(), t.TempDir()
	goCmd := filepath.Join(dir, "go")
	script := "#!/bin/sh\necho tamago: installing...\necho " + root + "\n"
	if err := os.WriteFile(goCmd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "src", "runtime")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for _, c := range changed {
		texts[c.file] += c.old + "\n// next\n"
	}
	for name, text := range texts {
		if err := os.WriteFile(filepath.Join(source, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	name, err := changeRuntime(goCmd, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &overlay); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"raspi5_preempt.go", "raspi5_reserve.go"} {
		if overlay.Replace[filepath.Join(source, name)] == "" {
			t.Errorf("%s is missing in %s", name, b)
		}
	}
	for _, c := range changed {
		b, err := os.ReadFile(overlay.Replace[filepath.Join(source, c.file)])
		if err != nil || !strings.Contains(string(b), c.new) {
			t.Errorf("%s does not have %q: %v", c.file, c.new, err)
		}
	}

	if err := os.WriteFile(filepath.Join(source, "proc.go"), []byte("package runtime\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := changeRuntime(goCmd, dir); err == nil {
		t.Error("a version of Go that does not fit was accepted")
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

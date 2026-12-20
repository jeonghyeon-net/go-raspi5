//go:build tamago

// SD card: list the boot partition, write, read back and remove a file, and
// measure the read speed. Built with -tags readonly nothing is written.
package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/disk"
)

func main() {
	card, err := open()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(card)
	fsys, err := disk.Open(card)
	if err != nil {
		log.Fatal(err)
	}
	files, err := fsys.ReadDir(".")
	if err != nil {
		log.Fatal(err)
	}
	largest, size := "", int64(0)
	for _, f := range files {
		info, _ := f.Info()
		fmt.Println(fs.FormatFileInfo(info))
		if !f.IsDir() && info.Size() > size {
			largest, size = f.Name(), info.Size()
		}
	}

	if !card.ReadOnly() {
		const name = "go-raspi5/example.bin"
		data := bytes.Repeat([]byte("Hello, card! "), 1<<20)
		start := time.Now()
		if err := fsys.MkdirAll("go-raspi5", 0o755); err != nil {
			log.Fatal(err)
		}
		if err := fsys.WriteFile(name, data, 0o644); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("wrote %s: %.1f MB/s\n", name, float64(len(data))/1e6/time.Since(start).Seconds())
		if back, err := fs.ReadFile(fsys, name); err != nil || !bytes.Equal(back, data) {
			log.Fatal("read back something else: ", err)
		}
		if err := fsys.Remove(name); err != nil {
			log.Fatal(err)
		}
	}

	if largest != "" {
		start := time.Now()
		data, err := fs.ReadFile(fsys, largest)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("read %s: %.1f MB/s, SHA-256 %x\n", largest, float64(size)/1e6/time.Since(start).Seconds(), sha256.Sum256(data))
	}
	if err := fsys.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("sdcard ok")
}

//go:build tamago

// USB: list devices as they are plugged in, print what is typed and read the
// first block of sticks, for 20 seconds.
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/usb"
	"github.com/jeonghyeon-net/go-raspi5/usb/hid"
	"github.com/jeonghyeon-net/go-raspi5/usb/storage"
)

func main() {
	devices, err := usb.Open()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("plug something in")
	for end, n := time.After(20*time.Second), 0; ; n++ {
		select {
		case d := <-devices:
			fmt.Println("new:", d)
			if d.Err != nil {
				log.Fatal(d.Err)
			}
			for _, f := range d.Functions {
				switch f := f.(type) {
				case *hid.Keyboard:
					go typed(f)
				case *storage.Disk:
					block := make([]byte, 512)
					if _, err := f.ReadAt(block, 0); err != nil {
						log.Fatal(err)
					}
					fmt.Printf("%s %s, %d MiB, starts with % x\n", f.Vendor, f.Model, f.Size()>>20, block[:16])
				}
			}
		case <-end:
			if n == 0 {
				fmt.Println("the controllers run, but nothing is plugged in")
				return
			}
			fmt.Println("usb ok")
			return
		}
	}
}

func typed(k *hid.Keyboard) {
	text := make([]byte, 64)
	for {
		n, err := k.Read(text)
		if err != nil {
			fmt.Println(err) // unplugged
			return
		}
		fmt.Printf("typed %q\n", text[:n])
	}
}

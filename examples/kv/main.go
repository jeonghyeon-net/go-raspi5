//go:build tamago

// Database: count the starts of this program in a database on the SD card.
package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/disk"
	"github.com/jeonghyeon-net/go-raspi5/kv"
	"github.com/jeonghyeon-net/go-raspi5/sd"
)

func main() {
	card, err := sd.Open()
	if err != nil {
		log.Fatal(err)
	}
	fsys, err := disk.Open(card)
	if err != nil {
		log.Fatal(err)
	}
	var files [2]*disk.File
	for i, name := range []string{"example.db", "example.db2"} {
		if files[i], err = fsys.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	db, err := kv.Open(files[0], files[1])
	if err != nil {
		log.Fatal(err)
	}

	starts := 0
	if v, err := db.Get("starts"); err == nil {
		starts, _ = strconv.Atoi(string(v))
	} else if err != kv.ErrNotFound {
		log.Fatal(err)
	}
	starts++
	if err := db.Put("starts", strconv.AppendInt(nil, int64(starts), 10)); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("this program was started %d times\n", starts)

	const n = 100
	begin := time.Now()
	for i := range n {
		if err := db.Put(fmt.Sprintf("setting/%03d", i), []byte("some value")); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Printf("%d values stored safely, %v each\n", n, time.Since(begin)/n)

	if err := fsys.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("kv ok")
}

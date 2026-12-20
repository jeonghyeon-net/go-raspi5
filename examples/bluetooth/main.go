//go:build tamago

// Bluetooth: a short scan, then a volume that a phone can read, change and
// subscribe to for a minute, with an app such as nRF Connect or LightBlue.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/bluetooth"
	_ "github.com/jeonghyeon-net/go-raspi5/board"
)

var (
	service = bluetooth.MustUUID("7a1f0001-5b0c-4d4e-9a57-3f1c2b6d8e90")
	level   = bluetooth.MustUUID("7a1f0002-5b0c-4d4e-9a57-3f1c2b6d8e90")
)

func main() {
	a, err := bluetooth.Open(bluetooth.Config{Name: "go-raspi5"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("chip:", a.Chip)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	near := map[bluetooth.Address]bool{}
	if err := a.Scan(ctx, func(r bluetooth.ScanResult) { near[r.Address] = true }); err != nil {
		log.Fatal(err)
	}
	fmt.Println("devices around:", len(near))

	volume := &bluetooth.Characteristic{
		UUID:  level,
		Flags: bluetooth.Read | bluetooth.Write | bluetooth.Notify,
		OnWrite: func(v []byte) error {
			if len(v) != 1 || v[0] > 100 {
				return fmt.Errorf("volume %v is not 0 to 100", v)
			}
			fmt.Println("volume set to", v[0])
			return nil
		},
	}
	volume.Set([]byte{50})
	if err := a.AddService(service, volume); err != nil {
		log.Fatal(err)
	}
	a.OnConnect(func(d *bluetooth.Device) {
		fmt.Println("connected")
		<-d.Done()
		fmt.Println(d.Err())
	})
	if err := a.Advertise(bluetooth.Advertisement{Services: []bluetooth.UUID{service}}); err != nil {
		log.Fatal(err)
	}
	fmt.Println("advertising as go-raspi5")
	for range 30 { // the volume creeps up, for those who subscribed
		time.Sleep(2 * time.Second)
		if err := volume.Set([]byte{min(volume.Get()[0]+1, 100)}); err != nil {
			fmt.Println(err)
		}
	}
	if err := a.StopAdvertising(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("bluetooth ok")
}

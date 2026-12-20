//go:build tamago

// Headphones: play a melody on Bluetooth headphones or a speaker. Put the name of
// yours below and switch them to pairing mode. The name here is that of the
// emulator's speaker.
package main

import (
	"fmt"
	"log"
	"math"
	"time"

	"tinygo.org/x/bluetooth/classic"

	"github.com/jeonghyeon-net/go-raspi5/bluetooth"
	"github.com/jeonghyeon-net/go-raspi5/bluetooth/audio"
	_ "github.com/jeonghyeon-net/go-raspi5/board"
)

const name = "QEMU Virtual Speaker"

func main() {
	if err := run(); err != nil {
		log.Print(err)
		return
	}
	fmt.Println("headphones ok")
}

func run() error {
	a, err := bluetooth.Open(bluetooth.Config{Name: "go-raspi5"})
	if err != nil {
		return err
	}
	player, err := audio.NewPlayer(a.Classic(classic.MemKeys{}))
	if err != nil {
		return err
	}
	found, err := player.Find(5 * time.Second)
	if err != nil {
		return err
	}
	fmt.Println("headphones and speakers around:", len(found))
	for _, d := range found {
		if d.Name == name {
			return play(player, d)
		}
	}
	return fmt.Errorf("no %q", name)
}

func play(player *audio.Player, d classic.Device) error {
	out, err := player.Connect(d.Addr)
	if err != nil {
		return err
	}
	fmt.Println("connected to", d.Name)
	if err := out.SetVolume(60); err != nil {
		fmt.Println(err)
	}
	start := time.Now()
	for _, hz := range []float64{440, 554.37, 659.26, 880, 659.26, 554.37, 440} {
		if err := out.Write(note(hz)); err != nil {
			return err
		}
	}
	fmt.Printf("played for %.1f s\n", time.Since(start).Seconds())
	return out.Close()
}

// note is half a second of a tone that fades.
func note(hz float64) []int32 {
	pcm := make([]int32, 2*audio.Rate/2)
	for i := range pcm {
		t := float64(i/2) / audio.Rate
		pcm[i] = int32(math.MaxInt32 / 4 * math.Exp(-6*t) * math.Sin(2*math.Pi*hz*t))
	}
	return pcm
}

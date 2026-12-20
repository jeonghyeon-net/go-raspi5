//go:build tamago

// Fan: run the fan at each speed, then let it follow the temperature.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/fan"
)

func main() {
	f, err := fan.Open()
	if err != nil {
		log.Fatal(err)
	}
	for _, level := range []uint8{255, 125, 0} {
		if err := f.Set(level); err != nil {
			log.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		fmt.Printf("level %3d: %d RPM\n", level, f.RPM())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = f.Auto(ctx) // a real program: go f.Auto(context.Background())
	fmt.Printf("automatic at %.1f °C: %d RPM\n", float64(board.Temperature())/1000, f.RPM())
	if errors.Is(err, context.DeadlineExceeded) {
		fmt.Println("fan ok")
	}
}

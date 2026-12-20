//go:build tamago

// HDMI: text and moving shapes on a monitor for ten seconds.
package main

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"log"
	"math"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/hdmi"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

func main() {
	screen, err := hdmi.Open(640, 360) // scaled to the monitor
	if err != nil {
		log.Fatal(err)
	}
	m := screen.Monitor
	fmt.Printf("monitor %q, %dx%d at %.2f Hz\n", m.Name, m.Width, m.Height, m.Rate)

	night := image.NewUniform(color.RGBA{16, 18, 40, 255})
	text := font.Drawer{Dst: screen.RGBA, Src: image.White, Face: basicfont.Face7x13}
	fps, frames := 0.0, 0
	for start := time.Now(); time.Since(start) < 10*time.Second; frames++ {
		draw.Draw(screen.RGBA, screen.Rect, night, image.Point{}, draw.Src)
		t := time.Since(start).Seconds()
		for i := range 24 {
			phase := t + float64(i)/4
			at := image.Pt(320+int(260*math.Cos(phase)), 190+int(120*math.Sin(2*phase)))
			c := color.RGBA{uint8(255 - 8*i), uint8(80 + 7*i), 120, 255}
			draw.Draw(screen.RGBA, image.Rectangle{at, at.Add(image.Pt(24, 24))}, image.NewUniform(c), image.Point{}, draw.Src)
		}
		text.Dot = fixed.P(16, 24)
		text.DrawString(fmt.Sprintf("Go on a bare Raspberry Pi 5   %s %dx%d   %.1f fps", m.Name, m.Width, m.Height, fps))
		if err := screen.Show(); err != nil {
			log.Fatal(err)
		}
		fps = float64(frames+1) / time.Since(start).Seconds()
	}
	fmt.Printf("%d frames, %.2f a second\n", frames, fps)
	fmt.Println("hdmi ok")
}

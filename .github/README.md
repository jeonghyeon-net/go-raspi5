<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
    <img alt="go-raspi5" src="assets/banner-light.svg" width="800">
  </picture>
</p>

<p align="center">Go on a Raspberry Pi 5, without an operating system.</p>

<p align="center"><b>English</b> · <a href="README.ko.md">한국어</a> · <a href="README.ja.md">日本語</a> · <a href="README.zh-CN.md">简体中文</a> · <a href="README.zh-TW.md">繁體中文</a></p>

Your program is the only software on the board. It starts in place of Linux, runs on all four cores and reaches the hardware through small packages that use the interfaces of the standard library. The Go runtime comes from [TamaGo](https://github.com/usbarmory/tamago).

```go
package main

import (
	"time"

	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

func main() {
	led, err := gpio.Open(22)
	if err != nil {
		panic(err)
	}
	led.Output()
	for on := true; ; on = !on {
		led.Set(on)
		time.Sleep(500 * time.Millisecond)
	}
}
```

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/board-dark.svg">
    <img alt="Raspberry Pi 5 board with the package for each part" src="assets/board-light.svg" width="800">
  </picture>
</p>

## Get started

You need [Go](https://go.dev/dl/) and the emulator [qemu-raspi5](https://github.com/jeonghyeon-net/qemu-raspi5). No board is needed for this.

```sh
git clone https://github.com/jeonghyeon-net/go-raspi5 && cd go-raspi5
export QEMU=/path/to/qemu-raspi5/qemu-system-aarch64

go run ./cmd/raspi5 run ./examples/hello
```

It prints:

```
Hello from go1.27.5 on a Raspberry Pi 5: 4 cores at 2400 MHz, 1 GB of memory, 45.5 °C
SHA-256 on 1 cores: 294 MiB/s
SHA-256 on 2 cores: 577 MiB/s
SHA-256 on 4 cores: 1117 MiB/s
hello ok
```

In a project of your own, add the library and its tool:

```sh
go get -tool github.com/jeonghyeon-net/go-raspi5/cmd/raspi5
go mod tidy
go tool raspi5 run .
```

## On a Raspberry Pi 5

Format an SD card as FAT32 and put the Pi's boot files and your program on it. `/Volumes/CARD` stands for the card:

```sh
go run ./cmd/raspi5 firmware -o /Volumes/CARD boot
go run ./cmd/raspi5 build -o /Volumes/CARD ./examples/hello
```

Messages appear on the debug UART, the small connector between the two HDMI ports, at 115200 baud.

If the Pi already runs Linux, you can start a program once over SSH as root. The tool prints what the program wrote, and the Pi returns to Linux. The program can run for up to three minutes:

```sh
go run ./cmd/raspi5 try root@raspberrypi.local ./examples/hello
```

## Packages

| Package | What it does | Example |
|---|---|---|
| [`board`](../board) | start-up, four cores, interrupts, clocks, temperature | [hello](../examples/hello/main.go) |
| [`gpio`](../gpio) | inputs, outputs and edge events | [gpio](../examples/gpio/main.go) |
| [`i2c`](../i2c) | I²C controller | [i2c](../examples/i2c/main.go) |
| [`spi`](../spi) | SPI controller | [spi](../examples/spi/main.go) |
| [`uart`](../uart) | serial ports as `io.ReadWriter` | [uart](../examples/uart/main.go) |
| [`pwm`](../pwm) | PWM outputs | [pwm](../examples/pwm/main.go) |
| [`i2s`](../i2s) | audio input and output in real time | [i2s](../examples/i2s/main.go) |
| [`fan`](../fan) | fan speed and temperature control | [fan](../examples/fan/main.go) |
| [`sd`](../sd) | the SD card, block by block | [sdcard](../examples/sdcard/main.go) |
| [`disk`](../disk) | files on FAT and exFAT as `io/fs`, with writing | [sdcard](../examples/sdcard/main.go) |
| [`kv`](../kv) | a small database that survives power cuts | [kv](../examples/kv/main.go) |
| [`eth`](../eth) | Gigabit Ethernet | [ethernet](../examples/ethernet/main.go) |
| [`wifi`](../wifi) | Wi-Fi with WPA2 | [wifi](../examples/wifi/main.go) |
| [`network`](../network) | DHCP and NTP; makes Go's `net` and `net/http` work | [ethernet](../examples/ethernet/main.go) |
| [`usb`](../usb) | keyboards, mice, disks, serial ports, MIDI and audio | [usb](../examples/usb/main.go) |
| [`hdmi`](../hdmi) | the screen as `image.RGBA`, without tearing | [hdmi](../examples/hdmi/main.go) |
| [`bluetooth`](../bluetooth) | Bluetooth LE: scan, advertise, GATT server and client | [bluetooth](../examples/bluetooth/main.go) |
| [`bluetooth/audio`](../bluetooth/audio) | sound to Bluetooth headphones and speakers, and from phones (Bluetooth Classic, A2DP) | [headphones](../examples/headphones/main.go), [receiver](../examples/receiver/main.go) |

Wi-Fi needs the firmware of its chip, which `raspi5 firmware` downloads. The same command can download an optional update for the Bluetooth chip. The [design document](../docs/design.md) explains how the parts fit together.

## What has been tested

Every example passes in the emulator. On a real Raspberry Pi 5 (8 GB, revision 1.1), everything that needs no extra hardware was tested. Not confirmed there yet:

- I²C, SPI and I²S with a chip connected. The controllers, their clocks and data paths were tested without one.
- USB devices. Both controllers run, but nothing was plugged in.
- Ethernet over a cable. The port reached 900 Mbit/s through its own loopback.
- HDMI on a monitor. The picture was read back inside the chip and compared pixel by pixel.
- Playing to Bluetooth headphones. Bluetooth LE connections and receiving sound from a computer work.
- Writing to the SD card, and with it `kv`. The card was only read.
- Messages on the debug UART, and starting from a newly made SD card. Programs were started from the card of an existing Linux system.
- Older boards with the C1 version of the processor.

## Limits

- IPv4 only.
- Wi-Fi joins open and WPA2 networks, not those that allow only WPA3.
- Bluetooth LE connections are not encrypted. Bluetooth Classic has sound (SBC codec), but no ready-made support for calls, keyboards or serial ports.
- HDMI carries no sound. Modes with a pixel clock above 340 MHz, such as 4K at 60 Hz, must be set by the firmware at start-up.
- The clock starts in 1970. Call `network.SetClock` before using HTTPS.

## Tests

```sh
go test ./...
```

This also runs every example in the emulator, if `QEMU` is set.

## License

[BSD-3-Clause](../LICENSE). `internal/fat` is a modified copy of [soypat/fat](https://github.com/soypat/fat) under [its own BSD-3-Clause license](../internal/fat/LICENSE). Raspberry Pi is a trademark of Raspberry Pi Ltd, which has no part in this project.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
    <img alt="go-raspi5" src="assets/banner-light.svg" width="800">
  </picture>
</p>

<p align="center">无需操作系统，直接在树莓派 5 上运行 Go。</p>

<p align="center"><a href="README.md">English</a> · <a href="README.ko.md">한국어</a> · <a href="README.ja.md">日本語</a> · <b>简体中文</b> · <a href="README.zh-TW.md">繁體中文</a></p>

板子上运行的软件只有你的程序。它取代 Linux 直接启动，使用全部四个核心，并通过一组遵循 Go 标准库接口的小型软件包访问硬件。Go 运行时来自 [TamaGo](https://github.com/usbarmory/tamago)。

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
    <img alt="标注了各部件对应软件包的树莓派 5 电路板" src="assets/board-light.svg" width="800">
  </picture>
</p>

## 快速开始

需要 [Go](https://go.dev/dl/) 和模拟器 [qemu-raspi5](https://github.com/jeonghyeon-net/qemu-raspi5)，没有开发板也可以运行。

```sh
git clone https://github.com/jeonghyeon-net/go-raspi5 && cd go-raspi5
export QEMU=/path/to/qemu-raspi5/qemu-system-aarch64

go run ./cmd/raspi5 run ./examples/hello
```

运行后会输出：

```
Hello from go1.27.5 on a Raspberry Pi 5: 4 cores at 2400 MHz, 1 GB of memory, 45.5 °C
SHA-256 on 1 cores: 294 MiB/s
SHA-256 on 2 cores: 577 MiB/s
SHA-256 on 4 cores: 1117 MiB/s
hello ok
```

在自己的项目中，添加本库及其工具即可：

```sh
go get -tool github.com/jeonghyeon-net/go-raspi5/cmd/raspi5
go mod tidy
go tool raspi5 run .
```

## 在树莓派 5 上运行

将 SD 卡格式化为 FAT32，然后写入启动文件和你的程序。`/Volumes/CARD` 代表 SD 卡的路径：

```sh
go run ./cmd/raspi5 firmware -o /Volumes/CARD boot
go run ./cmd/raspi5 build -o /Volumes/CARD ./examples/hello
```

输出信息通过两个 HDMI 接口之间的小型调试串口发送，波特率为 115200。

如果树莓派已经装有 Linux，可以用 root 通过 SSH 运行一次程序。程序的输出会显示出来，随后自动回到 Linux。程序最多运行三分钟：

```sh
go run ./cmd/raspi5 try root@raspberrypi.local ./examples/hello
```

## 软件包

| 软件包 | 功能 | 示例 |
|---|---|---|
| [`board`](../board) | 启动、四核、中断、时钟、温度 | [hello](../examples/hello/main.go) |
| [`gpio`](../gpio) | 输入、输出和边沿事件 | [gpio](../examples/gpio/main.go) |
| [`i2c`](../i2c) | I²C 控制器 | [i2c](../examples/i2c/main.go) |
| [`spi`](../spi) | SPI 控制器 | [spi](../examples/spi/main.go) |
| [`uart`](../uart) | 串口（`io.ReadWriter`） | [uart](../examples/uart/main.go) |
| [`pwm`](../pwm) | PWM 输出 | [pwm](../examples/pwm/main.go) |
| [`i2s`](../i2s) | 实时音频输入与输出 | [i2s](../examples/i2s/main.go) |
| [`fan`](../fan) | 风扇转速与温度控制 | [fan](../examples/fan/main.go) |
| [`sd`](../sd) | 按块读写 SD 卡 | [sdcard](../examples/sdcard/main.go) |
| [`disk`](../disk) | 读写 FAT 和 exFAT 文件（`io/fs`） | [sdcard](../examples/sdcard/main.go) |
| [`kv`](../kv) | 断电也不会损坏的小型数据库 | [kv](../examples/kv/main.go) |
| [`eth`](../eth) | 千兆以太网 | [ethernet](../examples/ethernet/main.go) |
| [`wifi`](../wifi) | Wi-Fi（WPA2） | [wifi](../examples/wifi/main.go) |
| [`network`](../network) | DHCP 和 NTP，让 Go 的 `net` 和 `net/http` 直接可用 | [ethernet](../examples/ethernet/main.go) |
| [`usb`](../usb) | 键盘、鼠标、磁盘、串口、MIDI 和音频 | [usb](../examples/usb/main.go) |
| [`hdmi`](../hdmi) | 无撕裂的屏幕输出（`image.RGBA`） | [hdmi](../examples/hdmi/main.go) |
| [`bluetooth`](../bluetooth) | 低功耗蓝牙：扫描、广播、GATT 服务端和客户端 | [bluetooth](../examples/bluetooth/main.go) |
| [`bluetooth/audio`](../bluetooth/audio) | 向蓝牙耳机和音箱播放声音，也可接收手机的声音（经典蓝牙，A2DP） | [headphones](../examples/headphones/main.go), [receiver](../examples/receiver/main.go) |

Wi-Fi 需要芯片固件，可用 `raspi5 firmware` 下载。该命令也能下载蓝牙芯片的更新，但不是必需的。整体结构请参阅[设计文档](../docs/design.md)（英文）。

## 测试情况

所有示例均在模拟器中通过。在真实的树莓派 5（8 GB，修订版 1.1）上，凡是不需要额外设备的功能都已测试。以下内容尚未在真机上确认：

- I²C、SPI 和 I²S 与外接芯片的通信。控制器、时钟和数据通路已在未接芯片的情况下测试。
- USB 设备。两个控制器都能工作，但还没有接过设备。
- 通过网线连接的以太网。端口内部回环达到了 900 Mbit/s。
- 显示器上的 HDMI 画面。画面已在芯片内读回并逐像素比较。
- 向蓝牙耳机播放声音。低功耗蓝牙连接和接收电脑的声音已确认可用。
- 写入 SD 卡，以及依赖写入的 `kv`。只测试了读取。
- 调试串口输出，以及从新制作的 SD 卡启动。测试时程序是从已有 Linux 系统的卡上启动的。
- 采用 C1 版处理器的早期电路板。

## 已知限制

- 仅支持 IPv4。
- Wi-Fi 可加入开放网络和 WPA2 网络，不支持仅限 WPA3 的网络。
- 低功耗蓝牙连接未加密。经典蓝牙支持音频（SBC 编码），暂不支持通话、键盘和串口。
- HDMI 不输出声音。像素时钟超过 340 MHz 的模式（例如 4K 60 Hz）只有在启动时由固件设置好才能使用。
- 时钟从 1970 年开始。使用 HTTPS 之前请先调用 `network.SetClock`。

## 测试

```sh
go test ./...
```

设置 `QEMU` 后，还会在模拟器中运行所有示例。

## 许可证

[BSD-3-Clause](../LICENSE)。`internal/fat` 是 [soypat/fat](https://github.com/soypat/fat) 的修改版，遵循其[自身的 BSD-3-Clause 许可证](../internal/fat/LICENSE)。Raspberry Pi 是 Raspberry Pi Ltd 的商标，本项目与该公司无关。

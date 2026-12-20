<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
    <img alt="go-raspi5" src="assets/banner-light.svg" width="800">
  </picture>
</p>

<p align="center">不需作業系統，直接在樹莓派 5 上執行 Go。</p>

<p align="center"><a href="README.md">English</a> · <a href="README.ko.md">한국어</a> · <a href="README.ja.md">日本語</a> · <a href="README.zh-CN.md">简体中文</a> · <b>繁體中文</b></p>

開發板上執行的軟體只有你的程式。它取代 Linux 直接啟動，使用全部四個核心，並透過一組遵循 Go 標準函式庫介面的小型套件存取硬體。Go runtime 來自 [TamaGo](https://github.com/usbarmory/tamago)。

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
    <img alt="標示各元件對應套件的樹莓派 5 電路板" src="assets/board-light.svg" width="800">
  </picture>
</p>

## 快速開始

需要 [Go](https://go.dev/dl/) 和模擬器 [qemu-raspi5](https://github.com/jeonghyeon-net/qemu-raspi5)，沒有開發板也能執行。

```sh
git clone https://github.com/jeonghyeon-net/go-raspi5 && cd go-raspi5
export QEMU=/path/to/qemu-raspi5/qemu-system-aarch64

go run ./cmd/raspi5 run ./examples/hello
```

執行後會輸出：

```
Hello from go1.27.5 on a Raspberry Pi 5: 4 cores at 2400 MHz, 1 GB of memory, 45.5 °C
SHA-256 on 1 cores: 294 MiB/s
SHA-256 on 2 cores: 577 MiB/s
SHA-256 on 4 cores: 1117 MiB/s
hello ok
```

在自己的專案中，加入本函式庫及其工具即可：

```sh
go get -tool github.com/jeonghyeon-net/go-raspi5/cmd/raspi5
go mod tidy
go tool raspi5 run .
```

## 在樹莓派 5 上執行

將 SD 卡格式化為 FAT32，再寫入開機檔案和你的程式。`/Volumes/CARD` 代表 SD 卡的路徑：

```sh
go run ./cmd/raspi5 firmware -o /Volumes/CARD boot
go run ./cmd/raspi5 build -o /Volumes/CARD ./examples/hello
```

輸出訊息會從兩個 HDMI 連接埠之間的小型除錯序列埠送出，鮑率為 115200。

如果樹莓派已經裝有 Linux，可以用 root 透過 SSH 執行一次程式。程式的輸出會顯示出來，之後自動回到 Linux。程式最多執行三分鐘：

```sh
go run ./cmd/raspi5 try root@raspberrypi.local ./examples/hello
```

## 套件

| 套件 | 功能 | 範例 |
|---|---|---|
| [`board`](../board) | 啟動、四核心、中斷、時脈、溫度 | [hello](../examples/hello/main.go) |
| [`gpio`](../gpio) | 輸入、輸出與邊緣事件 | [gpio](../examples/gpio/main.go) |
| [`i2c`](../i2c) | I²C 控制器 | [i2c](../examples/i2c/main.go) |
| [`spi`](../spi) | SPI 控制器 | [spi](../examples/spi/main.go) |
| [`uart`](../uart) | 序列埠（`io.ReadWriter`） | [uart](../examples/uart/main.go) |
| [`pwm`](../pwm) | PWM 輸出 | [pwm](../examples/pwm/main.go) |
| [`i2s`](../i2s) | 即時音訊輸入與輸出 | [i2s](../examples/i2s/main.go) |
| [`fan`](../fan) | 風扇轉速與溫度控制 | [fan](../examples/fan/main.go) |
| [`sd`](../sd) | 以區塊讀寫 SD 卡 | [sdcard](../examples/sdcard/main.go) |
| [`disk`](../disk) | 讀寫 FAT 與 exFAT 檔案（`io/fs`） | [sdcard](../examples/sdcard/main.go) |
| [`kv`](../kv) | 斷電也不會損毀的小型資料庫 | [kv](../examples/kv/main.go) |
| [`eth`](../eth) | Gigabit 乙太網路 | [ethernet](../examples/ethernet/main.go) |
| [`wifi`](../wifi) | Wi-Fi（WPA2） | [wifi](../examples/wifi/main.go) |
| [`network`](../network) | DHCP 與 NTP，讓 Go 的 `net` 和 `net/http` 直接可用 | [ethernet](../examples/ethernet/main.go) |
| [`usb`](../usb) | 鍵盤、滑鼠、磁碟、序列埠、MIDI 與音訊 | [usb](../examples/usb/main.go) |
| [`hdmi`](../hdmi) | 無撕裂的螢幕輸出（`image.RGBA`） | [hdmi](../examples/hdmi/main.go) |
| [`bluetooth`](../bluetooth) | 低功耗藍牙：掃描、廣播、GATT 伺服器與用戶端 | [bluetooth](../examples/bluetooth/main.go) |
| [`bluetooth/audio`](../bluetooth/audio) | 將聲音傳到藍牙耳機和喇叭，也能接收手機的聲音（傳統藍牙，A2DP） | [headphones](../examples/headphones/main.go), [receiver](../examples/receiver/main.go) |

Wi-Fi 需要晶片韌體，可用 `raspi5 firmware` 下載。這個指令也能下載藍牙晶片的更新，但並非必要。整體架構請參閱[設計文件](../docs/design.md)（英文）。

## 測試狀況

所有範例都在模擬器中通過。在實體樹莓派 5（8 GB，修訂版 1.1）上，凡是不需額外設備的功能都已測試。以下內容尚未在實機上確認：

- I²C、SPI 與 I²S 和外接晶片的通訊。控制器、時脈與資料路徑已在未接晶片的情況下測試。
- USB 裝置。兩個控制器都能運作，但還沒有接過裝置。
- 以網路線連接的乙太網路。連接埠內部迴路達到 900 Mbit/s。
- 螢幕上的 HDMI 畫面。畫面已在晶片內讀回並逐像素比對。
- 將聲音傳到藍牙耳機。低功耗藍牙連線與接收電腦的聲音已確認可用。
- 寫入 SD 卡，以及需要寫入的 `kv`。只測試了讀取。
- 除錯序列埠輸出，以及從新製作的 SD 卡開機。測試時程式是從既有 Linux 系統的卡片啟動的。
- 採用 C1 版處理器的早期電路板。

## 限制

- 僅支援 IPv4。
- Wi-Fi 可加入開放網路與 WPA2 網路，不支援僅限 WPA3 的網路。
- 低功耗藍牙連線未加密。傳統藍牙支援音訊（SBC 編碼），尚不支援通話、鍵盤與序列埠。
- HDMI 不輸出聲音。像素時脈超過 340 MHz 的模式（例如 4K 60 Hz）只有在開機時由韌體設定好才能使用。
- 時鐘從 1970 年開始。使用 HTTPS 之前，請先呼叫 `network.SetClock`。

## 測試

```sh
go test ./...
```

設定 `QEMU` 後，也會在模擬器中執行所有範例。

## 授權條款

[BSD-3-Clause](../LICENSE)。`internal/fat` 是 [soypat/fat](https://github.com/soypat/fat) 的修改版，依其[自身的 BSD-3-Clause 授權條款](../internal/fat/LICENSE)提供。Raspberry Pi 是 Raspberry Pi Ltd 的商標，本專案與該公司無關。

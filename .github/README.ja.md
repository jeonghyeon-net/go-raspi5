<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
    <img alt="go-raspi5" src="assets/banner-light.svg" width="800">
  </picture>
</p>

<p align="center">OS なしの Raspberry Pi 5 で Go を動かします。</p>

<p align="center"><a href="README.md">English</a> · <a href="README.ko.md">한국어</a> · <b>日本語</b> · <a href="README.zh-CN.md">简体中文</a> · <a href="README.zh-TW.md">繁體中文</a></p>

ボード上で動くソフトウェアは、あなたのプログラムだけです。Linux の代わりに直接起動して 4 つのコアをすべて使い、ハードウェアは Go 標準ライブラリのインターフェースに沿った小さなパッケージで扱います。Go ランタイムには [TamaGo](https://github.com/usbarmory/tamago) を使っています。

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
    <img alt="各部品を担当するパッケージを示した Raspberry Pi 5 ボード" src="assets/board-light.svg" width="800">
  </picture>
</p>

## はじめに

[Go](https://go.dev/dl/) とエミュレーターの [qemu-raspi5](https://github.com/jeonghyeon-net/qemu-raspi5) が必要です。ボードがなくても試せます。

```sh
git clone https://github.com/jeonghyeon-net/go-raspi5 && cd go-raspi5
export QEMU=/path/to/qemu-raspi5/qemu-system-aarch64

go run ./cmd/raspi5 run ./examples/hello
```

次のように表示されます。

```
Hello from go1.27.5 on a Raspberry Pi 5: 4 cores at 2400 MHz, 1 GB of memory, 45.5 °C
SHA-256 on 1 cores: 294 MiB/s
SHA-256 on 2 cores: 577 MiB/s
SHA-256 on 4 cores: 1117 MiB/s
hello ok
```

自分のプロジェクトでは、ライブラリとツールを追加して使います。

```sh
go get -tool github.com/jeonghyeon-net/go-raspi5/cmd/raspi5
go mod tidy
go tool raspi5 run .
```

## Raspberry Pi 5 で動かす

SD カードを FAT32 でフォーマットし、起動ファイルとプログラムを書き込みます。`/Volumes/CARD` はカードのパスです。

```sh
go run ./cmd/raspi5 firmware -o /Volumes/CARD boot
go run ./cmd/raspi5 build -o /Volumes/CARD ./examples/hello
```

出力は、2 つの HDMI ポートの間にある小さなデバッグ UART コネクターに 115200 baud で出ます。

Pi ですでに Linux が動いている場合は、root での SSH 接続でプログラムを 1 回だけ起動できます。プログラムの出力を表示したあと、Linux に戻ります。実行できる時間は 3 分までです。

```sh
go run ./cmd/raspi5 try root@raspberrypi.local ./examples/hello
```

## パッケージ

| パッケージ | 機能 | サンプル |
|---|---|---|
| [`board`](../board) | 起動、4 コア、割り込み、クロック、温度 | [hello](../examples/hello/main.go) |
| [`gpio`](../gpio) | 入力、出力、エッジ検出 | [gpio](../examples/gpio/main.go) |
| [`i2c`](../i2c) | I²C コントローラー | [i2c](../examples/i2c/main.go) |
| [`spi`](../spi) | SPI コントローラー | [spi](../examples/spi/main.go) |
| [`uart`](../uart) | シリアルポート（`io.ReadWriter`） | [uart](../examples/uart/main.go) |
| [`pwm`](../pwm) | PWM 出力 | [pwm](../examples/pwm/main.go) |
| [`i2s`](../i2s) | リアルタイムのオーディオ入出力 | [i2s](../examples/i2s/main.go) |
| [`fan`](../fan) | ファンの回転数と温度制御 | [fan](../examples/fan/main.go) |
| [`sd`](../sd) | SD カードのブロック単位の読み書き | [sdcard](../examples/sdcard/main.go) |
| [`disk`](../disk) | FAT、exFAT のファイルの読み書き（`io/fs`） | [sdcard](../examples/sdcard/main.go) |
| [`kv`](../kv) | 電源が切れても壊れない小さなデータベース | [kv](../examples/kv/main.go) |
| [`eth`](../eth) | ギガビットイーサネット | [ethernet](../examples/ethernet/main.go) |
| [`wifi`](../wifi) | Wi-Fi（WPA2） | [wifi](../examples/wifi/main.go) |
| [`network`](../network) | DHCP と NTP。Go の `net` と `net/http` がそのまま使えます | [ethernet](../examples/ethernet/main.go) |
| [`usb`](../usb) | キーボード、マウス、ディスク、シリアルポート、MIDI、オーディオ | [usb](../examples/usb/main.go) |
| [`hdmi`](../hdmi) | ティアリングのない画面出力（`image.RGBA`） | [hdmi](../examples/hdmi/main.go) |
| [`bluetooth`](../bluetooth) | Bluetooth LE のスキャン、アドバタイズ、GATT サーバーとクライアント | [bluetooth](../examples/bluetooth/main.go) |
| [`bluetooth/audio`](../bluetooth/audio) | Bluetooth のイヤホンやスピーカーへの再生と、スマートフォンからの受信（Bluetooth Classic、A2DP） | [headphones](../examples/headphones/main.go), [receiver](../examples/receiver/main.go) |

Wi-Fi にはチップのファームウェアが必要で、`raspi5 firmware` でダウンロードできます。Bluetooth チップの更新も同じコマンドで入手できますが、なくても動作します。全体の構成は[設計ドキュメント](../docs/design.md)（英語）にあります。

## テスト状況

すべてのサンプルがエミュレーターで動作します。実機の Raspberry Pi 5（8 GB、リビジョン 1.1）では、追加の機材なしで試せるものをすべて確認しました。実機でまだ確認できていないのは次のとおりです。

- チップを接続した I²C、SPI、I²S の通信。コントローラー、クロック、データ経路はチップなしで確認しました。
- USB デバイス。2 つのコントローラーは動作しますが、デバイスは接続していません。
- ケーブルを使ったイーサネット。ポート内部のループバックでは 900 Mbit/s が出ました。
- モニターでの HDMI 表示。チップ内で画面を読み戻し、ピクセル単位で比較しました。
- Bluetooth イヤホンでの再生。Bluetooth LE の接続と、パソコンからの音声の受信は確認しました。
- SD カードへの書き込みと、それを使う `kv`。確認したのは読み取りだけです。
- デバッグ UART への出力と、新しく作った SD カードからの起動。プログラムは既存の Linux のカードから起動しました。
- プロセッサーが C1 版の初期のボード。

## 制限事項

- IPv4 のみに対応します。
- Wi-Fi はオープンネットワークと WPA2 に対応します。WPA3 専用のネットワークには接続できません。
- Bluetooth LE の接続は暗号化されません。Bluetooth Classic はオーディオ（SBC コーデック）に対応し、通話、キーボード、シリアルポートには対応していません。
- HDMI から音声は出ません。4K 60 Hz など、ピクセルクロックが 340 MHz を超えるモードは、起動時にファームウェアが設定した場合だけ使えます。
- 時計は 1970 年から始まります。HTTPS を使う前に `network.SetClock` を呼び出してください。

## テスト

```sh
go test ./...
```

`QEMU` を設定しておくと、すべてのサンプルをエミュレーターでも実行します。

## ライセンス

[BSD-3-Clause](../LICENSE) です。`internal/fat` は [soypat/fat](https://github.com/soypat/fat) を修正したもので、[個別の BSD-3-Clause ライセンス](../internal/fat/LICENSE)に従います。Raspberry Pi は Raspberry Pi Ltd の商標です。本プロジェクトは同社とは関係ありません。

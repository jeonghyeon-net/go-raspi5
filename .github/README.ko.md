<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
    <img alt="go-raspi5" src="assets/banner-light.svg" width="800">
  </picture>
</p>

<p align="center">운영체제 없이 라즈베리파이 5에서 Go를 실행합니다.</p>

<p align="center"><a href="README.md">English</a> · <b>한국어</b> · <a href="README.ja.md">日本語</a> · <a href="README.zh-CN.md">简体中文</a> · <a href="README.zh-TW.md">繁體中文</a></p>

보드에서 도는 소프트웨어는 내가 만든 프로그램 하나뿐입니다. 리눅스 대신 바로 시작해 코어 4개를 모두 쓰고, 하드웨어는 Go 표준 라이브러리의 인터페이스를 따르는 작은 패키지로 다룹니다. Go 런타임은 [TamaGo](https://github.com/usbarmory/tamago)를 사용합니다.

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
    <img alt="부품마다 담당 패키지를 표시한 라즈베리파이 5 보드" src="assets/board-light.svg" width="800">
  </picture>
</p>

## 시작하기

[Go](https://go.dev/dl/)와 에뮬레이터 [qemu-raspi5](https://github.com/jeonghyeon-net/qemu-raspi5)가 필요합니다. 보드가 없어도 됩니다.

```sh
git clone https://github.com/jeonghyeon-net/go-raspi5 && cd go-raspi5
export QEMU=/path/to/qemu-raspi5/qemu-system-aarch64

go run ./cmd/raspi5 run ./examples/hello
```

실행하면 이렇게 나옵니다.

```
Hello from go1.27.5 on a Raspberry Pi 5: 4 cores at 2400 MHz, 1 GB of memory, 45.5 °C
SHA-256 on 1 cores: 294 MiB/s
SHA-256 on 2 cores: 577 MiB/s
SHA-256 on 4 cores: 1117 MiB/s
hello ok
```

내 프로젝트에서는 라이브러리와 도구를 추가해서 씁니다.

```sh
go get -tool github.com/jeonghyeon-net/go-raspi5/cmd/raspi5
go mod tidy
go tool raspi5 run .
```

## 라즈베리파이 5에서 실행하기

SD 카드를 FAT32로 포맷하고 부팅 파일과 프로그램을 넣습니다. `/Volumes/CARD`는 카드의 경로입니다.

```sh
go run ./cmd/raspi5 firmware -o /Volumes/CARD boot
go run ./cmd/raspi5 build -o /Volumes/CARD ./examples/hello
```

출력은 두 HDMI 포트 사이에 있는 작은 디버그 UART 커넥터로 나옵니다. 속도는 115200 baud입니다.

라즈베리파이에 이미 리눅스가 설치되어 있다면 root SSH 접속으로 프로그램을 한 번만 실행해 볼 수 있습니다. 프로그램의 출력을 보여 준 뒤 다시 리눅스로 돌아갑니다. 실행 시간은 최대 3분입니다.

```sh
go run ./cmd/raspi5 try root@raspberrypi.local ./examples/hello
```

## 패키지

| 패키지 | 기능 | 예제 |
|---|---|---|
| [`board`](../board) | 부팅, 코어 4개, 인터럽트, 클럭, 온도 | [hello](../examples/hello/main.go) |
| [`gpio`](../gpio) | 입력, 출력, 신호 변화 감지 | [gpio](../examples/gpio/main.go) |
| [`i2c`](../i2c) | I²C 컨트롤러 | [i2c](../examples/i2c/main.go) |
| [`spi`](../spi) | SPI 컨트롤러 | [spi](../examples/spi/main.go) |
| [`uart`](../uart) | 시리얼 포트 (`io.ReadWriter`) | [uart](../examples/uart/main.go) |
| [`pwm`](../pwm) | PWM 출력 | [pwm](../examples/pwm/main.go) |
| [`i2s`](../i2s) | 실시간 오디오 입출력 | [i2s](../examples/i2s/main.go) |
| [`fan`](../fan) | 팬 속도 제어, 온도에 따른 자동 조절 | [fan](../examples/fan/main.go) |
| [`sd`](../sd) | SD 카드 블록 읽기와 쓰기 | [sdcard](../examples/sdcard/main.go) |
| [`disk`](../disk) | FAT, exFAT 파일 읽기와 쓰기 (`io/fs`) | [sdcard](../examples/sdcard/main.go) |
| [`kv`](../kv) | 전원이 끊겨도 안전한 작은 데이터베이스 | [kv](../examples/kv/main.go) |
| [`eth`](../eth) | 기가비트 유선 랜 | [ethernet](../examples/ethernet/main.go) |
| [`wifi`](../wifi) | Wi-Fi (WPA2) | [wifi](../examples/wifi/main.go) |
| [`network`](../network) | DHCP, NTP, Go `net`과 `net/http` 지원 | [ethernet](../examples/ethernet/main.go) |
| [`usb`](../usb) | 키보드, 마우스, 디스크, 시리얼 포트, MIDI, 오디오 | [usb](../examples/usb/main.go) |
| [`hdmi`](../hdmi) | 티어링 없는 화면 출력 (`image.RGBA`) | [hdmi](../examples/hdmi/main.go) |
| [`bluetooth`](../bluetooth) | 블루투스 LE 검색, 광고, GATT 서버와 클라이언트 | [bluetooth](../examples/bluetooth/main.go) |
| [`bluetooth/audio`](../bluetooth/audio) | 블루투스 이어폰과 스피커로 소리 보내기, 휴대폰 소리 받기 (블루투스 클래식, A2DP) | [headphones](../examples/headphones/main.go), [receiver](../examples/receiver/main.go) |

Wi-Fi에는 칩 펌웨어가 필요하며, `raspi5 firmware`로 받을 수 있습니다. 블루투스 칩의 업데이트도 같은 명령으로 받지만, 없어도 동작합니다. 전체 구조는 [설계 문서](../docs/design.md)에 있습니다.

## 테스트 현황

모든 예제가 에뮬레이터에서 통과합니다. 실제 라즈베리파이 5(8GB, 리비전 1.1)에서는 추가 장비 없이 할 수 있는 것을 모두 확인했습니다. 실제 보드에서 아직 확인하지 못한 것은 다음과 같습니다.

- I²C, SPI, I²S에 칩을 연결한 통신. 컨트롤러와 클럭, 데이터 경로는 칩 없이 확인했습니다.
- USB 장치. 컨트롤러 두 개는 동작하지만 장치를 꽂아 보지는 못했습니다.
- 케이블을 연결한 유선 랜. 포트 내부 루프백으로는 900Mbit/s가 나왔습니다.
- 모니터에 나오는 HDMI 화면. 칩 안에서 화면을 다시 읽어 픽셀 단위로 비교했습니다.
- 블루투스 이어폰으로 소리 보내기. 블루투스 LE 연결과 컴퓨터 소리 받기는 확인했습니다.
- SD 카드 쓰기와, 쓰기가 필요한 `kv`. 지금까지는 읽기만 확인했습니다.
- 디버그 UART 출력과 새로 만든 SD 카드로 부팅하기. 프로그램은 리눅스가 설치된 기존 카드에서 실행했습니다.
- 프로세서가 C1 버전인 초기 보드.

## 제한 사항

- IPv4만 지원합니다.
- Wi-Fi는 개방형과 WPA2 네트워크에 접속합니다. WPA3 전용 네트워크는 지원하지 않습니다.
- 블루투스 LE 연결은 암호화되지 않습니다. 블루투스 클래식은 소리(SBC 코덱)를 지원하고, 통화, 키보드, 시리얼 포트는 아직 지원하지 않습니다.
- HDMI로 소리는 나오지 않습니다. 4K 60Hz처럼 픽셀 클럭이 340MHz를 넘는 모드는 부팅할 때 펌웨어가 설정한 경우에만 쓸 수 있습니다.
- 시계는 1970년부터 시작합니다. HTTPS를 쓰기 전에 `network.SetClock`을 호출하세요.

## 테스트

```sh
go test ./...
```

`QEMU`를 설정해 두면 모든 예제를 에뮬레이터에서도 실행합니다.

## 라이선스

[BSD-3-Clause](../LICENSE)입니다. `internal/fat`은 [soypat/fat](https://github.com/soypat/fat)을 수정한 코드이며, [원본의 BSD-3-Clause 라이선스](../internal/fat/LICENSE)를 따릅니다. Raspberry Pi는 Raspberry Pi Ltd의 상표이며, 이 프로젝트는 해당 회사와 관련이 없습니다.

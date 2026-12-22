# Design

go-raspi5 runs Go programs on a Raspberry Pi 5 without an operating system.
The program, the Go runtime and the drivers it imports are one image that the
Pi firmware loads directly.

## Goals

1. **Little code.** Write only what is specific to the Pi 5. Use the standard
   library, or an existing pure Go library, for everything else.
2. **Plain Go.** A file is an `fs.File`, a connection is a `net.Conn`, the
   screen is a `draw.Image`, a serial port is an `io.ReadWriter`. Code written
   for a desktop Go program works unchanged.
3. **Pay for what you import.** Each feature is its own package. A program that
   does not import `wifi` contains no Wi-Fi code.
4. **Only the Pi 5.** No abstraction over other boards.

## Layers

```
 application        your main package, examples/
 ---------------------------------------------------------------------------
 services           disk (io/fs)   kv (database)   network (net)
 ---------------------------------------------------------------------------
 drivers            gpio i2c spi uart pwm i2s fan        on the RP1 chip
                    eth usb                              on the RP1 chip
                    sd hdmi bluetooth wifi               on the BCM2712
 ---------------------------------------------------------------------------
 board              runtime hooks, 4 cores, interrupts, DMA memory,
                    firmware mailbox, clocks, watchdog
 ---------------------------------------------------------------------------
 TamaGo             the Go toolchain and runtime for GOOS=tamago
```

A package imports only from layers below its own. Two drivers never import each
other unless one is physically behind the other: `fan` uses `pwm`, `bluetooth`
uses `uart`, `usb` switches the ports' power with `gpio`, `sd` and `wifi` share
`internal/sdhci`, and `i2s` uses RP1's DMA controller in `internal/dmac`.

## Packages

| Package     | Gives you                                  | Built on               |
|-------------|--------------------------------------------|------------------------|
| `board`     | start-up, cores, interrupts, DMA, firmware | TamaGo `arm64`         |
| `gpio`      | `Pin`: input, output, edge events          | RP1                    |
| `i2c`       | `Bus.Tx(addr, w, r)`                       | RP1 DesignWare I2C     |
| `spi`       | `Bus.Tx(w, r)`                             | RP1 DesignWare SSI     |
| `uart`      | `io.ReadWriter`                            | RP1 PL011, BCM2712 16550 |
| `pwm`       | period and duty per channel                | RP1 PWM                |
| `i2s`       | stereo sample streams                      | RP1 DesignWare I2S     |
| `fan`       | speed, RPM, temperature control            | `pwm`                  |
| `sd`        | SD card as `io.ReaderAt` / `io.WriterAt`   | `internal/sdhci`       |
| `disk`      | partitions, FAT as `fs.FS` plus writes     | `internal/fat`, from `soypat/fat` |
| `kv`        | crash-safe key/value store in two files    | standard library only  |
| `eth`       | Ethernet frames                            | RP1 Cadence GEM        |
| `network`   | DHCP, then the whole `net` package         | `usbarmory/go-net`, gVisor |
| `usb`       | host controllers and hubs; packages below it for keyboards and mice, disks, serial ports, MIDI and audio | RP1 xHCI |
| `hdmi`      | `draw.Image`                               | display scaler (HVS), own mode setting |
| `bluetooth` | LE: scan, advertise, GATT server and client | `tinygo.org/x/bluetooth` |
| `bluetooth/audio` | Classic: sound to headphones, from phones | `bluetooth`, `tinygo.org/x/bluetooth/classic` |
| `wifi`      | scan, join, Ethernet frames                | CYW43455 over SDIO     |

`cmd/raspi5` builds an image, runs it in the emulator or once on a Pi, and
downloads the firmware files that belong to others. It is an ordinary Go program,
so it needs no shell or Python.

## Hardware and logic are separate

Every driver has two parts.

- **Logic** works on an interface: a register window, a block device or a byte
  stream. It has no build tag and is tested on the development machine with
  `go test ./...`.
- **Binding** is a small file tagged `tamago` that hands the real address,
  interrupt and DMA memory to the logic.

The register window is `mmio.Window`, with 32-bit atomic loads and stores so
that the compiler can neither drop nor merge an access. Tests put a model of the
device behind the same interface.

## Memory

At start `board` asks the firmware how much memory there is, so the same image
uses all of it on every Pi 5, from 1 to 16 GB. Go takes it piece by piece, when the
program needs it, and collects garbage more often when it has little left. A program
that needs more than there is ends with Go's `out of memory`.

| Memory                        | Use                                          |
|-------------------------------|----------------------------------------------|
| `0x0000_0000 - 0x0020_0000`   | firmware                                     |
| `0x0020_0000 - 0x3ec0_0000`   | Go: page tables, text, heap, stacks          |
| `0x3ec0_0000 - 0x3fc0_0000`   | shared with devices, mapped uncached, 16 MiB |
| `0x3fc0_0000 - 0x4000_0000`   | VideoCore                                    |
| `0x4000_0000 -` end           | Go                                           |

Large pages keep the TLB from being a bottleneck: all of it but the image's text is
mapped in blocks of 2 MiB or 1 GiB.

Go wants one range of addresses. The MMU closes the gap below 1 GiB: it shows the
last 20 MiB of the memory there. `board/memory.go` has the details.

Neither RP1 nor the SD controllers snoop the CPU caches, so buffers a device reads
or writes live in the uncached range. Drivers therefore contain no cache
maintenance, the usual source of rare and hard to find errors. Only `hdmi` shows
pictures from ordinary memory.

## Cores and interrupts

The Go scheduler runs on all four Cortex-A76 cores. The boot core starts the
others through PSCI when the runtime asks for a thread. An idle core sleeps in
`WFE`.

An interrupt is recorded by a few lines of assembly and handled by ordinary Go
code in a goroutine. RP1's interrupts arrive on one line and `board` passes them
on by source number. Drivers wait on a channel with a timeout, they do not spin.

Some registers belong to several drivers, such as those of a GPIO bank that
switches both radios. `mmio.Update` changes a part of a register under a lock.

A goroutine gives way after 10 ms, as everywhere in Go. The Go runtime needs an
operating system's signals for that, here a timer interrupts each core. If an
interrupt, a timer or a woken goroutine waits, a busy core gives way within a
fraction of a millisecond instead. On a real board with more endless loops than
cores, the program saw an input change after 0.7 ms at worst, usually in less than
0.1 ms. `board/preempt.go` has the details.

To stop all goroutines, which the garbage collector does twice in each cycle, a
core interrupts the others and does not wait for their timers. A call that stays
in assembly, such as `copy` of many megabytes, still holds its core until it
returns, and the others wait. Drivers therefore copy shared memory in small pieces,
and text for the debug UART, 87 µs for each character, waits in memory instead of
in the runtime's `print`.

### Start

Most of the time from power to `main` belongs to the firmware, and `board.EntryTime`
tells how much: it loads the image from the card, and by default also looks for a
keyboard for its network installation, which takes about a second
(`NET_INSTALL_ENABLED=0` in the settings of the board's EEPROM).

Drivers then mostly wait for their chip: `sd.Open` for some 50 ms and as long as the
card takes to start, `wifi.Open` and `bluetooth.Open` for 200 ms each. They do not
depend on each other, so a program can open them at the same time.

### Real time

`board.Reserve` gives a goroutine with deadlines, such as an audio loop, a core of
its own. Everything else runs on the cores that are left: other goroutines, the
garbage collector's work, interrupts. When the garbage collector stops all
goroutines, those with a core of their own run on until all others have stopped, so
that they lose only the time that the collector itself needs.

Such goroutines wait for each other with `board.Nap` and `board.Wake`, the `WFE` and
`SEV` instructions, and `i2s` waits like that too, without the interrupt, its
goroutines and the scheduler in between. `board.Stops` tells how often a goroutine
was stopped, and `board.Count` has the processor's counters of cycles, cache misses
and TLB misses.

The caches are shared all the same: the firmware does not allow programs to divide
the L3 cache between the cores.

The garbage collector counts only the cores that are left: it takes a quarter of
their time while it works, and no more than half when memory gets short. If that is
not enough, the program goes over its memory limit.

A program that has little time should also produce little garbage at that moment.
`debug.SetGCPercent(-1)` turns the garbage collector off until the program uses 90 %
of the memory, or less with `debug.SetMemoryLimit`.

### Changes to the Go runtime

The parts that look into the runtime are files that `raspi5 build` adds to it with
`-overlay`, and a few lines that it changes to call them. They use names, and a
version of Go that they do not fit stops the build. `cmd/raspi5/overlay.go` has the
list.

## Errors

Drivers return errors, wrapped with the package name, and never panic because of
what a device did. Every wait has a time limit. A missing device, cable or card
is an error that the program can handle.

## Testing

| Level            | What                                    | Command                 |
|------------------|-----------------------------------------|-------------------------|
| Logic            | device models, formats, crash recovery  | `go test ./...`         |
| Whole system     | every example, pauses, reserved cores and full memory, in qemu-raspi5 | `go test ./test/emulator` |
| Real Raspberry Pi 5 | every example the attached hardware allows | by hand           |

The README lists what has and has not been confirmed on a real board.

## Decisions

- **The firmware sets up PCIe.** Keeping its link to RP1 costs one `config.txt`
  line, `pciex4_reset=0`.
- **The screen is driven directly.** The firmware offers no framebuffer if no
  monitor was connected when it started, and cannot switch between pictures
  without tearing.
- **gVisor's TCP/IP.** It is twice as fast as the smaller stack that go-net also
  offers, and the image is not larger. IPv4 only.
- **FAT only.** The firmware needs a FAT partition to boot, so it is always
  there, and every computer can read it. The library is copied because it needed
  corrections, which `internal/fat/README.md` lists.
- **Wi-Fi and Bluetooth firmware is not in this repository.** It belongs to the
  chip vendor. `cmd/raspi5` downloads it on request.
- **The WPA2 handshake is done in Go.** The chip encrypts the frames, but its
  firmware for the Pi 5 does not agree on the keys itself.

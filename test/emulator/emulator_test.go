// Package emulator runs every example in qemu-raspi5. Set QEMU if its
// qemu-system-aarch64 is not the first one in PATH.
package emulator

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/fat"
)

// More programs like the examples, in testdata.
var programs = []struct {
	name string
	card bool
	qemu []string
}{
	{name: "pauses", card: true, qemu: []string{"-icount", "shift=0,sleep=off"}},
	{name: "reserve"},
	{name: "home"},
	{name: "timers"},
	{name: "memory", qemu: []string{"-m", "2G"}},
}

// An example prints "<name> ok" as its last line if everything worked.
var examples = []struct {
	name   string
	card   bool     // put an SD card with an empty FAT32 file system in
	stick  bool     // plug in a USB stick like it
	flash  bool     // connect a flash memory to SPI 0
	sound  bool     // the Bluetooth speaker must hear something
	qemu   []string // extra options
	alone  bool     // it has to keep up with time: try again if the computer was busy
	starts int      // times to start it, once if 0
	want   string   // in the output of the last start
}{
	{name: "bluetooth"},
	{name: "ethernet", qemu: []string{"-nic", "user"}},
	{name: "fan"},
	{name: "gpio"},
	{name: "hdmi"},
	{name: "headphones", sound: true},
	{name: "hello"},
	{name: "i2c", qemu: []string{"-device", "tmp105,bus=rp1-i2c1,address=0x48"}, want: "0x48"},
	{name: "i2s", alone: true, qemu: []string{"-machine", "audiodev=a", "-audiodev", "none,id=a,timer-period=1000"}},
	{name: "interrupts"},
	{name: "kv", card: true, starts: 2, want: "started 2 times"},
	{name: "pwm"},
	{name: "receiver"},
	{name: "sdcard", card: true},
	{name: "spi", flash: true, want: "bf 25 41"},
	{name: "uart"},
	{name: "usb", stick: true, qemu: []string{"-device", "usb-hub", "-device", "usb-mouse", "-device", "usb-kbd"}},
	{name: "wifi", qemu: []string{"-nic", "user,model=bcm43455"}},
}

// blocks makes a file a device of 512 byte blocks.
type blocks struct{ *os.File }

func (b blocks) ReadBlocks(p []byte, n int64) (int, error)  { return b.ReadAt(p, n*512) }
func (b blocks) WriteBlocks(p []byte, n int64) (int, error) { return b.WriteAt(p, n*512) }
func (b blocks) EraseBlocks(at, n int64) error {
	_, err := b.WriteAt(make([]byte, n*512), at*512)
	return err
}

func newCard(t *testing.T) string {
	t.Helper()
	const size = 256 << 20
	f, err := os.Create(filepath.Join(t.TempDir(), "card.img"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	var fm fat.Formatter
	if err := fm.Format(blocks{f}, 512, size/512, fat.FormatParams{Format: fat.FormatFAT32}); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

// build makes the raspi5 command, or skips the test without an emulator.
func build(t *testing.T) (tool string) {
	t.Helper()
	qemu := os.Getenv("QEMU")
	if qemu == "" {
		qemu = "qemu-system-aarch64"
	}
	if out, err := exec.Command(qemu, "-M", "help").Output(); err != nil || !bytes.Contains(out, []byte("raspi5b")) {
		t.Skip("needs https://github.com/jeonghyeon-net/qemu-raspi5")
	}
	tool = filepath.Join(t.TempDir(), "raspi5.exe")
	if out, err := exec.Command("go", "build", "-o", tool, "../../cmd/raspi5").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return tool
}

// run builds and runs a program, whose last line must be "<name> ok".
func run(t *testing.T, tool, dir, pkg string, options []string) (out []byte, err error) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, tool, append([]string{"run", "-o", dir, pkg}, options...)...)
	c.WaitDelay = time.Second
	out, err = c.CombinedOutput()
	if err == nil && !strings.HasSuffix(strings.TrimSpace(string(out)), "\n"+filepath.Base(pkg)+" ok") {
		err = errors.New("not ok")
	}
	return out, err
}

func TestPrograms(t *testing.T) {
	tool := build(t)
	for _, p := range programs {
		t.Run(p.name, func(t *testing.T) {
			if p.card {
				p.qemu = append(p.qemu, "-drive", "if=sd,format=raw,file="+newCard(t))
			}
			out, err := run(t, tool, t.TempDir(), "./testdata/"+p.name, p.qemu)
			t.Logf("%s", out)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExamples(t *testing.T) {
	tool := build(t)
	dirs, err := os.ReadDir("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != len(examples) {
		t.Errorf("%d examples, %d are tested", len(dirs), len(examples))
	}
	if out, err := exec.Command(tool, "firmware", "-o", "../../examples/wifi/files", "wifi").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	free := make(chan struct{}, 2) // each emulator keeps up to four host cores busy
	for _, e := range examples {
		t.Run(e.name, func(t *testing.T) {
			if !e.alone {
				t.Parallel()
			}
			free <- struct{}{}
			defer func() { <-free }()
			if e.card {
				e.qemu = append(e.qemu, "-drive", "if=sd,format=raw,file="+newCard(t))
			}
			if e.stick {
				e.qemu = append(e.qemu, "-drive", "if=none,id=stick,format=raw,file="+newCard(t), "-device", "usb-storage,drive=stick")
			}
			if e.flash {
				file := filepath.Join(t.TempDir(), "flash.img")
				if err := os.WriteFile(file, make([]byte, 2<<20), 0o644); err != nil {
					t.Fatal(err)
				}
				e.qemu = append(e.qemu, "-drive", "if=none,id=flash,format=raw,file="+file, "-device", "sst25vf016b,bus=rp1-spi0,cs=0,drive=flash")
			}
			wav := filepath.Join(t.TempDir(), "speaker.wav")
			if e.sound {
				e.qemu = append(e.qemu, "-machine", "bt-wav="+wav)
			}
			dir := t.TempDir()
			var out []byte
			var err error
			for range max(e.starts, 1) {
				for try := 0; try == 0 || err != nil && e.alone && try < 3; try++ {
					out, err = run(t, tool, dir, "../../examples/"+e.name, e.qemu)
				}
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			if e.sound {
				if b, err := os.ReadFile(wav); err != nil || len(b) < 500_000 || len(bytes.Trim(b[44:], "\x00")) < 100_000 {
					t.Errorf("the speaker heard nothing: %d bytes, %v", len(b), err)
				}
			}
			if !strings.Contains(string(out), e.want) {
				t.Errorf("no %q in\n%s", e.want, out)
			}
		})
	}
}

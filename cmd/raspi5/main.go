// Command raspi5 builds Go programs for the bare Raspberry Pi 5 and runs them
// in the qemu-raspi5 emulator.
//
//	raspi5 build [-o dir] [-tags list] [-ldflags flags] [package]
//	raspi5 run   [-o dir] [-tags list] [-ldflags flags] [package] [qemu option ...]
//	raspi5 try   [-o dir] [-tags list] [-ldflags flags] [-ssh command] host [package]
//	raspi5 firmware [-o dir] boot|wifi|bluetooth
package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const tamago = "v1.27.5" // the version in go.mod

//go:embed config.txt
var configTxt []byte

//go:embed runtime/preempt.go
var preempt []byte

const usage = `usage:
  raspi5 build [-o dir] [-tags list] [-ldflags flags] [package]
        build kernel_2712.img and config.txt into dir (default "out"); the
        flags go to the linker after its own, for example -X main.version=1
  raspi5 run [-o dir] [-tags list] [-ldflags flags] [package] [qemu option ...]
        build, then run in qemu-system-aarch64 from qemu-raspi5
  raspi5 try [-o dir] [-tags list] [-ldflags flags] [-ssh command] root@host [package]
        build, then boot it once on a Pi that runs Linux, print what it
        wrote and return to Linux; the program has three minutes
  raspi5 firmware [-o dir] boot|wifi|bluetooth
        download what the Pi's makers publish: the files an SD card needs to
        boot, or the firmware of the Wi-Fi or Bluetooth chip`

func main() {
	log.SetFlags(0)
	log.SetPrefix("raspi5: ")
	if len(os.Args) < 2 {
		log.Fatal(usage)
	}
	f := flag.NewFlagSet("raspi5", flag.ExitOnError)
	f.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	out := f.String("o", "out", "")
	tags := f.String("tags", "", "")
	ldflags := f.String("ldflags", "", "")
	ssh := f.String("ssh", "ssh", "")
	f.Parse(os.Args[2:])
	pkg, rest, host := ".", f.Args(), ""
	if os.Args[1] == "try" {
		if len(rest) == 0 {
			log.Fatal(usage)
		}
		host, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 && rest[0][0] != '-' {
		pkg, rest = rest[0], rest[1:]
	}
	var err error
	switch os.Args[1] {
	case "firmware":
		err = firmware(pkg, *out)
	case "build":
		err = build(pkg, *out, *tags, *ldflags)
	case "run":
		if err = build(pkg, *out, *tags, *ldflags); err == nil {
			err = run(*out, rest)
		}
	case "try":
		if err = build(pkg, *out, *tags+",ramlog", *ldflags); err == nil {
			err = try(*ssh, host, *out)
		}
	default:
		log.Fatal(usage)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// build compiles pkg with the TamaGo toolchain and lays out dir like the boot
// partition of an SD card.
func build(pkg, dir, tags, ldflags string) error {
	goCmd, err := toolchain()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "raspi5")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	overlay, err := addToRuntime(goCmd, tmp)
	if err != nil {
		return err
	}
	elf := filepath.Join(dir, "app.elf")
	c := command(goCmd, "build", "-overlay", overlay, "-tags", "linkcpuinit,"+tags, "-trimpath",
		"-ldflags", "-T 0x210000 -R 0x1000 -s -w -checklinkname=0 "+ldflags, "-o", elf, pkg)
	c.Env = append(os.Environ(), "GOOS=tamago", "GOARCH=arm64", "GOARM64=v8.2,crypto",
		"GOOSPKG=github.com/usbarmory/tamago")
	if err := c.Run(); err != nil {
		return fmt.Errorf("building %s: %w", pkg, err)
	}
	img, err := image(elf)
	if err != nil {
		return err
	}
	if err := os.Remove(elf); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.txt"), configTxt, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "kernel_2712.img"), img, 0o644)
}

// addToRuntime writes into dir what makes go build compile our file together
// with package runtime. The toolchain itself stays as it is.
func addToRuntime(goCmd, dir string) (overlay string, err error) {
	c := exec.Command(goCmd, "env", "GOROOT")
	c.Stderr = os.Stderr
	root, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("finding TamaGo: %w", err)
	}
	// TamaGo installs itself on first use and writes about it before the answer.
	lines := strings.Split(strings.TrimSpace(string(root)), "\n")
	file := filepath.Join(dir, "preempt.go")
	replace := map[string]string{
		filepath.Join(lines[len(lines)-1], "src", "runtime", "raspi5.go"): file,
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	overlay = filepath.Join(dir, "overlay.json")
	return overlay, errors.Join(os.WriteFile(file, preempt, 0o644), os.WriteFile(overlay, b, 0o644))
}

// toolchain returns the TamaGo go command, which installs itself on first use.
func toolchain() (string, error) {
	if t := os.Getenv("TAMAGO"); t != "" {
		return t, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "go-raspi5", tamago)
	bin, _ := filepath.Glob(filepath.Join(dir, "tamago*"))
	if len(bin) == 0 {
		c := command("go", "install", "github.com/usbarmory/tamago/cmd/tamago@"+tamago)
		c.Env = append(os.Environ(), "GOBIN="+dir, "GOOS=", "GOARCH=", "GOFLAGS=")
		if err := c.Run(); err != nil {
			return "", fmt.Errorf("installing TamaGo: %w", err)
		}
		bin, _ = filepath.Glob(filepath.Join(dir, "tamago*"))
	}
	return bin[0], nil
}

func run(dir string, opts []string) error {
	qemu := "qemu-system-aarch64"
	if q := os.Getenv("QEMU"); q != "" {
		qemu = q
	}
	c := command(qemu, append([]string{"-M", "raspi5b", "-m", "1G", "-nographic",
		"-global", "bcm2712-firmware.config=pciex4_reset=0",
		"-kernel", filepath.Join(dir, "kernel_2712.img")}, opts...)...)
	if err := c.Run(); err != nil {
		return fmt.Errorf("running the emulator (https://github.com/jeonghyeon-net/qemu-raspi5): %w", err)
	}
	return nil
}

func command(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c
}

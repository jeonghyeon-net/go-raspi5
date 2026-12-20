package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// What try runs on the Pi. The firmware reads tryboot.txt instead of
// config.txt for one boot only, so whatever the image does, the next start is
// the normal one. Package board keeps the console in memory (build tag
// ramlog), three times.
const (
	bootID  = `cat /proc/sys/kernel/random/boot_id`
	install = `cat > /boot/firmware/raspi5-try.img && sync`
	start   = `cat > /boot/firmware/tryboot.txt && sync && reboot '0 tryboot'`
	readLog = `rm -f /boot/firmware/raspi5-try.img /boot/firmware/tryboot.txt; sync
for mib in 944 960 976; do
	if dd if=/dev/mem bs=1048576 skip=$mib count=1 2>/dev/null | tr -d '\000' |
		sed -n '/^RASPI5-LOG/,/^RASPI5-END/p' | grep -a . > /tmp/raspi5.log && grep -aq '^RASPI5-END' /tmp/raspi5.log
	then grep -av '^RASPI5-' /tmp/raspi5.log; rm -f /tmp/raspi5.log; exit 0; fi
done
rm -f /tmp/raspi5.log; echo 'the program left no complete log' >&2; exit 1`
)

// try boots the image in dir once on a Pi that runs Linux and is reachable as
// root through the ssh command, then prints what the program wrote.
func try(ssh, host, dir string) error {
	remote := func(script string, stdin []byte) (string, error) {
		args := append(strings.Fields(ssh), "-o", "ConnectTimeout=5", host, script)
		c := exec.Command(args[0], args[1:]...)
		c.Stdin, c.Stderr = bytes.NewReader(stdin), os.Stderr
		out, err := c.Output()
		return string(out), err
	}
	img, err := os.ReadFile(filepath.Join(dir, "kernel_2712.img"))
	if err != nil {
		return err
	}
	before, err := remote(bootID, nil)
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", host, err)
	}
	if _, err := remote(install, img); err != nil {
		return fmt.Errorf("copying the image: %w", err)
	}
	config := bytes.ReplaceAll(configTxt, []byte("kernel_2712.img"), []byte("raspi5-try.img"))
	remote(start, config) // the connection breaks
	ssh += " -o BatchMode=yes -q"
	for begin := time.Now(); time.Since(begin) < 7*time.Minute; time.Sleep(2 * time.Second) {
		if id, err := remote(bootID, nil); err == nil && id != before {
			log, err := remote(readLog, nil)
			fmt.Print(log)
			return err
		}
	}
	return errors.New("the Pi did not come back")
}

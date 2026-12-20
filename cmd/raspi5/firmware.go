package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
)

// files are what the Pi's makers publish and this module doesn't contain.
var files = map[string][]struct{ url, sha256 string }{
	"boot": {
		{boot + "bcm2712-rpi-5-b.dtb", "5dc2627ac581eb9f82366bc28011e1e70a7da41a63a10ecca908ab2719766945"},
		{boot + "bcm2712d0-rpi-5-b.dtb", "5a44e1041339a04a037f4ee60213a586c6105cf23153b20398f880ec7e535d11"},
	},
	"wifi": {
		{wifi + "cypress/cyfmac43455-sdio-standard.bin", "d608f866582519c0a28d86db43040f4f1b98dd1d153e72e9752586546b4a36c3"},
		{wifi + "brcm/brcmfmac43455-sdio.txt", "ca709be81a78bdb6932936374f39943acbd7af07fae6151011127599a3ce9e3d"},
		{wifi + "cypress/cyfmac43455-sdio.clm_blob", "9823842cae9fb9a5dd1e5fb31f595516ec7deee341354bef30bb3026eee29cc1"},
	},
	"bluetooth": {
		{bluetooth + "BCM4345C0.hcd", "51c45e77ddad91a19e96dc8fb75295b2087c279940df2634b23baf71b6dea42c"},
	},
}

const (
	github    = "https://raw.githubusercontent.com/"
	boot      = github + "raspberrypi/firmware/65b6a5a78b5b8e9e9f1832ade0bb8749bca72c98/boot/"
	wifi      = github + "RPi-Distro/firmware-nonfree/323b1ec66b69c7b8f0f5cfa47e282d085b2e129e/debian/added-firmware/"
	bluetooth = github + "RPi-Distro/bluez-firmware/924fde7d1f0613d796e4512ac44ac33e4b91c4e3/debian/firmware/broadcom/"
)

// firmware downloads the files for a part of the board into dir.
func firmware(part, dir string) error {
	list, ok := files[part]
	if !ok {
		return fmt.Errorf("no firmware for %q: choose boot, wifi or bluetooth", part)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range list {
		name := filepath.Join(dir, path.Base(f.url))
		data, err := os.ReadFile(name)
		if err == nil && sum(data) == f.sha256 {
			continue
		}
		if data, err = get(f.url); err != nil {
			return err
		}
		if sum(data) != f.sha256 {
			return fmt.Errorf("%s: damaged", f.url)
		}
		if err := os.WriteFile(name, data, 0o644); err != nil {
			return err
		}
		fmt.Println(name)
	}
	return nil
}

func sum(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func get(url string) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

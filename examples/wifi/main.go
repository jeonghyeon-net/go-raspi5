//go:build tamago

// Wifi: scan for networks, join one and fetch a page over HTTPS. First put the
// chip's firmware into the folder files:
//
//	raspi5 firmware -o examples/wifi/files wifi
//
// and the name and the passphrase of your network, on two lines, into
// files/network.txt. Without that it joins the emulator's network, which needs
// the option -nic user,model=bcm43455 to lead anywhere.
package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/network"
	"github.com/jeonghyeon-net/go-raspi5/wifi"
	_ "golang.org/x/crypto/x509roots/fallback" // the certificates of the web
)

//go:embed all:files
var files embed.FS

func file(name string) []byte {
	b, _ := files.ReadFile("files/" + name) // Open says what is missing
	return b
}

func main() {
	if err := run(context.Background()); err != nil {
		log.Print(err)
		return
	}
	fmt.Println("wifi ok")
}

func run(ctx context.Context) error {
	dev, err := wifi.Open(wifi.Config{
		Firmware: file("cyfmac43455-sdio-standard.bin"),
		NVRAM:    file("brcmfmac43455-sdio.txt"),
		CLM:      file("cyfmac43455-sdio.clm_blob"),
		Country:  "KR",
	})
	if err != nil {
		return err
	}
	list, err := dev.Scan(ctx)
	if err != nil {
		return err
	}
	for _, n := range list {
		fmt.Println(n)
	}

	name, passphrase := "QEMU-WiFi", "qemuwifi"
	if own := file("network.txt"); own != nil {
		name, passphrase, _ = strings.Cut(strings.TrimSpace(string(own)), "\n")
	}
	if err := dev.Join(ctx, strings.TrimSpace(name), passphrase); err != nil {
		return err
	}
	n, err := network.Start(dev, network.Config{Hostname: "raspi5"})
	if err != nil {
		return err
	}
	if err := n.Wait(30 * time.Second); err != nil {
		return err
	}
	fmt.Println("address", n.Config().Address)

	if err := network.SetClock("pool.ntp.org"); err != nil {
		return err
	}
	resp, err := http.Get("https://example.com")
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Println("https://example.com says", resp.Status)
	return nil
}

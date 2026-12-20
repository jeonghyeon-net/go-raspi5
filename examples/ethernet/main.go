//go:build tamago

// Ethernet: the cable network by DHCP, a page fetched over HTTPS, and a web
// server on port 80 for ten seconds.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/eth"
	"github.com/jeonghyeon-net/go-raspi5/network"
	_ "golang.org/x/crypto/x509roots/fallback" // the certificates of the web
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		return
	}
	fmt.Println("ethernet ok")
}

func run() error {
	dev, err := eth.Open()
	if err != nil {
		return err
	}
	n, err := network.Start(dev, network.Config{Hostname: "raspi5"})
	if err != nil {
		return err
	}
	if err := n.Wait(20 * time.Second); err != nil {
		return err
	}
	fmt.Printf("%v at %d Mbit/s\n", n.Config().Address, dev.Speed())

	if err := network.SetClock("pool.ntp.org"); err != nil {
		return err
	}
	addrs, err := net.LookupHost("example.com")
	if err != nil {
		return err
	}
	resp, err := http.Get("https://example.com")
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Printf("%v: https://example.com %v says %s\n", time.Now().Format(time.DateTime), addrs, resp.Status)

	srv := http.Server{Addr: ":80", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello %s from a Raspberry Pi 5\n", r.RemoteAddr)
	})}
	time.AfterFunc(10*time.Second, func() { srv.Shutdown(context.Background()) })
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

//go:build tamago

package network

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

var open = sync.OnceValues(func() (*host, error) {
	h, err := newHost()
	if err == nil {
		net.SocketFunc = h.socket
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: h.dialDNS}
	}
	return h, err
})

// Start puts dev into service and returns at once, see [Interface.Wait].
// Whenever its link comes up, the interface gets its address, from a DHCP
// server unless cfg has one.
func Start(dev Device, cfg Config) (*Interface, error) {
	h, err := open()
	if err != nil {
		return nil, err
	}
	return h.start(dev, cfg)
}

// SetClock sets the clock, which starts in 1970, from an NTP server such as
// "pool.ntp.org". Without the time no TLS certificate is valid.
func SetClock(server string) error {
	var errs error
	for range 3 {
		conn, err := net.DialTimeout("udp", net.JoinHostPort(server, "123"), 5*time.Second)
		if err == nil {
			var t time.Time
			t, err = ntpTime(conn, 2*time.Second)
			conn.Close()
			if err == nil {
				board.SetTime(t)
				return nil
			}
		}
		errs = errors.Join(errs, err)
	}
	return fmt.Errorf("network: time from %s: %w", server, errs)
}

// Package wifi drives the Wi-Fi chip of the Pi 5, a CYW43455. The chip runs
// firmware of its vendor, which does the radio work and the encryption. The
// handshake of WPA2 is done here:
//
//	dev, err := wifi.Open(wifi.Config{Firmware: bin, NVRAM: txt, CLM: clm, Country: "DE"})
//	err = dev.Join(ctx, "my network", "passphrase")
//	n, err := network.Start(dev, network.Config{})
//
// "raspi5 firmware -o dir wifi" downloads the three files:
//
//	cyfmac43455-sdio-standard.bin  Firmware
//	brcmfmac43455-sdio.txt         NVRAM
//	cyfmac43455-sdio.clm_blob      CLM
package wifi

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"
)

// Config is what the chip needs to start.
type Config struct {
	Firmware []byte // the program for the chip
	NVRAM    []byte // text: calibration of this board's radio
	CLM      []byte // limits on channels and power in each country

	// Country is the ISO code of the country the board is in, such as "DE".
	// Without it only what is allowed everywhere is used.
	Country string
}

var (
	// ErrNotFound means that no access point with this name answered.
	ErrNotFound = errors.New("wifi: network not found")

	// ErrPassphrase means that the access point did not accept the
	// passphrase.
	ErrPassphrase = errors.New("wifi: wrong passphrase")
)

// start brings the chip up. The MAC address replaces the one in the NVRAM.
func start(h host, restart func() error, cfg Config, mac net.HardwareAddr) (*Device, error) {
	var d *Device
	for try := 1; ; try++ { // very rarely, the chip does not answer at first
		d = newDevice(h)
		err := restart()
		if err == nil {
			err = d.chip.boot(cfg.Firmware, packNVRAM(cfg.NVRAM))
		}
		if err == nil {
			break
		}
		if try == 2 {
			return nil, fmt.Errorf("wifi: %w", err)
		}
	}
	go d.run()
	go d.authenticate()
	go d.transmit()
	if err := d.setup(cfg, mac); err != nil {
		d.Close()
		return nil, fmt.Errorf("wifi: %w", err)
	}
	go d.keep()
	return d, nil
}

// Close stops the use of the chip. After that, or after an error of the chip,
// Open starts it anew.
func (d *Device) Close() error {
	d.closing.Store(true)
	<-d.dead
	return nil
}

func (d *Device) setup(cfg Config, mac net.HardwareAddr) error {
	if err := d.setVar("cur_etheraddr", []byte(mac)); err != nil {
		return err
	}
	addr, err := d.getVar("cur_etheraddr", 6)
	if err != nil {
		return err
	}
	d.mac = addr
	if err := d.loadCLM(cfg.CLM); err != nil {
		return err
	}
	if cfg.Country != "" {
		if len(cfg.Country) != 2 {
			return fmt.Errorf("country %q is not a code of two letters", cfg.Country)
		}
		var c struct {
			Abbreviation [4]byte
			Revision     int32
			Code         [4]byte
		}
		copy(c.Abbreviation[:], cfg.Country)
		copy(c.Code[:], cfg.Country)
		if err := d.setVar("country", c); err != nil {
			return err
		}
	}
	// From the chip's point of view it receives groups. Not every firmware can.
	if d.setVar("bus:rxglom", uint32(1)) == nil {
		d.bus.Lock()
		d.groups = true
		d.bus.Unlock()
	}
	var mask [16]byte
	for _, t := range []uint32{evSetSSID, evDeauth, evDeauthInd, evDisassoc, evDisassocInd, evLink, evScan} {
		mask[t/8] |= 1 << (t % 8)
	}
	return errors.Join(
		d.setVar("bus:txglom", uint32(0)), // it sends one message per transfer
		d.setVar("event_msgs", mask),
		d.set(cmdUp, 0),
		d.set(cmdSetPM, 0), // no power saving: it costs speed
	)
}

func (d *Device) loadCLM(clm []byte) error {
	const first, last, version = 2, 4, 1 << 12
	for off := 0; off < len(clm); {
		part := clm[off:min(off+1400, len(clm))]
		flags := uint16(version)
		if off == 0 {
			flags |= first
		}
		if off += len(part); off == len(clm) {
			flags |= last
		}
		h := struct {
			Flags, Type uint16
			Size, CRC   uint32
		}{flags, 2, uint32(len(part)), 0}
		b, _ := binary.Append(nil, binary.LittleEndian, h)
		if err := d.setVar("clmload", append(b, part...)); err != nil {
			return err
		}
	}
	status, err := d.getVar("clmload_status", 4)
	if err == nil && binary.LittleEndian.Uint32(status) != 0 {
		err = fmt.Errorf("CLM refused: %d", binary.LittleEndian.Uint32(status))
	}
	return err
}

// Version returns the version of the running firmware.
func (d *Device) Version() (string, error) {
	b, err := d.getVar("ver", 256)
	if err != nil {
		return "", fmt.Errorf("wifi: %w", err)
	}
	s, _, _ := strings.Cut(string(b), "\x00")
	return strings.TrimSpace(s), nil
}

// listen passes events on until the returned function is called.
func (d *Device) listen() (<-chan event, func()) {
	c := make(chan event, 256)
	d.listener.Store(&c)
	return c, func() { d.listener.Store(nil) }
}

// Scan looks for networks on all channels, which takes a few seconds. The
// strongest comes first. A Join or Leave meanwhile ends it with an error.
func (d *Device) Scan(ctx context.Context) ([]Network, error) {
	ctx, end, err := d.turns.begin(ctx, scan)
	if err != nil {
		return nil, fmt.Errorf("wifi: scan: %w", err)
	}
	defer end()
	return d.scan(ctx, "")
}

// near is the signal in dBm of an access point that is as good as any.
const near = -65

// scan looks for all networks, or only for ssid until it is near: all channels
// take some seconds.
func (d *Device) scan(ctx context.Context, ssid string) ([]Network, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	d.scans++
	p := struct {
		Version            uint32
		Action, ID         uint16
		SSID               ssidField
		BSSID              [6]byte
		Type, Passive      uint8
		Probes             int32
		Active, Wait, Home int32
		Channels           uint32
	}{
		Version: 1, Action: 1, ID: d.scans, SSID: newSSID(ssid),
		BSSID: broadcast, Type: 2, Probes: -1, Active: -1, Wait: -1, Home: -1,
	}
	events, stop := d.listen()
	defer stop()
	if err := d.setVar("escan", p); err != nil {
		return nil, fmt.Errorf("wifi: %w", err)
	}
	best := map[string]Network{} // by BSSID
	var stopped <-chan time.Time
	for {
		select {
		case <-stopped:
			return strongest(best), nil
		case <-ctx.Done():
			p.Action = 3 // abort
			d.setVar("escan", p)
			return nil, fmt.Errorf("wifi: scan: %w", context.Cause(ctx))
		case <-d.dead:
			return nil, fmt.Errorf("wifi: %w", d.err)
		case e := <-events:
			if e.kind != evScan || len(e.data) < 12 || binary.LittleEndian.Uint16(e.data[8:]) != d.scans {
				continue
			}
			switch e.status {
			case 8: // one more network
				for n := range parseScan(e.data) {
					if old, ok := best[string(n.BSSID)]; !ok || n.RSSI > old.RSSI {
						best[string(n.BSSID)] = n
					}
					if ssid != "" && n.SSID == ssid && n.RSSI >= near && stopped == nil {
						p.Action = 3
						d.setVar("escan", p)
						stopped = time.After(100 * time.Millisecond) // if the chip does not confirm it
					}
				}
			case 0:
				return strongest(best), nil
			default:
				if stopped != nil {
					return strongest(best), nil
				}
				return nil, fmt.Errorf("wifi: scan failed with status %d", e.status)
			}
		}
	}
}

func strongest(found map[string]Network) []Network {
	return slices.SortedFunc(maps.Values(found), func(a, b Network) int { return cmp.Compare(b.RSSI, a.RSSI) })
}

type credentials struct{ ssid, passphrase string }

// Join connects to a network: WPA2 with a passphrase, or open with an empty
// one. Once joined, the chip moves between the network's access points by
// itself, and when it loses the network it is joined again until Leave or the
// next Join. Those also end a Join that is not done yet, with an error.
func (d *Device) Join(ctx context.Context, ssid, passphrase string) error {
	if len(ssid) == 0 || len(ssid) > 32 {
		return errors.New("wifi: a network name has 1 to 32 bytes")
	}
	if n := len(passphrase); n != 0 && (n < 8 || n > 64) {
		return errors.New("wifi: a passphrase has 8 to 63 characters, or 64 hex digits")
	}
	ctx, end, err := d.turns.begin(ctx, change)
	if err != nil {
		return fmt.Errorf("wifi: join: %w", err)
	}
	defer end()
	d.leave()
	c := &credentials{ssid, passphrase}
	if err := d.join(ctx, c); err != nil {
		d.leave()
		return err
	}
	d.wanted.Store(c)
	return nil
}

func (d *Device) join(ctx context.Context, c *credentials) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	i := -1
	var found []Network
	for try := 0; i < 0; try++ { // one scan can miss a network
		if try == 3 {
			return ErrNotFound
		}
		var err error
		if found, err = d.scan(ctx, c.ssid); err != nil {
			return err
		}
		i = slices.IndexFunc(found, func(n Network) bool { return n.SSID == c.ssid })
	}
	n := found[i]
	var keys *supplicant
	var auth uint32
	switch {
	case n.Security == None && c.passphrase == "":
	case n.Security == WPA2 && c.passphrase != "":
		master, err := pairwiseMaster(c.ssid, c.passphrase)
		if err != nil {
			return err
		}
		keys = &supplicant{master: master, mac: d.mac, element: rsnElement(n.ciphers)}
		auth = 0x80 // WPA2 with a passphrase
	case n.Security == None:
		return errors.New("wifi: the network has no passphrase")
	case c.passphrase == "":
		return errors.New("wifi: the network needs a passphrase")
	default:
		return fmt.Errorf("wifi: %v is not supported", n.Security)
	}
	d.supplicant.Store(keys)
	err := errors.Join(
		d.set(cmdSetInfra, 1),
		d.set(cmdSetAuth, 0),
		d.setVar("wpa_auth", auth),
		d.setVar("wsec", n.ciphers),
		d.setVar("mfp", uint32(0)),
	)
	if keys != nil {
		err = errors.Join(err, d.setVar("wpaie", keys.element))
	}
	if err != nil {
		return fmt.Errorf("wifi: %w", err)
	}

	p, _ := binary.Append(nil, binary.LittleEndian, struct {
		SSID     ssidField
		BSSID    [6]byte
		_        [2]byte
		Channels uint32
		Channel  uint16
		_        [2]byte
	}{SSID: newSSID(c.ssid), BSSID: broadcast, Channels: 1, Channel: n.chanspec()})
	events, stop := d.listen()
	defer stop()
	if _, err := d.command(cmdSetSSID, true, p); err != nil {
		return fmt.Errorf("wifi: %w", err)
	}
	failed := func(err error) error {
		if keys != nil && keys.waiting.Load() {
			return ErrPassphrase // it did not go on after our answer
		}
		return err
	}
	for linked, keyed := false, keys == nil; !linked || !keyed; {
		select {
		case <-ctx.Done():
			return failed(fmt.Errorf("wifi: join: %w", context.Cause(ctx)))
		case <-d.dead:
			return fmt.Errorf("wifi: %w", d.err)
		case e := <-events:
			switch e.kind {
			case evSetSSID:
				if e.status == 3 {
					return ErrNotFound
				} else if e.status != 0 {
					return fmt.Errorf("wifi: join failed with status %d", e.status)
				}
			case evKeys:
				if e.status != 0 {
					return errors.New("wifi: the chip refused the keys")
				}
				keyed = true
			case evLink, evDeauthInd, evDisassocInd:
				linked = e.kind == evLink && e.flags&1 != 0
				if !linked {
					return failed(fmt.Errorf("wifi: the access point ended the link, reason %d", e.reason))
				}
			}
		}
	}
	d.setLink(true)
	return nil
}

// Leave disconnects from the network.
func (d *Device) Leave() error {
	_, end, err := d.turns.begin(context.Background(), change)
	if err != nil {
		return nil // a newer Join or Leave decides
	}
	defer end()
	if err := d.leave(); err != nil {
		return fmt.Errorf("wifi: %w", err)
	}
	return nil
}

func (d *Device) leave() error {
	d.wanted.Store(nil)
	d.setLink(false)
	return d.set(cmdDisassociate, 0)
}

// handle looks after the link and passes events on to Scan and Join.
func (d *Device) handle(e event) {
	switch e.kind {
	case evDeauth, evDeauthInd, evDisassoc, evDisassocInd, evLink:
		if d.up.Load() && (e.kind != evLink || e.flags&1 == 0) {
			d.setLink(false)
			notify(d.lost)
		}
	}
	if c := d.listener.Load(); c != nil {
		select {
		case *c <- e:
		default:
		}
	}
}

// keep joins a lost network again.
func (d *Device) keep() {
	for {
		select {
		case <-d.dead:
			return
		case <-d.lost:
		}
		for pause := time.Second; ; pause = min(2*pause, 30*time.Second) {
			if ctx, end, err := d.turns.begin(context.Background(), rejoin); err == nil {
				c := d.wanted.Load()
				done := c == nil || d.up.Load() || d.join(ctx, c) == nil
				end()
				if done {
					break
				}
			}
			select {
			case <-d.dead:
				return
			case <-time.After(pause):
			}
		}
	}
}

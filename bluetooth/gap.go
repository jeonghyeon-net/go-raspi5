package bluetooth

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

const (
	opAdvertise  = hci.OGFLECtrl<<10 | hci.OCFLESetAdvertiseEnable
	opScan       = hci.OGFLECtrl<<10 | hci.OCFLESetScanEnable
	opScanParams = hci.OGFLECtrl<<10 | hci.OCFLESetScanParameters
)

// Types of the fields in advertising data.
const (
	adFlags        = 0x01
	adUUID16       = 0x03 // 0x02 if the list is incomplete
	adUUID128      = 0x07 // 0x06 if the list is incomplete
	adShortName    = 0x08
	adName         = 0x09
	adManufacturer = 0xff

	adSize = 31
)

// Advertisement is what a device tells everyone around it. Advertise adds the
// adapter's name.
type Advertisement struct {
	Services     []UUID
	Manufacturer []byte        // company number (2 bytes, little endian), then any data
	Interval     time.Duration // 20 ms to 10.24 s, 100 ms if 0
}

func field(b []byte, typ byte, data ...byte) []byte {
	return append(append(b, byte(len(data)+1), typ), data...)
}

// encode returns the advertising data and the response to active scans, which
// takes the name if it does not fit into the first.
func (ad Advertisement) encode(name string) (data, response []byte, err error) {
	data = field(nil, adFlags, 0x06) // discoverable, no Bluetooth Classic
	var short, long []byte
	for _, u := range ad.Services {
		if u.Is16Bit() {
			short = binary.LittleEndian.AppendUint16(short, u.Get16Bit())
		} else {
			b := u.BytesLittleEndian()
			long = append(long, b[:]...)
		}
	}
	if short != nil {
		data = field(data, adUUID16, short...)
	}
	if long != nil {
		data = field(data, adUUID128, long...)
	}
	if ad.Manufacturer != nil {
		data = field(data, adManufacturer, ad.Manufacturer...)
	}
	if len(data)+2+len(name) <= adSize {
		return field(data, adName, []byte(name)...), nil, nil
	}
	response = field(nil, adName, []byte(name)...)
	if len(data) > adSize || len(response) > adSize {
		return nil, nil, errors.New("bluetooth: the advertisement or the name is too long")
	}
	return data, response, nil
}

// Advertise makes the adapter visible and lets other devices connect. While
// one is connected it stops, and goes on afterwards. A second call replaces
// the advertisement.
func (a *Adapter) Advertise(ad Advertisement) error {
	data, response, err := ad.encode(a.name)
	if err != nil {
		return err
	}
	if ad.Interval == 0 {
		ad.Interval = 100 * time.Millisecond
	}
	interval := uint16(ad.Interval / (625 * time.Microsecond))
	if err := a.StopAdvertising(); err != nil {
		return err
	}
	if err := errors.Join(
		a.HCI.LESetAdvertisingParameters(interval, interval, 0, 0, 0, [6]byte{}, 7, 0),
		a.HCI.LESetAdvertisingData(data),
		a.HCI.LESetScanResponseData(response),
	); err != nil {
		return err
	}
	return a.advertise(true)
}

// StopAdvertising makes the adapter invisible. Connections stay.
func (a *Adapter) StopAdvertising() error {
	a.mu.Lock()
	on := a.advertising
	a.mu.Unlock()
	if !on {
		return nil
	}
	return a.advertise(false)
}

func (a *Adapter) advertise(on bool) error {
	var v byte
	if on {
		v = 1
	}
	if _, err := a.command(opAdvertise, v); err != nil {
		return err
	}
	a.mu.Lock()
	a.advertising = on
	a.mu.Unlock()
	return nil
}

// ScanResult is one advertisement or scan response that was received.
type ScanResult struct {
	Address      Address
	RSSI         int // signal strength in dBm
	Connectable  bool
	Name         string
	Services     []UUID
	Manufacturer []byte // company number (2 bytes, little endian), then its data
}

func parseReport(r *hci.AdvertisementReport) ScanResult {
	s := ScanResult{
		Address:     ble.NewMACAddress(r.Address, r.AddressType&1 != 0),
		RSSI:        int(r.RSSI),
		Connectable: r.Type < 2,
	}
	for b := r.Data[:r.DataLen]; len(b) >= 2 && b[0] > 0 && len(b) > int(b[0]); b = b[1+b[0]:] {
		v := b[2 : 1+b[0]]
		switch b[1] {
		case adUUID16, adUUID16 - 1:
			for ; len(v) >= 2; v = v[2:] {
				s.Services = append(s.Services, UUID16(binary.LittleEndian.Uint16(v)))
			}
		case adUUID128, adUUID128 - 1:
			for ; len(v) >= 16; v = v[16:] {
				s.Services = append(s.Services, uuid(v[:16]))
			}
		case adShortName, adName:
			s.Name = string(v)
		case adManufacturer:
			s.Manufacturer = append([]byte(nil), v...)
		}
	}
	return s
}

// uuid decodes the 2 or 16 bytes of a UUID as they are sent.
func uuid(b []byte) UUID {
	if len(b) == 2 {
		return UUID16(binary.LittleEndian.Uint16(b))
	}
	var u [16]byte
	for i, v := range b {
		u[15-i] = v
	}
	return ble.NewUUID(u)
}

// Scan calls found for the devices around until ctx ends, and then returns
// nil. It reports a device's advertisement and its scan response, which often
// has the name, once each.
func (a *Adapter) Scan(ctx context.Context, found func(ScanResult)) error {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	for len(a.reports) > 0 {
		<-a.reports
	}
	// active, listening for 30 ms in every 60 ms
	if _, err := a.command(opScanParams, 1, 0x60, 0, 0x30, 0, 0, 0); err != nil {
		return err
	}
	if _, err := a.command(opScan, 1, 1); err != nil {
		return err
	}
	for {
		select {
		case r := <-a.reports:
			found(parseReport(&r))
		case <-ctx.Done():
			_, err := a.command(opScan, 0, 0)
			return err
		}
	}
}

// Connect connects to the device with an address that Scan found. It returns
// ctx.Err() if ctx ends first.
func (a *Adapter) Connect(ctx context.Context, to Address) (*Device, error) {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	a.dial(true)
	random := uint8(0)
	if to.IsRandom() {
		random = 1
	}
	// connection interval 15 to 30 ms, given up after 4 s without contact
	if err := a.HCI.LECreateConn(0x60, 0x30, 0, random, to.MAC, 0, 12, 24, 0, 400, 0, 0); err != nil {
		a.dial(false)
		return nil, fmt.Errorf("bluetooth: connecting: %w", err)
	}
	var d *Device
	var err error
	select {
	case d = <-a.connected:
	case <-ctx.Done():
		err = ctx.Err()
		a.HCI.LECancelConn()
		select { // the chip confirms, or was faster
		case d = <-a.connected:
		case <-time.After(time.Second):
			if !a.dial(false) {
				d = <-a.connected
			}
		}
	}
	if d == nil {
		if err == nil {
			err = errors.New("bluetooth: the device did not answer")
		}
		return nil, err
	}
	// longer values than 20 bytes, if the device knows them
	if err := a.att.MTUReq(d.conn); err != nil && !errors.Is(err, hci.ErrATTOp) {
		d.Close()
		return nil, err
	}
	return d, nil
}

// dial sets whether Connect waits for a connection and returns whether it did.
func (a *Adapter) dial(on bool) (was bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	was, a.dialing = a.dialing, on
	return was
}

// Device is a connection to another device, whoever made it.
type Device struct {
	Address Address

	a      *Adapter
	conn   uint16
	done   chan struct{}
	reason ble.DisconnectReason

	mu   sync.Mutex // one request at a time
	subs map[uint16]func([]byte)
}

// Done is closed when the connection has ended.
func (d *Device) Done() <-chan struct{} { return d.done }

// Err returns why the connection ended, or nil while it has not.
func (d *Device) Err() error {
	select {
	case <-d.done:
		return fmt.Errorf("bluetooth: %w", d.reason)
	default:
		return nil
	}
}

// Close ends the connection.
func (d *Device) Close() error {
	if d.Err() != nil {
		return nil
	}
	if err := d.a.HCI.Disconnect(d.conn); err != nil {
		return err
	}
	select {
	case <-d.done:
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("bluetooth: the connection does not end")
	}
}

package bluetooth

import (
	"errors"
	"fmt"
	"slices"

	"tinygo.org/x/bluetooth/hci"
)

// RemoteService is a service of a connected device.
type RemoteService struct {
	UUID            UUID
	Characteristics []*RemoteCharacteristic
}

// RemoteCharacteristic is a value on a connected device.
type RemoteCharacteristic struct {
	UUID  UUID
	Flags Flags

	d           *Device
	handle, end uint16 // of the value, and the last one that may describe it
}

// Services asks the device for everything it offers.
func (d *Device) Services() ([]RemoteService, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cd, err := d.a.att.ConnectionData(d.conn)
	if err != nil {
		return nil, d.wrap(err)
	}
	cd.Services = nil
	for start := uint16(1); start != 0; {
		n := len(cd.Services)
		err := d.a.att.ReadByGroupReq(d.conn, start, 0xffff, hci.UUIDPrimaryService)
		if errors.Is(err, hci.ErrATTAttributeNotFound) || err == nil && len(cd.Services) == n {
			break
		} else if err != nil {
			return nil, d.wrap(err)
		}
		next := cd.Services[len(cd.Services)-1].EndHandle + 1
		if next != 0 && next <= start {
			break // a device that counts backwards
		}
		start = next
	}
	var services []RemoteService
	for _, s := range cd.Services {
		chars, err := d.characteristics(cd, s)
		if err != nil {
			return nil, err
		}
		services = append(services, RemoteService{s.UUID, chars})
	}
	return services, nil
}

func (d *Device) characteristics(cd *hci.ConnectionData, s hci.Service) (chars []*RemoteCharacteristic, err error) {
	cd.Characteristics = nil
	for start := s.StartHandle; start < s.EndHandle; {
		n := len(cd.Characteristics)
		err := d.a.att.ReadByTypeReq(d.conn, start, s.EndHandle, hci.UUIDCharacteristic)
		if errors.Is(err, hci.ErrATTAttributeNotFound) || err == nil && len(cd.Characteristics) == n {
			break
		} else if err != nil {
			return nil, d.wrap(err)
		}
		next := cd.Characteristics[len(cd.Characteristics)-1].ValueHandle
		if next <= start {
			break
		}
		start = next
	}
	for i, c := range cd.Characteristics {
		end := s.EndHandle
		if i+1 < len(cd.Characteristics) {
			end = cd.Characteristics[i+1].StartHandle - 1
		}
		chars = append(chars, &RemoteCharacteristic{c.UUID, Flags(c.Properties), d, c.ValueHandle, end})
	}
	return chars, nil
}

// Characteristic finds one characteristic of a service.
func (d *Device) Characteristic(service, char UUID) (*RemoteCharacteristic, error) {
	services, err := d.Services()
	if err != nil {
		return nil, err
	}
	for _, s := range services {
		for _, c := range s.Characteristics {
			if s.UUID == service && c.UUID == char {
				return c, nil
			}
		}
	}
	return nil, fmt.Errorf("bluetooth: the device has no characteristic %v in service %v", char, service)
}

// Read asks the device for the value. Of values longer than 247 bytes it
// returns the beginning.
func (c *RemoteCharacteristic) Read() ([]byte, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	if err := c.d.a.att.ReadReq(c.d.conn, c.handle); err != nil {
		return nil, c.d.wrap(err)
	}
	cd, err := c.d.a.att.ConnectionData(c.d.conn)
	if err != nil {
		return nil, c.d.wrap(err)
	}
	return slices.Clone(cd.Value), nil
}

// Write changes the value and waits until the device has confirmed it, if the
// characteristic has the flag Write.
func (c *RemoteCharacteristic) Write(value []byte) error {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	write := c.d.a.att.WriteReq
	if c.Flags&Write == 0 {
		write = c.d.a.att.WriteCmd
	}
	if err := write(c.d.conn, c.handle, value); err != nil {
		return c.d.wrap(err)
	}
	return nil
}

// Subscribe has f called with every new value the device sends. It must not
// wait long: values that come meanwhile can get lost. nil unsubscribes.
func (c *RemoteCharacteristic) Subscribe(f func(value []byte)) error {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()
	const indicate = 0x20
	on := []byte{1, 0}
	switch {
	case f == nil:
		on[0] = 0
	case c.Flags&Notify == 0 && c.Flags&indicate != 0:
		on[0] = 2
	}
	cccd, err := c.cccd()
	if err != nil {
		return err
	}
	d.a.mu.Lock()
	d.subs[c.handle] = f
	d.a.mu.Unlock()
	if err := d.a.att.WriteReq(d.conn, cccd, on); err != nil {
		return d.wrap(err)
	}
	return nil
}

// cccd finds the descriptor that turns notifications on.
func (c *RemoteCharacteristic) cccd() (uint16, error) {
	d := c.d
	cd, err := d.a.att.ConnectionData(d.conn)
	if err != nil {
		return 0, d.wrap(err)
	}
	for start := c.handle + 1; start <= c.end && start != 0; {
		cd.Descriptors = nil
		err := d.a.att.FindInfoReq(d.conn, start, c.end)
		if errors.Is(err, hci.ErrATTAttributeNotFound) || err == nil && len(cd.Descriptors) == 0 {
			break
		} else if err != nil {
			return 0, d.wrap(err)
		}
		for _, x := range cd.Descriptors {
			if (len(x.Data) == 2 || len(x.Data) == 16) && uuid(x.Data) == hci.UUIDClientCharacteristicConfig.UUID() {
				return x.Handle, nil
			}
		}
		next := cd.Descriptors[len(cd.Descriptors)-1].Handle + 1
		if next <= start {
			break
		}
		start = next
	}
	return 0, errors.New("bluetooth: the characteristic does not notify")
}

// notifications passes on the values that devices send.
func (a *Adapter) notifications() {
	for n := range a.att.Notifications() {
		var f func([]byte)
		a.mu.Lock()
		if d := a.devices[n.ConnectionHandle]; d != nil {
			f = d.subs[n.Handle]
		}
		a.mu.Unlock()
		if f != nil {
			f(n.Data)
		}
	}
}

// wrap names the reason if the connection has ended, else what the device
// answered.
func (d *Device) wrap(err error) error {
	if e := d.Err(); e != nil {
		return e
	}
	if e, ok := d.a.att.LastError(d.conn); ok && errors.Is(err, hci.ErrATTOp) {
		return fmt.Errorf("bluetooth: the device refused: %w", e.Code)
	}
	return err
}

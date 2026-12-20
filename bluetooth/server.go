package bluetooth

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

// Flags say what can be done with a characteristic.
type Flags uint8

const (
	Read         Flags = 0x02
	WriteCommand Flags = 0x04 // writes that are not acknowledged
	Write        Flags = 0x08
	Notify       Flags = 0x10
)

// maxValue is the longest value that fits into one packet.
const maxValue = hci.MaximumMTU - 3

// Characteristic is a value that other devices can see: a parameter, a
// measurement. Set its fields before AddService.
type Characteristic struct {
	UUID  UUID
	Flags Flags

	// OnWrite is called when a device writes the value. If it returns an error
	// the device is told so and the value stays. It must return soon and must
	// not call the Adapter, but may call Set of other characteristics.
	OnWrite func(value []byte) error

	mu         sync.Mutex
	value      []byte
	subscribed uint16
	notify     func(value []byte) error
}

// Get returns the value, which must not be modified.
func (c *Characteristic) Get() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}

// Set changes the value, of at most 245 bytes, and sends it to the device that
// subscribed to it.
func (c *Characteristic) Set(value []byte) error {
	if len(value) > maxValue {
		return errors.New("bluetooth: the value is too long")
	}
	c.mu.Lock()
	c.value = slices.Clone(value)
	send := c.subscribed&1 != 0
	c.mu.Unlock()
	if !send {
		return nil
	}
	if err := c.notify(value); err != nil {
		return fmt.Errorf("bluetooth: notifying: %w", err)
	}
	return nil
}

func (c *Characteristic) write(v []byte) (int, error) {
	v = slices.Clone(v)
	if c.OnWrite != nil {
		if err := c.OnWrite(v); err != nil {
			return 0, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = v
	return len(v), nil
}

func (c *Characteristic) subscribe(v uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribed = v
	return nil
}

// AddService offers a service. Add all services before Advertise.
func (a *Adapter) AddService(service UUID, chars ...*Characteristic) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.advertising || len(a.devices) > 0 {
		return errors.New("bluetooth: AddService after Advertise or Connect")
	}
	id := service.BytesLittleEndian()
	first := a.att.AddLocalAttribute(hci.AttributeTypeService, 0, hci.UUIDPrimaryService.UUID(), 0, id[:])
	last := first
	for _, c := range chars {
		id := c.UUID.BytesLittleEndian()
		decl := a.att.AddLocalAttribute(hci.AttributeTypeCharacteristic, first, hci.UUIDCharacteristic.UUID(), 0, id[:])
		value := a.att.AddLocalAttribute(hci.AttributeTypeCharacteristicValue, decl, c.UUID, 0, nil)
		last = value
		var h hci.CharacteristicHandler
		if c.Flags&Read != 0 {
			h.ReadValue = func() ([]byte, error) { return c.Get(), nil }
		}
		if c.Flags&(Write|WriteCommand) != 0 {
			h.WriteValue = c.write
		}
		if c.Flags&WriteCommand != 0 {
			a.commands[value] = c
		}
		if c.Flags&Notify != 0 {
			h.ReadCCCD = func() (uint16, error) {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.subscribed, nil
			}
			h.WriteCCCD = c.subscribe
			c.notify = func(v []byte) error { return a.att.SendNotification(value, v) }
			last = a.att.AddLocalAttribute(hci.AttributeTypeDescriptor, decl, hci.UUIDClientCharacteristicConfig.UUID(), 0, nil)
			a.chars[last] = c
		}
		a.att.AddLocalCharacteristic(decl, uint8(c.Flags), value, c.UUID, h)
	}
	a.att.AddLocalService(first, last, service)
	a.services = append(a.services, hci.Service{StartHandle: first, EndHandle: last, UUID: service})
	return nil
}

// filter handles what hci leaves unanswered, which would end the connection
// after 30 s, or cannot cope with.
func (a *Adapter) filter(conn uint16, pdu []byte) (handled bool) {
	fail := func(handle uint16, code ble.AttributeProtocolError) {
		a.reply(conn, hci.OpError, pdu[0], byte(handle), byte(handle>>8), code.Code())
	}
	le := binary.LittleEndian
	switch op := pdu[0]; op {
	case hci.OpHandleInd: // a notification that wants an answer
		a.reply(conn, hci.OpHandleCNF)
		pdu[0] = hci.OpHandleNotify
		return false

	case hci.OpWriteReq:
		if len(pdu) < 3 {
			return true
		}
		a.mu.Lock()
		_, cccd := a.chars[le.Uint16(pdu[1:])]
		a.mu.Unlock()
		if cccd && len(pdu) != 5 {
			fail(le.Uint16(pdu[1:]), ble.ErrAttInvalidLength)
			return true
		}
		return false

	case hci.OpWriteCmd: // hci drops it
		if len(pdu) < 3 {
			return true
		}
		a.mu.Lock()
		c := a.commands[le.Uint16(pdu[1:])]
		a.mu.Unlock()
		if c != nil {
			c.write(pdu[3:])
		}
		return true

	case hci.OpFindByTypeReq:
		if len(pdu) < 7 {
			return true
		}
		start, end := le.Uint16(pdu[1:]), le.Uint16(pdu[3:])
		found := []byte{hci.OpFindByTypeResponse}
		if n := len(pdu) - 7; le.Uint16(pdu[5:]) == uint16(hci.UUIDPrimaryService) && (n == 2 || n == 16) {
			a.mu.Lock()
			for _, s := range a.services {
				if s.UUID == uuid(pdu[7:]) && s.StartHandle >= start && s.StartHandle <= end && len(found)+4 <= hci.DefaultMTU {
					found = le.AppendUint16(le.AppendUint16(found, s.StartHandle), s.EndHandle)
				}
			}
			a.mu.Unlock()
		}
		if len(found) == 1 {
			fail(start, ble.ErrAttNotFound)
		} else {
			a.reply(conn, found...)
		}
		return true

	case hci.OpReadMultiReq, hci.OpPrepWriteReq, hci.OpExecWriteReq:
		fail(0, ble.ErrAttRequestNotSupported)
		return true
	}
	return false
}

// reply sends without waiting: the caller receives the packets that sending
// may have to wait for.
func (a *Adapter) reply(conn uint16, pdu ...byte) {
	go a.HCI.SendACLPacket(conn, hci.CIDATT, pdu)
}

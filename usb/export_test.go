package usb

import "testing"

// Plug connects a device to a model of the controller, for the tests of the
// packages below. It has the handlers of gadget.
func Plug(t *testing.T, speed Speed, descriptor, config []byte,
	control func(setup [8]byte, data []byte) ([]byte, bool), endpoint map[uint32]func([]byte) int) *Device {
	t.Helper()
	m, _, devices := startModel(t)
	m.plug(1, &gadget{speed: speed, descriptor: descriptor, config: configDescriptor(config...), control: control, endpoint: endpoint})
	return arrival(t, devices)
}

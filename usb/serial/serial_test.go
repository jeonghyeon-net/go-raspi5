package serial

import "testing"

func TestFTDIDivisor(t *testing.T) {
	// FTDI application note AN232B-05
	for _, tt := range []struct {
		baud         int
		value, index uint16
	}{{300, 0x2710, 0}, {9600, 0x4138, 0}, {38400, 0xc04e, 0}, {57600, 0xc034, 0}, {115200, 0x001a, 0},
		{230400, 0x000d, 0}, {460800, 0x4006, 0}, {921600, 0x8003, 0}, {2000000, 1, 0}, {3000000, 0, 0}} {
		value, index, err := ftdiDivisor(tt.baud)
		if value != tt.value || index != tt.index || err != nil {
			t.Errorf("%d baud: %#x %#x %v, want %#x %#x", tt.baud, value, index, err, tt.value, tt.index)
		}
	}
	for _, baud := range []int{0, 100, 4000000} {
		if _, _, err := ftdiDivisor(baud); err == nil {
			t.Errorf("%d baud accepted", baud)
		}
	}
}

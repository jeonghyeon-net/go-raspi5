package hdmi

import "testing"

// edid returns the EDID of a monitor with fullHD and 1280x720i modes.
func edid() []byte {
	b := make([]byte, 128)
	copy(b, "\x00\xff\xff\xff\xff\xff\xff\x00")
	copy(b[54:], "\x01\x1d\x00\x72\x51\xd0\x1e\x20\x6e\x28\x55\x00\xc4\x8e\x21\x00\x00\x9e")
	copy(b[72:], "\x00\x00\x00\xfc\x00Test Monitor\n")
	copy(b[90:], "\x02\x3a\x80\x18\x71\x38\x2d\x40\x58\x2c\x45\x00\xc4\x8e\x21\x00\x00\x1e")
	return seal(b)
}

func seal(b []byte) []byte {
	b[127] = 0
	for _, v := range b[:127] {
		b[127] -= v
	}
	return b
}

func TestParseEDID(t *testing.T) {
	name, modes, err := parseEDID(edid())
	if err != nil || name != "Test Monitor" || len(modes) != 1 || modes[0] != fullHD {
		t.Errorf("got %q, %+v, %v", name, modes, err)
	}
	blank := edid()
	clear(blank[54:126])
	if name, modes, err := parseEDID(seal(blank)); err != nil || name != "" || modes != nil {
		t.Errorf("no descriptors: %q, %+v, %v", name, modes, err)
	}
	flipped := edid()
	flipped[60] ^= 1
	for name, b := range map[string][]byte{"nil": nil, "short": edid()[:127], "zero": make([]byte, 128), "flipped": flipped} {
		if _, _, err := parseEDID(b); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

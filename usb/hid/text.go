package hid

// The characters of key codes 0x04-0x38 and, shifted, behind them.
const (
	plain   = "abcdefghijklmnopqrstuvwxyz1234567890\n\x1b\b\t -=[]\\\\;'`,./"
	shifted = "ABCDEFGHIJKLMNOPQRSTUVWXYZ!@#$%^&*()\n\x1b\b\t _+{}||:\"~<>?"
	keypad  = "/*-+\n1234567890." // 0x54-0x63
)

// typist turns key events into text.
type typist struct {
	text []byte
	held uint8 // modifiers: control, shift, alt, GUI, left and right
	leds uint8 // 1: num lock, 2: caps lock
}

// typed takes an event and returns the LEDs that should be on.
func (t *typist) typed(e Event) uint8 {
	code := int(e.Usage - KeyPage)
	switch {
	case e.Usage&^0xffff != KeyPage:
	case code >= 0xe0 && code < 0xe8:
		t.held = t.held&^(1<<(code-0xe0)) | uint8(e.Value)<<(code-0xe0)
	case e.Value == 0:
	case code == 0x39:
		t.leds ^= 2
	case code == 0x53:
		t.leds ^= 1
	case code >= 4 && code-4 < len(plain):
		c := plain[code-4]
		letter := c >= 'a' && c <= 'z'
		if shift := t.held&0x22 != 0; shift != (letter && t.leds&2 != 0) {
			c = shifted[code-4]
		}
		if letter && t.held&0x11 != 0 {
			c &= 0x1f // control characters
		}
		t.text = append(t.text, c)
	case code >= 0x54 && code-0x54 < len(keypad):
		t.text = append(t.text, keypad[code-0x54])
	}
	return t.leds
}

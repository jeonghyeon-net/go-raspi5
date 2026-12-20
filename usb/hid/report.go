package hid

// Usage says what a control is: its usage page in the upper and its number in
// the lower 16 bits (HID usage tables). Keys are KeyPage plus a key code.
type Usage uint32

// Often used usages.
const (
	Mouse    Usage = 0x1_0002 // kinds of device
	Joystick Usage = 0x1_0004
	Gamepad  Usage = 0x1_0005
	Keys     Usage = 0x1_0006

	X     Usage = 0x1_0030 // axes
	Y     Usage = 0x1_0031
	Z     Usage = 0x1_0032
	Wheel Usage = 0x1_0038

	KeyPage Usage = 0x7_0000 // key codes
	LEDPage Usage = 0x8_0000

	Left   Usage = 0x9_0001 // buttons
	Right  Usage = 0x9_0002
	Middle Usage = 0x9_0003
)

// Event is a change of one control.
type Event struct {
	Usage Usage
	// Value is 1 or 0 for a key or button that was pressed or released, the
	// distance for a mouse axis and the position for other axes.
	Value int
	// Min and Max are the limits of Value that the device declares.
	Min, Max int
}

// field is a group of equal controls in a report.
type field struct {
	report      uint8
	at          int // first bit, after the report number
	size, count int
	min, max    int
	flags       int
	usages      []Usage // of each control, or of each value of an array
	last        []int   // values of the last report
}

const ( // flags
	constant = 1 << 0
	variable = 1 << 1 // else each control holds the index of a usage
	relative = 1 << 2
)

// layout is what a report descriptor says about a device.
type layout struct {
	kind     Usage // of the first collection
	inputs   []*field
	numbered bool // reports start with their number
	size     int  // longest input report in bytes
}

// parse reads a report descriptor.
func parse(b []byte) layout {
	type globals struct {
		page                  Usage
		min, max, size, count int
		report                uint8
	}
	var l layout
	var g globals
	var stack []globals
	var usages []Usage
	var first Usage
	ends := map[uint8]int{}
	for len(b) > 0 {
		head := b[0]
		n := int(head & 3)
		if n == 3 {
			n = 4
		}
		if head == 0xfe || len(b) < 1+n { // no device uses long items
			break
		}
		u := uint32(0)
		for i, v := range b[1 : 1+n] {
			u |= uint32(v) << (8 * i)
		}
		shift := 32 - 8*n
		signed := int(int32(u<<shift) >> shift)
		b = b[1+n:]
		usage := g.page | Usage(u)
		if n == 4 {
			usage = Usage(u)
		}

		switch head &^ 3 {
		case 0x04:
			g.page = Usage(u << 16)
		case 0x14:
			g.min = signed
		case 0x24:
			g.max = signed
			if g.min >= 0 { // an unsigned range
				g.max = int(u)
			}
		case 0x74:
			g.size = min(int(u), 32)
		case 0x84:
			g.report, l.numbered = uint8(u), true
		case 0x94:
			g.count = min(int(u), 4096)
		case 0xa4:
			stack = append(stack, g)
		case 0xb4:
			if len(stack) > 0 {
				g, stack = stack[len(stack)-1], stack[:len(stack)-1]
			}
		case 0x08:
			usages = append(usages, usage)
		case 0x18:
			first = usage
		case 0x28:
			for ; first <= usage && len(usages) < 4096; first++ {
				usages = append(usages, first)
			}
		case 0x80: // input
			f := &field{g.report, ends[g.report], g.size, g.count, g.min, g.max, int(u), usages, make([]int, g.count)}
			if ends[g.report] += g.size * g.count; f.flags&constant == 0 && len(usages) > 0 && g.size > 0 {
				l.inputs = append(l.inputs, f)
			}
			l.size = max(l.size, (ends[g.report]+7)/8)
			usages = nil
		case 0xa0: // collection
			if l.kind == 0 && len(usages) > 0 {
				l.kind = usages[0]
			}
			usages = nil
		case 0x90, 0xb0, 0xc0: // output, feature, end of collection
			usages = nil
		}
	}
	if l.numbered {
		l.size++
	}
	return l
}

// usage returns what control i of a field is; the last usage is for the rest.
func (f *field) usage(i int) Usage { return f.usages[min(i, len(f.usages)-1)] }

// value returns control i of a report.
func (f *field) value(b []byte, i int) int {
	v := 0
	for k := range f.size {
		if bit := f.at + i*f.size + k; bit/8 < len(b) {
			v |= int(b[bit/8]>>(bit%8)&1) << k
		}
	}
	if f.min < 0 { // two's complement
		v = v << (64 - f.size) >> (64 - f.size)
	}
	return v
}

// decode returns the changes since the report before.
func (l layout) decode(b []byte) []Event {
	number := uint8(0)
	if l.numbered && len(b) > 0 {
		number, b = b[0], b[1:]
	}
	var events []Event
	for _, f := range l.inputs {
		if f.report != number || f.at+f.size*f.count > len(b)*8 {
			continue
		}
		now := make([]int, f.count)
		for i := range now {
			now[i] = f.value(b, i)
		}
		switch {
		case f.flags&variable == 0:
			if f.usage(0)&^0xffff == KeyPage && now[0] == 1 { // too many keys at once
				continue
			}
			events = append(events, f.missing(f.last, now, 0)...)
			events = append(events, f.missing(now, f.last, 1)...)
		case f.flags&relative != 0:
			for i, v := range now {
				if v != 0 {
					events = append(events, Event{f.usage(i), v, f.min, f.max})
				}
			}
		default:
			for i, v := range now {
				if v != f.last[i] {
					events = append(events, Event{f.usage(i), v, f.min, f.max})
				}
			}
		}
		f.last = now
	}
	return events
}

// missing returns an event for each usage that array a holds and b does not.
func (f *field) missing(a, b []int, value int) []Event {
	var events []Event
next:
	for _, v := range a {
		if v < f.min || v > f.max || v-f.min >= len(f.usages) || f.usages[v-f.min]&0xffff == 0 {
			continue
		}
		for _, w := range b {
			if v == w {
				continue next
			}
		}
		events = append(events, Event{f.usages[v-f.min], value, 0, 1})
	}
	return events
}

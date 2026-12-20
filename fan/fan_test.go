package fan

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStep(t *testing.T) {
	s := 0
	for _, tt := range []struct{ temp, want int }{
		{20000, 0}, {49999, 0}, {50000, 1}, {45000, 1}, {44999, 0}, // hysteresis
		{60000, 2}, {55000, 2}, {54999, 1}, {67500, 3}, {75000, 4},
		{70000, 4}, {69999, 3}, {62500, 3}, {62499, 2},
		{90000, 4}, {30000, 0}, // over several trips at once
	} {
		if s = step(s, tt.temp); s != tt.want {
			t.Errorf("at %d m°C: step %d, want %d", tt.temp, s, tt.want)
		}
	}
}

// low records how long the pin, which is active low, is on per mille.
type low struct{ on []int }

func (l *low) Set(period, duty time.Duration) error {
	l.on = append(l.on, int((period-duty)*1000/period))
	return nil
}

func TestSet(t *testing.T) {
	l := &low{}
	f := &Fan{pwm: l}
	for level, want := range map[uint8]int{0: 0, 75: 294, 250: 980, 255: 1000} {
		f.Set(level)
		if got := l.on[len(l.on)-1]; got < want || got > want+1 {
			t.Errorf("level %d: on for %d/1000, want %d", level, got, want)
		}
	}
}

func TestAuto(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &low{}
	f := &Fan{pwm: l, temp: func() int { cancel(); return 61000 }}
	if err := f.Auto(ctx); !errors.Is(err, context.Canceled) || len(l.on) != 1 || l.on[0] != 490 {
		t.Errorf("Auto at 61 °C: %v, on %v", err, l.on)
	}
}

package audio

import (
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"tinygo.org/x/bluetooth/classic"
	"tinygo.org/x/bluetooth/classic/hcihost"
	"tinygo.org/x/bluetooth/classic/sim"
	"tinygo.org/x/bluetooth/hci"
)

// host runs the protocols on a simulated chip.
func host(t *testing.T, air *sim.Air, addr classic.Addr, name string) *hcihost.Host {
	t.Helper()
	c := air.Controller(addr)
	h := hci.NewStack(c).HCI
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-time.After(time.Millisecond):
				h.Poll()
			}
		}
	}()
	t.Cleanup(func() { close(quit); <-done; c.Close() })
	if err := errors.Join(h.Reset(), h.SetEventMask(0x3fffffffffffffff)); err != nil {
		t.Fatal(err)
	}
	host := hcihost.New(h, classic.MemKeys{})
	host.Name = name
	return host
}

// One adapter plays a tone to another one.
func TestPlayAndReceive(t *testing.T) {
	const hz, seconds = 1000, 2
	air := sim.NewAir()
	type result struct {
		rate int
		pcm  []int32
		lost uint64
		err  error
	}
	results := make(chan result, 1)
	err := Receive(host(t, air, classic.Addr{1}, "receiver"), func(in *Input) {
		r := result{rate: in.Rate}
		for b := make([]int32, 100); r.err == nil; {
			var n int
			n, r.err = in.Read(b)
			r.pcm = append(r.pcm, b[:n]...)
		}
		r.lost = in.Lost()
		results <- r
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPlayer(host(t, air, classic.Addr{2}, "player"))
	if err != nil {
		t.Fatal(err)
	}
	found, err := p.Find(2 * time.Second)
	if err != nil || len(found) != 1 || found[0].Name != "receiver" {
		t.Fatalf("found %+v, %v", found, err)
	}
	out, err := p.Connect(found[0].Addr)
	if err != nil {
		t.Fatal(err)
	}
	const volume = 100
	if err := out.SetVolume(volume); err != nil {
		t.Error(err)
	}

	pcm := make([]int32, 2*Rate*seconds) // the right channel has half the level
	for i := range Rate * seconds {
		v := math.MaxInt32 / 2 * math.Sin(2*math.Pi*hz*float64(i)/Rate)
		pcm[2*i], pcm[2*i+1] = int32(v), int32(v/2)
	}
	start := time.Now()
	for b := pcm; len(b) > 0; b = b[min(len(b), 1234):] {
		if err := out.Write(b[:min(len(b), 1234)]); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < (seconds-1)*time.Second {
		t.Errorf("sent %d s of sound in %v", seconds, took)
	}
	time.Sleep(2 * lead)
	if err := out.Close(); err != nil {
		t.Error(err)
	}

	var r result
	select {
	case r = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("the receiver heard no end")
	}
	if r.rate != Rate || r.lost != 0 || r.err != io.EOF {
		t.Errorf("%d Hz, %d packets lost, %v", r.rate, r.lost, r.err)
	}
	if n := len(r.pcm); n < len(pcm)-2*maxFrames*128 || n > len(pcm) {
		t.Fatalf("%d samples came, %d sent", n, len(pcm))
	}
	for ch, want := range []float64{0.5, 0.25} {
		want *= math.Pow(volume/127., 3)
		if got := level(r.pcm[2*Rate/2:], ch, hz); math.Abs(got-want) > 0.01 {
			t.Errorf("channel %d: a tone of level %.3f, want %.3f", ch, got, want)
		}
	}
}

// level is that of the tone of hz in a second of one channel, 1 for full scale.
func level(pcm []int32, ch int, hz float64) float64 {
	var re, im float64
	for i := range Rate {
		s, c := math.Sincos(2 * math.Pi * hz * float64(i) / Rate)
		v := float64(pcm[2*i+ch]) / math.MaxInt32
		re, im = re+v*c, im+v*s
	}
	return 2 * math.Hypot(re, im) / Rate
}

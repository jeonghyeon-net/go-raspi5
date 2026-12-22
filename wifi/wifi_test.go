package wifi

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var mac = net.HardwareAddr{2, 1, 2, 3, 4, 5}

func open(t *testing.T) (*Device, *model) {
	m := newModel()
	return openModel(t, m), m
}

func openModel(t *testing.T, m *model) *Device {
	d, err := start(m, m.restart, Config{Firmware: make([]byte, 1000), NVRAM: []byte("a=1"), CLM: bytes.Repeat([]byte("clm"), 1000), Country: "DE"}, mac)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestOpen(t *testing.T) {
	d, m := open(t)
	if v, err := d.Version(); v != "wl0: test" || err != nil {
		t.Errorf("version %q, %v", v, err)
	}
	if !bytes.Equal(d.HardwareAddr(), mac) || string(m.vars["country"][:2]) != "DE" || !bytes.Equal(m.clm, bytes.Repeat([]byte("clm"), 1000)) {
		t.Error("settings did not arrive")
	}
	if _, err := d.getVar("nothing", 4); !errors.Is(err, firmwareError(-23)) {
		t.Errorf("unknown variable: %v", err)
	}
}

func TestScan(t *testing.T) {
	d, _ := open(t)
	for range 3 {
		list, err := d.Scan(context.Background())
		if err != nil || len(list) != 2 || list[0].SSID != "home" || list[1].SSID != "other" {
			t.Fatalf("%v, %v", list, err)
		}
	}
}

// Join does not wait for the channels that are left when the network is near.
func TestNear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, m := open(t)
		defer d.Close()
		m.do(func() { m.slow = true })
		start := time.Now()
		if err := d.Join(t.Context(), "home", passphrase); err != nil {
			t.Error(err)
		}
		if d := time.Since(start); d > 50*time.Millisecond {
			t.Errorf("took %v", d)
		}
	})
}

func TestJoin(t *testing.T) {
	d, m := open(t)
	ctx := context.Background()
	for _, tt := range []struct {
		ssid, passphrase string
		security         Security
		want             error // any other error if errAny
	}{
		{"away", passphrase, WPA2, ErrNotFound},
		{"home", "not the one", WPA2, ErrPassphrase},
		{"home", "", WPA2, errAny},
		{"home", "short", WPA2, errAny},
		{"home", passphrase, None, errAny}, // an imitation
		{"home", "", None, nil},
		{"home", passphrase, WPA2, nil},
	} {
		m.do(func() { m.security = tt.security })
		err := d.Join(ctx, tt.ssid, tt.passphrase)
		if !errors.Is(err, tt.want) && (tt.want != errAny || err == nil) {
			t.Errorf("%+v: %v", tt, err)
		}
		if d.up.Load() != (err == nil) {
			t.Errorf("%+v: link is %v", tt, d.up.Load())
		}
	}
	if got := drain(d.Link()); !equal(got, true, false, true) {
		t.Errorf("link: %v", got)
	}
	if err := d.Leave(); err != nil || d.up.Load() {
		t.Errorf("leave: %v", err)
	}
}

var errAny = errors.New("any")

func drain(c <-chan bool) (got []bool) {
	for {
		select {
		case v := <-c:
			got = append(got, v)
		default:
			return got
		}
	}
}

func equal(got []bool, want ...bool) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestRejoin(t *testing.T) {
	d, m := open(t)
	if err := d.Join(context.Background(), "home", passphrase); err != nil {
		t.Fatal(err)
	}
	m.do(func() { m.event(evDeauthInd, 0, 1, 0, nil) })
	for _, want := range []bool{true, false, true} {
		select {
		case up := <-d.Link():
			if up != want {
				t.Fatalf("link %v, want %v", up, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("not joined again")
		}
	}
}

// Join and Leave do not wait for what goes on, for up to 30 seconds.
func TestTurns(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name  string
		begin func(d *Device, m *model) error // does not end by itself
		then  func(d *Device) error
	}{
		{"scan, leave", func(d *Device, _ *model) error { _, err := d.Scan(ctx); return err }, (*Device).Leave},
		{"scan, join", func(d *Device, _ *model) error { _, err := d.Scan(ctx); return err }, nil},
		{"join, leave", func(d *Device, _ *model) error { return d.Join(ctx, "home", passphrase) }, (*Device).Leave},
		{"join, join", func(d *Device, _ *model) error { return d.Join(ctx, "home", passphrase) }, nil},
		{"lost, leave", loseLink, (*Device).Leave},
		{"lost, join", loseLink, nil},
		{"lost, scan", loseLink, func(d *Device) error { _, err := d.Scan(ctx); return err }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, m := open(t)
				defer d.Close()
				m.do(func() { m.deaf = true })
				ended := make(chan error, 1)
				go func() { ended <- tt.begin(d, m) }()
				time.Sleep(3 * time.Second)
				m.do(func() { m.deaf = false })
				start := time.Now()
				up := tt.then == nil
				if up {
					tt.then = func(d *Device) error { return d.Join(ctx, "home", passphrase) }
				}
				if err := tt.then(d); err != nil {
					t.Error(err)
				}
				if d := time.Since(start); d > 100*time.Millisecond {
					t.Errorf("waited for %v", d)
				}
				if err := <-ended; err == nil {
					t.Error("what was interrupted returned no error")
				}
				if d.up.Load() != up {
					t.Errorf("link: %v", d.up.Load())
				}
			})
		})
	}
}

// loseLink has the device join again, in vain.
func loseLink(d *Device, m *model) error {
	m.do(func() { m.deaf = false })
	if err := d.Join(context.Background(), "home", passphrase); err != nil {
		return nil
	}
	m.do(func() {
		m.deaf = true
		m.event(evDeauthInd, 0, 1, 0, nil)
	})
	notify(m.interrupt)
	return errAny
}

// Of many at once the last one counts, and nothing stays locked.
func TestManyTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, m := open(t)
		defer d.Close()
		m.do(func() { m.deaf = true })
		var all sync.WaitGroup
		for i := range 30 {
			all.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i%7)*time.Millisecond)
				defer cancel()
				switch i % 3 {
				case 0:
					d.Scan(ctx)
				case 1:
					d.Join(ctx, "home", passphrase)
				case 2:
					d.Leave()
				}
			})
		}
		all.Wait()
		m.do(func() { m.deaf = false })
		if err := d.Join(t.Context(), "home", passphrase); err != nil || !d.up.Load() {
			t.Error(err)
		}
	})
}

func TestFrames(t *testing.T) {
	t.Run("groups", func(t *testing.T) {
		m := newModel()
		testFrames(t, m)
		m.do(func() {
			if m.largest < 2 || m.largest > maxGroup {
				t.Errorf("the largest group had %d messages", m.largest)
			}
		})
	})
	t.Run("single", func(t *testing.T) {
		m := newModel()
		m.single = true
		testFrames(t, m)
	})
}

func testFrames(t *testing.T, m *model) {
	d := openModel(t, m)
	m.echo = true
	frame := bytes.Repeat([]byte{0xa5}, 1514)
	if err := d.WriteFrame(frame); err != nil || m.seq == 0 {
		t.Fatal(err) // without a link it is lost
	}
	if err := d.Join(context.Background(), "home", passphrase); err != nil {
		t.Fatal(err)
	}
	m.do(func() { m.damage = 2 }) // two do not survive the bus
	go func() {
		for n := range 300 { // more than there are credits
			frame[0] = byte(n)
			if err := d.WriteFrame(frame[:60+n*4]); err != nil {
				t.Error(err)
			}
		}
	}()
	buf := make([]byte, 2000)
	for next := 0; next < 290; next++ {
		n, err := d.ReadFrame(buf)
		if err != nil {
			t.Fatal(err)
		}
		if next = (n - 60) / 4; buf[0] != byte(next) || buf[n-1] != 0xa5 {
			t.Fatalf("frame of %d bytes starts with %d", n, buf[0])
		}
	}
	m.do(func() {
		if m.damaged != 2 {
			t.Errorf("%d damaged messages", m.damaged)
		}
	})
	if err := d.WriteFrame(make([]byte, 2000)); err == nil {
		t.Error("sent a frame that is too long")
	}
}

func TestCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, m := open(t)
		m.do(func() {
			m.regs[toHostData] = 0x10
			m.regs[intStatus] |= mailboxSignal
		})
		notify(m.interrupt)
		if _, err := d.ReadFrame(nil); err == nil {
			t.Error("no error after the firmware crashed")
		}
		if _, err := d.Scan(t.Context()); err == nil {
			t.Error("scanned without firmware")
		}
		d.Close()
	})
}

func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // no goroutine may remain
		d, _ := open(t)
		d.Close()
		if err := d.Join(t.Context(), "home", passphrase); err == nil {
			t.Error("joined with a closed device")
		}
	})
}

func TestSilentChip(t *testing.T) {
	cfg := Config{Firmware: make([]byte, 1000), NVRAM: []byte("a=1"), CLM: []byte("clm")}
	for silent := range 3 {
		m := newModel()
		m.silent = silent
		d, err := start(m, m.restart, cfg, net.HardwareAddr{2, 0, 0, 0, 0, 1})
		if ok := silent < 2; (err == nil) != ok || m.starts != min(silent+1, 2) {
			t.Errorf("silent at %d starts: %d starts, %v", silent, m.starts, err)
		}
		if d != nil {
			d.Close()
		}
	}
}

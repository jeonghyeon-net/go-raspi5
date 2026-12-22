package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// wire is one end of a cable.
type wire struct {
	mac     net.HardwareAddr
	in, out chan *[]byte
	link    chan bool
	closed  chan struct{}
}

func cable() (a, b *wire) {
	x, y := make(chan *[]byte, 512), make(chan *[]byte, 512)
	a = &wire{net.HardwareAddr{2, 0, 0, 0, 0, 1}, x, y, make(chan bool, 8), make(chan struct{})}
	b = &wire{net.HardwareAddr{2, 0, 0, 0, 0, 2}, y, x, make(chan bool, 8), make(chan struct{})}
	a.link <- true
	b.link <- true
	return a, b
}

func (w *wire) HardwareAddr() net.HardwareAddr { return w.mac }
func (w *wire) Link() <-chan bool              { return w.link }

func (w *wire) ReadFrame(buf []byte) (int, error) {
	select {
	case f := <-w.in:
		defer frames.Put(f)
		return copy(buf, *f), nil
	case <-w.closed:
		return 0, errors.New("unplugged")
	}
}

func (w *wire) WriteFrame(f []byte) error {
	b := frames.Get().(*[]byte)
	*b = append((*b)[:0], f...)
	w.out <- b
	return nil
}

// frames are reused, so that a benchmark counts only what the package allocates.
var frames = sync.Pool{New: func() any { return new([]byte) }}

func start(t testing.TB, dev Device, cfg Config) (*host, *Interface) {
	t.Helper()
	h, err := newHost()
	if err != nil {
		t.Fatal(err)
	}
	n, err := h.start(dev, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h, n
}

// pair returns two hosts, 10.0.0.1 and 10.0.0.2, on one cable.
func pair(t testing.TB) (a, b *host) {
	t.Helper()
	x, y := cable()
	a, na := start(t, x, Config{Address: netip.MustParsePrefix("10.0.0.1/24")})
	b, nb := start(t, y, Config{Address: netip.MustParsePrefix("10.0.0.2/24")})
	if err := errors.Join(na.Wait(time.Second), nb.Wait(time.Second)); err != nil {
		t.Fatal(err)
	}
	return a, b
}

func (h *host) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if network == "udp" {
		a, _ := net.ResolveUDPAddr(network, addr)
		c, err := h.socket(ctx, network, syscall.AF_INET, syscall.SOCK_DGRAM, nil, a)
		if err != nil {
			return nil, err
		}
		return c.(net.Conn), nil
	}
	a, _ := net.ResolveTCPAddr(network, addr)
	c, err := h.socket(ctx, network, syscall.AF_INET, syscall.SOCK_STREAM, nil, a)
	if err != nil {
		return nil, err
	}
	return c.(net.Conn), nil
}

func (h *host) listen(t testing.TB, port int) net.Listener {
	t.Helper()
	l, err := h.socket(t.Context(), "tcp", syscall.AF_INET, syscall.SOCK_STREAM, &net.TCPAddr{Port: port}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l.(net.Listener)
}

func TestHTTP(t *testing.T) {
	a, b := pair(t)
	go http.Serve(a.listen(t, 80), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello %s", r.URL.Path)
	}))
	for name, h := range map[string]*host{"10.0.0.1": b, "127.0.0.1": a} {
		client := http.Client{Transport: &http.Transport{DialContext: h.dial}}
		var wg sync.WaitGroup
		for i := range 300 {
			wg.Go(func() {
				resp, err := client.Get(fmt.Sprintf("http://%s/%d", name, i))
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				if body, _ := io.ReadAll(resp.Body); string(body) != fmt.Sprintf("hello /%d", i) {
					t.Errorf("answer %d: %q", i, body)
				}
			})
		}
		wg.Wait()
	}
}

// dhcpServer answers DHCP requests arriving at w with the address
// 10.0.0.<last>, and reports them.
func dhcpServer(w *wire, last byte, hostnames chan<- string) {
	buf := make([]byte, maxFrame)
	for {
		size, err := w.ReadFrame(buf)
		if err != nil {
			return
		}
		const boot, options = 14 + 20 + 8, 14 + 20 + 8 + 240
		if size < options || binary.BigEndian.Uint16(buf[36:]) != 67 {
			continue
		}
		opt := map[byte][]byte{}
		for o := buf[options:size]; len(o) > 2 && o[0] != 255; o = o[2+o[1]:] {
			opt[o[0]] = slices.Clone(o[2 : 2+o[1]])
		}
		answer := byte(2) // offer
		if opt[53][0] == 3 {
			answer = 5 // acknowledge
			hostnames <- string(opt[12])
		}
		server := []byte{10, 0, 0, 1}
		f := slices.Clone(buf[:options])
		copy(f, buf[6:12])
		copy(f[6:], w.mac)
		f[boot] = 2 // reply
		copy(f[boot+16:], []byte{10, 0, 0, last})
		f = append(f, 53, 1, answer, 54, 4, 10, 0, 0, 1, 51, 4, 0, 0, 14, 16,
			1, 4, 255, 255, 255, 0, 3, 4, 10, 0, 0, 1, 6, 4, 10, 0, 0, 9, 255)
		ip := header.IPv4(f[14:])
		ip.Encode(&header.IPv4Fields{TotalLength: uint16(len(ip)), TTL: 64, Protocol: 17})
		copy(ip[12:], server)
		copy(ip[16:], []byte{255, 255, 255, 255})
		ip.SetChecksum(0)
		ip.SetChecksum(^ip.CalculateChecksum())
		header.UDP(f[34:]).Encode(&header.UDPFields{SrcPort: 67, DstPort: 68, Length: uint16(len(f) - 34)})
		w.WriteFrame(f)
	}
}

func TestDHCP(t *testing.T) {
	x, y := cable()
	names := make(chan string, 10)
	go dhcpServer(y, 7, names)
	h, _ := newHost()
	dns := func() string {
		c, err := h.dialDNS(t.Context(), "udp", "")
		if err != nil {
			return ""
		}
		defer c.Close()
		return c.RemoteAddr().String()
	}
	if s := dns(); s != "" {
		t.Errorf("DNS server %v before there is a network", s)
	}
	n, err := h.start(x, Config{Hostname: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 { // the link comes up, goes down and comes back
		if err := n.Wait(10 * time.Second); err != nil {
			t.Fatal(err)
		}
		c := n.Config()
		if c.Address != netip.MustParsePrefix("10.0.0.7/24") || c.Gateway != netip.MustParseAddr("10.0.0.1") {
			t.Errorf("configuration %+v", c)
		}
		if name := <-names; name != "pi" {
			t.Errorf("host name %q", name)
		}
		if s := dns(); s != "10.0.0.9:53" {
			t.Errorf("DNS server %v", s)
		}
		x.link <- false
		n.until(time.Second, func() bool { return !n.config.Address.IsValid() })
		if s := dns(); s != "" {
			t.Errorf("DNS server without a link: %v", s)
		}
		if err := n.Wait(10 * time.Millisecond); err == nil {
			t.Error("an address without a link")
		}
		x.link <- true
	}
	if err := n.Wait(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	close(x.closed)
	n.until(time.Second, func() bool { return n.err != nil })
	if err := n.Wait(time.Second); err == nil {
		t.Error("no error after the device went away")
	}
}

// Of two interfaces the first is used whenever its link is up, except for the
// neighbours of the second.
func TestTwoInterfaces(t *testing.T) {
	h, err := newHost()
	if err != nil {
		t.Fatal(err)
	}
	x, xs := cable()
	go dhcpServer(xs, 7, make(chan string, 10))
	y, _ := cable()
	first, err := h.start(x, Config{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.start(y, Config{Address: netip.MustParsePrefix("10.1.0.2/24"), Gateway: netip.MustParseAddr("10.1.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want *Interface, addr ...byte) {
		t.Helper()
		r, err := h.stack.FindRoute(0, tcpip.Address{}, tcpip.AddrFromSlice(addr), header.IPv4ProtocolNumber, false)
		if err != nil {
			t.Errorf("%v: %v", addr, err)
			return
		}
		defer r.Release()
		if r.NICID() != want.gnet.NICID {
			t.Errorf("%v leaves through interface %d, want %d", addr, r.NICID(), want.gnet.NICID)
		}
	}
	for range 2 {
		if err := errors.Join(first.Wait(10*time.Second), second.Wait(time.Second)); err != nil {
			t.Fatal(err)
		}
		check(first, 8, 8, 8, 8)
		check(second, 10, 1, 0, 9)
		x.link <- false
		first.until(time.Second, func() bool { return !first.up && !first.config.Address.IsValid() })
		check(second, 8, 8, 8, 8)
		x.link <- true
	}
}

// A connection outlives a short loss of the link.
func TestLinkLoss(t *testing.T) {
	a, b := cable()
	ha, _ := start(t, a, Config{Address: netip.MustParsePrefix("10.0.0.1/24")})
	hb, nb := start(t, b, Config{Address: netip.MustParsePrefix("10.0.0.2/24")})
	l := ha.listen(t, 7)
	go func() {
		c, err := l.Accept()
		if err == nil {
			io.Copy(c, c)
		}
	}()
	if err := nb.Wait(time.Second); err != nil {
		t.Fatal(err)
	}
	c, err := hb.dial(t.Context(), "tcp", "10.0.0.1:7")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		buf := []byte{byte(i), 1, 2, 3}
		if _, err := c.Write(buf); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(c, buf); err != nil || buf[0] != byte(i) {
			t.Fatalf("echo %d: %v, %v", i, buf, err)
		}
		b.link <- false
		nb.until(time.Second, func() bool { return !nb.up })
		b.link <- true
		if err := nb.Wait(time.Second); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNTP(t *testing.T) {
	want := time.Date(2037, 1, 2, 3, 4, 5, 5e8, time.UTC) // after the 32 bits wrapped
	for _, stratum := range []byte{1, 0} {
		client, server := net.Pipe()
		go func() {
			b := make([]byte, 48)
			io.ReadFull(server, b)
			copy(b[24:], b[40:])
			b[0], b[1] = 4<<3|4, stratum
			binary.BigEndian.PutUint32(b[40:], uint32(want.Unix()+2208988800))
			binary.BigEndian.PutUint32(b[44:], 1<<31)
			server.Write(make([]byte, 48)) // someone else's
			server.Write(b)
		}()
		got, err := ntpTime(client, time.Second)
		if stratum == 0 {
			if err == nil {
				t.Error("believed a server without the time")
			}
		} else if d := got.Sub(want); err != nil || d < 0 || d > 100*time.Millisecond {
			t.Errorf("got %v, %v", got, err)
		}
	}
	client, _ := net.Pipe()
	if _, err := ntpTime(client, 10*time.Millisecond); err == nil {
		t.Error("no timeout")
	}
}

// After an error, of the configuration or of the device, Start works again.
func TestAgain(t *testing.T) {
	a, b := cable()
	good := Config{Address: netip.MustParsePrefix("10.0.0.2/24"), DNS: []netip.Addr{netip.MustParseAddr("10.0.0.9")}}
	h, n := start(t, b, good)
	if _, err := h.start(b, Config{Address: netip.MustParsePrefix("fe80::1/64")}); err == nil {
		t.Error("took an IPv6 address")
	}
	if err := n.Wait(time.Second); err != nil {
		t.Fatal(err)
	}
	close(b.link) // says no more, and works on
	if err := n.Wait(time.Second); err != nil {
		t.Error(err)
	}
	close(b.closed)
	if !n.until(time.Second, func() bool { return n.err != nil && !n.config.Address.IsValid() }) {
		t.Fatal("the interface is still there")
	}
	server, _ := start(t, a, Config{Address: netip.MustParsePrefix("10.0.0.1/24")})
	l := server.listen(t, 7)
	b.closed, b.link = make(chan struct{}), make(chan bool, 1)
	b.link <- true
	n, err := h.start(b, good)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Wait(time.Second); err != nil {
		t.Fatal(err)
	}
	c, err := h.dial(t.Context(), "tcp", "10.0.0.1:7")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	l.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.interfaces) != 1 || len(h.stack.NICInfo()) != 2 {
		t.Errorf("%d interfaces, %d in the stack", len(h.interfaces), len(h.stack.NICInfo()))
	}
}

// A connection that the program does not read holds little memory.
func TestUnread(t *testing.T) {
	x, y := cable()
	server, na := start(t, x, Config{Address: netip.MustParsePrefix("10.0.0.1/24")})
	client, nb := start(t, y, Config{Address: netip.MustParsePrefix("10.0.0.2/24")})
	if err := errors.Join(na.Wait(time.Second), nb.Wait(time.Second)); err != nil {
		t.Fatal(err)
	}
	l := server.listen(t, 9)
	out, err := client.dial(t.Context(), "tcp", "10.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	in, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	out.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
	for err == nil {
		_, err = out.Write(make([]byte, 64<<10))
	}
	close(y.closed) // nothing follows
	in.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _ := io.Copy(io.Discard, in); n < 32<<10 || n > 128<<10 {
		t.Errorf("%d KB were waiting", n>>10)
	}
}

func BenchmarkTCP(b *testing.B) {
	server, client := pair(b)
	l := server.listen(b, 9)
	go func() {
		c, _ := l.Accept()
		io.Copy(io.Discard, c)
		c.Close()
	}()
	c, err := client.dial(b.Context(), "tcp", "10.0.0.1:9")
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 64<<10)
	b.SetBytes(int64(len(buf)))
	for b.Loop() {
		c.Write(buf)
	}
}

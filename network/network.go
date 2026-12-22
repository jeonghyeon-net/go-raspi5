// Package network connects Ethernet devices, such as the cable (eth) and
// Wi-Fi (wifi), to Go's net package. After Start, net.Dial, net.Listen,
// net/http and TLS work as on any other computer:
//
//	n, err := network.Start(dev, network.Config{}) // DHCP
//	err = n.Wait(30 * time.Second)
//	err = network.SetClock("pool.ntp.org") // certificates need the time
//	resp, err := http.Get("https://example.com")
//
// To trust the certificate authorities of the web, a program also imports
// golang.org/x/crypto/x509roots/fallback.
//
// A TCP connection keeps up to 128 KB that the program has not read yet, or up to
// 1 MB if it needs that to be fast, because the other side is far away.
//
// The TCP/IP stack is gVisor's, for IPv4. Start may be called for several
// devices: connections leave through the first one whose link is up. When a device
// has failed, open it again and call Start with the new one.
package network

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	gnet "github.com/usbarmory/go-net"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// Device sends and receives Ethernet frames, without their checksum (FCS).
type Device interface {
	HardwareAddr() net.HardwareAddr

	// ReadFrame waits for a frame, copies it into buf and returns its
	// length. An error means that the device is gone for good.
	ReadFrame(buf []byte) (int, error)

	// WriteFrame sends a frame, which it must not keep. It may wait for
	// the frames before it, but not for the link: without one, frames are
	// lost. There is one call at a time.
	WriteFrame(frame []byte) error

	// Link returns the channel that receives the state of the link, up or
	// down, at first and after each change. After a change of the network
	// behind the link it must receive false, then true.
	Link() <-chan bool
}

// Config is the IPv4 configuration of an interface.
type Config struct {
	Address netip.Prefix // such as 192.168.0.2/24; if not set, DHCP is used
	Gateway netip.Addr
	DNS     []netip.Addr

	Hostname string // sent to the DHCP server
}

// maxFrame is an Ethernet header and the MTU of 1500 bytes, with room for the
// four more bytes that gnet asks for.
const maxFrame = gnet.MTU + gnet.EthernetMaximumSize

// host is a TCP/IP stack and its interfaces, in order of preference.
type host struct {
	stack *stack.Stack
	asked atomic.Uint32 // how often a name server was chosen

	mu         sync.Mutex
	interfaces []*Interface
	last       tcpip.NICID
}

func newHost() (*host, error) {
	h := &host{stack: stack.New(gnet.DefaultStackOptions), last: 2}
	// What a connection received waits in memory until the program reads it. The
	// buffer grows if the program is fast and the sender far away.
	receive := tcpip.TCPReceiveBufferSizeRangeOption{Min: tcp.MinBufferSize, Default: 128 << 10, Max: 1 << 20}
	if err := h.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &receive); err != nil {
		return nil, fmt.Errorf("network: %v", err)
	}
	lo := gnet.GVisorStack{Stack: h.stack, NICID: h.last} // takes 1 itself
	if err := lo.EnableLoopback(); err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	return h, nil
}

// socket is a net.SocketFunc.
func (h *host) socket(ctx context.Context, network string, family, sotype int, laddr, raddr net.Addr) (any, error) {
	g := gnet.GVisorStack{Stack: h.stack}
	return g.Socket(ctx, network, family, sotype, laddr, raddr)
}

// dialDNS connects to a name server of the interfaces, another one each time.
// Go's own list never changes after the first lookup, the network can.
func (h *host) dialDNS(ctx context.Context, network, _ string) (net.Conn, error) {
	h.mu.Lock()
	var servers []netip.Addr
	for _, i := range h.interfaces {
		servers = append(servers, i.Config().DNS...)
	}
	h.mu.Unlock()
	if len(servers) == 0 {
		return nil, errors.New("network: no name server")
	}
	server := servers[int(h.asked.Add(1)-1)%len(servers)]
	return new(net.Dialer).DialContext(ctx, network, netip.AddrPortFrom(server, 53).String())
}

// Interface is a device with an address in a network.
type Interface struct {
	host   *host
	dev    Device
	gnet   *gnet.GVisorStack
	static Config

	txMu sync.Mutex // keeps the frames in order
	tx   [maxFrame]byte

	mu      sync.Mutex
	up      bool
	config  Config
	err     error
	changed chan struct{} // closed, and replaced, when one of the above changes

	gone chan struct{} // closed when the device is
}

func (h *host) start(dev Device, cfg Config) (*Interface, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last++
	n := &Interface{
		host:    h,
		dev:     dev,
		gnet:    &gnet.GVisorStack{Stack: h.stack, NICID: h.last},
		static:  cfg,
		changed: make(chan struct{}),
		gone:    make(chan struct{}),
	}
	if err := n.gnet.Configure(dev.HardwareAddr(), cfg.Address, cfg.Gateway); err != nil {
		h.stack.RemoveNIC(n.gnet.NICID)
		return nil, fmt.Errorf("network: %w", err)
	}
	n.gnet.SetWriteNotify(n.transmit)
	h.stack.DisableNIC(n.gnet.NICID)
	h.interfaces = append(h.interfaces, n)
	go n.receive()
	go n.follow()
	return n, nil
}

// transmit passes one frame from the stack to the device. gnet has functions
// for this and for deliver too, but they do not give the packets back, whose
// memory the stack would use again.
func (n *Interface) transmit([]byte) {
	n.txMu.Lock()
	defer n.txMu.Unlock()
	p := n.gnet.Link.Read()
	if p == nil {
		return
	}
	defer p.DecRef()
	f := append(n.tx[:0], p.EgressRoute.RemoteLinkAddress...)
	f = append(f, n.gnet.Link.LinkAddress()...)
	f = binary.BigEndian.AppendUint16(f, uint16(p.NetworkProtocolNumber))
	for _, b := range p.AsSlices() {
		f = append(f, b...)
	}
	n.dev.WriteFrame(f) // a lost frame is for TCP to notice
}

// deliver passes a frame from the device to the stack, which copies it.
func (n *Interface) deliver(frame []byte) {
	const header = gnet.EthernetMinimumSize
	if len(frame) < header {
		return
	}
	p := stack.NewPacketBuffer(stack.PacketBufferOptions{
		ReserveHeaderBytes: header,
		Payload:            buffer.MakeWithData(frame[header:]),
	})
	defer p.DecRef()
	copy(p.LinkHeader().Push(header), frame)
	n.gnet.Link.InjectInbound(tcpip.NetworkProtocolNumber(binary.BigEndian.Uint16(frame[header-2:])), p)
}

// receive passes the frames of the device to the stack.
func (n *Interface) receive() {
	buf := make([]byte, maxFrame)
	for {
		size, err := n.dev.ReadFrame(buf)
		if err != nil {
			n.change(func() { n.err = err })
			close(n.gone)
			return
		}
		n.deliver(buf[:size])
	}
}

// follow configures the interface whenever the link comes up, and removes it when
// the device is gone.
func (n *Interface) follow() {
	stop := func() {}
	link := n.dev.Link()
	for {
		var up, ok bool
		select {
		case up, ok = <-link:
			if !ok {
				link = nil // no more changes
				continue
			}
		case <-n.gone:
			stop()
			n.host.stack.RemoveNIC(n.gnet.NICID)
			n.host.mu.Lock()
			defer n.host.mu.Unlock()
			n.host.interfaces = slices.DeleteFunc(n.host.interfaces, func(i *Interface) bool { return i == n })
			return
		}
		stop()
		stop = func() {}
		n.change(func() { n.up = up })
		if !up {
			n.host.stack.DisableNIC(n.gnet.NICID)
			continue
		}
		n.host.stack.EnableNIC(n.gnet.NICID)
		if n.static.Address.IsValid() {
			n.set(n.static)
			stop = func() { n.set(Config{}) }
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		go n.gnet.DHCP(ctx, &gnet.DHCPConfig{Hostname: n.static.Hostname, OnLease: n.lease})
		stop = func() {
			cancel()
			// the client gives its address back before the next one starts
			n.until(time.Second, func() bool { return !n.config.Address.IsValid() })
		}
	}
}

func (n *Interface) lease(l *gnet.DHCPLease) {
	if l == nil {
		n.set(Config{})
	} else {
		n.set(Config{Address: l.Address, Gateway: l.Gateway, DNS: l.DNS})
	}
}

func (n *Interface) set(c Config) {
	c.Hostname = n.static.Hostname
	n.change(func() { n.config = c })

	n.host.mu.Lock()
	defer n.host.mu.Unlock()
	// the first route that fits is taken: neighbours, then by preference
	routes := n.host.stack.GetRouteTable()
	slices.SortStableFunc(routes, func(a, b tcpip.Route) int {
		return cmp.Or(cmp.Compare(b.Destination.Prefix(), a.Destination.Prefix()), cmp.Compare(a.NIC, b.NIC))
	})
	n.host.stack.SetRouteTable(routes)
}

func (n *Interface) change(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
	close(n.changed)
	n.changed = make(chan struct{})
}

// until waits until cond, called with n.mu held, is true.
func (n *Interface) until(timeout time.Duration, cond func() bool) bool {
	end := time.After(timeout)
	for {
		n.mu.Lock()
		ok, changed := cond(), n.changed
		n.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-changed:
		case <-end:
			return false
		}
	}
}

// Config returns the configuration in use. Its Address is not valid while the
// interface has none.
func (n *Interface) Config() Config {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.config
}

// Wait waits until the interface has an address. After an error the interface
// still comes up as soon as it can.
func (n *Interface) Wait(timeout time.Duration) error {
	n.until(timeout, func() bool { return n.config.Address.IsValid() || n.err != nil })
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.err != nil:
		return fmt.Errorf("network: %w", n.err)
	case n.config.Address.IsValid():
		return nil
	case n.up:
		return errors.New("network: no answer from a DHCP server")
	}
	return errors.New("network: no link")
}

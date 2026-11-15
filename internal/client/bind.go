package client

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"golang.zx2c4.com/wireguard/conn"

	"lanlink/internal/proto"
)

// bind is a wireguard-go conn.Bind that shares the client's single UDP
// socket. The client's read loop feeds it WireGuard packets; on send it asks
// the client which path (direct or relay) a peer currently uses.
type bind struct {
	c    *Client
	recv chan inbound

	mu     sync.Mutex
	closed chan struct{}
}

type inbound struct {
	data []byte
	ep   conn.Endpoint
}

var _ conn.Bind = (*bind)(nil)

func newBind(c *Client) *bind {
	return &bind{c: c, recv: make(chan inbound, 1024)}
}

// deliver hands a WireGuard packet to the device (dropping it if the device
// is not keeping up, which is what a full socket buffer would do anyway).
func (b *bind) deliver(data []byte, ep conn.Endpoint) {
	select {
	case b.recv <- inbound{data: data, ep: ep}:
	default:
	}
}

func (b *bind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	closed := make(chan struct{})
	b.closed = closed
	b.mu.Unlock()

	fn := func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		var p inbound
		select {
		case <-closed:
			return 0, net.ErrClosed
		case p = <-b.recv:
		}
		n := 0
		for {
			sizes[n] = copy(bufs[n], p.data)
			eps[n] = p.ep
			n++
			if n == len(bufs) {
				return n, nil
			}
			select {
			case p = <-b.recv:
			default:
				return n, nil
			}
		}
	}
	return []conn.ReceiveFunc{fn}, uint16(b.c.LocalPort()), nil
}

func (b *bind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed != nil {
		close(b.closed)
		b.closed = nil
	}
	return nil
}

func (b *bind) SetMark(uint32) error { return nil }

func (b *bind) BatchSize() int { return 16 }

func (b *bind) Send(bufs [][]byte, ep conn.Endpoint) error {
	switch e := ep.(type) {
	case *peerEndpoint:
		for _, buf := range bufs {
			if err := b.c.sendToPeer(e.key, buf); err != nil {
				return err
			}
		}
	case *addrEndpoint:
		for _, buf := range bufs {
			if err := b.c.writeTo(buf, e.addr); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown endpoint type %T", ep)
	}
	return nil
}

func (b *bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	if ks, ok := strings.CutPrefix(s, peerEndpointPrefix); ok {
		k, err := proto.ParseKey(ks)
		if err != nil {
			return nil, err
		}
		return b.c.peerEndpoint(k), nil
	}
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return &addrEndpoint{addr: ap}, nil
}

const peerEndpointPrefix = "peer:"

// peerEndpoint is a synthetic endpoint naming a peer rather than an address;
// the real destination is chosen per packet.
type peerEndpoint struct {
	key proto.Key
	ip  netip.Addr // stable fake IP for WireGuard's handshake rate limiter
}

func newPeerEndpoint(k proto.Key) *peerEndpoint {
	return &peerEndpoint{key: k, ip: netip.AddrFrom16([16]byte(k[:16]))}
}

func (e *peerEndpoint) ClearSrc()           {}
func (e *peerEndpoint) SrcToString() string { return "" }
func (e *peerEndpoint) DstToString() string { return peerEndpointPrefix + e.key.URLString() }
func (e *peerEndpoint) DstToBytes() []byte  { return e.key[:] }
func (e *peerEndpoint) DstIP() netip.Addr   { return e.ip }
func (e *peerEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

// addrEndpoint is a plain UDP address, used for packets from addresses we
// have not yet tied to a peer.
type addrEndpoint struct{ addr netip.AddrPort }

func (e *addrEndpoint) ClearSrc()           {}
func (e *addrEndpoint) SrcToString() string { return "" }
func (e *addrEndpoint) DstToString() string { return e.addr.String() }
func (e *addrEndpoint) DstToBytes() []byte  { b, _ := e.addr.MarshalBinary(); return b }
func (e *addrEndpoint) DstIP() netip.Addr   { return e.addr.Addr() }
func (e *addrEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

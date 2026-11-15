// Package client implements a LanLink network member: it joins a network via
// the server, punches direct UDP paths to every peer (falling back to the
// server's relay), and runs a userspace WireGuard tunnel over those paths.
package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"

	"lanlink/internal/proto"
)

// MTU of the tunnel interface; leaves room for WireGuard and relay headers.
const MTU = 1380

const (
	joinRetry      = 2 * time.Second
	pingEvery      = 10 * time.Second
	serverTimeout  = 30 * time.Second
	probeEvery     = time.Second
	pathStale      = 4 * time.Second
	reflexiveStale = 30 * time.Second
	switchMargin   = 5 * time.Millisecond
)

// Config configures a Client.
type Config struct {
	Invite     proto.Invite
	PrivateKey proto.Key
	Network    string
	Password   string
	Name       string

	// ListenAddr is the local UDP address (default ":0", any port).
	ListenAddr string
	// MakeTUN creates the tunnel interface once the virtual IP is known.
	// Nil uses the operating system's TUN driver.
	MakeTUN func(addr netip.Prefix, mtu int) (tun.Device, error)
	// LocalEndpoints lists LAN addresses peers may try (nil = auto-detect).
	LocalEndpoints func(port int) []string
	// DisableDirect forces every peer through the relay (for testing).
	DisableDirect bool
	Logger        *slog.Logger
}

// Client is one member of a LanLink network.
type Client struct {
	cfg    Config
	log    *slog.Logger
	priv   proto.Key
	pub    proto.Key
	conn   *net.UDPConn
	server netip.AddrPort
	bind   *bind
	seq    atomic.Uint64

	joinResult chan error

	mu         sync.Mutex
	state      string
	lastErr    string
	vip        netip.Prefix
	public     string
	peers      map[proto.Key]*peer
	byAddr     map[netip.AddrPort]proto.Key
	endpoints  map[proto.Key]*peerEndpoint
	lastServer time.Time
	joined     bool
	dev        *device.Device
}

type peer struct {
	info      proto.PeerInfo
	cands     map[netip.AddrPort]*candidate
	pending   map[uint64]pendingProbe
	direct    netip.AddrPort // chosen direct path; invalid = use relay
	relayRTT  time.Duration
	relayLast time.Time
	inWG      bool
}

type candidate struct {
	rtt       time.Duration
	last      time.Time // last successful probe reply
	reflexive bool      // learned from an incoming probe, not from the server
	seen      time.Time // last time we heard from this address at all
}

type pendingProbe struct {
	addr  netip.AddrPort
	relay bool
	sent  time.Time
}

// States reported in Status.State.
const (
	StateConnecting   = "connecting"
	StateConnected    = "connected"
	StateReconnecting = "reconnecting"
	StateStopped      = "stopped"
)

// New validates the config. Call Run to connect.
func New(cfg Config) (*Client, error) {
	if cfg.PrivateKey.IsZero() {
		return nil, errors.New("missing private key")
	}
	if cfg.Network == "" || cfg.Password == "" {
		return nil, errors.New("network name and password are required")
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":0"
	}
	if cfg.MakeTUN == nil {
		cfg.MakeTUN = makeSystemTUN
	}
	if cfg.LocalEndpoints == nil {
		cfg.LocalEndpoints = discoverLocalEndpoints
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	c := &Client{
		cfg:        cfg,
		log:        cfg.Logger.With("component", "client", "name", cfg.Name),
		priv:       cfg.PrivateKey,
		pub:        proto.PublicKey(cfg.PrivateKey),
		state:      StateConnecting,
		peers:      map[proto.Key]*peer{},
		byAddr:     map[netip.AddrPort]proto.Key{},
		endpoints:  map[proto.Key]*peerEndpoint{},
		joinResult: make(chan error, 1),
	}
	c.seq.Store(uint64(time.Now().UnixNano()))
	c.bind = newBind(c)
	return c, nil
}

// PublicKey is this member's WireGuard public key.
func (c *Client) PublicKey() proto.Key { return c.pub }

// LocalPort is the UDP port in use (0 before Run).
func (c *Client) LocalPort() int {
	if c.conn == nil {
		return 0
	}
	return c.conn.LocalAddr().(*net.UDPAddr).Port
}

// Run connects and keeps the tunnel up until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	defer c.setState(StateStopped, "")
	srv, err := net.ResolveUDPAddr("udp", c.cfg.Invite.Addr)
	if err != nil {
		return fmt.Errorf("server address: %w", err)
	}
	c.server = netip.AddrPortFrom(srv.AddrPort().Addr().Unmap(), srv.AddrPort().Port())
	laddr, err := net.ResolveUDPAddr("udp", c.cfg.ListenAddr)
	if err != nil {
		return err
	}
	if c.server.Addr().Is4() && laddr.IP == nil {
		laddr.IP = net.IPv4zero // avoid dual-stack quirks when talking IPv4
	}
	c.conn, err = net.ListenUDP("udp", laddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer c.conn.Close()
	go c.readLoop()

	// 1. Join and learn our virtual IP.
	if err := c.join(ctx); err != nil {
		return err
	}

	// 2. Bring up the tunnel.
	c.mu.Lock()
	vip := c.vip
	c.mu.Unlock()
	tdev, err := c.cfg.MakeTUN(vip, MTU)
	if err != nil {
		return fmt.Errorf("create tunnel adapter: %w", err)
	}
	wlog := &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf:   func(f string, a ...any) { c.log.Debug("wireguard: " + fmt.Sprintf(f, a...)) },
	}
	dev := device.NewDevice(tdev, c.bind, wlog)
	defer dev.Close()
	if err := dev.IpcSet("private_key=" + c.priv.Hex() + "\n"); err != nil {
		return fmt.Errorf("configure wireguard: %w", err)
	}
	if err := dev.Up(); err != nil {
		return fmt.Errorf("start wireguard: %w", err)
	}
	c.mu.Lock()
	c.dev = dev
	c.mu.Unlock()
	c.syncWireGuard()
	c.setState(StateConnected, "")
	c.log.Info("connected", "vip", vip.Addr(), "port", c.LocalPort())

	// 3. Keep everything alive.
	probeT := time.NewTicker(probeEvery)
	defer probeT.Stop()
	pingT := time.NewTicker(pingEvery)
	defer pingT.Stop()
	for {
		select {
		case <-ctx.Done():
			c.sendCtrl(proto.Msg{T: proto.MsgLeave})
			return nil
		case <-probeT.C:
			c.probeAll()
			c.mu.Lock()
			lost := time.Since(c.lastServer) > serverTimeout
			c.mu.Unlock()
			if lost {
				c.setState(StateReconnecting, "lost contact with the server")
				c.sendJoin()
			}
		case <-pingT.C:
			c.sendCtrl(proto.Msg{T: proto.MsgPing, Local: c.localEndpoints()})
		}
	}
}

func (c *Client) join(ctx context.Context) error {
	t := time.NewTicker(joinRetry)
	defer t.Stop()
	c.sendJoin()
	deadline := time.After(45 * time.Second)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-c.joinResult:
			return err
		case <-deadline:
			return errors.New("no answer from the server: check the invite, and that the host forwarded the UDP port")
		case <-t.C:
			c.sendJoin()
		}
	}
}

func (c *Client) sendJoin() {
	c.sendCtrl(proto.Msg{
		T:        proto.MsgJoin,
		Network:  c.cfg.Network,
		Password: c.cfg.Password,
		Name:     c.cfg.Name,
		Local:    c.localEndpoints(),
	})
}

func (c *Client) localEndpoints() []string {
	if c.LocalPort() == 0 {
		return nil
	}
	return c.cfg.LocalEndpoints(c.LocalPort())
}

func (c *Client) sendCtrl(m proto.Msg) {
	m.Seq = c.seq.Add(1)
	pkt, err := proto.Seal(proto.TypeCtrl, c.priv, c.pub, c.cfg.Invite.Key, m)
	if err != nil {
		c.log.Error("seal", "err", err)
		return
	}
	c.writeTo(pkt, c.server)
}

func (c *Client) writeTo(b []byte, to netip.AddrPort) error {
	_, err := c.conn.WriteToUDPAddrPort(b, to)
	if err != nil {
		c.log.Debug("write", "to", to, "err", err)
	}
	return nil // UDP send errors are transient; never fail WireGuard's send path
}

// sendToPeer sends a packet to a peer over its current path.
func (c *Client) sendToPeer(k proto.Key, b []byte) error {
	c.mu.Lock()
	var direct netip.AddrPort
	if p := c.peers[k]; p != nil {
		direct = p.direct
	}
	c.mu.Unlock()
	if direct.IsValid() {
		return c.writeTo(b, direct)
	}
	return c.writeTo(proto.Relay(k, b), c.server)
}

func (c *Client) peerEndpoint(k proto.Key) *peerEndpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peerEndpointLocked(k)
}

func (c *Client) peerEndpointLocked(k proto.Key) *peerEndpoint {
	ep := c.endpoints[k]
	if ep == nil {
		ep = newPeerEndpoint(k)
		c.endpoints[k] = ep
	}
	return ep
}

func (c *Client) readLoop() {
	buf := make([]byte, 65535)
	for {
		n, from, err := c.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue // e.g. ICMP port unreachable surfaced on Windows
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		c.dispatch(buf[:n], from, nil)
	}
}

// dispatch routes one received packet. relayFrom is set when the packet
// arrived wrapped in a relay frame from that peer.
func (c *Client) dispatch(pkt []byte, from netip.AddrPort, relayFrom *proto.Key) {
	switch proto.PacketType(pkt) {
	case 0: // WireGuard
		if len(pkt) < 4 {
			return
		}
		data := append([]byte(nil), pkt...)
		if relayFrom != nil {
			c.bind.deliver(data, c.peerEndpoint(*relayFrom))
			return
		}
		c.mu.Lock()
		var ep *peerEndpoint
		if k, known := c.byAddr[from]; known {
			ep = c.peerEndpointLocked(k)
		}
		c.mu.Unlock()
		if ep != nil {
			c.bind.deliver(data, ep)
		} else if !c.cfg.DisableDirect {
			c.bind.deliver(data, &addrEndpoint{addr: from})
		}
	case proto.TypeCtrl:
		if relayFrom != nil || from != c.server {
			return
		}
		var m proto.Msg
		_, sender, err := proto.Open(pkt, c.priv, &m)
		if err != nil || sender != c.cfg.Invite.Key {
			return
		}
		c.handleCtrl(&m)
	case proto.TypeProbe:
		var pr proto.Probe
		_, sender, err := proto.Open(pkt, c.priv, &pr)
		if err != nil {
			return
		}
		c.handleProbe(sender, from, relayFrom != nil, pr)
	case proto.TypeRelay:
		if relayFrom != nil || from != c.server {
			return
		}
		src, payload, err := proto.ParseRelay(pkt)
		if err != nil || proto.PacketType(payload) == proto.TypeRelay || proto.PacketType(payload) == proto.TypeCtrl {
			return
		}
		c.dispatch(payload, from, &src)
	}
}

func (c *Client) handleCtrl(m *proto.Msg) {
	switch m.T {
	case proto.MsgWelcome:
		addr, err := netip.ParseAddr(m.VIP)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.lastServer = time.Now()
		c.public = m.Public
		first := !c.joined
		if first {
			c.vip = netip.PrefixFrom(addr, m.Prefix)
			c.joined = true
		} else if c.vip.Addr() != addr {
			c.log.Warn("server assigned a different IP; keeping the current one", "old", c.vip.Addr(), "new", addr)
		}
		state := c.state
		c.mu.Unlock()
		if first {
			c.joinResult <- nil
		} else if state == StateReconnecting {
			c.setState(StateConnected, "")
		}
	case proto.MsgPeers:
		c.mu.Lock()
		c.lastServer = time.Now()
		if m.Public != "" {
			c.public = m.Public
		}
		c.mu.Unlock()
		c.applyPeers(m.Peers)
	case proto.MsgError:
		c.mu.Lock()
		joined := c.joined
		c.mu.Unlock()
		if !joined {
			select {
			case c.joinResult <- fmt.Errorf("server: %s", m.Error):
			default:
			}
			return
		}
		if m.Error == "not joined" { // server restarted or dropped us
			c.sendJoin()
			return
		}
		c.setState("", m.Error)
	}
}

func (c *Client) applyPeers(list []proto.PeerInfo) {
	c.mu.Lock()
	seen := map[proto.Key]bool{}
	for _, info := range list {
		if info.Key == c.pub {
			continue
		}
		seen[info.Key] = true
		p := c.peers[info.Key]
		if p == nil {
			p = &peer{cands: map[netip.AddrPort]*candidate{}, pending: map[uint64]pendingProbe{}}
			c.peers[info.Key] = p
		}
		p.info = info
		want := map[netip.AddrPort]bool{}
		for _, e := range info.Endpoints {
			ap, err := netip.ParseAddrPort(e)
			if err != nil {
				continue
			}
			ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			want[ap] = true
			if cd := p.cands[ap]; cd == nil {
				p.cands[ap] = &candidate{}
			} else {
				cd.reflexive = false
			}
			c.byAddr[ap] = info.Key
		}
		for ap, cd := range p.cands {
			if !want[ap] && (!cd.reflexive || !info.Online) {
				c.forgetCandidate(info.Key, p, ap)
			}
		}
	}
	for k, p := range c.peers {
		if !seen[k] {
			for ap := range p.cands {
				c.forgetCandidate(k, p, ap)
			}
			p.info.Online = false
		}
	}
	c.mu.Unlock()
	c.syncWireGuard()
	c.probeAll() // start punching right away
}

func (c *Client) forgetCandidate(k proto.Key, p *peer, ap netip.AddrPort) {
	delete(p.cands, ap)
	if c.byAddr[ap] == k {
		delete(c.byAddr, ap)
	}
	if p.direct == ap {
		p.direct = netip.AddrPort{}
	}
}

// syncWireGuard adds online peers to the WireGuard device and removes others.
func (c *Client) syncWireGuard() {
	c.mu.Lock()
	dev := c.dev
	if dev == nil {
		c.mu.Unlock()
		return
	}
	var b strings.Builder
	for k, p := range c.peers {
		want := p.info.Online && p.info.VIP != ""
		switch {
		case want && !p.inWG:
			fmt.Fprintf(&b, "public_key=%s\nendpoint=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\npersistent_keepalive_interval=25\n",
				k.Hex(), c.peerEndpointLocked(k).DstToString(), p.info.VIP)
			p.inWG = true
		case !want && p.inWG:
			fmt.Fprintf(&b, "public_key=%s\nremove=true\n", k.Hex())
			p.inWG = false
		}
	}
	c.mu.Unlock()
	if b.Len() > 0 {
		if err := dev.IpcSet(b.String()); err != nil {
			c.log.Error("wireguard peers", "err", err)
		}
	}
}

func (c *Client) setState(state, errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if state != "" {
		c.state = state
	}
	c.lastErr = errMsg
}

// PeerStatus is one row in the member list.
type PeerStatus struct {
	Name     string  `json:"name"`
	VIP      string  `json:"vip"`
	Key      string  `json:"key"`
	Online   bool    `json:"online"`
	Path     string  `json:"path"` // "direct", "relay", "connecting" or "offline"
	Endpoint string  `json:"endpoint,omitempty"`
	RTTms    float64 `json:"rtt_ms"`
}

// Status is a snapshot for the UI.
type Status struct {
	State   string       `json:"state"`
	Error   string       `json:"error,omitempty"`
	Network string       `json:"network"`
	Name    string       `json:"name"`
	VIP     string       `json:"vip,omitempty"`
	Public  string       `json:"public,omitempty"`
	Peers   []PeerStatus `json:"peers"`
}

// Status returns a snapshot of the connection and peers.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Status{State: c.state, Error: c.lastErr, Network: c.cfg.Network, Name: c.cfg.Name, Public: c.public, Peers: []PeerStatus{}}
	if c.vip.IsValid() {
		s.VIP = c.vip.Addr().String()
	}
	for k, p := range c.peers {
		ps := PeerStatus{Name: p.info.Name, VIP: p.info.VIP, Key: k.String(), Online: p.info.Online}
		now := time.Now()
		switch {
		case !p.info.Online:
			ps.Path = "offline"
		case p.direct.IsValid():
			ps.Path = "direct"
			ps.Endpoint = p.direct.String()
			ps.RTTms = ms(p.cands[p.direct].rtt)
		case now.Sub(p.relayLast) < pathStale:
			ps.Path = "relay"
			ps.RTTms = ms(p.relayRTT)
		default:
			ps.Path = "connecting"
		}
		s.Peers = append(s.Peers, ps)
	}
	sort.Slice(s.Peers, func(i, j int) bool { return s.Peers[i].VIP < s.Peers[j].VIP })
	return s
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

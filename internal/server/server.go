// Package server implements the LanLink matchmaker and relay.
//
// It tells network members where to find each other and, when two members
// cannot reach each other directly, forwards their (already encrypted)
// WireGuard packets.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"lanlink/internal/proto"
)

const (
	// DefaultPort is the UDP port the server listens on.
	DefaultPort = 51900
	// OfflineAfter is how long a member may stay silent before it is offline.
	OfflineAfter = 35 * time.Second
	// VIPPrefix is the prefix length of the virtual network.
	VIPPrefix = 16

	maxNetworks = 250
	maxMembers  = 250
	joinEvery   = 500 * time.Millisecond // per-address join rate limit
)

// Config configures a Server.
type Config struct {
	Listen    string // UDP address, e.g. ":51900"
	StatePath string // JSON file for keys, networks and IP assignments ("" = memory only)
	// PublicHost is the host's public IP or DNS name. Members that reach the
	// server from loopback or the LAN (the host's own client, or friends in
	// the same house) are advertised to others at PublicHost:<their port>.
	PublicHost string
	Logger     *slog.Logger
}

// Server is a running matchmaker/relay.
type Server struct {
	cfg  Config
	log  *slog.Logger
	conn *net.UDPConn
	now  func() time.Time

	mu        sync.Mutex
	state     state
	clients   map[proto.Key]*client
	byAddr    map[netip.AddrPort]proto.Key
	lastJoin  map[netip.Addr]time.Time
	relayed   uint64
	publicIP  netip.Addr
	closeOnce sync.Once
}

// state is what persists across restarts.
type state struct {
	PrivateKey proto.Key           `json:"private_key"`
	Networks   map[string]*network `json:"networks"`
}

type network struct {
	Name    string             `json:"name"`
	Index   int                `json:"index"` // third octet of 10.66.<index>.x
	Salt    []byte             `json:"salt"`
	Hash    []byte             `json:"hash"`
	Members map[string]*member `json:"members"` // by public key string
	version uint64
}

type member struct {
	Name string `json:"name"`
	VIP  string `json:"vip"`
}

type client struct {
	key      proto.Key
	network  string
	addr     netip.AddrPort
	local    []string
	lastSeen time.Time
	lastSeq  uint64
}

// New loads (or creates) server state and binds the UDP socket.
func New(cfg Config) (*Server, error) {
	if cfg.Listen == "" {
		cfg.Listen = fmt.Sprintf(":%d", DefaultPort)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{
		cfg:      cfg,
		log:      cfg.Logger.With("component", "server"),
		now:      time.Now,
		clients:  map[proto.Key]*client{},
		byAddr:   map[netip.AddrPort]proto.Key{},
		lastJoin: map[netip.Addr]time.Time{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	addr, err := net.ResolveUDPAddr("udp", cfg.Listen)
	if err != nil {
		return nil, err
	}
	s.conn, err = net.ListenUDP("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	return s, nil
}

// PublicKey is the key clients must know (it goes in the invite).
func (s *Server) PublicKey() proto.Key { return proto.PublicKey(s.state.PrivateKey) }

// LocalAddr is the bound UDP address.
func (s *Server) LocalAddr() netip.AddrPort {
	return s.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// Invite builds an invite for the given public host (IP or DNS name).
func (s *Server) Invite(publicHost string) proto.Invite {
	return proto.Invite{
		Addr: net.JoinHostPort(publicHost, fmt.Sprint(s.LocalAddr().Port())),
		Key:  s.PublicKey(),
	}
}

// Stats is a snapshot for the UI.
type Stats struct {
	Online   int    `json:"online"`
	Networks int    `json:"networks"`
	Relayed  uint64 `json:"relayed_packets"`
}

// Stats returns current counters.
func (s *Server) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{Online: len(s.clients), Networks: len(s.state.Networks), Relayed: s.relayed}
}

// Close stops the server.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() { err = s.conn.Close() })
	return err
}

// Serve handles packets until ctx is done or the socket is closed.
func (s *Server) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		s.Close()
	}()
	go s.janitor(ctx)
	go s.resolvePublic(ctx)
	s.log.Info("listening", "addr", s.conn.LocalAddr().String(), "key", s.PublicKey().String())
	buf := make([]byte, 65535)
	for {
		n, from, err := s.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			s.log.Warn("read", "err", err)
			continue
		}
		s.handle(buf[:n], netip.AddrPortFrom(from.Addr().Unmap(), from.Port()))
	}
}

func (s *Server) handle(pkt []byte, from netip.AddrPort) {
	switch proto.PacketType(pkt) {
	case proto.TypeCtrl:
		var m proto.Msg
		_, sender, err := proto.Open(pkt, s.state.PrivateKey, &m)
		if err != nil {
			return // not for us, or forged
		}
		s.handleCtrl(sender, from, &m)
	case proto.TypeRelay:
		s.handleRelay(pkt, from)
	}
}

func (s *Server) send(to netip.AddrPort, key proto.Key, m proto.Msg) {
	pkt, err := proto.Seal(proto.TypeCtrl, s.state.PrivateKey, s.PublicKey(), key, m)
	if err != nil {
		s.log.Error("seal", "err", err)
		return
	}
	if _, err := s.conn.WriteToUDPAddrPort(pkt, to); err != nil {
		s.log.Debug("write", "to", to, "err", err)
	}
}

func (s *Server) handleCtrl(key proto.Key, from netip.AddrPort, m *proto.Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c := s.clients[key]
	if c != nil {
		if m.Seq <= c.lastSeq {
			return // replayed or reordered
		}
		c.lastSeq = m.Seq
	}

	switch m.T {
	case proto.MsgJoin:
		s.handleJoin(key, from, m)
	case proto.MsgPing:
		if c == nil {
			s.send(from, key, proto.Msg{T: proto.MsgError, Error: "not joined"})
			return
		}
		c.lastSeen = s.now()
		changed := c.addr != from || !equalStrings(c.local, m.Local)
		if changed {
			s.setAddr(c, from)
			c.local = m.Local
			s.bump(c.network)
		}
		s.sendPeers(c)
	case proto.MsgLeave:
		if c != nil {
			s.drop(c)
		}
	}
}

func (s *Server) handleJoin(key proto.Key, from netip.AddrPort, m *proto.Msg) {
	now := s.now()
	if t, ok := s.lastJoin[from.Addr()]; ok && now.Sub(t) < joinEvery {
		return
	}
	s.lastJoin[from.Addr()] = now
	fail := func(msg string) { s.send(from, key, proto.Msg{T: proto.MsgError, Error: msg}) }

	if m.Network == "" || len(m.Network) > 64 || m.Password == "" {
		fail("network name and password are required")
		return
	}
	name := m.Name
	if name == "" || len(name) > 32 {
		name = key.String()[:8]
	}

	n := s.state.Networks[m.Network]
	if n == nil {
		idx := s.freeIndex()
		if idx == 0 {
			fail("server has too many networks")
			return
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			fail("internal error")
			return
		}
		n = &network{Name: m.Network, Index: idx, Salt: salt, Hash: hashPassword(m.Password, salt), Members: map[string]*member{}}
		s.state.Networks[m.Network] = n
		s.log.Info("network created", "network", m.Network, "subnet", fmt.Sprintf("10.66.%d.0/24", idx))
	} else if subtle.ConstantTimeCompare(hashPassword(m.Password, n.Salt), n.Hash) != 1 {
		fail("wrong password")
		return
	}

	mem := n.Members[key.String()]
	if mem == nil {
		vip := s.freeVIP(n)
		if vip == "" {
			fail("network is full")
			return
		}
		mem = &member{VIP: vip}
		n.Members[key.String()] = mem
	}
	mem.Name = name
	s.save()

	if old := s.clients[key]; old != nil && old.network != n.Name {
		s.drop(old)
	}
	c := s.clients[key]
	if c == nil {
		c = &client{key: key}
		s.clients[key] = c
	}
	c.network = n.Name
	c.local = m.Local
	c.lastSeen = now
	c.lastSeq = m.Seq
	s.setAddr(c, from)
	s.bump(n.Name)
	s.log.Info("joined", "network", n.Name, "name", name, "vip", mem.VIP, "from", from)

	s.send(from, key, proto.Msg{T: proto.MsgWelcome, VIP: mem.VIP, Prefix: VIPPrefix, Public: from.String()})
	s.broadcastPeers(n.Name)
}

func (s *Server) handleRelay(pkt []byte, from netip.AddrPort) {
	dst, payload, err := proto.ParseRelay(pkt)
	if err != nil {
		return
	}
	s.mu.Lock()
	srcKey, ok := s.byAddr[from]
	src := s.clients[srcKey]
	d := s.clients[dst]
	if !ok || src == nil || d == nil || d.network != src.network {
		s.mu.Unlock()
		return
	}
	to := d.addr
	s.relayed++
	s.mu.Unlock()
	s.conn.WriteToUDPAddrPort(proto.Relay(srcKey, payload), to)
}

// setAddr updates a client's public address and the reverse index.
func (s *Server) setAddr(c *client, addr netip.AddrPort) {
	if c.addr.IsValid() && s.byAddr[c.addr] == c.key {
		delete(s.byAddr, c.addr)
	}
	if other, ok := s.byAddr[addr]; ok && other != c.key {
		if oc := s.clients[other]; oc != nil {
			oc.addr = netip.AddrPort{}
		}
	}
	c.addr = addr
	s.byAddr[addr] = c.key
}

func (s *Server) drop(c *client) {
	delete(s.clients, c.key)
	if s.byAddr[c.addr] == c.key {
		delete(s.byAddr, c.addr)
	}
	s.bump(c.network)
	s.broadcastPeers(c.network)
	s.log.Info("left", "network", c.network, "key", c.key.String()[:8])
}

func (s *Server) bump(name string) {
	if n := s.state.Networks[name]; n != nil {
		n.version++
	}
}

func (s *Server) peersMsg(name string) proto.Msg {
	n := s.state.Networks[name]
	m := proto.Msg{T: proto.MsgPeers, Version: n.version}
	for ks, mem := range n.Members {
		k, err := proto.ParseKey(ks)
		if err != nil {
			continue
		}
		p := proto.PeerInfo{Key: k, Name: mem.Name, VIP: mem.VIP}
		if c := s.clients[k]; c != nil && c.network == name && c.addr.IsValid() {
			p.Online = true
			if a := c.addr.Addr(); (a.IsLoopback() || a.IsPrivate()) && s.publicIP.IsValid() {
				p.Endpoints = append(p.Endpoints, netip.AddrPortFrom(s.publicIP, c.addr.Port()).String())
			}
			p.Endpoints = append(p.Endpoints, c.addr.String())
			p.Endpoints = append(p.Endpoints, c.local...)
		}
		m.Peers = append(m.Peers, p)
	}
	sort.Slice(m.Peers, func(i, j int) bool { return m.Peers[i].VIP < m.Peers[j].VIP })
	return m
}

func (s *Server) sendPeers(c *client) {
	m := s.peersMsg(c.network)
	m.Public = c.addr.String()
	s.send(c.addr, c.key, m)
}

func (s *Server) broadcastPeers(name string) {
	if s.state.Networks[name] == nil {
		return
	}
	for _, c := range s.clients {
		if c.network == name && c.addr.IsValid() {
			s.sendPeers(c)
		}
	}
}

func (s *Server) janitor(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		now := s.now()
		for _, c := range s.clients {
			if now.Sub(c.lastSeen) > OfflineAfter {
				s.drop(c)
			}
		}
		for a, t := range s.lastJoin {
			if now.Sub(t) > time.Minute {
				delete(s.lastJoin, a)
			}
		}
		s.mu.Unlock()
	}
}

// resolvePublic keeps publicIP current (PublicHost may be a dynamic DNS name).
func (s *Server) resolvePublic(ctx context.Context) {
	if s.cfg.PublicHost == "" {
		return
	}
	for {
		var ip netip.Addr
		if a, err := netip.ParseAddr(s.cfg.PublicHost); err == nil {
			ip = a
		} else if ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", s.cfg.PublicHost); err == nil && len(ips) > 0 {
			ip = ips[0]
		} else if err != nil && ctx.Err() == nil {
			s.log.Warn("resolve public host", "host", s.cfg.PublicHost, "err", err)
		}
		if ip.IsValid() {
			s.mu.Lock()
			if s.publicIP != ip.Unmap() {
				s.publicIP = ip.Unmap()
				for name := range s.state.Networks {
					s.bump(name)
					s.broadcastPeers(name)
				}
			}
			s.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

func (s *Server) freeIndex() int {
	used := map[int]bool{}
	for _, n := range s.state.Networks {
		used[n.Index] = true
	}
	for i := 1; i <= maxNetworks; i++ {
		if !used[i] {
			return i
		}
	}
	return 0
}

func (s *Server) freeVIP(n *network) string {
	used := map[string]bool{}
	for _, m := range n.Members {
		used[m.VIP] = true
	}
	for h := 2; h <= maxMembers+1 && h < 255; h++ {
		ip := fmt.Sprintf("10.66.%d.%d", n.Index, h)
		if !used[ip] {
			return ip
		}
	}
	return ""
}

func hashPassword(pw string, salt []byte) []byte {
	return argon2.IDKey([]byte(pw), salt, 2, 19*1024, 1, 32)
}

func (s *Server) load() error {
	s.state.Networks = map[string]*network{}
	if s.cfg.StatePath != "" {
		data, err := os.ReadFile(s.cfg.StatePath)
		switch {
		case err == nil:
			if err := json.Unmarshal(data, &s.state); err != nil {
				return fmt.Errorf("read %s: %w", s.cfg.StatePath, err)
			}
			if s.state.Networks == nil {
				s.state.Networks = map[string]*network{}
			}
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	if s.state.PrivateKey.IsZero() {
		k, err := proto.GeneratePrivateKey()
		if err != nil {
			return err
		}
		s.state.PrivateKey = k
		s.save()
	}
	return nil
}

// save writes state atomically; callers hold s.mu (or are in New).
func (s *Server) save() {
	if s.cfg.StatePath == "" {
		return
	}
	data, err := json.MarshalIndent(&s.state, "", "  ")
	if err != nil {
		s.log.Error("encode state", "err", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.StatePath), 0o700); err != nil {
		s.log.Error("save state", "err", err)
		return
	}
	tmp := s.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		s.log.Error("save state", "err", err)
		return
	}
	if err := os.Rename(tmp, s.cfg.StatePath); err != nil {
		s.log.Error("save state", "err", err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

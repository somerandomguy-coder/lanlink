package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lanlink/internal/client"
	"lanlink/internal/proto"
	"lanlink/internal/server"
	"lanlink/internal/upnp"
)

// Manager owns the running client and (optionally) the built-in server.
type Manager struct {
	dir string
	log *slog.Logger

	mu        sync.Mutex
	cfg       Config
	cl        *client.Client
	clCancel  context.CancelFunc
	clDone    chan struct{}
	clErr     string
	srv       *server.Server
	srvCancel context.CancelFunc
	srvErr    string

	hostStarting bool
	hostPublic   string        // public address in the invite (configured or from the router)
	ports        []PortStatus  // router forwarding state per host port
	upnpNote     string        // shown above the port list
	upnpDone     chan struct{} // closed when keepPorts has removed its forwards
}

// NewManager loads settings from dir.
func NewManager(dir string, log *slog.Logger) (*Manager, error) {
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	return &Manager{dir: dir, log: log, cfg: cfg}, nil
}

// Settings is the editable part of Config shown in the UI (no private key).
type Settings struct {
	Name     string     `json:"name"`
	Invite   string     `json:"invite"`
	Network  string     `json:"network"`
	Password string     `json:"password"`
	Host     HostConfig `json:"host"`
}

// Settings returns the current settings.
func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Settings{Name: m.cfg.Name, Invite: m.cfg.Invite, Network: m.cfg.Network, Password: m.cfg.Password, Host: m.cfg.Host}
}

// UpdateSettings validates and saves settings.
func (m *Manager) UpdateSettings(s Settings) error {
	s.Name = strings.TrimSpace(s.Name)
	s.Network = strings.TrimSpace(s.Network)
	s.Invite = strings.TrimSpace(s.Invite)
	s.Host.PublicHost = strings.TrimSpace(s.Host.PublicHost)
	if len(s.Name) > 32 {
		return errors.New("name must be 32 characters or fewer")
	}
	if len(s.Network) > 64 {
		return errors.New("network name must be 64 characters or fewer")
	}
	if s.Invite != "" {
		if _, err := proto.ParseInvite(s.Invite); err != nil {
			return err
		}
	}
	if s.Host.Port == 0 {
		s.Host.Port = server.DefaultPort
	}
	if s.Host.Port < 1 || s.Host.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Name, m.cfg.Invite, m.cfg.Network, m.cfg.Password, m.cfg.Host = s.Name, s.Invite, s.Network, s.Password, s.Host
	return SaveConfig(m.dir, m.cfg)
}

// StartHost starts the built-in server and asks the router (UPnP) to forward
// its ports. If no public address is configured, the router's is used.
func (m *Manager) StartHost() error {
	m.mu.Lock()
	if m.srv != nil || m.hostStarting {
		m.mu.Unlock()
		return nil
	}
	m.hostStarting = true
	host := m.cfg.Host
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.hostStarting = false
		m.mu.Unlock()
	}()

	// Router discovery happens without the lock so the UI keeps updating.
	gw, gwErr := upnp.Discover(context.Background())
	if gwErr != nil {
		m.log.Info("upnp: no router", "err", gwErr)
	} else {
		m.log.Info("upnp: router found", "router", gw.RouterIP, "local", gw.LocalIP, "server", gw.Server)
	}
	public := host.PublicHost
	if public == "" {
		if gw == nil {
			return errors.New("couldn't find your public IP automatically (your router didn't answer). Enter it above: search \"what is my IP\"")
		}
		ip, err := gw.ExternalIP(context.Background())
		switch {
		case err != nil:
			return fmt.Errorf("couldn't get your public IP from the router (%v). Enter it above: search \"what is my IP\"", err)
		case isCGNAT(ip):
			return fmt.Errorf("your ISP shares one public IP between customers (CGNAT, router WAN IP %s), so friends can't reach this PC. Ask your ISP for a public IP, or let a friend host", ip)
		case !ip.IsGlobalUnicast() || ip.IsPrivate():
			return fmt.Errorf("your router is behind another router (its internet IP is %s). Enter your public IP above (search \"what is my IP\"), and forward the ports on the main router", ip)
		}
		public = ip.String()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	srv, err := server.New(server.Config{
		Listen:     fmt.Sprintf(":%d", host.Port),
		StatePath:  filepath.Join(m.dir, "server.json"),
		PublicHost: public,
		Logger:     m.log,
	})
	if err != nil {
		m.srvErr = err.Error()
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.srv, m.srvCancel, m.srvErr, m.hostPublic = srv, cancel, "", public
	go func() {
		if err := srv.Serve(ctx); err != nil {
			m.mu.Lock()
			m.srvErr = err.Error()
			m.mu.Unlock()
		}
	}()

	ports := []PortStatus{
		{Proto: "UDP", Port: uint16(srv.LocalAddr().Port()), Purpose: "matchmaker and relay", Required: true},
		{Proto: "UDP", Port: HostClientPort, Purpose: "your own game traffic"},
	}
	if gw == nil {
		for i := range ports {
			ports[i].State, ports[i].Detail = "manual", "forward it on your router"
		}
		m.upnpNote = "Your router didn't answer automatic port opening (UPnP), so forward these ports on your router."
		m.ports = ports
	} else {
		for i := range ports {
			ports[i].State = "opening"
		}
		m.upnpNote = ""
		m.ports = ports
		done := make(chan struct{})
		m.upnpDone = done
		go m.keepPorts(ctx, gw, done)
	}

	m.cfg.Host.Enabled = true
	SaveConfig(m.dir, m.cfg)
	return nil
}

// PortStatus describes one port the host needs reachable.
type PortStatus struct {
	Proto    string `json:"proto"`
	Port     uint16 `json:"port"`
	Purpose  string `json:"purpose"`
	Required bool   `json:"required"`
	State    string `json:"state"` // opening, open, failed, manual
	Detail   string `json:"detail,omitempty"`
}

const upnpLease = time.Hour

// keepPorts maps the host ports on the router, renews them, and removes
// them when hosting stops.
func (m *Manager) keepPorts(ctx context.Context, gw *upnp.Gateway, done chan struct{}) {
	defer close(done)
	m.mu.Lock()
	current := append([]PortStatus(nil), m.ports...) // owned by this goroutine
	m.mu.Unlock()
	mapAll := func() {
		ports := append([]PortStatus(nil), current...)
		for i, p := range ports {
			err := gw.AddPortMapping(ctx, p.Proto, p.Port, "LanLink", upnpLease)
			if ctx.Err() != nil {
				break // stopping; keep what was mapped so it gets removed
			}
			if err != nil {
				ports[i].State, ports[i].Detail = "failed", upnp.Explain(err)+"; forward it on your router"
				m.log.Warn("upnp: map failed", "port", p.Port, "err", err)
			} else {
				if ports[i].State != "open" {
					m.log.Info("upnp: port open", "proto", p.Proto, "port", p.Port, "to", gw.LocalIP)
				}
				ports[i].State, ports[i].Detail = "open", "opened automatically on your router"
			}
		}
		current = ports
		m.mu.Lock()
		if m.upnpDone == done {
			m.ports = append([]PortStatus(nil), ports...)
		}
		m.mu.Unlock()
	}
	mapAll()
	t := time.NewTicker(upnpLease / 3)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			mapAll()
		case <-ctx.Done():
			cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			for _, p := range current {
				if p.State == "open" {
					if err := gw.DeletePortMapping(cctx, p.Proto, p.Port); err != nil {
						m.log.Warn("upnp: unmap failed", "port", p.Port, "err", err)
					}
				}
			}
			cancel()
			return
		}
	}
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func isCGNAT(ip netip.Addr) bool { return cgnat.Contains(ip) }

// StopHost stops the built-in server.
func (m *Manager) StopHost() {
	m.StopHostKeepSetting()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Host.Enabled = false
	SaveConfig(m.dir, m.cfg)
}

// Connect joins the configured network. When hosting, it connects to the
// built-in server directly.
func (m *Manager) Connect() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cl != nil {
		return nil
	}
	cfg := client.Config{
		PrivateKey: m.cfg.PrivateKey,
		Network:    m.cfg.Network,
		Password:   m.cfg.Password,
		Name:       m.cfg.Name,
		Logger:     m.log,
	}
	switch {
	case m.srv != nil:
		cfg.Invite = proto.Invite{
			Addr: net.JoinHostPort("127.0.0.1", fmt.Sprint(m.srv.LocalAddr().Port())),
			Key:  m.srv.PublicKey(),
		}
		cfg.ListenAddr = fmt.Sprintf(":%d", HostClientPort)
	case m.cfg.Invite != "":
		inv, err := proto.ParseInvite(m.cfg.Invite)
		if err != nil {
			return err
		}
		cfg.Invite = inv
	default:
		return errors.New("paste the invite from your host, or start hosting on this PC")
	}
	if cfg.Name == "" {
		return errors.New("enter your name")
	}
	if cfg.Network == "" || cfg.Password == "" {
		return errors.New("enter the network name and password")
	}
	cl, err := client.New(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cl, m.clCancel, m.clDone, m.clErr = cl, cancel, done, ""
	go func() {
		defer close(done)
		err := cl.Run(ctx)
		m.mu.Lock()
		defer m.mu.Unlock()
		if err != nil && !errors.Is(err, context.Canceled) {
			m.clErr = err.Error()
			m.log.Error("connection ended", "err", err)
		}
		if m.cl == cl {
			m.cl = nil
		}
	}()
	return nil
}

// Disconnect leaves the network and removes the adapter.
func (m *Manager) Disconnect() {
	m.mu.Lock()
	cancel, done := m.clCancel, m.clDone
	m.cl = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
}

// Shutdown stops everything.
func (m *Manager) Shutdown() {
	m.Disconnect()
	m.StopHostKeepSetting()
}

// StopHostKeepSetting stops the server without forgetting it was enabled,
// so it starts again next launch. It waits briefly for the router forwards
// to be removed.
func (m *Manager) StopHostKeepSetting() {
	m.mu.Lock()
	done := m.upnpDone
	if m.srv != nil {
		m.srvCancel()
		m.srv.Close()
		m.srv = nil
	}
	m.upnpDone, m.ports, m.upnpNote, m.hostPublic = nil, nil, "", ""
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(4 * time.Second):
		}
	}
}

// AutoStart restores hosting from the last session.
func (m *Manager) AutoStart() {
	m.mu.Lock()
	host := m.cfg.Host.Enabled
	m.mu.Unlock()
	if host {
		if err := m.StartHost(); err != nil {
			m.log.Warn("could not restart hosting", "err", err)
		}
	}
}

// AppStatus is what the UI polls.
type AppStatus struct {
	Connected bool           `json:"connected"`
	Client    *client.Status `json:"client,omitempty"`
	Error     string         `json:"error,omitempty"`
	Settings  Settings       `json:"settings"`
	Host      HostStatus     `json:"host"`
	PublicKey string         `json:"public_key"`
}

// HostStatus describes the built-in server.
type HostStatus struct {
	Running bool          `json:"running"`
	Invite  string        `json:"invite,omitempty"`
	Error   string        `json:"error,omitempty"`
	Stats   *server.Stats `json:"stats,omitempty"`
	Public  string        `json:"public,omitempty"`
	Auto    bool          `json:"auto_public,omitempty"` // public address came from the router
	Ports   []PortStatus  `json:"ports,omitempty"`
	Note    string        `json:"note,omitempty"`
}

// Status returns a snapshot for the UI.
func (m *Manager) Status() AppStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := AppStatus{
		Error:     m.clErr,
		Settings:  Settings{Name: m.cfg.Name, Invite: m.cfg.Invite, Network: m.cfg.Network, Password: m.cfg.Password, Host: m.cfg.Host},
		PublicKey: proto.PublicKey(m.cfg.PrivateKey).String(),
	}
	if m.cl != nil {
		s := m.cl.Status()
		st.Client = &s
		st.Connected = true
	}
	st.Host.Error = m.srvErr
	if m.srv != nil {
		stats := m.srv.Stats()
		st.Host.Running = true
		st.Host.Stats = &stats
		st.Host.Invite = m.srv.Invite(m.hostPublic).String()
		st.Host.Public = m.hostPublic
		st.Host.Auto = m.cfg.Host.PublicHost == ""
		st.Host.Ports = append([]PortStatus(nil), m.ports...)
		st.Host.Note = m.upnpNote
	}
	return st
}

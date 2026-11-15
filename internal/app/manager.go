package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lanlink/internal/client"
	"lanlink/internal/proto"
	"lanlink/internal/server"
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

// StartHost starts the built-in server.
func (m *Manager) StartHost() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srv != nil {
		return nil
	}
	if m.cfg.Host.PublicHost == "" {
		return errors.New("enter your public IP address or DDNS name first")
	}
	srv, err := server.New(server.Config{
		Listen:     fmt.Sprintf(":%d", m.cfg.Host.Port),
		StatePath:  filepath.Join(m.dir, "server.json"),
		PublicHost: m.cfg.Host.PublicHost,
		Logger:     m.log,
	})
	if err != nil {
		m.srvErr = err.Error()
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.srv, m.srvCancel, m.srvErr = srv, cancel, ""
	go func() {
		if err := srv.Serve(ctx); err != nil {
			m.mu.Lock()
			m.srvErr = err.Error()
			m.mu.Unlock()
		}
	}()
	m.cfg.Host.Enabled = true
	SaveConfig(m.dir, m.cfg)
	return nil
}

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
// so it starts again next launch.
func (m *Manager) StopHostKeepSetting() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.srv != nil {
		m.srvCancel()
		m.srv.Close()
		m.srv = nil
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
	Ports   []string      `json:"ports,omitempty"`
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
		st.Host.Invite = m.srv.Invite(m.cfg.Host.PublicHost).String()
		st.Host.Ports = []string{
			fmt.Sprintf("UDP %d (matchmaker and relay, required)", m.srv.LocalAddr().Port()),
			fmt.Sprintf("UDP %d (your own game traffic, recommended)", HostClientPort),
		}
	}
	return st
}

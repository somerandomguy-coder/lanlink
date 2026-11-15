// Package app is the desktop application: saved settings, the connection and
// hosting manager, and the local web UI.
package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"lanlink/internal/proto"
	"lanlink/internal/server"
)

const (
	// UIPort serves the local UI (127.0.0.1 only).
	UIPort = 51902
	// HostClientPort is the fixed UDP port the host's own client uses, so it
	// can be port-forwarded next to the server port for guaranteed direct
	// connections to the host.
	HostClientPort = 51901
)

// Config is everything the app remembers between runs.
type Config struct {
	PrivateKey proto.Key `json:"private_key"`
	Name       string    `json:"name"`
	Invite     string    `json:"invite"`
	Network    string    `json:"network"`
	Password   string    `json:"password"`

	Host HostConfig `json:"host"`
}

// HostConfig controls the built-in server.
type HostConfig struct {
	Enabled    bool   `json:"enabled"`
	PublicHost string `json:"public_host"` // the host's public IP or DDNS name
	Port       int    `json:"port"`
}

// Dir is where settings and server state live.
// LANLINK_DIR overrides it (handy for running two copies while testing).
func Dir() (string, error) {
	if d := os.Getenv("LANLINK_DIR"); d != "" {
		return d, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "LanLink"), nil
}

func configPath(dir string) string { return filepath.Join(dir, "config.json") }

// LoadConfig reads the config, creating keys and defaults on first run.
func LoadConfig(dir string) (Config, error) {
	var c Config
	data, err := os.ReadFile(configPath(dir))
	if err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			return c, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	if c.PrivateKey.IsZero() {
		if c.PrivateKey, err = proto.GeneratePrivateKey(); err != nil {
			return c, err
		}
	}
	if c.Name == "" {
		if h, err := os.Hostname(); err == nil {
			c.Name = h
		}
	}
	if c.Host.Port == 0 {
		c.Host.Port = server.DefaultPort
	}
	return c, SaveConfig(dir, c)
}

// SaveConfig writes the config with owner-only permissions.
func SaveConfig(dir string, c Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := configPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath(dir))
}

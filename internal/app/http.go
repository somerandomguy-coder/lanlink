package app

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

// UI serves the app's interface on 127.0.0.1. API calls must carry a random
// per-install token, and the Host header must be the loopback address, so
// web pages in the user's browser cannot drive the app (CSRF / DNS rebinding).
type UI struct {
	m     *Manager
	token string
	srv   *http.Server
	quit  chan struct{}
}

// TokenPath stores the UI token so a second launch can open the window.
func TokenPath(dir string) string { return filepath.Join(dir, "ui-token") }

// URL is the address to open in the app window.
func URL(token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/#t=%s", UIPort, token)
}

// NewUI prepares the UI server and writes a fresh token.
func NewUI(m *Manager) (*UI, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	u := &UI{m: m, token: hex.EncodeToString(b), quit: make(chan struct{})}
	if err := os.WriteFile(TokenPath(m.dir), []byte(u.token), 0o600); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(static)))
	mux.HandleFunc("GET /api/status", u.api(func(*http.Request) (any, error) { return m.Status(), nil }))
	mux.HandleFunc("POST /api/settings", u.api(func(r *http.Request) (any, error) {
		var s Settings
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			return nil, err
		}
		return nil, m.UpdateSettings(s)
	}))
	mux.HandleFunc("POST /api/connect", u.api(func(*http.Request) (any, error) { return nil, m.Connect() }))
	mux.HandleFunc("POST /api/disconnect", u.api(func(*http.Request) (any, error) { m.Disconnect(); return nil, nil }))
	mux.HandleFunc("POST /api/host/start", u.api(func(*http.Request) (any, error) { return nil, m.StartHost() }))
	mux.HandleFunc("POST /api/host/stop", u.api(func(*http.Request) (any, error) { m.StopHost(); return nil, nil }))
	mux.HandleFunc("POST /api/quit", u.api(func(*http.Request) (any, error) {
		go func() { time.Sleep(200 * time.Millisecond); close(u.quit) }()
		return nil, nil
	}))
	u.srv = &http.Server{Handler: u.guard(mux), ReadHeaderTimeout: 5 * time.Second}
	return u, nil
}

// Token is the API token.
func (u *UI) Token() string { return u.token }

// Quit is closed when the user presses Quit.
func (u *UI) Quit() <-chan struct{} { return u.quit }

// Listen binds the UI port; it fails if another instance is running.
func (u *UI) Listen() (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", UIPort))
}

// Serve serves until Shutdown.
func (u *UI) Serve(ln net.Listener) error {
	err := u.srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops the HTTP server.
func (u *UI) Shutdown(ctx context.Context) error { return u.srv.Shutdown(ctx) }

func (u *UI) guard(next http.Handler) http.Handler {
	allowed := map[string]bool{
		fmt.Sprintf("127.0.0.1:%d", UIPort): true,
		fmt.Sprintf("localhost:%d", UIPort): true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed[r.Host] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			got := r.Header.Get("X-LanLink-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(u.token)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (u *UI) api(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		v, err := fn(r)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if v == nil {
			v = map[string]bool{"ok": true}
		}
		json.NewEncoder(w).Encode(v)
	}
}

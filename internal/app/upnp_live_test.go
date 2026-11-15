//go:build live

// Manual test against the real home router (it briefly opens and closes
// ports on it):
//
//	go test -tags live -run TestLiveHostUPnP -v ./internal/app/
package app

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"lanlink/internal/upnp"
)

func TestLiveHostUPnP(t *testing.T) {
	dir := t.TempDir()
	m, err := NewManager(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateSettings(Settings{Name: "live", Host: HostConfig{Port: 52900}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	gw, err := upnp.Discover(ctx)
	if err != nil {
		t.Skipf("no UPnP router: %v", err)
	}
	t.Logf("router %s (%s), this PC %s", gw.RouterIP, gw.Server, gw.LocalIP)

	start := time.Now()
	if err := m.StartHost(); err != nil {
		t.Fatalf("StartHost: %v", err)
	}
	t.Logf("StartHost took %v", time.Since(start).Round(time.Millisecond))

	var st AppStatus
	for i := 0; i < 20; i++ {
		st = m.Status()
		opening := false
		for _, p := range st.Host.Ports {
			opening = opening || p.State == "opening"
		}
		if !opening {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Logf("public %s (auto=%v), invite %s", st.Host.Public, st.Host.Auto, st.Host.Invite)
	for _, p := range st.Host.Ports {
		t.Logf("  %s %d: %s %s", p.Proto, p.Port, p.State, p.Detail)
		if p.State != "open" {
			t.Errorf("port %d not open", p.Port)
		}
		got, err := gw.Mapping(ctx, p.Proto, p.Port)
		t.Logf("    router says: %q %v", got, err)
		if want := gw.LocalIP.String() + ":" + strconv.Itoa(int(p.Port)); got != want {
			t.Errorf("router forwards %d to %q, want %q", p.Port, got, want)
		}
	}

	m.StopHost()
	for _, p := range st.Host.Ports {
		got, err := gw.Mapping(ctx, p.Proto, p.Port)
		t.Logf("after stop, router %s %d: %q %v", p.Proto, p.Port, got, err)
		if got != "" {
			t.Errorf("forward for %d left behind", p.Port)
		}
	}
}

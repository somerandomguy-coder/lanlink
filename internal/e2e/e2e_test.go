// Package e2e runs a real server and several clients in one process. Each
// client uses wireguard-go's netstack (a userspace TCP/IP stack) instead of a
// real adapter, so the test needs no admin rights and works on any OS.
package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"lanlink/internal/client"
	"lanlink/internal/proto"
	"lanlink/internal/server"
)

type node struct {
	c   *client.Client
	net *netstack.Net
	vip netip.Addr
}

func logger(t *testing.T) *slog.Logger {
	level := slog.LevelWarn
	if os.Getenv("LANLINK_TEST_DEBUG") != "" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func startServer(t *testing.T, ctx context.Context) (*server.Server, proto.Invite) {
	t.Helper()
	srv, err := server.New(server.Config{Listen: "127.0.0.1:0", Logger: logger(t)})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ctx)
	return srv, srv.Invite("127.0.0.1")
}

func startNode(t *testing.T, ctx context.Context, inv proto.Invite, name, password string, relayOnly bool) *node {
	t.Helper()
	priv, _ := proto.GeneratePrivateKey()
	n := &node{}
	ready := make(chan struct{})
	c, err := client.New(client.Config{
		Invite: inv, PrivateKey: priv, Network: "squad", Password: password, Name: name,
		ListenAddr:     "127.0.0.1:0",
		LocalEndpoints: func(int) []string { return nil },
		DisableDirect:  relayOnly,
		Logger:         logger(t),
		MakeTUN: func(addr netip.Prefix, mtu int) (tun.Device, error) {
			dev, tnet, err := netstack.CreateNetTUN([]netip.Addr{addr.Addr()}, nil, mtu)
			n.net, n.vip = tnet, addr.Addr()
			close(ready)
			return dev, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.c = c
	errc := make(chan error, 1)
	go func() { errc <- c.Run(ctx) }()
	select {
	case <-ready:
	case err := <-errc:
		t.Fatalf("%s: %v", name, err)
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: timed out joining", name)
	}
	return n
}

// waitPath waits until a sees b on the given path ("direct" or "relay").
func waitPath(t *testing.T, a, b *node, path string) client.PeerStatus {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last client.Status
	for time.Now().Before(deadline) {
		last = a.c.Status()
		for _, p := range last.Peers {
			if p.VIP == b.vip.String() && p.Path == path {
				return p
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s never saw %s via %s; status: %+v", a.c.Status().Name, b.vip, path, last)
	return client.PeerStatus{}
}

// echo checks a TCP round trip from a to b over the tunnel.
func echo(t *testing.T, a, b *node, port uint16) {
	t.Helper()
	ln, err := b.net.ListenTCPAddrPort(netip.AddrPortFrom(b.vip, port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(conn, conn)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var conn io.ReadWriteCloser
	for {
		c, err := a.net.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(b.vip, port))
		if err == nil {
			conn = c
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("dial %s: %v", b.vip, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	defer conn.Close()
	msg := []byte(fmt.Sprintf("hello from %s", a.vip))
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(msg) {
		t.Fatalf("echo mismatch: %q", got)
	}
}

func TestDirectMesh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, inv := startServer(t, ctx)
	syd := startNode(t, ctx, inv, "sydney", "pw", false)
	mel := startNode(t, ctx, inv, "melbourne", "pw", false)
	vn := startNode(t, ctx, inv, "vietnam", "pw", false)

	if syd.vip == mel.vip || mel.vip == vn.vip {
		t.Fatalf("duplicate IPs: %v %v %v", syd.vip, mel.vip, vn.vip)
	}
	pairs := [][2]*node{{syd, mel}, {mel, vn}, {vn, syd}}
	for _, p := range pairs {
		ps := waitPath(t, p[0], p[1], "direct")
		if ps.RTTms <= 0 {
			t.Errorf("no RTT measured: %+v", ps)
		}
	}
	before := srv.Stats().Relayed
	var wg sync.WaitGroup
	for i, p := range pairs {
		wg.Add(1)
		go func() { defer wg.Done(); echo(t, p[0], p[1], uint16(7000+i)) }()
	}
	wg.Wait()
	// Only a few relay probes may pass the server; game traffic must not.
	if relayed := srv.Stats().Relayed - before; relayed > 30 {
		t.Errorf("direct mesh pushed %d packets through the relay", relayed)
	}
}

func TestRelayFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, inv := startServer(t, ctx)
	a := startNode(t, ctx, inv, "sydney", "pw", false)
	b := startNode(t, ctx, inv, "vietnam-cgnat", "pw", true) // cannot be reached directly

	waitPath(t, a, b, "relay")
	waitPath(t, b, a, "relay")
	echo(t, a, b, 7100)
	echo(t, b, a, 7101)
	if srv.Stats().Relayed == 0 {
		t.Fatal("expected relayed packets")
	}
}

func TestWrongPassword(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, inv := startServer(t, ctx)
	startNode(t, ctx, inv, "owner", "right", false)

	priv, _ := proto.GeneratePrivateKey()
	c, _ := client.New(client.Config{
		Invite: inv, PrivateKey: priv, Network: "squad", Password: "wrong", Name: "intruder",
		ListenAddr: "127.0.0.1:0", LocalEndpoints: func(int) []string { return nil }, Logger: logger(t),
	})
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	defer rcancel()
	err := c.Run(rctx)
	if err == nil || err.Error() != "server: wrong password" {
		t.Fatalf("expected wrong password error, got %v", err)
	}
}

func TestStableIPAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	priv, _ := proto.GeneratePrivateKey()
	var first netip.Addr
	for round := 0; round < 2; round++ {
		ctx, cancel := context.WithCancel(context.Background())
		srv, err := server.New(server.Config{Listen: "127.0.0.1:0", StatePath: dir + "/server.json", Logger: logger(t)})
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(ctx)
		var got netip.Addr
		ready := make(chan struct{})
		c, _ := client.New(client.Config{
			Invite: srv.Invite("127.0.0.1"), PrivateKey: priv, Network: "squad", Password: "pw", Name: "me",
			ListenAddr: "127.0.0.1:0", LocalEndpoints: func(int) []string { return nil }, Logger: logger(t),
			MakeTUN: func(addr netip.Prefix, mtu int) (tun.Device, error) {
				got = addr.Addr()
				dev, _, err := netstack.CreateNetTUN([]netip.Addr{got}, nil, mtu)
				close(ready)
				return dev, err
			},
		})
		go c.Run(ctx)
		select {
		case <-ready:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out")
		}
		if round == 0 {
			first = got
		} else if got != first {
			t.Fatalf("IP changed across restart: %v -> %v", first, got)
		}
		cancel()
		srv.Close()
		time.Sleep(200 * time.Millisecond)
	}
}

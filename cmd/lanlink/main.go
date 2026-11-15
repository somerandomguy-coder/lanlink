// Command lanlink is a self-hosted peer-to-peer VPN for gaming with friends.
//
//	lanlink                 open the app (default)
//	lanlink server ...      run only the matchmaker/relay (headless)
//	lanlink connect ...     join a network from the terminal (headless)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"lanlink/internal/app"
	"lanlink/internal/client"
	"lanlink/internal/proto"
	"lanlink/internal/server"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "", "app":
		err = runApp(args)
	case "server":
		err = runServer(args)
	case "connect":
		err = runConnect(args)
	case "version":
		fmt.Println("lanlink", version)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "lanlink:", err)
		if runtime.GOOS == "windows" && cmd == "" {
			time.Sleep(5 * time.Second) // keep the console readable when double-clicked
		}
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `LanLink - peer-to-peer virtual LAN for gaming

Usage:
  lanlink                     open the app
  lanlink server [flags]      run the matchmaker/relay only
  lanlink connect [flags]     join a network from the terminal
  lanlink version

Run "lanlink <command> -h" for flags.
`)
}

func newLogger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func runApp(args []string) error {
	fs := flag.NewFlagSet("lanlink", flag.ExitOnError)
	noWindow := fs.Bool("no-window", false, "don't open the app window")
	verbose := fs.Bool("v", false, "verbose logging")
	fs.Parse(args)

	if runtime.GOOS == "windows" && !app.IsElevated() && os.Getenv("LANLINK_NO_ELEVATE") == "" {
		// Creating the virtual adapter needs Administrator rights.
		return app.RelaunchElevated(strings.Join(args, " "))
	}

	dir, err := app.Dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	log := newLogger(*verbose)
	if f, err := os.OpenFile(filepath.Join(dir, "lanlink.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		defer f.Close()
		log = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	slog.SetDefault(log)

	m, err := app.NewManager(dir, log)
	if err != nil {
		return err
	}
	ui, err := app.NewUI(m)
	if err != nil {
		return err
	}
	ln, err := ui.Listen()
	if err != nil {
		// Probably already running: just show its window.
		if tok, rerr := os.ReadFile(app.TokenPath(dir)); rerr == nil && !*noWindow {
			return app.OpenWindow(app.URL(strings.TrimSpace(string(tok))))
		}
		return fmt.Errorf("UI port %d is busy: %w", app.UIPort, err)
	}
	// NewUI rewrote the token file; it is valid now that we own the port.
	m.AutoStart()
	if m.Settings().Network != "" {
		if err := m.Connect(); err != nil {
			log.Warn("auto-connect", "err", err)
		}
	}
	url := app.URL(ui.Token())
	fmt.Println("LanLink is running. Open:", url)
	if !*noWindow {
		if err := app.OpenWindow(url); err != nil {
			fmt.Println("Could not open a window:", err)
		}
	}

	ctx, stop := signalContext()
	defer stop()
	go ui.Serve(ln)
	select {
	case <-ctx.Done():
	case <-ui.Quit():
	}
	m.Shutdown()
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return ui.Shutdown(sctx)
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	port := fs.Int("port", server.DefaultPort, "UDP port")
	public := fs.String("public-host", "", "your public IP or DDNS name (for the invite)")
	state := fs.String("state", "", "state file (default: <config dir>/LanLink/server.json)")
	verbose := fs.Bool("v", false, "verbose logging")
	fs.Parse(args)
	if *state == "" {
		dir, err := app.Dir()
		if err != nil {
			return err
		}
		*state = filepath.Join(dir, "server.json")
	}
	srv, err := server.New(server.Config{
		Listen: fmt.Sprintf(":%d", *port), StatePath: *state, PublicHost: *public, Logger: newLogger(*verbose),
	})
	if err != nil {
		return err
	}
	host := *public
	if host == "" {
		host = "<your-public-ip>"
	}
	fmt.Println("Invite for your friends:", srv.Invite(host))
	ctx, stop := signalContext()
	defer stop()
	return srv.Serve(ctx)
}

func runConnect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	invite := fs.String("invite", "", "invite from the host (lanlink://host:port/key)")
	network := fs.String("network", "", "network name")
	password := fs.String("password", "", "network password (or LANLINK_PASSWORD)")
	name := fs.String("name", "", "your display name")
	port := fs.Int("port", 0, "local UDP port (0 = any)")
	verbose := fs.Bool("v", false, "verbose logging")
	fs.Parse(args)

	dir, err := app.Dir()
	if err != nil {
		return err
	}
	cfg, err := app.LoadConfig(dir)
	if err != nil {
		return err
	}
	pick := func(flagVal, saved string) string {
		if flagVal != "" {
			return flagVal
		}
		return saved
	}
	pw := pick(*password, os.Getenv("LANLINK_PASSWORD"))
	cfg.Invite, cfg.Network, cfg.Password, cfg.Name = pick(*invite, cfg.Invite), pick(*network, cfg.Network), pick(pw, cfg.Password), pick(*name, cfg.Name)
	if err := app.SaveConfig(dir, cfg); err != nil {
		return err
	}
	inv, err := proto.ParseInvite(cfg.Invite)
	if err != nil {
		return errors.New("missing or invalid -invite")
	}
	c, err := client.New(client.Config{
		Invite: inv, PrivateKey: cfg.PrivateKey, Network: cfg.Network, Password: cfg.Password, Name: cfg.Name,
		ListenAddr: fmt.Sprintf(":%d", *port), Logger: newLogger(*verbose),
	})
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s := c.Status()
				fmt.Printf("[%s] you: %s (%s)\n", s.State, s.VIP, s.Name)
				for _, p := range s.Peers {
					fmt.Printf("    %-16s %-14s %-10s %6.1f ms\n", p.Name, p.VIP, p.Path, p.RTTms)
				}
			}
		}
	}()
	return c.Run(ctx)
}

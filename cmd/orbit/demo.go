package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-x/clock"
)

// Demo credentials are for the offline demo instance only (also used by the
// end-to-end tests). They are documented in docs/guides/demo.md.
const (
	demoUser     = "demo"
	demoPassword = "orbit-demo-password"
)

func init() { extraCommands["demo"] = cmdDemo }

// demoListenIsLoopback reports whether the listen address is a loopback host,
// the only place OAuth is allowed over plain http.
func demoListenIsLoopback(listen string) bool {
	h, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.IsLoopback()
}

// cmdDemo serves an offline instance with a seeded administrator and sample
// data. It never contacts external services.
func cmdDemo(args []string, _, stderr io.Writer) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:8080", "listen address")
	dataDir := fs.String("data-dir", ".data-demo", "data directory (created if missing)")
	clockAt := fs.String("clock", "", "freeze the clock at this RFC 3339 time (deterministic screenshots and tests)")
	seed := fs.String("seed", "auto", "sample data: rich (items, views, pictures, a bot and Pulse rules, dated relative to the clock), "+
		"none (only the demo user), or auto: rich unless --clock is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *seed {
	case "auto":
		// The end-to-end tests run with a frozen clock and seed their own data.
		*seed = "rich"
		if *clockAt != "" {
			*seed = "none"
		}
	case "rich", "none":
	default:
		return fmt.Errorf("--seed must be rich, none or auto")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	cfg := config.Defaults()
	cfg.HTTP.Listen = *listen
	cfg.HTTP.ManagementListen = ""
	cfg.HTTP.PublicURL = "http://" + *listen
	cfg.Auth.CookieSecure = false
	// OAuth for MCP apps may run over plain http only on a loopback address.
	cfg.MCP.OAuth.Enabled = demoListenIsLoopback(*listen)
	cfg.Database.Path = filepath.Join(*dataDir, "orbit.db")
	cfg.Storage.Path = filepath.Join(*dataDir, "blobs")
	cfg.Log.Format = "text"
	if err := cfg.Validate(); err != nil {
		return err
	}
	log := obs.NewLogger(stderr, obs.ParseLevel("info"), "text")
	var clk clock.Clock = clock.Real{}
	if *clockAt != "" {
		t, err := time.Parse(time.RFC3339, *clockAt)
		if err != nil {
			return fmt.Errorf("--clock: %w", err)
		}
		clk = clock.Frozen{At: t}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := app.New(ctx, cfg, app.Options{Version: version, Log: log, Clock: clk})
	if err != nil {
		return err
	}
	defer a.Close()
	sys := audit.WithVia(auth.WithPrincipal(ctx, auth.System), "cli")
	has, err := a.Auth.HasUsers(sys)
	if err != nil {
		return err
	}
	if !has {
		if _, err := a.Auth.CreateUser(sys, auth.CreateUserInput{Username: demoUser, DisplayName: "Demo", Role: auth.RoleAdmin, Password: demoPassword}); err != nil {
			return err
		}
	}
	if *seed == "rich" {
		if err := seedDemo(sys, a, demoUser); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("seed demo data: %w", err)
		}
	}
	log.Info("demo.ready", "url", cfg.HTTP.PublicURL, "username", demoUser, "password", "see docs/guides/demo.md")
	return a.Run(ctx)
}

// Package app is Orbit's composition root: it opens storage, wires services,
// builds HTTP handlers and runs listeners and background jobs.
package app

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/mcp"
	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/webui"
	"github.com/aurimasniekis/go-orbit/migrations"
	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/health"
	"github.com/aurimasniekis/go-x/httpmw"
	"github.com/aurimasniekis/go-x/httpserver"
	"github.com/aurimasniekis/go-x/sqlitedb"
)

// Options configure New.
type Options struct {
	Version string
	Log     *slog.Logger
	Clock   clock.Clock
	// BreakGlassAdmin re-enables password sign-in for this administrator
	// while auth.password_login is false (provider outage recovery).
	BreakGlassAdmin string
	// FetchPolicy guards URL fetches made for users (attachment uploads by
	// URL). The zero value allows public destinations only; tests allow
	// loopback through PrivateCIDRs. AllowHTTP is ignored: each feature sets
	// its own (see newOutboundPolicies).
	FetchPolicy netpolicy.Policy
	// OAuthMetadataRootCAs replaces the system roots for OAuth client
	// metadata document fetches (tests serve documents over httptest TLS).
	OAuthMetadataRootCAs *x509.CertPool
	// SQLite adds options for the database handle (tests inject busy commits).
	SQLite []sqlitedb.Option
	// NoUpgrade leaves upgrading an existing database to serve and migrate,
	// for commands that may run beside a server: New refuses one with pending
	// migrations or with secrets to seal and no keys yet, both with
	// store.ErrUpgradeNeeded, and does not re-seal or VACUUM.
	NoUpgrade bool

	// beforeVacuum, if set, runs before a due VACUUM; an error stops the
	// start there (tests only).
	beforeVacuum func() error
}

// App holds the running application.
type App struct {
	Cfg     config.Config
	Log     *slog.Logger
	Metrics *obs.Metrics
	DB      *store.DB
	Clock   clock.Clock
	Version string

	Auth *auth.Service
	Svc  *Services
	API  *api.API
	MCP  *mcp.Server
	// Publisher drains the event outbox (nil when Pulse is disabled).
	Publisher *events.Publisher
	// PulseSink overrides the Pulse connection (tests).
	PulseSink events.Sink

	health *health.Checker
	// box seals the secrets stored in the database.
	box *secretbox.Box
	// beforeVacuum is Options.beforeVacuum.
	beforeVacuum func() error

	// readiness mirrors the checks in health, for pulseStatus.
	readiness []ReadinessCheck
	jobs      []Job
	handler   http.Handler
	outbound  outboundPolicies
	// onShutdown runs when shutdown begins (ends long-lived streams).
	onShutdown []func()
}

// ReadinessCheck reports one dependency. Required checks gate /readyz;
// optional ones are reported but never fail it.
type ReadinessCheck struct {
	Name     string
	Required bool
	Check    func(ctx context.Context) error
}

// New opens the database, applies migrations, loads the keys of the stored
// secrets and wires services.
func New(ctx context.Context, cfg config.Config, o Options) (*App, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	db, err := store.Open(ctx, store.Options{
		Path: cfg.Database.Path, Migrations: migrations.Main(),
		BackupBeforeMigrate: cfg.Database.BackupBeforeMigrate, NoUpgrade: o.NoUpgrade, Log: o.Log, SQLite: o.SQLite,
	})
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, Log: o.Log, Metrics: obs.NewMetrics(o.Version), DB: db, Clock: o.Clock, Version: o.Version, outbound: newOutboundPolicies(o.FetchPolicy, &cfg), beforeVacuum: o.beforeVacuum}
	a.health = health.New(health.WithTimeout(3*time.Second), health.WithLogger(o.Log))
	a.AddReadiness(ReadinessCheck{Name: "database", Required: true, Check: db.Ping})
	if a.box, err = a.openSecrets(ctx, o.NoUpgrade); err != nil {
		db.Close()
		return nil, err
	}
	if err := a.wire(o); err != nil {
		db.Close()
		return nil, err
	}
	a.handler = a.buildHandler()
	a.health.MarkReady()
	a.Metrics.SetReady(true)
	return a, nil
}

// Close ends live streams and releases resources.
func (a *App) Close() error {
	for _, f := range a.onShutdown {
		f()
	}
	return a.DB.Close()
}

// Handler returns the main HTTP handler (API and web UI).
func (a *App) Handler() http.Handler { return a.handler }

func (a *App) buildHandler() http.Handler {
	r := chi.NewRouter()
	root := r
	r.Use(api.RequestID, api.Recoverer(a.Log), api.SecurityHeaders, reqmeta.Middleware(a.trustedProxies()), api.AccessLog(a.Log, a.Metrics))
	if a.Cfg.HTTP.ManagementListen == "" {
		a.mountManagement(r)
	}
	r.Route(api.Prefix, func(r chi.Router) {
		r.Use(httpmw.NoStore(), api.MaxBodyFunc(func(r *http.Request) int64 { return a.Svc.bodyLimit(r, a.Cfg.HTTP.MaxBodyBytes) }), a.Auth.Middleware)
		r.NotFound(func(w http.ResponseWriter, r *http.Request) { api.WriteError(w, r, api.NotFound("endpoint")) })
		r.Get("/version", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"version": a.Version, "api": api.Version})
		})
		a.API = api.New(r, a.Version)
		a.API.Clock = a.Clock.Now
		a.API.Reauth = a.Cfg.Auth.ReauthWindow
		a.API.Errors = func(kind string) { a.Metrics.Errors.WithLabelValues(kind).Inc() }
		a.API.AuditWrite = a.auditTokenWrite
		a.API.Log = a.Log
		RegisterOperations(a.API, a.Svc)
		a.mountBrowserRoutes(r)
		if a.Cfg.MCP.Enabled {
			mo := mcp.Options{Version: a.Version, Summary: a.summary, Metrics: a.Metrics, Now: a.Clock.Now}
			if d, on := a.oauthDiscovery(); on {
				mo.OAuth = &mcp.OAuthOptions{ResourceMetadata: d.resourceMetadataURL(), Scopes: d.scopes}
			}
			srv, err := mcp.New(a.API, mcp.InProcess{Handler: root}, mo)
			if err != nil {
				panic(err) // a programming error in operation metadata
			}
			a.MCP = srv
			r.Handle("/mcp", srv.HTTPHandler(func(r *http.Request) bool { return auth.FromContext(r.Context()).Kind == auth.KindToken }))
		}
	})
	a.mountOAuthRegistration(r)
	a.mountOAuthDiscovery(r)
	a.Svc.AuthAPI.MountOAuthRoutes(r)
	ui := webui.Handler()
	r.Get("/sign-in", func(w http.ResponseWriter, r *http.Request) {
		if a.Svc.AuthAPI.SignInRedirect(w, r) {
			return
		}
		ui.ServeHTTP(w, r)
	})
	r.Handle("/*", ui)
	return r
}

func (a *App) trustedProxies() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range a.Cfg.HTTP.TrustedProxies {
		if pr, err := netip.ParsePrefix(p); err == nil {
			out = append(out, pr)
		}
	}
	return out
}

// warnTrustAllProxies logs a warning when http.trusted_proxies holds a /0
// range: every client is then a trusted proxy and picks its own address with
// X-Forwarded-For. Refusing it would stop servers that start today.
func (a *App) warnTrustAllProxies() {
	for _, p := range a.trustedProxies() {
		if p.Bits() == 0 {
			a.Log.Warn("http.trusted_proxies_any", "range", p.String(),
				"hint", "clients can choose their own address and avoid the sign-in limits; list only your reverse proxies")
		}
	}
}

// auditTokenWrite records each state-changing call made with an API token.
func (a *App) auditTokenWrite(ctx context.Context, op api.Op, err error) {
	e := audit.Entry{Action: "api.write", TargetKind: "operation", TargetID: op.ID, Details: map[string]any{"method": op.Method, "path": op.Path}}
	if err != nil {
		e.Outcome = audit.Failed
		var ae *api.Error
		if errors.As(err, &ae) {
			e.Details["error"] = ae.Code()
			if ae.Status() == http.StatusForbidden || ae.Status() == http.StatusUnauthorized {
				e.Outcome = audit.Denied
			}
		}
	}
	if aerr := audit.Record(ctx, a.DB.W, a.Clock.Now(), e); aerr != nil {
		a.Log.WarnContext(ctx, "audit.write_failed", "err", aerr)
	}
}

// ManagementHandler serves /metrics, /healthz and /readyz. It is
// unauthenticated by design and must only listen on loopback or a private
// interface.
func (a *App) ManagementHandler() http.Handler {
	r := chi.NewRouter()
	r.Use(api.RequestID, api.Recoverer(a.Log), api.AccessLog(a.Log, a.Metrics))
	a.mountManagement(r)
	return r
}

func (a *App) mountManagement(r chi.Router) {
	r.Get("/healthz", a.health.Liveness().ServeHTTP)
	r.Get("/readyz", a.health.Readiness().ServeHTTP)
	r.Handle("/metrics", a.Metrics.Handler())
}

// AddReadiness registers a readiness check. The name is public and unique.
func (a *App) AddReadiness(c ReadinessCheck) {
	a.readiness = append(a.readiness, c)
	a.health.MustAdd(health.Check{Name: c.Name, Required: c.Required, Func: c.Check})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Run serves until ctx is cancelled, then shuts down gracefully: not ready,
// drain HTTP (long-lived streams end as draining starts), stop jobs. The
// caller closes the database.
func (a *App) Run(ctx context.Context) error {
	beginShutdown := sync.OnceFunc(func() {
		a.health.MarkStopping()
		a.Metrics.SetReady(false)
		a.Log.Info("shutdown.start")
	})
	group := &httpserver.Group{ShutdownTimeout: a.Cfg.HTTP.ShutdownTimeout}
	names := []string{"http"}
	servers := []*http.Server{a.server(a.Cfg.HTTP.Listen, a.Handler())}
	if a.Cfg.HTTP.ManagementListen != "" {
		names = append(names, "management")
		servers = append(servers, a.server(a.Cfg.HTTP.ManagementListen, a.ManagementHandler()))
	}
	a.warnTrustAllProxies()
	a.warnOAuthProxies()
	for i, s := range servers {
		// Also when a server fails and the group shuts the others down.
		s.RegisterOnShutdown(beginShutdown)
		for _, f := range a.onShutdown {
			s.RegisterOnShutdown(f)
		}
		group.Add(names[i], s)
	}
	if err := group.Listen(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	for _, name := range names {
		a.Log.Info("http.listen", "addr", group.Addr(name).String())
	}
	bg, stopBG := context.WithCancel(context.WithoutCancel(ctx))
	jobsDone := a.startJobs(bg)

	// The group starts draining only after the app reports not ready.
	serving, stopServing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopServing()
	stop := context.AfterFunc(ctx, func() {
		beginShutdown()
		stopServing()
	})
	defer stop()
	err := group.Run(serving)
	beginShutdown()
	stopBG()
	<-jobsDone
	a.Log.Info("shutdown.done")
	return a.serveFailure(err)
}

// serveFailure returns the serve errors in the group's result; a shutdown that
// ran out of time is only logged.
func (a *App) serveFailure(err error) error {
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // splitting errors.Join
		errs = j.Unwrap()
	}
	var failed []error
	for _, e := range errs {
		var se *httpserver.ServerError
		if errors.As(e, &se) && se.Op == httpserver.OpShutdown {
			a.Log.Warn("shutdown.http", "err", e)
			continue
		}
		failed = append(failed, e)
	}
	return errors.Join(failed...)
}

// server builds a listener's server. The timeouts are validated as positive,
// so none of them takes an httpserver default. Uploads and the change stream
// move their own deadlines.
func (a *App) server(addr string, h http.Handler) *http.Server {
	return httpserver.New(h, httpserver.Config{
		Addr:              addr,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       a.Cfg.HTTP.ReadTimeout,
		WriteTimeout:      a.Cfg.HTTP.WriteTimeout,
		IdleTimeout:       a.Cfg.HTTP.IdleTimeout,
		MaxHeaderBytes:    64 << 10,
		Logger:            a.Log,
	})
}

// summary is the non-secret configuration summary exposed to MCP clients.
func (a *App) summary(context.Context) any {
	c := a.Cfg
	enabled := map[string]bool{
		"pulse_events": c.Events.Pulse.Enabled,
		"oidc":         c.Auth.OIDC.Enabled,
	}
	return map[string]any{"version": a.Version, "timezone": c.Locale.Timezone, "integrations": enabled}
}

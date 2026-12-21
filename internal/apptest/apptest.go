// Package apptest starts a complete Orbit instance on httptest for
// integration tests and provides session- and token-authenticated clients.
// Everything runs offline.
package apptest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-x/clock"
)

// AdminPassword is the bootstrap administrator's password.
const AdminPassword = "correct horse battery staple"

// Env is a running test instance.
type Env struct {
	T      testing.TB
	App    *app.App
	Server *httptest.Server
	Clock  *clock.Fake
	Cfg    config.Config
	Admin  *Client // signed-in administrator session
}

// Option adjusts the configuration or options before start.
type Option func(*config.Config, *app.Options)

// WithConfig mutates the configuration.
func WithConfig(f func(*config.Config)) Option {
	return func(c *config.Config, _ *app.Options) { f(c) }
}

// WithOptions mutates app options.
func WithOptions(f func(*app.Options)) Option {
	return func(_ *config.Config, o *app.Options) { f(o) }
}

// Start creates an instance with a bootstrapped administrator "admin".
func Start(t testing.TB, opts ...Option) *Env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC))
	cfg := config.Defaults()
	cfg.Database.Path = filepath.Join(t.TempDir(), "orbit.db")
	cfg.Auth.CookieSecure = false
	cfg.HTTP.ManagementListen = ""
	cfg.Storage.Path = filepath.Join(t.TempDir(), "blobs")
	o := app.Options{Version: "test", Clock: clk}
	srv := httptest.NewUnstartedServer(nil)
	cfg.HTTP.PublicURL = "http://" + srv.Listener.Addr().String()
	for _, f := range opts {
		f(&cfg, &o)
	}
	a, err := app.New(context.Background(), cfg, o)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a.Handler()
	srv.Start()
	t.Cleanup(func() { srv.Close(); a.Close() })
	e := &Env{T: t, App: a, Server: srv, Clock: clk, Cfg: cfg}
	ctx := audit.WithVia(auth.WithPrincipal(context.Background(), auth.System), "cli")
	if _, err := a.Auth.CreateUser(ctx, auth.CreateUserInput{Username: "admin", Role: auth.RoleAdmin, Password: AdminPassword}); err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.PasswordLogin || o.BreakGlassAdmin != "" {
		e.Admin = e.SignIn("admin", AdminPassword)
	}
	return e
}

// Client calls the API as one browser session or one API token.
type Client struct {
	env   *Env
	http  *http.Client
	csrf  string
	token string
}

// NewBrowser returns an unauthenticated browser-like client with a cookie jar.
func (e *Env) NewBrowser() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{env: e, http: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// WithToken returns a client authenticating with a bearer token.
func (e *Env) WithToken(tok string) *Client {
	return &Client{env: e, http: &http.Client{}, token: tok}
}

// SignIn signs in with a password and fails the test unless it fully succeeds.
func (e *Env) SignIn(username, password string) *Client {
	e.T.Helper()
	c := e.NewBrowser()
	var s struct {
		CSRFToken string `json:"csrf_token"`
		Limit     string `json:"limit"`
	}
	c.MustDo(http.MethodPost, "/auth/sign-in", map[string]string{"username": username, "password": password}, 200, &s)
	c.csrf = s.CSRFToken
	return c
}

// SetCSRF stores the CSRF token returned by a session response.
func (c *Client) SetCSRF(tok string) { c.csrf = tok }

// CSRF returns the stored CSRF token.
func (c *Client) CSRF() string { return c.csrf }

// Response is a decoded API response.
type Response struct {
	Status  int
	Header  http.Header
	Body    []byte
	Code    string // error code from the envelope
	Message string
}

// Do performs a request against /api/v1 (paths starting with /api or / are
// used as-is when they do not start with an API path).
func (c *Client) Do(method, path string, body any, hdr ...string) *Response {
	c.env.T.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.env.T.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	url := c.env.Server.URL + "/api/v1" + path
	if strings.HasPrefix(path, "!") {
		url = c.env.Server.URL + path[1:]
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		c.env.T.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else if method != http.MethodGet {
		req.Header.Set("Origin", c.env.Cfg.HTTP.PublicURL)
		if c.csrf != "" {
			req.Header.Set("X-CSRF-Token", c.csrf)
		}
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.env.T.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	r := &Response{Status: resp.StatusCode, Header: resp.Header, Body: b}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if resp.StatusCode >= 400 && json.Unmarshal(b, &env) == nil {
		r.Code, r.Message = env.Error.Code, env.Error.Message
	}
	return r
}

// Raw performs a request with a raw body and returns the response unread
// (for uploads, file downloads and streams). The caller closes the body.
func (c *Client) Raw(method, path string, body io.Reader, hdr ...string) *http.Response {
	c.env.T.Helper()
	req, err := http.NewRequest(method, c.env.Server.URL+"/api/v1"+path, body)
	if err != nil {
		c.env.T.Fatal(err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Origin", c.env.Cfg.HTTP.PublicURL)
		if c.csrf != "" {
			req.Header.Set("X-CSRF-Token", c.csrf)
		}
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.env.T.Fatal(err)
	}
	return resp
}

// MustDo performs a request, requires the status and decodes into out.
func (c *Client) MustDo(method, path string, body any, status int, out any, hdr ...string) *Response {
	c.env.T.Helper()
	r := c.Do(method, path, body, hdr...)
	if r.Status != status {
		c.env.T.Fatalf("%s %s: status %d, want %d: %s", method, path, r.Status, status, r.Body)
	}
	if out != nil && len(r.Body) > 0 {
		if err := json.Unmarshal(r.Body, out); err != nil {
			c.env.T.Fatalf("%s %s: decode: %v: %s", method, path, err, r.Body)
		}
	}
	return r
}

// CreateToken creates an API token through the admin session.
func (e *Env) CreateToken(name string, root bool, grants ...auth.Permission) string {
	e.T.Helper()
	var out struct {
		Token string `json:"token"`
	}
	body := map[string]any{"name": name, "root": root}
	if len(grants) > 0 {
		body["grants"] = grants
	}
	e.Admin.MustDo(http.MethodPost, "/tokens", body, 201, &out)
	return out.Token
}

// NewMember creates a member account and returns its signed-in session.
func (e *Env) NewMember(username string) *Client {
	e.T.Helper()
	ctx := audit.WithVia(auth.WithPrincipal(context.Background(), auth.System), "cli")
	pw := username + " has a long password"
	if _, err := e.App.Auth.CreateUser(ctx, auth.CreateUserInput{Username: username, Role: auth.RoleMember, Password: pw}); err != nil {
		e.T.Fatal(err)
	}
	return e.SignIn(username, pw)
}

// AuditActions returns the audit actions recorded so far, newest first.
func (e *Env) AuditActions() []string {
	e.T.Helper()
	rows, err := e.App.DB.R.Query(`SELECT action || ':' || outcome FROM audit_log ORDER BY id DESC`)
	if err != nil {
		e.T.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			e.T.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		e.T.Fatal(err)
	}
	return out
}

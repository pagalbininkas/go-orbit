// Package links fetches and caches link previews: the title, description,
// site name, image and icon a page declares about itself. Pages are fetched
// on request only (POST /links/preview), through the outbound network policy
// (public addresses only, every redirect re-checked), without cookies or
// credentials. Items show cached previews for the URLs in their title and
// notes; reading an item never fetches.
package links

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Limits and cache lifetimes.
const (
	// TTL is how long a successful preview is served before a new request
	// fetches the page again.
	TTL = 7 * 24 * time.Hour
	// FailedTTL is how long a failure is remembered (negative cache).
	FailedTTL = time.Hour
	// KeepStale is how long an expired successful preview stays in the cache
	// for items to show, after which the prune job removes it.
	KeepStale = 90 * 24 * time.Hour
	// Timeout bounds one fetch, redirects and body included.
	Timeout = 5 * time.Second
	// MaxBytes is how much of a page is read; metadata lives in the head.
	MaxBytes = 1 << 20
	// MaxURLLength bounds the URLs accepted and returned.
	MaxURLLength = 2048
	// MaxItemLinks bounds the links listed on one item.
	MaxItemLinks = 10
)

// Preview statuses.
const (
	StatusOK     = "ok"
	StatusFailed = "failed"
)

// Failure reasons (fixed strings; never the transport error).
const (
	ErrBlocked     = "blocked"
	ErrTimeout     = "timeout"
	ErrUnreachable = "unreachable"
	ErrHTTP        = "http_error"
	ErrNotHTML     = "not_html"
)

// PreviewInput asks for one URL's preview.
type PreviewInput struct {
	URL string `json:"url" minLength:"1" maxLength:"2048" doc:"An http or https URL. Fragments are ignored; credentials are refused."`
}

// Preview is a page's description of itself.
type Preview struct {
	URL         string    `json:"url" doc:"The normalised URL (the cache key)."`
	FinalURL    string    `json:"final_url,omitempty" doc:"Where redirects ended."`
	Status      string    `json:"status" enum:"ok,failed"`
	Title       string    `json:"title,omitempty"`
	Description string    `json:"description,omitempty"`
	SiteName    string    `json:"site_name,omitempty" doc:"og:site_name, or the host name without www."`
	Image       string    `json:"image,omitempty" doc:"Absolute URL of the page's preview image (og:image or twitter:image)."`
	Favicon     string    `json:"favicon,omitempty" doc:"Absolute URL of the icon the page declares (rel=icon, else apple-touch-icon)."`
	Error       string    `json:"error,omitempty" enum:"blocked,timeout,unreachable,http_error,not_html" doc:"Why the preview failed."`
	Cached      bool      `json:"cached" doc:"Served from the cache without fetching."`
	FetchedAt   time.Time `json:"fetched_at"`
	ExpiresAt   time.Time `json:"expires_at" doc:"When a new request fetches the page again."`
}

// ItemLink is a URL in an item with its cached preview, if any.
type ItemLink struct {
	URL   string `json:"url" doc:"The URL as written in the title or notes."`
	Title string `json:"title,omitempty"`
	Site  string `json:"site,omitempty"`
	Image string `json:"image,omitempty"`
}

// Options configure the service.
type Options struct {
	// Enabled is links.previews; when false POST /links/preview is refused.
	Enabled bool
	// PerMinute is the per-user fetch budget (cache hits are free).
	PerMinute int
	// Policy guards every dial and redirect.
	Policy netpolicy.Policy
	// Version goes into the User-Agent (orbit/<version>).
	Version string
	Log     *slog.Logger
}

// Service fetches and caches previews.
type Service struct {
	domain.Deps
	o      Options
	client *http.Client
	limit  *ratelimit.Bucket

	mu       sync.Mutex
	inflight map[string]*call
}

type call struct {
	done chan struct{}
	p    *Preview
	err  error
}

// New creates the service.
func New(d domain.Deps, o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.PerMinute < 1 {
		o.PerMinute = 1
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	c := o.Policy.Client(Timeout)
	c.Jar = nil // never send or keep cookies
	s := &Service{Deps: d, o: o, client: c, inflight: map[string]*call{}}
	s.limit = ratelimit.New(o.PerMinute, o.PerMinute, d.Clock.Now)
	return s
}

// Normalize returns the cache key for raw: scheme and host lower-cased,
// default ports and the fragment removed, "/" for an empty path. Only http(s)
// URLs with a host and without credentials are accepted.
func Normalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxURLLength {
		return "", errors.New("must be an http or https URL of at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("is not a valid URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("must be an http or https URL")
	}
	if u.User != nil {
		return "", errors.New("must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", errors.New("has no host")
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	u.Fragment, u.RawFragment = "", ""
	if u.Path == "" && u.RawPath == "" {
		u.Path = "/"
	}
	out := u.String()
	if len(out) > MaxURLLength {
		return "", errors.New("is too long")
	}
	return out, nil
}

// Preview returns the cached preview of in.URL, fetching the page when the
// cache has none or it expired. Fetches count against the caller's
// per-minute budget; failures are cached for an hour.
func (s *Service) Preview(ctx context.Context, in PreviewInput) (*Preview, error) {
	if !s.o.Enabled {
		return nil, api.Errorf(http.StatusNotFound, "link_previews_disabled", "link previews are turned off on this server (links.previews)")
	}
	key, err := Normalize(in.URL)
	if err != nil {
		return nil, domain.Invalid("url", "%s", err.Error())
	}
	u, _ := url.Parse(key)
	now := s.Clock.Now()
	if err := s.o.Policy.CheckURL(u); err != nil {
		// A literal private address or localhost: nothing to fetch or cache.
		return &Preview{URL: key, Status: StatusFailed, Error: ErrBlocked, FetchedAt: now, ExpiresAt: now}, nil //nolint:nilerr // a refusal is reported in the preview, not as an API error
	}
	if p, err := s.cached(ctx, key, now); err != nil || p != nil {
		return p, err
	}
	if ok, wait := s.limit.Allow("user:" + auth.FromContext(ctx).UserID); !ok {
		return nil, api.TooMany("too many link previews; try again shortly").
			WithDetails(map[string]any{"retry_after_seconds": int(wait.Seconds()) + 1})
	}
	return s.fetchOnce(ctx, key, u)
}

// fetchOnce lets concurrent requests for one URL share a fetch.
func (s *Service) fetchOnce(ctx context.Context, key string, u *url.URL) (*Preview, error) {
	s.mu.Lock()
	if c, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		select {
		case <-c.done:
			return c.p, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c := &call{done: make(chan struct{})}
	s.inflight[key] = c
	s.mu.Unlock()

	// The fetch outlives a caller that gives up, so waiters and the cache
	// still get the result; the client timeout bounds it.
	c.p, c.err = s.fetchAndStore(context.WithoutCancel(ctx), key, u)
	s.mu.Lock()
	delete(s.inflight, key)
	s.mu.Unlock()
	close(c.done)
	return c.p, c.err
}

func (s *Service) fetchAndStore(ctx context.Context, key string, u *url.URL) (*Preview, error) {
	p := s.fetch(ctx, key, u)
	p.FetchedAt = s.Clock.Now()
	if p.Status == StatusOK {
		p.ExpiresAt = p.FetchedAt.Add(TTL)
	} else {
		p.ExpiresAt = p.FetchedAt.Add(FailedTTL)
	}
	_, err := s.DB.W.ExecContext(ctx, `INSERT INTO link_previews(url, final_url, status, title, description, site_name, image_url, favicon_url,
		error, fetched_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(url) DO UPDATE SET final_url = excluded.final_url, status = excluded.status, title = excluded.title,
		description = excluded.description, site_name = excluded.site_name, image_url = excluded.image_url,
		favicon_url = excluded.favicon_url, error = excluded.error, fetched_at = excluded.fetched_at, expires_at = excluded.expires_at`,
		p.URL, p.FinalURL, p.Status, p.Title, p.Description, p.SiteName, p.Image, p.Favicon, p.Error,
		domain.MS(p.FetchedAt), domain.MS(p.ExpiresAt))
	if err != nil {
		return nil, fmt.Errorf("cache link preview: %w", err)
	}
	return p, nil
}

// fetch GETs the page and extracts its metadata. Failures are reported in
// the preview with a fixed reason.
func (s *Service) fetch(ctx context.Context, key string, u *url.URL) *Preview {
	p := &Preview{URL: key, Status: StatusFailed}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		p.Error = ErrUnreachable
		return p
	}
	// Only these headers: no cookies, no authorisation, nothing about the user.
	req.Header.Set("User-Agent", "orbit/"+s.o.Version)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9")
	resp, err := s.client.Do(req) //nolint:gosec // destination checked by the policy on every dial and redirect
	if err != nil {
		p.Error = failure(err)
		s.o.Log.Debug("link preview failed", "host", u.Hostname(), "reason", p.Error)
		return p
	}
	defer resp.Body.Close()
	p.FinalURL = resp.Request.URL.String()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		p.Error = ErrHTTP
		return p
	}
	ct := resp.Header.Get("Content-Type")
	if mt, _, err := mime.ParseMediaType(ct); err != nil || (mt != "text/html" && mt != "application/xhtml+xml") {
		p.Error = ErrNotHTML
		return p
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes))
	if err != nil && len(body) == 0 {
		p.Error = failure(err)
		return p
	}
	m := Extract(body, ct, resp.Request.URL)
	p.Status, p.Title, p.Description, p.SiteName, p.Image, p.Favicon = StatusOK, m.Title, m.Description, m.SiteName, m.Image, m.Favicon
	if p.SiteName == "" {
		p.SiteName = strings.TrimPrefix(resp.Request.URL.Hostname(), "www.")
	}
	return p
}

func failure(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, netpolicy.ErrDestinationBlocked):
		return ErrBlocked
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ErrTimeout
	}
	return ErrUnreachable
}

const cols = `url, final_url, status, title, description, site_name, image_url, favicon_url, error, fetched_at, expires_at`

func scan(sc store.Scanner) (Preview, error) {
	var p Preview
	var fetched, expires int64
	err := sc.Scan(&p.URL, &p.FinalURL, &p.Status, &p.Title, &p.Description, &p.SiteName, &p.Image, &p.Favicon, &p.Error, &fetched, &expires)
	p.FetchedAt, p.ExpiresAt = domain.FromMS(fetched), domain.FromMS(expires)
	return p, err
}

// cached returns an unexpired cache row, or nil.
func (s *Service) cached(ctx context.Context, key string, now time.Time) (*Preview, error) {
	p, err := scan(s.DB.R.QueryRowContext(ctx, `SELECT `+cols+` FROM link_previews WHERE url = ? AND expires_at > ?`, key, domain.MS(now)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.Cached = true
	return &p, nil
}

// Prune removes expired failures and successful previews expired for longer
// than KeepStale.
func (s *Service) Prune(ctx context.Context) error {
	now := s.Clock.Now()
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM link_previews WHERE (status = 'failed' AND expires_at <= ?) OR expires_at <= ?`,
		domain.MS(now), domain.MS(now.Add(-KeepStale)))
	return err
}

// ForURLs returns each text's links with their cached successful previews
// (stale ones included), in order of appearance, deduplicated by normalised
// URL and capped at MaxItemLinks. It never fetches.
func ForURLs(ctx context.Context, q store.Execer, urls map[string][]string) (map[string][]ItemLink, error) {
	out := map[string][]ItemLink{}
	keys := map[string]string{} // written URL -> normalised
	var args []any
	for id, list := range urls {
		seen := map[string]bool{}
		for _, raw := range list {
			if len(out[id]) == MaxItemLinks {
				break
			}
			k, err := Normalize(raw)
			if err != nil || seen[k] {
				continue
			}
			seen[k] = true
			if _, ok := keys[raw]; !ok {
				args = append(args, k)
			}
			keys[raw] = k
			out[id] = append(out[id], ItemLink{URL: raw})
		}
	}
	found := map[string]Preview{}
	const chunk = 500
	for len(args) > 0 {
		n := min(chunk, len(args))
		list, err := store.Query(ctx, q, scan, `SELECT `+cols+` FROM link_previews WHERE status = 'ok' AND url IN (`+store.Placeholders(n)+`)`,
			args[:n]...)
		if err != nil {
			return nil, err
		}
		for _, p := range list {
			found[p.URL] = p
		}
		args = args[n:]
	}
	for _, list := range out {
		for i := range list {
			if p, ok := found[keys[list[i].URL]]; ok {
				list[i].Title, list[i].Site, list[i].Image = p.Title, p.SiteName, p.Image
			}
		}
	}
	return out, nil
}

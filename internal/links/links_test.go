package links

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/clock"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

func TestExtract(t *testing.T) {
	base, _ := url.Parse("https://www.example.com/blog/post?id=1")
	for _, tc := range []struct {
		name, doc, ct string
		want          Meta
	}{
		{"opengraph wins", `<!doctype html><html><head><title>Plain</title>
			<meta property="og:title" content="OG &amp; title"><meta name="twitter:title" content="Twitter">
			<meta property="og:description" content="  A   page
			 about things ">
			<meta property="og:site_name" content="Example">
			<meta property="og:image" content="/img/cover.jpg">
			<link rel="shortcut icon" href="favicon.png"></head><body><title>svg</title></body></html>`, "text/html",
			Meta{Title: "OG & title", Description: "A page about things", SiteName: "Example", Image: "https://www.example.com/img/cover.jpg",
				Favicon: "https://www.example.com/blog/favicon.png"}},
		{"twitter then title", `<html><head><title> Tokyo &mdash; guide </title><meta name="description" content="desc">
			<meta name=twitter:image content=https://cdn.example.net/t.png><link rel="apple-touch-icon" href="/touch.png"></head>`, "",
			Meta{Title: "Tokyo — guide", Description: "desc", Image: "https://cdn.example.net/t.png", Favicon: "https://www.example.com/touch.png"}},
		{"comments scripts and body are skipped", `<head><!-- <title>no</title> --><script>var s = "<title>no</title>";</script>
			<style>title{}</style><TITLE>Yes</TITLE></head><meta property="og:title" content="after head">`, "",
			Meta{Title: "Yes"}},
		{"unsafe and relative URLs", `<head><base href="https://static.example.org/a/"><meta property="og:image" content="javascript:alert(1)">
			<meta name="twitter:image" content="x.png"><link rel=icon href="data:image/png;base64,AAAA"></head>`, "",
			Meta{Image: "https://static.example.org/a/x.png"}},
		{"latin-1", "<head><meta charset=\"iso-8859-1\"><title>Caf\xe9</title></head>", "", Meta{Title: "Café"}},
		{"header charset", "<title>Caf\xe9</title>", "text/html; charset=windows-1252", Meta{Title: "Café"}},
		{"invalid utf-8 and controls", "<title>a\x00b\xffc</title>", "text/html; charset=utf-8", Meta{Title: "ab�c"}},
		{"unterminated", `<head><meta property="og:title" content="half`, "", Meta{}},
		{"long title", "<title>" + strings.Repeat("x", 400) + "</title>", "", Meta{Title: strings.Repeat("x", 299) + "…"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Extract([]byte(tc.doc), tc.ct, base); got != tc.want {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"HTTPS://Example.COM":                              "https://example.com/",
		"https://example.com:443/a?b=1#frag":               "https://example.com/a?b=1",
		"http://example.com:80/x":                          "http://example.com/x",
		"http://example.com:8080/x":                        "http://example.com:8080/x",
		" https://example.com/Path/ ":                      "https://example.com/Path/",
		"https://[2001:DB8::1]:443/":                       "https://[2001:db8::1]/",
		"ftp://example.com/":                               "",
		"https://user:pw@example.com/":                     "",
		"https:///nohost":                                  "",
		"https://example.com/" + strings.Repeat("a", 2100): "",
	} {
		got, err := Normalize(in)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
}

type env struct {
	svc  *Service
	clk  *clock.Fake
	db   *store.DB
	ctx  context.Context
	hits atomic.Int32
	srv  *httptest.Server
}

// newEnv serves pages from a loopback test server, allowed through
// PrivateCIDRs; a second server stands for a disallowed destination.
func newEnv(t *testing.T, perMinute int, handler http.HandlerFunc) *env {
	t.Helper()
	e := &env{clk: clock.NewFake(time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC))}
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: t.TempDir() + "/orbit.db", Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e.db = db
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(e.srv.Close)
	policy := netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, AllowHTTP: true}
	e.svc = New(domain.Deps{DB: db, Clock: e.clk}, Options{Enabled: true, PerMinute: perMinute, Policy: policy, Version: "1.2.3"})
	e.svc.client.Timeout = time.Second // Timeout in production; shorter keeps the slow-server case quick
	e.ctx = auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindUser, UserID: "usr_ann"})
	return e
}

func (e *env) preview(t *testing.T, path string) *Preview {
	t.Helper()
	p, err := e.svc.Preview(e.ctx, PreviewInput{URL: e.srv.URL + path})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPreviewFetchesAndCaches(t *testing.T) {
	var gotUA, gotCookie, gotAuth string
	e := newEnv(t, 30, func(w http.ResponseWriter, r *http.Request) {
		gotUA, gotCookie, gotAuth = r.Header.Get("User-Agent"), r.Header.Get("Cookie"), r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/moved":
			http.SetCookie(w, &http.Cookie{Name: "track", Value: "1"})
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<head><meta property="og:title" content="Shibuya Sky"><meta property="og:image" content="/sky.jpg"></head>`))
		}
	})
	p := e.preview(t, "/moved#top")
	if p.Status != StatusOK || p.Title != "Shibuya Sky" || p.Cached || p.URL != e.srv.URL+"/moved" || p.FinalURL != e.srv.URL+"/page" ||
		p.Image != e.srv.URL+"/sky.jpg" || p.SiteName != "127.0.0.1" || !p.ExpiresAt.Equal(e.clk.Now().Add(TTL)) {
		t.Fatalf("preview %+v", p)
	}
	if gotUA != "orbit/1.2.3" || gotCookie != "" || gotAuth != "" {
		t.Fatalf("request headers: ua %q cookie %q auth %q", gotUA, gotCookie, gotAuth)
	}
	hits := e.hits.Load()
	again := e.preview(t, "/moved")
	if !again.Cached || again.Title != "Shibuya Sky" || e.hits.Load() != hits {
		t.Fatalf("second preview %+v (hits %d -> %d)", again, hits, e.hits.Load())
	}
	// After the TTL the page is fetched again.
	e.clk.Advance(TTL + time.Minute)
	if p := e.preview(t, "/moved"); p.Cached || e.hits.Load() == hits {
		t.Fatalf("expired preview served from cache: %+v", p)
	}
}

func TestPreviewFailures(t *testing.T) {
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a redirect reached a disallowed host")
	}))
	defer blocked.Close()
	// The blocked server listens on 127.0.0.1 too; reach it as 127.0.0.2,
	// which the policy does not allow.
	blockedURL := strings.Replace(blocked.URL, "127.0.0.1", "127.0.0.2", 1)
	e := newEnv(t, 30, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/private":
			http.Redirect(w, r, blockedURL+"/secret", http.StatusFound)
		case "/scheme":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4"))
		case "/gone":
			http.Error(w, "gone", http.StatusGone)
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "/huge":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><!-- " + strings.Repeat("x", 2*MaxBytes) + " --><title>Too far</title>"))
		}
	})
	for _, tc := range []struct{ path, status, reason string }{
		{"/private", StatusFailed, ErrBlocked},
		{"/scheme", StatusFailed, ErrBlocked},
		{"/pdf", StatusFailed, ErrNotHTML},
		{"/gone", StatusFailed, ErrHTTP},
		{"/slow", StatusFailed, ErrTimeout},
		{"/huge", StatusOK, ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			p := e.preview(t, tc.path)
			if p.Status != tc.status || p.Error != tc.reason || p.Title != "" {
				t.Fatalf("%+v", p)
			}
		})
	}
	// Failures are cached for an hour.
	hits := e.hits.Load()
	if p := e.preview(t, "/gone"); !p.Cached || p.Error != ErrHTTP || e.hits.Load() != hits {
		t.Fatalf("negative cache %+v", p)
	}
	e.clk.Advance(FailedTTL + time.Second)
	if p := e.preview(t, "/gone"); p.Cached || e.hits.Load() == hits {
		t.Fatalf("expired failure served %+v", p)
	}
	// Literal private addresses are refused without a request or a cache row.
	for _, raw := range []string{"http://10.0.0.1/", "http://localhost:8080/", "http://169.254.169.254/latest/meta-data/"} {
		p, err := e.svc.Preview(e.ctx, PreviewInput{URL: raw})
		if err != nil || p.Error != ErrBlocked {
			t.Fatalf("%s: %+v %v", raw, p, err)
		}
	}
	var n int
	if err := e.db.R.QueryRow(`SELECT count(*) FROM link_previews WHERE url LIKE 'http://10.%' OR url LIKE '%localhost%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("blocked literal cached: %d %v", n, err)
	}
	// Invalid URLs are validation errors.
	var ve domain.ValidationError
	if _, err := e.svc.Preview(e.ctx, PreviewInput{URL: "mailto:a@example.com"}); !errors.As(err, &ve) {
		t.Fatalf("mailto: %v", err)
	}
}

func TestPreviewRateLimitAndPrune(t *testing.T) {
	e := newEnv(t, 2, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<title>" + r.URL.Path + "</title>"))
	})
	e.preview(t, "/a")
	e.preview(t, "/b")
	e.preview(t, "/a") // cache hits are free
	_, err := e.svc.Preview(e.ctx, PreviewInput{URL: e.srv.URL + "/c"})
	var ae *api.Error
	if !errors.As(err, &ae) || ae.GetStatus() != http.StatusTooManyRequests {
		t.Fatalf("third fetch: %v", err)
	}
	// Another user has their own budget.
	bob := auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.KindUser, UserID: "usr_bob"})
	if _, err := e.svc.Preview(bob, PreviewInput{URL: e.srv.URL + "/c"}); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Minute)
	e.preview(t, "/d")

	// Items show cached successes, stale ones included, never failures.
	links, err := ForURLs(e.ctx, e.db.R, map[string][]string{"itm_1": {e.srv.URL + "/a#x", e.srv.URL + "/a", e.srv.URL + "/unknown"}})
	if err != nil {
		t.Fatal(err)
	}
	if l := links["itm_1"]; len(l) != 2 || l[0].Title != "/a" || l[0].URL != e.srv.URL+"/a#x" || l[1].Title != "" {
		t.Fatalf("item links %+v", l)
	}
	e.clk.Advance(TTL + KeepStale/2)
	if err := e.svc.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if l, _ := ForURLs(e.ctx, e.db.R, map[string][]string{"x": {e.srv.URL + "/a"}}); l["x"][0].Title != "/a" {
		t.Fatalf("stale preview pruned too early: %+v", l)
	}
	e.clk.Advance(KeepStale)
	if err := e.svc.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.db.R.QueryRow(`SELECT count(*) FROM link_previews`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows after prune %v", n, err)
	}
}

func TestPreviewDisabled(t *testing.T) {
	e := newEnv(t, 1, func(http.ResponseWriter, *http.Request) {})
	e.svc.o.Enabled = false
	var ae *api.Error
	if _, err := e.svc.Preview(e.ctx, PreviewInput{URL: "https://example.com/"}); !errors.As(err, &ae) || ae.GetStatus() != http.StatusNotFound {
		t.Fatalf("disabled: %v", err)
	}
}

package acceptance_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

type itemLinks struct {
	ID    string `json:"id"`
	Links []struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Site  string `json:"site"`
		Image string `json:"image"`
	} `json:"links"`
}

type linkPreview struct {
	URL      string `json:"url"`
	Status   string `json:"status"`
	Title    string `json:"title"`
	SiteName string `json:"site_name"`
	Image    string `json:"image"`
	Error    string `json:"error"`
	Cached   bool   `json:"cached"`
}

// TestLinkPreviews covers POST /links/preview, the MCP tool, items showing
// cached previews and the per-user rate limit.
func TestLinkPreviews(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<head><title>` + strings.TrimPrefix(r.URL.Path, "/") + `</title>
			<meta property="og:site_name" content="Guide"><meta property="og:image" content="/cover.jpg"></head>`))
	}))
	defer page.Close()
	e := start(t,
		apptest.WithOptions(func(o *app.Options) {
			o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
		}),
		apptest.WithConfig(func(c *config.Config) { c.Links.PerMinute = 3 }))
	c := e.Admin

	// An item with URLs lists them before any preview exists.
	it := createItem(t, c, map[string]any{"title": "Read " + page.URL + "/ramen", "body_md": "See also " + page.URL + "/sushi and " + page.URL + "/ramen#top"})
	var got itemLinks
	c.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, &got)
	if len(got.Links) != 2 || got.Links[0].URL != page.URL+"/ramen" || got.Links[0].Title != "" || got.Links[1].URL != page.URL+"/sushi" {
		t.Fatalf("links before preview %+v", got.Links)
	}
	plain := createItem(t, c, map[string]any{"title": "No links"})
	c.MustDo(http.MethodGet, "/items/"+plain.ID, nil, 200, &got)
	if got.Links == nil || len(got.Links) != 0 {
		t.Fatalf("links of an item without URLs %+v", got.Links)
	}

	var p linkPreview
	c.MustDo(http.MethodPost, "/links/preview", map[string]any{"url": page.URL + "/ramen"}, 200, &p)
	if p.Status != "ok" || p.Title != "ramen" || p.SiteName != "Guide" || p.Image != page.URL+"/cover.jpg" || p.Cached {
		t.Fatalf("preview %+v", p)
	}
	c.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, &got)
	if l := got.Links[0]; l.Title != "ramen" || l.Site != "Guide" || l.Image != page.URL+"/cover.jpg" || got.Links[1].Title != "" {
		t.Fatalf("links after preview %+v", got.Links)
	}
	var page1 struct{ Items []itemLinks }
	c.MustDo(http.MethodGet, "/items?q=read", nil, 200, &page1)
	if len(page1.Items) != 1 || page1.Items[0].Links[0].Title != "ramen" {
		t.Fatalf("list links %+v", page1.Items)
	}

	// MCP: preview_link is a read tool.
	cs := mcpSession(t, e, e.CreateToken("agent", false, auth.PermItemsRead))
	var viaMCP linkPreview
	callTool(t, cs, "preview_link", map[string]any{"body": map[string]any{"url": page.URL + "/sushi"}}, &viaMCP)
	if viaMCP.Title != "sushi" {
		t.Fatalf("mcp preview %+v", viaMCP)
	}

	// Private destinations are refused; invalid URLs are 422.
	c.MustDo(http.MethodPost, "/links/preview", map[string]any{"url": "http://192.168.1.10/admin"}, 200, &p)
	if p.Status != "failed" || p.Error != "blocked" {
		t.Fatalf("private preview %+v", p)
	}
	if r := c.Do(http.MethodPost, "/links/preview", map[string]any{"url": "javascript:alert(1)"}); r.Status != 422 {
		t.Fatalf("javascript URL: %d %s", r.Status, r.Body)
	}
	// Three fetches per minute: ramen and sushi used two (sushi through the
	// token, which acts as the same user).
	c.MustDo(http.MethodPost, "/links/preview", map[string]any{"url": page.URL + "/udon"}, 200, nil)
	r := c.Do(http.MethodPost, "/links/preview", map[string]any{"url": page.URL + "/soba"})
	if r.Status != 429 || r.Code != "rate_limited" {
		t.Fatalf("over the limit: %d %s", r.Status, r.Body)
	}
	// Cache hits are not limited.
	c.MustDo(http.MethodPost, "/links/preview", map[string]any{"url": page.URL + "/ramen"}, 200, &p)
	if !p.Cached {
		t.Fatalf("cached preview %+v", p)
	}
	runJob(t, e, "links.prune")
}

func TestLinkPreviewsDisabled(t *testing.T) {
	e := start(t, apptest.WithConfig(func(c *config.Config) { c.Links.Previews = false }))
	if r := e.Admin.Do(http.MethodPost, "/links/preview", map[string]any{"url": "https://example.com/"}); r.Status != 404 ||
		r.Code != "link_previews_disabled" {
		t.Fatalf("disabled: %d %s", r.Status, r.Body)
	}
}

package acceptance_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

type attachment struct {
	ID        string         `json:"id"`
	ItemID    *string        `json:"item_id"`
	Kind      string         `json:"kind"`
	Filename  string         `json:"filename"`
	MimeType  string         `json:"mime_type"`
	SizeBytes int64          `json:"size_bytes"`
	SHA256    string         `json:"sha256"`
	Meta      map[string]any `json:"meta"`
	URL       string         `json:"url"`
	ThumbURL  *string        `json:"thumb_url"`
	Revision  int64          `json:"revision"`
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 200, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// rawUpload posts bytes to the browser upload route.
func rawUpload(t *testing.T, c *apptest.Client, q url.Values, contentType string, body []byte) (int, attachment, string) {
	t.Helper()
	resp := c.Raw(http.MethodPost, "/attachments?"+q.Encode(), bytes.NewReader(body), "Content-Type", contentType)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var at attachment
	if resp.StatusCode == 201 {
		if err := json.Unmarshal(b, &at); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, at, string(b)
}

func fetch(t *testing.T, c *apptest.Client, path string, hdr ...string) (*http.Response, []byte) {
	t.Helper()
	resp := c.Raw(http.MethodGet, strings.TrimPrefix(path, "/api/v1"), nil, hdr...)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func blobCount(t *testing.T, e *apptest.Env) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(e.Cfg.Storage.Path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestBrowserUploadServingAndThumbnails(t *testing.T) {
	e := start(t, apptest.WithConfig(func(c *config.Config) { c.Storage.MaxUploadBytes = 256 << 10 }))
	it := createItem(t, e.Admin, map[string]any{"title": "Receipt"})
	img := testPNG(t, 1200, 300)

	// The type is sniffed, not taken from the client.
	st, at, body := rawUpload(t, e.Admin, url.Values{"item_id": {it.ID}, "filename": {"scan.bin"}}, "application/octet-stream", img)
	if st != 201 || at.Kind != "image" || at.MimeType != "image/png" || at.SizeBytes != int64(len(img)) || at.ThumbURL == nil ||
		at.ItemID == nil || *at.ItemID != it.ID || at.Meta["width"] != float64(1200) || len(at.SHA256) != 64 {
		t.Fatalf("upload %d %s", st, body)
	}
	var got item
	e.Admin.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, &got)
	if len(got.Attachments) != 1 || got.Attachments[0].ID != at.ID {
		t.Fatalf("item attachments %+v", got.Attachments)
	}

	resp, b := fetch(t, e.Admin, at.URL)
	h := resp.Header
	if resp.StatusCode != 200 || !bytes.Equal(b, img) || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Security-Policy") != "sandbox" || h.Get("Cache-Control") != "private, max-age=86400" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "inline") || h.Get("ETag") == "" {
		t.Fatalf("content %d %v", resp.StatusCode, h)
	}
	resp, b = fetch(t, e.Admin, at.URL, "Range", "bytes=0-7")
	if resp.StatusCode != 206 || !bytes.Equal(b, img[:8]) {
		t.Fatalf("range %d %d bytes", resp.StatusCode, len(b))
	}
	resp, _ = fetch(t, e.Admin, at.URL, "If-None-Match", h.Get("ETag"))
	if resp.StatusCode != 304 {
		t.Fatalf("conditional get %d", resp.StatusCode)
	}
	resp, b = fetch(t, e.Admin, *at.ThumbURL)
	if resp.StatusCode != 200 {
		t.Fatalf("thumb %d", resp.StatusCode)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width != 640 || cfg.Height != 160 {
		t.Fatalf("thumbnail %v %+v", err, cfg)
	}

	// HTML is never rendered inline.
	st, html, _ := rawUpload(t, e.Admin, url.Values{"item_id": {it.ID}, "filename": {"page.png"}}, "image/png", []byte("<!DOCTYPE html><script>alert(1)</script>"))
	if st != 201 || html.Kind != "file" || html.ThumbURL != nil {
		t.Fatalf("html upload %d %+v", st, html)
	}
	resp, _ = fetch(t, e.Admin, html.URL)
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") || strings.Contains(resp.Header.Get("Content-Type"), "image") {
		t.Fatalf("html served as %v", resp.Header)
	}

	// Limits and authentication.
	if st, _, _ := rawUpload(t, e.Admin, url.Values{"item_id": {it.ID}}, "image/png", make([]byte, 300<<10)); st != 413 {
		t.Fatalf("oversized upload %d", st)
	}
	if st, _, _ := rawUpload(t, e.NewBrowser(), nil, "image/png", img); st != 401 {
		t.Fatalf("anonymous upload %d", st)
	}
	csrf := e.Admin.CSRF()
	e.Admin.SetCSRF("")
	if st, _, _ := rawUpload(t, e.Admin, nil, "image/png", img); st != 403 {
		t.Fatalf("upload without CSRF %d", st)
	}
	e.Admin.SetCSRF(csrf)
	tok := e.WithToken(e.CreateToken("uploader", true))
	if st, _, body := rawUpload(t, tok, url.Values{"item_id": {it.ID}}, "image/png", img); st != 201 {
		t.Fatalf("token upload %d %s", st, body)
	}

	// Another user sees neither the metadata nor the bytes of a private item's file.
	bob := e.NewMember("bob")
	if resp, _ := fetch(t, bob, at.URL); resp.StatusCode != 404 {
		t.Fatalf("bob read the file: %d", resp.StatusCode)
	}
	if r := bob.Do(http.MethodGet, "/attachments/"+at.ID, nil); r.Status != 404 {
		t.Fatalf("bob read the metadata: %d", r.Status)
	}
	if st, _, _ := rawUpload(t, bob, url.Values{"item_id": {it.ID}}, "image/png", img); st != 404 {
		t.Fatalf("bob attached to the admin's item: %d", st)
	}
	// Household items share their files.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"visibility": "household"}, 200, nil, "If-Match", "*")
	if resp, _ := fetch(t, bob, at.URL); resp.StatusCode != 200 {
		t.Fatalf("bob cannot read a household file: %d", resp.StatusCode)
	}

	// Metadata merges; deleting removes the file.
	var upd attachment
	e.Admin.MustDo(http.MethodPatch, "/attachments/"+at.ID, map[string]any{"meta": map[string]any{"duration_sec": 3.5}}, 200, &upd, "If-Match", `"r1"`)
	if upd.Meta["duration_sec"] != 3.5 || upd.Meta["width"] != float64(1200) || upd.Revision != 2 {
		t.Fatalf("meta %+v", upd.Meta)
	}
	if r := e.Admin.Do(http.MethodPatch, "/attachments/"+at.ID, map[string]any{"meta": map[string]any{"waveform": []any{2}}}, "If-Match", "*"); r.Status != 422 {
		t.Fatalf("bad waveform accepted: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodDelete, "/attachments/"+at.ID, nil, 204, nil)
	if resp, _ := fetch(t, e.Admin, at.URL); resp.StatusCode != 404 {
		t.Fatalf("deleted content %d", resp.StatusCode)
	}
	before := blobCount(t, e)
	if err := e.App.RunJob(context.Background(), "attachments.purge"); err != nil {
		t.Fatal(err)
	}
	if after := blobCount(t, e); after != before-2 { // file and thumbnail
		t.Fatalf("blobs %d -> %d", before, after)
	}
	// Deleting the item for good deletes the rest; the trash keeps them.
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if err := e.App.RunJob(context.Background(), "attachments.purge"); err != nil {
		t.Fatal(err)
	}
	if n := blobCount(t, e); n == 0 {
		t.Fatal("trashing the item deleted its files")
	}
	e.Admin.MustDo(http.MethodDelete, "/trash/"+it.ID, nil, 204, nil)
	if err := e.App.RunJob(context.Background(), "attachments.purge"); err != nil {
		t.Fatal(err)
	}
	if n := blobCount(t, e); n != 0 {
		t.Fatalf("%d blobs left after deleting the item", n)
	}
}

func TestJSONUploadLinkAndPurge(t *testing.T) {
	e := start(t)
	img := testPNG(t, 20, 20)
	var at attachment
	e.Admin.MustDo(http.MethodPost, "/attachments/upload", map[string]any{"filename": "dot.png",
		"content_base64": "data:image/png;base64," + base64.StdEncoding.EncodeToString(img)}, 201, &at)
	if at.ItemID != nil || at.MimeType != "image/png" || at.Filename != "dot.png" {
		t.Fatalf("upload %+v", at)
	}
	var unlinked struct{ Items []attachment }
	e.Admin.MustDo(http.MethodGet, "/attachments", nil, 200, &unlinked)
	if len(unlinked.Items) != 1 {
		t.Fatalf("unlinked %+v", unlinked.Items)
	}
	// Another user cannot link someone else's upload.
	bob := e.NewMember("bob")
	if r := bob.Do(http.MethodPost, "/items", map[string]any{"title": "steal", "attachment_ids": []string{at.ID}}); r.Status < 400 {
		t.Fatalf("bob linked the admin's upload: %d", r.Status)
	}
	it := createItem(t, e.Admin, map[string]any{"title": "With photo", "attachment_ids": []string{at.ID}})
	if len(it.Attachments) != 1 {
		t.Fatalf("not linked: %+v", it)
	}
	// A linked upload survives the purge; an unlinked one expires after 24 hours.
	var stale attachment
	e.Admin.MustDo(http.MethodPost, "/attachments/upload", map[string]any{"content_base64": base64.StdEncoding.EncodeToString([]byte("hello"))}, 201, &stale)
	if stale.Kind != "file" || stale.MimeType != "text/plain; charset=utf-8" {
		t.Fatalf("text upload %+v", stale)
	}
	e.Clock.Advance(25 * time.Hour)
	if err := e.App.RunJob(context.Background(), "attachments.purge"); err != nil {
		t.Fatal(err)
	}
	c := e.SignIn("admin", apptest.AdminPassword) // the old session went idle
	if r := c.Do(http.MethodGet, "/attachments/"+stale.ID, nil); r.Status != 404 {
		t.Fatalf("expired upload kept: %d", r.Status)
	}
	c.MustDo(http.MethodGet, "/attachments/"+at.ID, nil, 200, nil)
	if r := c.Do(http.MethodPost, "/items", map[string]any{"title": "late", "attachment_ids": []string{stale.ID}}); r.Status < 400 {
		t.Fatalf("purged upload linked: %d", r.Status)
	}
	if r := c.Do(http.MethodPost, "/attachments/upload", map[string]any{"content_base64": "!!!"}); r.Status != 422 {
		t.Fatalf("bad base64: %d", r.Status)
	}
	if r := c.Do(http.MethodPost, "/attachments/upload", map[string]any{}); r.Status != 422 {
		t.Fatalf("empty upload: %d", r.Status)
	}
}

func TestURLUploadSSRFGuard(t *testing.T) {
	img := testPNG(t, 10, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	defer srv.Close()

	// Loopback is refused by default.
	e := start(t)
	r := e.Admin.Do(http.MethodPost, "/attachments/upload", map[string]any{"url": srv.URL + "/a.png"})
	if r.Status != 422 || !strings.Contains(string(r.Body), "url") {
		t.Fatalf("loopback fetch: %d %s", r.Status, r.Body)
	}
	for _, u := range []string{"http://169.254.169.254/latest/meta-data", "file:///etc/passwd", "http://[::1]/x"} {
		if r := e.Admin.Do(http.MethodPost, "/attachments/upload", map[string]any{"url": u}); r.Status != 422 {
			t.Fatalf("%s: %d %s", u, r.Status, r.Body)
		}
	}

	// Explicitly allowed (as an operator would for a LAN host), it works.
	e2 := start(t, apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	}))
	var at attachment
	e2.Admin.MustDo(http.MethodPost, "/attachments/upload", map[string]any{"url": srv.URL + "/photos/a.png"}, 201, &at)
	if at.Filename != "a.png" || at.MimeType != "image/png" || at.SizeBytes != int64(len(img)) {
		t.Fatalf("fetched %+v", at)
	}
}

// TestTIFFUploadGetsNoThumbnail: end to end, a TIFF declared as a JPEG is
// stored as a plain file and never reaches the image decoder.
func TestTIFFUploadGetsNoThumbnail(t *testing.T) {
	e := start(t)
	it := createItem(t, e.Admin, map[string]any{"title": "Scan"})
	heads := map[string][]byte{
		"little-endian": {'I', 'I', '*', 0, 8, 0, 0, 0, 0, 0},
		"big-endian":    {'M', 'M', 0, '*', 0, 0, 0, 8, 0, 0},
	}
	for name, head := range heads {
		t.Run(name, func(t *testing.T) {
			st, at, body := rawUpload(t, e.Admin, url.Values{"item_id": {it.ID}, "filename": {"scan.jpg"}}, "image/jpeg", head)
			if st != 201 || at.Kind != "file" || at.MimeType == "image/tiff" || strings.HasPrefix(at.MimeType, "image/") ||
				at.ThumbURL != nil || at.Meta["width"] != nil {
				t.Fatalf("upload %d %s", st, body)
			}
		})
	}
}

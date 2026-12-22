package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":            {Data: []byte("<!doctype html><title>Orbit</title>")},
		"sw.js":                 {Data: []byte("self.addEventListener('install',()=>{})")},
		"manifest.webmanifest":  {Data: []byte(`{"name":"Orbit"}`)},
		"assets/index-abc12.js": {Data: []byte("console.log(1)")},
		"icons/icon-192.png":    {Data: []byte("\x89PNG\r\n\x1a\n")},
	}
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestServiceWorkerAndManifestRevalidate(t *testing.T) {
	h := newHandler(testFS())
	for _, tc := range []struct {
		path, ctype string
	}{
		{"/sw.js", "text/javascript"},
		{"/manifest.webmanifest", "application/manifest+json"},
	} {
		rec := get(t, h, tc.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s: Cache-Control = %q, want no-cache", tc.path, got)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.ctype) {
			t.Errorf("%s: Content-Type = %q, want %s", tc.path, got, tc.ctype)
		}
	}
}

func TestHashedAssetsAreImmutable(t *testing.T) {
	rec := get(t, newHandler(testFS()), "/assets/index-abc12.js")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("status %d, Cache-Control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestOtherFilesAreCachedForAnHour(t *testing.T) {
	rec := get(t, newHandler(testFS()), "/icons/icon-192.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("status %d, Cache-Control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestClientRoutesFallBackToIndex(t *testing.T) {
	h := newHandler(testFS())
	for _, p := range []string{"/", "/today", "/views/diy", "/settings/security"} {
		rec := get(t, h, p)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>Orbit</title>") {
			t.Errorf("%s: status %d body %q", p, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: index must not be cached", p)
		}
	}
}

func TestMissingFilesWithExtensionsAre404(t *testing.T) {
	h := newHandler(testFS())
	for _, p := range []string{"/assets/gone.js", "/nope.png"} {
		if rec := get(t, h, p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
}

func TestUnbuiltUIServesFallbackPage(t *testing.T) {
	rec := get(t, newHandler(fstest.MapFS{}), "/today")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "make web") {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
}

func TestWritesAreRejected(t *testing.T) {
	rec := httptest.NewRecorder()
	newHandler(testFS()).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/today", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", rec.Code)
	}
}

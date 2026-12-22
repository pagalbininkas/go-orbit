package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-x/health"

	"github.com/aurimasniekis/go-orbit/internal/config"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	cfg := config.Defaults()
	cfg.Database.Path = filepath.Join(t.TempDir(), "orbit.db")
	a, err := New(context.Background(), cfg, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestManagementEndpoints(t *testing.T) {
	a := newTestApp(t)
	h := a.ManagementHandler()
	for _, tc := range []struct{ path, want string }{
		{"/healthz", `"ok"`},
		{"/readyz", `{"name":"database","status":"ok","required":true`},
		{"/metrics", "orbit_build_info"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	// Management routes are not on the main listener when a separate one is configured.
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(rec.Body.String(), "orbit_build_info") {
		t.Fatal("metrics exposed on main listener")
	}
}

func TestReadinessFailsOnlyForRequiredChecks(t *testing.T) {
	a := newTestApp(t)
	a.AddReadiness(ReadinessCheck{Name: "fx", Check: func(context.Context) error { return context.DeadlineExceeded }})
	rec := httptest.NewRecorder()
	a.ManagementHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body health.Report
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 200 || body.Status != health.StatusDegraded || len(body.Checks) != 2 || body.Checks[1].Status != health.CheckDegraded {
		t.Fatalf("optional failure must not fail readiness: %d %+v", rec.Code, body)
	}
	a.AddReadiness(ReadinessCheck{Name: "db2", Required: true, Check: func(context.Context) error { return context.Canceled }})
	rec = httptest.NewRecorder()
	a.ManagementHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("required failure must fail readiness: %d", rec.Code)
	}
}

func TestRequestIDAndErrorEnvelope(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nope", nil)
	req.Header.Set("X-Request-ID", "client-supplied-1")
	a.Handler().ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") != "client-supplied-1" {
		t.Fatalf("request id not propagated: %q", rec.Header().Get("X-Request-ID"))
	}
	var body struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 404 || body.Error.Code != "not_found" || body.Error.RequestID != "client-supplied-1" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

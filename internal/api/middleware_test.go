package api

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/obs"
)

// chain is the order internal/app uses.
func chain(log *slog.Logger, m *obs.Metrics, register func(chi.Router)) http.Handler {
	r := chi.NewRouter()
	r.Use(RequestID, Recoverer(log), SecurityHeaders, AccessLog(log, m))
	r.Route(Prefix, func(r chi.Router) {
		// Replaces the request, as authentication does.
		r.Use(MaxBody(1024))
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(r.Context()))
			})
		})
		register(r)
	})
	return r
}

func serve(h http.Handler, method, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRequestIDs(t *testing.T) {
	h := RequestID(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, tc := range []struct {
		name, in string
		kept     bool
	}{
		{"one character", "a", true},
		{"64 characters", strings.Repeat("a", 64), true},
		{"65 characters", strings.Repeat("a", 65), false},
		{"bad character", "a b", false},
		{"none", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := serve(h, http.MethodGet, "/", "X-Request-ID", tc.in).Header().Get("X-Request-ID")
			if tc.kept && got != tc.in || !tc.kept && (!strings.HasPrefix(got, "req_") || len(got) != 28) {
				t.Errorf("X-Request-ID %q became %q", tc.in, got)
			}
		})
	}
}

func TestAccessLogAndMetrics(t *testing.T) {
	var logs bytes.Buffer
	m := obs.NewMetrics("test")
	h := chain(obs.NewLogger(&logs, slog.LevelInfo, "json"), m, func(r chi.Router) {
		r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	})
	serve(h, http.MethodGet, Prefix+"/items/itm_1?token=query-secret", "X-Request-ID", "abc")

	line := logs.String()
	for _, want := range []string{`"msg":"http.request"`, `"path":"/api/v1/items/itm_1"`, `"pattern":"/api/v1/items/{id}"`, `"status":202`} {
		if !strings.Contains(line, want) {
			t.Errorf("no %s in %s", want, line)
		}
	}
	if strings.Count(line, `"request_id":"abc"`) != 1 || strings.Contains(line, "query-secret") {
		t.Errorf("log: %s", line)
	}
	out := serve(m.Handler(), http.MethodGet, "/metrics").Body.String()
	for _, want := range []string{
		`orbit_http_requests_total{code="2xx",method="GET",route="/api/v1/items/{id}"} 1`,
		`orbit_http_request_duration_seconds_count{method="GET",route="/api/v1/items/{id}"} 1`,
		"orbit_http_inflight_requests 0",
		"orbit_build_info{",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in the metrics", want)
		}
	}
}

// A plain logger shows that secret paths are masked before the redactor sees
// them.
func TestSecretPathsNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := chain(log, nil, func(r chi.Router) {
		r.Put("/uploads/{token}", func(http.ResponseWriter, *http.Request) {})
		r.Put("/uploads/{token}/{filename}", func(http.ResponseWriter, *http.Request) { panic("boom") })
		r.Put("/telegram/webhook/{secret}", func(http.ResponseWriter, *http.Request) {})
	})
	for _, p := range []string{
		"/uploads/s3cret-token",
		"/uploads/s3cret-token/s3cret-name.txt", // panics
		"/uploads/s3cret-token/a/b",             // matches no route
		"/telegram/webhook/s3cret-token",
		"/oauth/requests/s3cret-request/approve",
		"/oauth/requests/s3cret-request/uploads/x",
		"/Uploads/s3cret-token",
	} {
		serve(h, http.MethodPut, Prefix+p)
	}
	serve(h, http.MethodPut, "/elsewhere/s3cret-token") // no route at all
	out := logs.String()
	if strings.Contains(out, "s3cret") {
		t.Errorf("a secret path was logged: %s", out)
	}
	for _, want := range []string{"/api/v1/uploads/" + obs.Redacted, "/api/v1/telegram/webhook/" + obs.Redacted, `"msg":"http.panic"`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
}

func TestRedactPath(t *testing.T) {
	for in, want := range map[string]string{
		"/api/v1/items/itm_1":                     "/api/v1/items/itm_1",
		"/api/v1/uploads/":                        "/api/v1/uploads/",
		"/api/v1/uploads/tok/name":                "/api/v1/uploads/" + obs.Redacted,
		"/api/v1/oauth/requests/s3cret/uploads/x": "/api/v1/oauth/requests/" + obs.Redacted,
		"/api/v1/Uploads/s3cret":                  "/api/v1/Uploads/" + obs.Redacted,
	} {
		if got := redactPath(in); got != want {
			t.Errorf("redactPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPanicReturnsAProblem(t *testing.T) {
	var logs bytes.Buffer
	m := obs.NewMetrics("test")
	h := chain(obs.NewLogger(&logs, slog.LevelInfo, "json"), m, func(r chi.Router) {
		r.Get("/boom", func(http.ResponseWriter, *http.Request) { panic("password=hunter2-secret") })
	})
	rec := serve(h, http.MethodGet, Prefix+"/boom", "X-Request-ID", "abc")
	const want = `{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"internal server error","code":"internal","request_id":"abc"}` + "\n"
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != want {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Security-Policy") != csp || rec.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Errorf("headers: %v", rec.Header())
	}
	if out := logs.String(); !strings.Contains(out, `"msg":"http.panic"`) || strings.Contains(out, "hunter2") {
		t.Errorf("log: %s", out)
	}
	out := serve(m.Handler(), http.MethodGet, "/metrics").Body.String()
	if !strings.Contains(out, `orbit_http_requests_total{code="5xx",method="GET",route="/api/v1/boom"} 1`) {
		t.Error("the panic was not counted")
	}
}

func TestPanicAfterTheResponseStartedDropsTheConnection(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	srv := httptest.NewServer(chain(log, nil, func(r chi.Router) {
		r.Get("/half", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "half")
			_ = http.NewResponseController(w).Flush()
			panic("boom")
		})
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + Prefix + "/half")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("a truncated response read as complete: %q", b)
	}
}

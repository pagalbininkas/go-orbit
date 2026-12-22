package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aurimasniekis/go-x/httpmw"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/obs"
)

// RandomID returns n random bytes hex-encoded.
func RandomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// RequestID assigns X-Request-ID, or keeps a well-formed one the client sent
// (1 to 64 characters of A-Z, a-z, 0-9, '.', '_' and '-'), echoes it in the
// response and puts it on every log line of the request.
func RequestID(next http.Handler) http.Handler {
	assign := httpmw.RequestID(httpmw.RequestIDConfig{
		TrustIncoming: true,
		New:           func() string { return "req_" + RandomID(12) },
	})
	return assign(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(obs.WithRequestID(r.Context(), httpmw.RequestIDFrom(r.Context()))))
	}))
}

// Recoverer converts panics into a redacted 500 envelope. When the response
// has already started, the connection is dropped instead.
func Recoverer(log *slog.Logger) func(http.Handler) http.Handler {
	return httpmw.Recover(httpLogger(log, "http.panic"), func(w http.ResponseWriter, r *http.Request, _ int) {
		WriteError(w, r, Internal())
	})
}

// httpLogger adapts log for the go-x middleware: it keeps Orbit's event name,
// redacts secret paths and leaves request_id to the request context, which
// already carries it.
func httpLogger(log *slog.Logger, event string) *slog.Logger {
	return slog.New(&httpLogHandler{Handler: log.Handler(), event: event})
}

type httpLogHandler struct {
	slog.Handler
	event string
}

func (h *httpLogHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, h.event, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "request_id":
			return true
		case "path":
			a = slog.String(a.Key, logPath(ctx, a.Value.String()))
		}
		out.AddAttrs(a)
		return true
	})
	return h.Handler.Handle(ctx, out)
}

// secretPaths are followed by something that must not be logged: an upload
// link's token (and file name), an OAuth consent request id, and whatever is
// sent below the Telegram webhook. Add here any route that puts a credential in
// its path: the access log records paths, not only patterns.
var secretPaths = []string{"/uploads/", "/oauth/requests/", "/telegram/webhook/"}

// logPath is the path to log. When no route matched, or only a wildcard one,
// the path is whatever the client typed (a mistyped secret link, say), so none
// of it is logged.
func logPath(ctx context.Context, p string) string {
	if rc := chi.RouteContext(ctx); rc != nil {
		if pattern := rc.RoutePattern(); pattern == "" || strings.HasSuffix(pattern, "*") {
			return obs.Redacted
		}
	}
	return redactPath(p)
}

// redactPath masks everything after the earliest secret path marker in p,
// ignoring case.
func redactPath(p string) string {
	for i := range len(p) {
		for _, m := range secretPaths {
			if end := i + len(m); end < len(p) && strings.EqualFold(p[i:end], m) {
				return p[:end] + obs.Redacted
			}
		}
	}
	return p
}

// iconifyHosts are the public Iconify API hosts the browser reaches through
// @iconify/react (its default host and the one fallback it ships) to load icons that
// are not in the built-in set, and to search them in the icon picker. They are
// allowed in connect-src only: the server never proxies or caches them, and
// nothing else (scripts, styles, images, frames) is opened to them.
const iconifyHosts = "https://api.iconify.design https://api2.iconify.design"

const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
	"font-src 'self'; connect-src 'self' " + iconifyHosts + "; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"

// SecurityHeaders sets defensive response headers for UI and API routes.
var SecurityHeaders = httpmw.SecurityHeaders(httpmw.SecurityConfig{
	CSP: func(*http.Request, string) string { return csp },
})

// MaxBody caps request bodies; individual operations may set lower limits.
func MaxBody(n int64) func(http.Handler) http.Handler {
	return MaxBodyFunc(func(*http.Request) int64 { return n })
}

// MaxBodyFunc caps request bodies with a per-request limit (uploads get a
// larger one than JSON calls).
func MaxBodyFunc(limit func(*http.Request) int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := limit(r)
			if r.ContentLength > n {
				WriteError(w, r, Errorf(http.StatusRequestEntityTooLarge, "too_large", "request body too large"))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}

// AccessLog logs one structured line per request and records metrics by route
// pattern (never by raw path), method and status class.
func AccessLog(log *slog.Logger, m *obs.Metrics) func(http.Handler) http.Handler {
	access := httpmw.AccessLog(httpmw.AccessLogConfig{
		Logger:     httpLogger(log, "http.request"),
		RedactPath: redactPath,
		Level: func(rec *httpmw.Record) slog.Level {
			switch rec.Pattern {
			case "/healthz", "/readyz", "/metrics":
				return slog.LevelDebug
			}
			return slog.LevelInfo
		},
	})
	return func(next http.Handler) http.Handler {
		h := access(routePattern(next))
		if m == nil {
			return h
		}
		return m.HTTPMiddleware(h)
	}
}

// routePattern copies chi's route pattern to r.Pattern, which the access log
// and the metrics read. chi sets it only on the request its handler receives,
// which middleware in between has copied.
func routePattern(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rc := chi.RouteContext(r.Context()); rc != nil {
				r.Pattern = rc.RoutePattern()
			}
		}()
		next.ServeHTTP(w, r)
	})
}

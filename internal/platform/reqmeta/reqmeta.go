// Package reqmeta carries per-request client metadata (client IP, user agent)
// derived with trusted-proxy rules.
package reqmeta

import (
	"context"
	"net"
	"net/http"
	"net/netip"

	"github.com/aurimasniekis/go-x/httpmw"
	"github.com/aurimasniekis/go-x/ratelimit"
)

// Meta describes the caller of an HTTP request.
type Meta struct {
	IP        string
	UserAgent string
}

type ctxKey struct{}

// From returns request metadata from the context.
func From(ctx context.Context) Meta {
	m, _ := ctx.Value(ctxKey{}).(Meta)
	return m
}

// With stores metadata on the context.
func With(ctx context.Context, m Meta) context.Context { return context.WithValue(ctx, ctxKey{}, m) }

// Middleware derives the client IP. X-Forwarded-For is honoured only when the
// direct peer is a trusted proxy; see ClientIP.
func Middleware(trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ua := r.UserAgent()
			if len(ua) > 256 {
				ua = ua[:256]
			}
			m := Meta{IP: ClientIP(r, trusted), UserAgent: ua}
			next.ServeHTTP(w, r.WithContext(With(r.Context(), m)))
		})
	}
}

// ClientIP computes the client address of r (httpmw.Resolver): the right-most
// X-Forwarded-For hop a trusted proxy did not add. The walk stops at a
// malformed entry and keeps the last valid hop; when every hop is trusted the
// left-most one is the client.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	if a := (httpmw.Resolver{Trusted: trusted}).Resolve(r); a.IsValid() {
		return a.String()
	}
	// Not an IP peer (a custom listener or a hand-made request).
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// RateKey groups IPv6 clients by /64 for rate limiting. An address that does
// not parse is its own key, so such callers do not all share one bucket.
func RateKey(ip string) string {
	if k := ratelimit.IPKey(ip); k != "" {
		return k
	}
	return ip
}

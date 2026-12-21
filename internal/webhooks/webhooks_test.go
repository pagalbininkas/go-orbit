package webhooks

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/people"
	"github.com/aurimasniekis/go-orbit/internal/platform/clock"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

func TestSignVerifyRoundTrip(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	body := []byte(`{"id":"evt_1","type":"orbit.item.mentioned.v1"}`)
	sig := Sign(body, at, "whsec_new", "whsec_old")
	parts := strings.Split(sig, ",")
	if len(parts) != 3 || parts[0] != "t=1800000000" {
		t.Fatalf("signature %q", sig)
	}
	// Independent computation of the documented scheme.
	m := hmac.New(sha256.New, []byte("whsec_new"))
	m.Write([]byte("1800000000." + string(body)))
	if parts[1] != "v1="+hex.EncodeToString(m.Sum(nil)) {
		t.Fatalf("v1 %q", parts[1])
	}
	for _, tc := range []struct {
		name   string
		secret string
		body   []byte
		now    time.Time
		ok     bool
	}{
		{"current secret", "whsec_new", body, at, true},
		{"previous secret during rotation", "whsec_old", body, at.Add(4 * time.Minute), true},
		{"wrong secret", "whsec_other", body, at, false},
		{"tampered body", "whsec_new", []byte(`{"id":"evt_2"}`), at, false},
		{"too old", "whsec_new", body, at.Add(6 * time.Minute), false},
		{"from the future", "whsec_new", body, at.Add(-6 * time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Verify(sig, tc.body, tc.secret, tc.now, 5*time.Minute); got != tc.ok {
				t.Fatalf("Verify = %v", got)
			}
		})
	}
	for _, bad := range []string{"", "v1=abc", "t=x,v1=abc", "t=1800000000"} {
		if Verify(bad, body, "whsec_new", at, time.Minute) {
			t.Fatalf("verified %q", bad)
		}
	}
}

func TestBackoff(t *testing.T) {
	s := &Service{Jitter: func() float64 { return 1 }}
	for _, tc := range []struct {
		attempts   int
		retryAfter time.Duration
		want       time.Duration
	}{
		{1, 0, 30 * time.Second},
		{2, 0, time.Minute},
		{5, 0, 8 * time.Minute},
		{20, 0, MaxDelay},
		{60, 0, MaxDelay},
		{1, 10 * time.Minute, 10 * time.Minute},
		{1, 48 * time.Hour, MaxDelay},
	} {
		if got := s.backoff(tc.attempts, tc.retryAfter); got != tc.want {
			t.Errorf("backoff(%d, %s) = %s, want %s", tc.attempts, tc.retryAfter, got, tc.want)
		}
	}
	s.Jitter = func() float64 { return 0.8 }
	if got := s.backoff(1, 0); got != 24*time.Second {
		t.Fatalf("jitter: %s", got)
	}
}

// TestPostRefusals: a delivery the network policy refuses is marked blocked
// with a fixed reason that names neither the URL nor the resolved address.
func TestPostRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://10.0.0.1/")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	const blocked = "destination blocked by the network policy: "
	const address = blocked + "private, local or otherwise forbidden address"
	open := netpolicy.Policy{AllowHTTP: true}
	loopback := netpolicy.Policy{AllowHTTP: true, PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	for _, tc := range []struct {
		name, url string
		policy    netpolicy.Policy
		blocked   bool
		err       string
	}{
		{"address in the URL", srv.URL, open, true, address},
		{"address found when dialling", strings.Replace(srv.URL, "127.0.0.1", "localhost.", 1), open, true, address},
		{"scheme", "ftp://example.com/", open, true, blocked + "only http and https URLs are allowed"},
		{"credentials", "http://user:hunter2@example.com/", open, true, blocked + "the URL is not valid"},
		{"redirect not followed", srv.URL, loopback, false, "HTTP 307 (redirects are not followed)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(domain.Deps{Clock: clock.Real{}}, Options{Policy: tc.policy})
			r := s.post(context.Background(), &people.Destination{URL: tc.url}, "dlv_1", "test", []byte("{}"))
			if r.Blocked != tc.blocked || r.Err != tc.err {
				t.Fatalf("blocked %v, %q", r.Blocked, r.Err)
			}
		})
	}
}

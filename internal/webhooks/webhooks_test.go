package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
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
	s := &Service{Rand: func() float64 { return 0.5 }}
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
	s.Rand = func() float64 { return 0 }
	if got := s.backoff(1, 0); got != 24*time.Second {
		t.Fatalf("jitter: %s", got)
	}
}

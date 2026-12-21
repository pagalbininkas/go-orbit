package webhooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/people"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// Header names.
const (
	HeaderSignature = "Orbit-Signature"
	HeaderDelivery  = "Orbit-Delivery"
	HeaderEvent     = "Orbit-Event"
)

// Timeout bounds one delivery attempt, connection to last byte.
const Timeout = 10 * time.Second

// MaxResponseBody is how much of a response body is kept.
const MaxResponseBody = 4 << 10

// Redacted replaces secret header values wherever headers are shown.
const Redacted = "[secret]"

// Sign returns the Orbit-Signature value t=<unix>,v1=<hex>[,v1=<hex>…]: one
// HMAC-SHA256 of "<t>.<body>" per secret (current first, then the previous
// one during a rotation).
func Sign(body []byte, at time.Time, secrets ...string) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	parts := []string{"t=" + ts}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		parts = append(parts, "v1="+mac(s, ts, body))
	}
	return strings.Join(parts, ",")
}

func mac(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks an Orbit-Signature header the way a receiver should: the
// timestamp is within tolerance of now and one v1 value matches.
func Verify(header string, body []byte, secret string, now time.Time, tolerance time.Duration) bool {
	var ts string
	var sigs []string
	for _, p := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || now.Sub(time.Unix(sec, 0)).Abs() > tolerance {
		return false
	}
	want := mac(secret, ts, body)
	for _, s := range sigs {
		if hmac.Equal([]byte(s), []byte(want)) {
			return true
		}
	}
	return false
}

// newClient returns the guarded client: the policy is checked on every dial,
// environment proxies are ignored, redirects are never followed and the whole
// exchange is bounded by Timeout.
func newClient(p netpolicy.Policy) *http.Client {
	c := p.Client(Timeout)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// result is one attempt's outcome. Err is a sanitised description: never a
// URL, header value or secret.
type result struct {
	Status     int
	Body       string
	Latency    time.Duration
	Err        string
	Blocked    bool
	RetryAfter time.Duration
}

func (r result) ok() bool { return r.Status >= 200 && r.Status < 300 }

// requestHeaders returns the headers of a delivery. With redact, static
// header values are replaced and no signature is added.
func requestHeaders(d *people.Destination, version, deliveryID, eventType string, body []byte, at time.Time, redact bool) http.Header {
	h := http.Header{}
	for k, v := range d.Headers {
		if redact {
			v = Redacted
		}
		h.Set(k, v)
	}
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "orbit/"+version)
	h.Set(HeaderEvent, eventType)
	h.Set(HeaderDelivery, deliveryID)
	if !redact {
		h.Set(HeaderSignature, Sign(body, at, d.Secrets...))
	}
	return h
}

// post sends one delivery attempt.
func (s *Service) post(ctx context.Context, d *people.Destination, deliveryID, eventType string, body []byte) result {
	u, err := url.Parse(d.URL)
	if err != nil {
		return result{Err: "the persona's URL is not valid"}
	}
	if err := s.Policy.CheckURL(u); err != nil {
		return result{Blocked: true, Err: blockedMessage(err)}
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return result{Err: "the persona's URL is not valid"}
	}
	req.Header = requestHeaders(d, s.Version, deliveryID, eventType, body, s.Clock.Now(), false)
	start := time.Now()
	resp, err := s.client.Do(req) //nolint:gosec // destination checked by the network policy on every dial
	lat := time.Since(start)
	if err != nil {
		r := result{Latency: lat, Err: transportMessage(err)}
		r.Blocked = netpolicy.Refused(err)
		return r
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBody))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	r := result{Status: resp.StatusCode, Body: strings.ToValidUTF8(string(b), "�"), Latency: lat}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if sec, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && sec > 0 {
			r.RetryAfter = time.Duration(sec) * time.Second
		}
	}
	switch {
	case r.ok():
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		r.Err = fmt.Sprintf("HTTP %d (redirects are not followed)", resp.StatusCode)
	default:
		r.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return r
}

// blockedMessage says why the policy refused a destination. It never names the
// address a host resolved to.
func blockedMessage(err error) string {
	const blocked = "destination blocked by the network policy"
	switch {
	case errors.Is(err, netpolicy.ErrBlockedAddress):
		return blocked + ": private, local or otherwise forbidden address"
	case errors.Is(err, netpolicy.ErrScheme):
		return blocked + ": only http and https URLs are allowed"
	case errors.Is(err, netpolicy.ErrInvalidURL):
		return blocked + ": the URL is not valid"
	}
	return blocked
}

// transportMessage describes a transport error without the URL (which may
// carry credentials).
func transportMessage(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var netErr net.Error
	switch {
	case netpolicy.Refused(err):
		return blockedMessage(err)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timed out after " + Timeout.String()
	case errors.As(err, &dnsErr):
		return "could not resolve the host"
	case errors.As(err, &certErr):
		return "the TLS certificate could not be verified"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "connection failed"
}

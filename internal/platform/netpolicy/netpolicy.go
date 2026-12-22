// Package netpolicy guards outbound HTTP requests made on behalf of users
// (attachment URL fetches, link previews, webhook deliveries, CalDAV, push
// endpoints and OAuth client metadata documents) against server-side request
// forgery.
//
// The rules are those of go-x's netpolicy, enforced at dial time on the
// resolved IP address, so they also cover redirects and DNS rebinding. This
// package is the adapter Orbit needs on top: redirects that are re-checked,
// streamed bodies with a size limit, and a few stricter refusals (addresses
// with a zone, localhost names, IPv6 forms of a private IPv4 address that is not
// itself listed).
package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"

	gox "github.com/aurimasniekis/go-x/netpolicy"
)

// Errors callers branch on with errors.Is. Refused matches every way the
// policy turns a request down.
var (
	// ErrBlockedAddress: the destination address is one the policy forbids.
	ErrBlockedAddress = gox.ErrBlockedAddress
	// ErrScheme: the URL scheme is not allowed.
	ErrScheme = gox.ErrScheme
	// ErrInvalidURL: the URL cannot be fetched safely (no host, credentials
	// in the URL, a bad port).
	ErrInvalidURL = gox.ErrInvalidURL
	// ErrTooManyRedirects: the redirect chain is longer than MaxRedirects.
	ErrTooManyRedirects = errors.New("too many redirects")
	// ErrTooLarge: a response body exceeds the limit.
	ErrTooLarge = gox.ErrTooLarge
)

// Refused reports whether err means the policy turned the request down, as
// opposed to a network or server failure.
func Refused(err error) bool {
	return errors.Is(err, ErrBlockedAddress) || errors.Is(err, ErrScheme) || errors.Is(err, ErrInvalidURL) || errors.Is(err, ErrTooManyRedirects)
}

// Policy controls which destinations a client may connect to. The zero value
// allows https to public internet destinations only.
type Policy struct {
	// PrivateCIDRs are private ranges that may be reached: what the operator
	// lists in webhooks.allowed_cidrs or calendar.allowed_cidrs, and loopback
	// in tests. They never unblock link-local, cloud metadata, multicast or
	// unspecified addresses, even when a listed range contains them.
	PrivateCIDRs []netip.Prefix
	// AllowHTTP allows plain http URLs besides https.
	AllowHTTP bool
}

// rules is the go-x policy p stands for. PrivateCIDRs must stay
// PrivatePrefixes: AllowPrefixes would open metadata addresses too.
func (p Policy) rules() gox.Policy {
	g := gox.Policy{PrivatePrefixes: p.PrivateCIDRs}
	if p.AllowHTTP {
		g.AllowHTTP = func(string) bool { return true }
	}
	return g
}

// IPv6 ranges that carry an IPv4 address the packet may reach. Local-use NAT64
// (64:ff9b:1::/48) is not one of them: it does not say where its IPv4 address
// is, and go-x already reads it in every RFC 6052 layout and opens it only when
// PrivatePrefixes holds every candidate, whatever IPv6 range is listed.
var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
	v4Compat  = netip.MustParsePrefix("::/96")
	teredo    = netip.MustParsePrefix("2001::/32")
)

// embeddedV4 returns the IPv4 address carried by ip, when ip has one of those
// forms.
func embeddedV4(ip netip.Addr) (netip.Addr, bool) {
	b := ip.As16()
	switch {
	case nat64.Contains(ip),
		v4Compat.Contains(ip) && !ip.IsLoopback() && !ip.IsUnspecified():
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	case teredo.Contains(ip):
		// The client's address, stored inverted.
		return netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]}), true
	}
	return netip.Addr{}, false
}

// reachable is rules with every private range open: it refuses only what no
// listed range may ever unblock.
func (p Policy) reachable() gox.Policy {
	g := p.rules()
	g.AllowPrivate = true
	return g
}

// CheckAddr reports whether ip may be dialled.
func (p Policy) CheckAddr(ip netip.Addr) error {
	// A zoned address (fe80::1%eth0) names an interface-scoped destination.
	// go-x ignores the zone; nothing public carries one, so refuse it.
	if ip.Zone() != "" {
		return fmt.Errorf("%w: interface-scoped (zoned) address", ErrBlockedAddress)
	}
	// An IPv4-mapped address is judged as the IPv4 address it carries. Left as
	// it is, a listed ::/0 would match its IPv6 form and open it.
	ip = ip.Unmap()
	// An IPv6 address that carries a non-public IPv4 address is allowed only
	// when that IPv4 address is listed. go-x would also open it for a listed
	// IPv6 range such as ::/0.
	if v4, ok := embeddedV4(ip); ok && (gox.Policy{}).CheckAddr(v4) != nil {
		if err := p.rules().CheckAddr(v4); err != nil {
			return fmt.Errorf("%w (embedded IPv4 address)", err)
		}
		return p.reachable().CheckAddr(ip)
	}
	return p.rules().CheckAddr(ip)
}

// CheckURL validates the scheme and, for literal IP hosts, the address. Names
// are checked again on every dial.
func (p Policy) CheckURL(u *url.URL) error {
	if err := p.reachable().CheckURL(u); err != nil { // the address is judged below
		return err
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, "%") {
		return fmt.Errorf("%w: interface-scoped (zoned) address", ErrBlockedAddress)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return p.CheckAddr(ip)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("%w: localhost", ErrBlockedAddress)
	}
	return nil
}

// control checks a resolved address just before the socket connects (covering
// DNS rebinding and multi-address dials).
func (p Policy) control(network, address string, c syscall.RawConn) error {
	if err := p.reachable().DialControl()(network, address, c); err != nil { // the address is judged below
		return err
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparsable address", ErrBlockedAddress)
	}
	return p.CheckAddr(ap.Addr())
}

// Transport returns go-x's guarded transport (no environment proxy, TLS 1.2
// or later, bounded response headers) with Orbit's stricter address check on
// every dial. timeout bounds the dial, the TLS handshake and the wait for
// response headers.
func (p Policy) Transport(timeout time.Duration) *http.Transport {
	tr := p.rules().Transport(timeout)
	d := &net.Dialer{Timeout: min(timeout, 10*time.Second), KeepAlive: 30 * time.Second, Control: p.control}
	tr.DialContext = d.DialContext
	return tr
}

// MaxRedirects bounds redirect chains.
const MaxRedirects = 5

// Client returns an http.Client over Transport that re-checks each redirect
// target with CheckURL, follows at most MaxRedirects and gives up after
// timeout. It does not check the first URL: call CheckURL, or use Fetch.
func (p Policy) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: p.Transport(min(timeout, 20*time.Second)), Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= MaxRedirects {
			return ErrTooManyRedirects
		}
		return p.CheckURL(req.URL)
	}}
}

// Fetched is a fetched response body.
type Fetched struct {
	Body io.ReadCloser
	// ContentType is the declared type (not trusted; callers sniff).
	ContentType string
	// Filename comes from Content-Disposition or the URL path.
	Filename string
}

// Fetch GETs rawURL through the guarded client. The body reader fails with
// ErrTooLarge after maxBytes.
func (p Policy) Fetch(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) (*Fetched, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: the URL does not parse", ErrInvalidURL)
	}
	if err := p.CheckURL(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Orbit/1 (attachment fetch)")
	resp, err := client.Do(req) //nolint:gosec // destination checked by the policy on every dial
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		resp.Body.Close()
		return nil, fmt.Errorf("the server answered HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		resp.Body.Close()
		return nil, ErrTooLarge
	}
	name := ""
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		name = params["filename"]
	}
	if name == "" {
		name = path.Base(resp.Request.URL.Path)
		if name == "/" || name == "." {
			name = ""
		}
	}
	return &Fetched{Body: &limited{rc: resp.Body, left: maxBytes}, ContentType: resp.Header.Get("Content-Type"), Filename: name}, nil
}

// limited fails once more than left bytes are read.
type limited struct {
	rc   io.ReadCloser
	left int64
}

func (l *limited) Read(b []byte) (int, error) {
	if l.left < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(b)) > l.left+1 {
		b = b[:l.left+1]
	}
	n, err := l.rc.Read(b)
	l.left -= int64(n)
	if l.left < 0 {
		return 0, ErrTooLarge
	}
	return n, err
}

func (l *limited) Close() error { return l.rc.Close() }

// LimitReader wraps r so reading more than n bytes fails with ErrTooLarge.
func LimitReader(r io.Reader, n int64) io.Reader {
	return &limited{rc: io.NopCloser(r), left: n}
}

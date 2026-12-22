package netpolicy_test

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// loopback is a policy for test servers: plain http, and the listed ranges.
func loopback(cidrs ...string) netpolicy.Policy {
	p := netpolicy.Policy{AllowHTTP: true}
	for _, c := range cidrs {
		p.PrivateCIDRs = append(p.PrivateCIDRs, netip.MustParsePrefix(c))
	}
	return p
}

func TestCheckAddr(t *testing.T) {
	var p netpolicy.Policy
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.1.1", "0.0.0.0",
		"::1", "fd00:ec2::254", "fe80::1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "2002:c0a8:101::", "224.0.0.1", "::", "fc00::1"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); !errors.Is(err, netpolicy.ErrBlockedAddress) {
			t.Errorf("%s allowed", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "93.184.216.34", "2606:4700:4700::1111"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s blocked: %v", s, err)
		}
	}
	allow := netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	if err := allow.CheckAddr(netip.MustParseAddr("127.0.0.1")); err != nil {
		t.Fatal(err)
	}
}

func TestCheckURL(t *testing.T) {
	var p netpolicy.Policy
	for _, s := range []string{"file:///etc/passwd", "ftp://example.com/x", "gopher://x", "http://localhost/", "http://a.localhost/",
		"http://[::1]/", "http://user:pw@example.com/", "http:///nohost", "http://169.254.169.254/latest/meta-data"} {
		u, _ := url.Parse(s)
		if err := p.CheckURL(u); err == nil {
			t.Errorf("%s allowed", s)
		}
	}
}

func TestFetchRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "secret") }))
	defer srv.Close()
	p := netpolicy.Policy{AllowHTTP: true}
	_, err := p.Fetch(t.Context(), p.Client(5*time.Second), srv.URL+"/x", 1024)
	if !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Fatalf("loopback fetched: %v", err)
	}
	// A hostname resolving to loopback is refused at dial time.
	u, _ := url.Parse(srv.URL)
	_, err = p.Fetch(t.Context(), p.Client(5*time.Second), "http://localhost.:"+u.Port()+"/x", 1024)
	if !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Fatalf("name resolving to loopback fetched: %v", err)
	}
}

func TestFetchAllowedWithLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/file.txt", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("a", 100))
	}))
	defer srv.Close()
	p := loopback("127.0.0.0/8")
	f, err := p.Fetch(t.Context(), p.Client(5*time.Second), srv.URL+"/redirect", 1000)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f.Body)
	f.Body.Close()
	if err != nil || len(b) != 100 || f.Filename != "file.txt" {
		t.Fatalf("%d %v %q", len(b), err, f.Filename)
	}
	f, err = p.Fetch(t.Context(), p.Client(5*time.Second), srv.URL+"/big", 50)
	if err == nil {
		_, err = io.ReadAll(f.Body)
		f.Body.Close()
	}
	if !errors.Is(err, netpolicy.ErrTooLarge) {
		t.Fatalf("limit not enforced: %v", err)
	}
}

// TestRedirects: 127.0.0.1 stands for a public server and 127.0.0.2 for a
// private one. Every hop is checked and the chain is bounded.
func TestRedirects(t *testing.T) {
	var private atomic.Int32
	var target atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !strings.HasPrefix(r.Host, "127.0.0.1:"):
			private.Add(1)
		case r.URL.Path == "/out":
			http.Redirect(w, r, target.Load().(string), http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/hop/"):
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
			if n > 0 {
				http.Redirect(w, r, "/hop/"+strconv.Itoa(n-1), http.StatusFound)
			}
		}
	}))
	defer srv.Close()
	p := loopback("127.0.0.1/32")
	client := p.Client(5 * time.Second)
	fetch := func(path string) error {
		f, err := p.Fetch(t.Context(), client, srv.URL+path, 1024)
		if err == nil {
			f.Body.Close()
		}
		return err
	}
	for _, tc := range []struct {
		to   string
		want error
	}{
		{strings.Replace(srv.URL, "127.0.0.1", "127.0.0.2", 1), netpolicy.ErrBlockedAddress},
		{"http://10.0.0.1/", netpolicy.ErrBlockedAddress},
		{"http://169.254.169.254/latest/meta-data/", netpolicy.ErrBlockedAddress},
		{"http://[::1%25lo]/", netpolicy.ErrBlockedAddress},
		{"http://localhost/", netpolicy.ErrBlockedAddress},
		{"file:///etc/passwd", netpolicy.ErrInvalidURL},
		{"ftp://example.com/x", netpolicy.ErrScheme},
		{"http://user:pw@127.0.0.1/", netpolicy.ErrInvalidURL},
	} {
		target.Store(tc.to)
		if err := fetch("/out"); !errors.Is(err, tc.want) || !netpolicy.Refused(err) {
			t.Errorf("redirect to %s: %v", tc.to, err)
		}
	}
	if private.Load() != 0 {
		t.Error("the private server was reached")
	}
	if err := fetch("/hop/" + strconv.Itoa(netpolicy.MaxRedirects-1)); err != nil {
		t.Errorf("chain within the limit: %v", err)
	}
	if err := fetch("/hop/" + strconv.Itoa(netpolicy.MaxRedirects+1)); !errors.Is(err, netpolicy.ErrTooManyRedirects) || !netpolicy.Refused(err) {
		t.Errorf("chain over the limit: %v", err)
	}
}

// TestPlainHTTPNeedsAllowHTTP: https only by default, also for a redirect.
func TestPlainHTTPNeedsAllowHTTP(t *testing.T) {
	var p netpolicy.Policy
	u, _ := url.Parse("http://example.com/")
	if err := p.CheckURL(u); !errors.Is(err, netpolicy.ErrScheme) {
		t.Errorf("http without AllowHTTP: %v", err)
	}
	if err := p.Client(time.Second).CheckRedirect(&http.Request{URL: u}, nil); !errors.Is(err, netpolicy.ErrScheme) {
		t.Errorf("redirect to http without AllowHTTP: %v", err)
	}
	p.AllowHTTP = true
	if err := p.CheckURL(u); err != nil {
		t.Errorf("http with AllowHTTP: %v", err)
	}
}

// TestFetchStopsUndeclaredBodies: a streamed body without a Content-Length
// stops at the limit.
func TestFetchStopsUndeclaredBodies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			if _, err := io.WriteString(w, strings.Repeat("a", 1024)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	p := loopback("127.0.0.1/32")
	f, err := p.Fetch(t.Context(), p.Client(5*time.Second), srv.URL, 5000)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Body.Close()
	if n, err := io.Copy(io.Discard, f.Body); !errors.Is(err, netpolicy.ErrTooLarge) || n > 5000 {
		t.Fatalf("read %d bytes: %v", n, err)
	}
}

func TestLimitReader(t *testing.T) {
	if b, err := io.ReadAll(netpolicy.LimitReader(strings.NewReader("12345"), 5)); err != nil || string(b) != "12345" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := io.ReadAll(netpolicy.LimitReader(strings.NewReader("123456"), 5)); !errors.Is(err, netpolicy.ErrTooLarge) {
		t.Fatalf("over limit: %v", err)
	}
}

func TestPrivateCIDRsNeverUnblockMetadata(t *testing.T) {
	p := netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("::/0")}}
	for _, s := range []string{"192.168.1.20", "10.0.0.5", "127.0.0.1"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s blocked: %v", s, err)
		}
	}
	for _, s := range []string{"169.254.169.254", "fd00:ec2::254", "fe80::1", "100.100.100.200", "168.63.129.16", "64:ff9b::a9fe:a9fe",
		"::ffff:169.254.169.254", "2002:a9fe:a9fe::", "fd20:ce::254", "fd00:42::42", "fd00:c1::a9fe:a9fe", "2001:0:4136:e378:8000:63bf:5601:5601", "224.0.0.1", "0.0.0.0", "::"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); !errors.Is(err, netpolicy.ErrBlockedAddress) {
			t.Errorf("metadata %s reachable through PrivateCIDRs", s)
		}
	}
	lan := netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}}
	if err := lan.CheckAddr(netip.MustParseAddr("192.168.2.1")); !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Error("unlisted private range allowed")
	}
}

// TestEmbeddedIPv4NeedsTheInnerRange: an IPv6 form of a private, loopback or
// CGNAT IPv4 address opens only when that IPv4 address is listed, not through
// an IPv6 range that covers the form.
func TestEmbeddedIPv4NeedsTheInnerRange(t *testing.T) {
	for _, tc := range []struct {
		form, outer, addr, inner string
	}{
		{"NAT64 private", "64:ff9b::/96", "64:ff9b::a00:1", "10.0.0.0/8"},
		{"NAT64 loopback", "64:ff9b::/96", "64:ff9b::7f00:1", "127.0.0.0/8"},
		{"NAT64 CGNAT", "64:ff9b::/96", "64:ff9b::6440:101", "100.64.0.0/10"},
		{"local-use NAT64 private", "64:ff9b:1::/48", "64:ff9b:1::a00:1", "10.0.0.0/8"},
		{"local-use NAT64 loopback", "64:ff9b:1::/48", "64:ff9b:1::7f00:1", "127.0.0.0/8"},
		{"local-use NAT64 CGNAT", "64:ff9b:1::/48", "64:ff9b:1::6440:101", "100.64.0.0/10"},
		{"6to4 private", "2002::/16", "2002:c0a8:101::", "192.168.1.0/24"},
		{"6to4 loopback", "2002::/16", "2002:7f00:1::", "127.0.0.0/8"},
		{"6to4 CGNAT", "2002::/16", "2002:6440:101::", "100.64.0.0/10"},
		{"IPv4-compatible private", "::/96", "::10.0.0.1", "10.0.0.0/8"},
		{"IPv4-compatible loopback", "::/96", "::127.0.0.1", "127.0.0.0/8"},
		{"IPv4-compatible CGNAT", "::/96", "::100.64.1.1", "100.64.0.0/10"},
		{"Teredo private", "2001::/32", "2001:0:4136:e378:8000:63bf:f5ff:fffe", "10.0.0.0/8"},
		{"Teredo loopback", "2001::/32", "2001:0:4136:e378:8000:63bf:80ff:fffe", "127.0.0.0/8"},
		{"Teredo CGNAT", "2001::/32", "2001:0:4136:e378:8000:63bf:9bbf:fefe", "100.64.0.0/10"},
	} {
		t.Run(tc.form, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.addr)
			u := &url.URL{Scheme: "http", Host: "[" + tc.addr + "]"}
			for _, cidrs := range [][]string{nil, {"::/0"}, {tc.outer}} {
				p := loopback(cidrs...)
				if err := p.CheckAddr(ip); !errors.Is(err, netpolicy.ErrBlockedAddress) {
					t.Errorf("%v: CheckAddr: %v", cidrs, err)
				}
				if err := p.CheckURL(u); !errors.Is(err, netpolicy.ErrBlockedAddress) {
					t.Errorf("%v: CheckURL: %v", cidrs, err)
				}
				c, err := p.Transport(time.Second).DialContext(t.Context(), "tcp", net.JoinHostPort(tc.addr, "9"))
				if err == nil {
					c.Close()
				}
				if !errors.Is(err, netpolicy.ErrBlockedAddress) && !errors.Is(err, syscall.EAFNOSUPPORT) {
					t.Errorf("%v: dial: %v", cidrs, err)
				}
			}
			p := loopback(tc.inner)
			if err := p.CheckAddr(ip); err != nil {
				t.Errorf("%s listed: CheckAddr: %v", tc.inner, err)
			}
			if err := p.CheckURL(u); err != nil {
				t.Errorf("%s listed: CheckURL: %v", tc.inner, err)
			}
		})
	}
}

// TestZonedAddressesBlocked: an IPv6 zone (fe80::1%eth0) must not slip past
// the prefix checks, at URL check and at dial time, whatever is allowed.
func TestZonedAddressesBlocked(t *testing.T) {
	everything := []netip.Prefix{netip.MustParsePrefix("::/0")}
	for _, p := range []netpolicy.Policy{{AllowHTTP: true}, {AllowHTTP: true, PrivateCIDRs: everything}} {
		for _, s := range []string{"fe80::1%eth0", "fd00:ec2::254%eth0", "2606:4700:4700::1111%en0", "fe80::1"} {
			if err := p.CheckAddr(netip.MustParseAddr(s)); !errors.Is(err, netpolicy.ErrBlockedAddress) {
				t.Errorf("%+v: %s allowed", p, s)
			}
		}
		for _, raw := range []string{"http://[fe80::1%25eth0]/", "http://[fe80::1%25eth0]:8080/x", "https://[fd00:ec2::254%25en0]/"} {
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.CheckURL(u); !errors.Is(err, netpolicy.ErrBlockedAddress) {
				t.Errorf("%+v: %s allowed by CheckURL", p, raw)
			}
		}
		// A zone on an otherwise allowed address: only Orbit's own check refuses it.
		c, err := p.Transport(time.Second).DialContext(t.Context(), "tcp", "[::1%lo]:9")
		if err == nil {
			c.Close()
		}
		if !errors.Is(err, netpolicy.ErrBlockedAddress) && !errors.Is(err, syscall.EAFNOSUPPORT) {
			t.Errorf("%+v: zoned address dialled: %v", p, err)
		}
	}
	p := netpolicy.Policy{AllowHTTP: true}
	if _, err := p.Fetch(t.Context(), p.Client(time.Second), "http://[fe80::1%25lo0]:80/", 1024); !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Fatalf("zoned fetch: %v", err)
	}
}

// TestMappedIPv4IsJudgedAsIPv4: ::ffff:10.0.0.1 is the IPv4 address 10.0.0.1, so
// a listed ::/0 does not open it; only a range that holds 10.0.0.1 does.
func TestMappedIPv4IsJudgedAsIPv4(t *testing.T) {
	mapped := netip.MustParseAddr("::ffff:10.0.0.1")
	for _, tc := range []struct {
		name  string
		cidrs []string
		allow bool
	}{
		{"nothing listed", nil, false},
		{"::/0 listed", []string{"::/0"}, false},
		{"10.0.0.0/8 listed", []string{"10.0.0.0/8"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := loopback(tc.cidrs...).CheckAddr(mapped); (err == nil) != tc.allow {
				t.Errorf("CheckAddr(%s) = %v, allowed want %v", mapped, err, tc.allow)
			}
		})
	}
}

// TestLocalUseNAT64: 64:ff9b:1::/48 does not say where its IPv4 address is, so
// it is read in every RFC 6052 layout. It opens only when every candidate is in
// a listed IPv4 range; a listed IPv6 range, or ::/0, never opens it.
func TestLocalUseNAT64(t *testing.T) {
	for _, tc := range []struct {
		name, addr string
		inner      []string // ranges that hold every candidate
		partial    []string // ranges that miss one
	}{
		// 10.0.0.1 in one layout, 8.8.8.8 in /96: both must be listed.
		{"/48", "64:ff9b:1:a00:0:100:808:808", []string{"10.0.0.0/8", "8.8.8.8/32"}, []string{"10.0.0.0/8"}},
		{"/56", "64:ff9b:1:a:0:1:808:808", []string{"10.0.0.0/8", "8.8.8.8/32"}, []string{"10.0.0.0/8"}},
		{"/64", "64:ff9b:1:0:a:0:108:808", []string{"10.0.0.0/8", "1.8.8.8/32"}, []string{"10.0.0.0/8"}},
		// Every candidate inside one range.
		{"/48 in one range", "64:ff9b:1:a00:0:100:a00:1", []string{"10.0.0.0/8"}, []string{"10.0.0.0/32"}},
		{"/56 in one range", "64:ff9b:1:a:0:1:a00:1", []string{"10.0.0.0/8"}, []string{"10.0.0.0/32"}},
		{"/64 in one range", "64:ff9b:1:0:a:0:a00:1", []string{"10.0.0.0/8"}, []string{"10.0.0.1/32"}},
		{"/96", "64:ff9b:1::a00:1", []string{"10.0.0.0/8"}, []string{"192.168.0.0/16"}},
		{"/96 public", "64:ff9b:1::808:808", []string{"8.8.8.8/32"}, []string{"10.0.0.0/8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.addr)
			u := &url.URL{Scheme: "http", Host: "[" + tc.addr + "]"}
			for _, cidrs := range [][]string{nil, {"::/0"}, {"64:ff9b:1::/48"}, tc.partial, append([]string{"::/0"}, tc.partial...)} {
				p := loopback(cidrs...)
				if err := p.CheckAddr(ip); !errors.Is(err, netpolicy.ErrBlockedAddress) {
					t.Errorf("%v: CheckAddr: %v", cidrs, err)
				}
				if err := p.CheckURL(u); !errors.Is(err, netpolicy.ErrBlockedAddress) {
					t.Errorf("%v: CheckURL: %v", cidrs, err)
				}
				c, err := p.Transport(time.Second).DialContext(t.Context(), "tcp", net.JoinHostPort(tc.addr, "9"))
				if err == nil {
					c.Close()
				}
				if !errors.Is(err, netpolicy.ErrBlockedAddress) && !errors.Is(err, syscall.EAFNOSUPPORT) {
					t.Errorf("%v: dial: %v", cidrs, err)
				}
			}
			p := loopback(tc.inner...)
			if err := p.CheckAddr(ip); err != nil {
				t.Errorf("%v: CheckAddr: %v", tc.inner, err)
			}
			if err := p.CheckURL(u); err != nil {
				t.Errorf("%v: CheckURL: %v", tc.inner, err)
			}
		})
	}
}

// TestLocalUseNAT64Metadata: a metadata address in any layout stays blocked,
// whatever is listed.
func TestLocalUseNAT64Metadata(t *testing.T) {
	p := loopback("0.0.0.0/0", "::/0")
	for _, tc := range []struct{ layout, addr string }{
		{"/48", "64:ff9b:1:a9fe:a9:fe00:808:808"},
		{"/56", "64:ff9b:1:a9:fe:a9fe:808:808"},
		{"/64", "64:ff9b:1:0:a9:fea9:fe00:0"},
		{"/96", "64:ff9b:1::a9fe:a9fe"},
	} {
		t.Run(tc.layout, func(t *testing.T) {
			err := p.CheckAddr(netip.MustParseAddr(tc.addr))
			if !errors.Is(err, netpolicy.ErrBlockedAddress) || !strings.Contains(err.Error(), "169.254.169.254") {
				t.Errorf("CheckAddr(%s) = %v", tc.addr, err)
			}
		})
	}
}

// TestSpecialRangesRefusedByDefault: special-purpose ranges inside 2000::/3 and
// 192.88.99.0/24 are refused unless a listed range holds them.
func TestSpecialRangesRefusedByDefault(t *testing.T) {
	var p netpolicy.Policy
	for _, s := range []string{"3fff::1", "3fff:fff::1", "2001:2::1", "192.88.99.1"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); !errors.Is(err, netpolicy.ErrBlockedAddress) {
			t.Errorf("%s allowed by default: %v", s, err)
		}
	}
}

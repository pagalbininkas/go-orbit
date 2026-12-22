package reqmeta

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}
	for _, tc := range []struct {
		name, remote string
		xff          []string
		want         string
	}{
		{"direct peer", "192.0.2.1:5000", nil, "192.0.2.1"},
		{"spoofed header from an untrusted peer", "192.0.2.1:5000", []string{"198.51.100.9"}, "192.0.2.1"},
		{"one hop", "10.0.0.1:5000", []string{"198.51.100.9"}, "198.51.100.9"},
		{"spoofed left entry", "10.0.0.1:5000", []string{"203.0.113.66, 198.51.100.9"}, "198.51.100.9"},
		{"header lines in order", "10.0.0.1:5000", []string{"203.0.113.66", "198.51.100.9", "10.0.0.2"}, "198.51.100.9"},
		{"entry with a port", "10.0.0.1:5000", []string{"198.51.100.9:443"}, "198.51.100.9"},
		{"mapped peer", "[::ffff:10.0.0.1]:5000", []string{"198.51.100.9"}, "198.51.100.9"},
		{"malformed only entry", "10.0.0.1:5000", []string{"not-an-address"}, "10.0.0.1"},
		{"malformed entry keeps the last valid hop", "10.0.0.1:5000", []string{"198.51.100.9, junk, 10.0.0.2"}, "10.0.0.2"},
		{"empty entry keeps the last valid hop", "10.0.0.1:5000", []string{"198.51.100.9,, 10.0.0.2"}, "10.0.0.2"},
		{"every hop trusted", "10.0.0.1:5000", []string{"10.0.0.3, 10.0.0.2"}, "10.0.0.3"},
		{"peer is not an address", "pipe", nil, "pipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := ClientIP(r, trusted); got != tc.want {
				t.Errorf("ClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

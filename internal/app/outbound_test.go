package app

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// TestOutboundPolicies covers the policy of every feature that connects to
// user-supplied addresses, with the default configuration and with
// allowed_cidrs opened as wide as they go. Every address is tried as a URL
// and, when it must be refused, as a dial.
func TestOutboundPolicies(t *testing.T) {
	const (
		public  = iota // always reachable
		private        // reachable only where allowed_cidrs lists it
		never          // never reachable, whatever is listed
	)
	addrs := []struct {
		name, addr string
		class      int
	}{
		{"public v4", "93.184.216.34", public},
		{"public v6", "2606:4700:4700::1111", public},
		{"NAT64 of public", "64:ff9b::5db8:d822", public},
		{"loopback v4", "127.0.0.1", private},
		{"loopback v6", "::1", private},
		{"loopback mapped", "::ffff:127.0.0.1", private},
		{"private 10/8", "10.1.2.3", private},
		{"private 172.16/12", "172.16.0.1", private},
		{"private 192.168/16", "192.168.1.1", private},
		{"unique local", "fd12:3456::1", private},
		{"CGNAT", "100.64.1.1", private},
		{"NAT64 of private", "64:ff9b::a00:1", private},
		{"6to4 of private", "2002:c0a8:101::1", private},
		{"link-local v4", "169.254.1.1", never},
		{"link-local v6", "fe80::1", never},
		{"metadata v4", "169.254.169.254", never},
		{"metadata mapped", "::ffff:169.254.169.254", never},
		{"metadata Alibaba", "100.100.100.200", never},
		{"metadata Azure", "168.63.129.16", never},
		{"metadata Oracle v4", "192.0.0.192", never},
		{"metadata AWS v6", "fd00:ec2::254", never},
		{"metadata Google v6", "fd20:ce::254", never},
		{"metadata Oracle v6", "fd00:c1::a9fe:a9fe", never},
		{"metadata Scaleway v6", "fd00:42::42", never},
		{"NAT64 of metadata", "64:ff9b::a9fe:a9fe", never},
		{"NAT64 local use of metadata", "64:ff9b:1::a9fe:a9fe", never},
		{"6to4 of metadata", "2002:a9fe:a9fe::1", never},
		{"Teredo of metadata", "2001:0:4136:e378:8000:63bf:5601:5601", never},
		{"multicast v4", "224.0.0.1", never},
		{"multicast v6", "ff02::1", never},
		{"unspecified v4", "0.0.0.0", never},
		{"unspecified v6", "::", never},
		{"zoned loopback", "::1%lo", never},
		{"zoned link-local", "fe80::1%lo", never},
		{"zoned unique local", "fd12:3456::1%lo", never},
		{"zoned public", "2606:4700:4700::1111%lo", never},
	}
	var open config.Config
	open.Webhooks.AllowedCIDRs = []string{"0.0.0.0/0", "::/0"}
	open.Calendar.AllowedCIDRs = []string{"0.0.0.0/0", "::/0"}

	for _, cfg := range []struct {
		name string
		p    outboundPolicies
		open bool
	}{
		{"default", newOutboundPolicies(netpolicy.Policy{}, &config.Config{}), false},
		{"everything listed", newOutboundPolicies(netpolicy.Policy{}, &open), true},
	} {
		for _, caller := range []struct {
			name   string
			p      netpolicy.Policy
			http   bool // plain http URLs are accepted
			listed bool // allowed_cidrs applies
		}{
			{"attachments", cfg.p.Attachments, true, false},
			{"links", cfg.p.Links, true, false},
			{"push", cfg.p.Push, false, false},
			{"oauth metadata", cfg.p.OAuthMetadata, false, false},
			{"people and webhooks", cfg.p.Webhooks, true, cfg.open},
			{"calendar", cfg.p.Calendar, true, cfg.open},
		} {
			t.Run(cfg.name+"/"+caller.name, func(t *testing.T) {
				if err := caller.p.CheckURL(&url.URL{Scheme: "http", Host: "example.com"}); caller.http && err != nil ||
					!caller.http && !errors.Is(err, netpolicy.ErrScheme) {
					t.Errorf("plain http: %v", err)
				}
				dial := caller.p.Transport(time.Second).DialContext
				for _, a := range addrs {
					allowed := a.class == public || a.class == private && caller.listed
					hostport := net.JoinHostPort(a.addr, "9")
					addrErr := caller.p.CheckAddr(netip.MustParseAddr(a.addr))
					urlErr := caller.p.CheckURL(&url.URL{Scheme: "https", Host: hostport})
					if allowed {
						if addrErr != nil || urlErr != nil {
							t.Errorf("%s (%s) refused: %v, %v", a.name, a.addr, addrErr, urlErr)
						}
						continue
					}
					if !errors.Is(addrErr, netpolicy.ErrBlockedAddress) || !errors.Is(urlErr, netpolicy.ErrBlockedAddress) {
						t.Errorf("%s (%s) allowed: %v, %v", a.name, a.addr, addrErr, urlErr)
					}
					c, err := dial(t.Context(), "tcp", hostport)
					if err == nil {
						c.Close()
					}
					if !errors.Is(err, netpolicy.ErrBlockedAddress) && !errors.Is(err, syscall.EAFNOSUPPORT) {
						t.Errorf("%s (%s) dialled: %v", a.name, a.addr, err)
					}
				}
			})
		}
	}
}

// TestOutboundPoliciesDoNotShareRanges: a range listed for one feature stays
// out of the others, and the base policy is not modified.
func TestOutboundPoliciesDoNotShareRanges(t *testing.T) {
	base := netpolicy.Policy{PrivateCIDRs: append(make([]netip.Prefix, 0, 8), netip.MustParsePrefix("127.0.0.0/8"))}
	var cfg config.Config
	cfg.Webhooks.AllowedCIDRs = []string{"192.168.1.0/24"}
	cfg.Calendar.AllowedCIDRs = []string{"10.0.0.0/8"}
	p := newOutboundPolicies(base, &cfg)
	lan, corp, loop := netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("127.0.0.1")
	if p.Webhooks.CheckAddr(lan) != nil || p.Webhooks.CheckAddr(corp) == nil || p.Webhooks.CheckAddr(loop) != nil {
		t.Error("webhooks policy")
	}
	if p.Calendar.CheckAddr(corp) != nil || p.Calendar.CheckAddr(lan) == nil || p.Calendar.CheckAddr(loop) != nil {
		t.Error("calendar policy")
	}
	if p.Attachments.CheckAddr(lan) == nil || p.Attachments.CheckAddr(corp) == nil || p.Attachments.CheckAddr(loop) != nil {
		t.Error("attachments policy")
	}
}

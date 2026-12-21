package app

import (
	"net/netip"
	"slices"

	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// outboundPolicies are the network policies of the features that connect to
// user-supplied addresses, one per purpose, so that a private range opened
// for one never widens another.
type outboundPolicies struct {
	Attachments   netpolicy.Policy
	Links         netpolicy.Policy
	Push          netpolicy.Policy
	OAuthMetadata netpolicy.Policy
	// Webhooks is used when a persona is saved and on every delivery.
	Webhooks netpolicy.Policy
	Calendar netpolicy.Policy
}

// newOutboundPolicies derives every policy from base (Options.FetchPolicy)
// and the operator's allowed_cidrs. Plain http is allowed only where users may
// enter http URLs; push endpoints and OAuth metadata documents are https.
func newOutboundPolicies(base netpolicy.Policy, c *config.Config) outboundPolicies {
	policy := func(allowHTTP bool, cidrs []string) netpolicy.Policy {
		p := netpolicy.Policy{PrivateCIDRs: slices.Clone(base.PrivateCIDRs), AllowHTTP: allowHTTP}
		for _, s := range cidrs {
			if pre, err := netip.ParsePrefix(s); err == nil { // validated by internal/config
				p.PrivateCIDRs = append(p.PrivateCIDRs, pre)
			}
		}
		return p
	}
	return outboundPolicies{
		Attachments:   policy(true, nil),
		Links:         policy(true, nil),
		Push:          policy(false, nil),
		OAuthMetadata: policy(false, nil),
		Webhooks:      policy(true, c.Webhooks.AllowedCIDRs),
		Calendar:      policy(true, c.Calendar.AllowedCIDRs),
	}
}

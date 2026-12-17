package dnswatch

import (
	"context"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// Asks the real servers every check of DefaultDomains, as the taskworker's
// watch does: each domain's authority, 9.9.9.9 and 8.8.8.8. It needs the
// network, so it runs only with URNETWORK_DNSWATCH_LIVE=1, and it judges the
// AddressLb names only when URNETWORK_DNSWATCH_LB_ADDRESSES lists the lb's
// addresses, comma separated (the addresses of versions[0].lb.interfaces in
// vault services.yml, which public DNS serves). Run it after changing
// DefaultDomains or our DNS: every observed check must match.
func TestDefaultDomainsLive(t *testing.T) {
	if os.Getenv("URNETWORK_DNSWATCH_LIVE") != "1" {
		t.Skip("set URNETWORK_DNSWATCH_LIVE=1 to ask the real servers")
	}
	inputs := &Inputs{}
	for _, value := range strings.Split(os.Getenv("URNETWORK_DNSWATCH_LB_ADDRESSES"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			inputs.LbAddresses = append(inputs.LbAddresses, netip.MustParseAddr(value))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	resolverSettings := DefaultResolverSettings()
	quad9 := NewRecursiveResolver("9.9.9.9:53", resolverSettings)
	for _, domain := range DefaultDomains() {
		sources := map[string]Resolver{
			"9.9.9.9": quad9,
			"8.8.8.8": NewRecursiveResolver("8.8.8.8:53", resolverSettings),
		}
		authority, err := AuthorityResolver(ctx, quad9, domain, resolverSettings)
		if err != nil {
			t.Errorf("%s: no authority: %v", domain.Name, err)
		} else {
			sources["authoritative"] = authority
		}
		for source, resolver := range sources {
			results := CheckDomain(ctx, resolver, domain, inputs, &CheckSettings{
				Authoritative: source == "authoritative",
				Concurrency:   8,
			})
			for _, result := range results {
				switch result.Outcome {
				case OutcomeMismatch:
					t.Errorf("%s %s %s: %s", source, result.Name, result.Type, result.Detail)
				case OutcomeUnobserved:
					t.Logf("%s %s %s: unobserved (%s)", source, result.Name, result.Type, result.Detail)
				}
			}
		}
	}
}

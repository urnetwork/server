package providertunnel

import (
	"context"
	"net/url"
	"testing"
)

// SN25 providers may refuse outbound mail (TCP 25, 465 and 587) on their own
// hosts with no loss of score, eligibility or quality (owner decision,
// 2026-12-17). The provider tunnel grants a URL probe, or a hop of its
// redirects, only on 443, so no probe through a provider dials a mail port, in
// either IP family.
func TestProviderUrlProbeNeverDialsMailPorts(t *testing.T) {
	transport := &providerHttpTransport{}
	for _, port := range []string{"25", "465", "587"} {
		target, err := url.Parse("https://mail.example:" + port + "/")
		if err != nil {
			t.Fatal(err)
		}
		for _, ipVersion := range []int{4, 6} {
			for _, redirect := range []bool{false, true} {
				if _, err := transport.ProviderUrlProbeFamilyContext(context.Background(), target, redirect, ipVersion); err == nil {
					t.Errorf("a URL probe to mail port %s was granted (IPv%d, redirect %t)", port, ipVersion, redirect)
				}
			}
		}
	}
	target, err := url.Parse("https://mail.example/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.ProviderUrlProbeFamilyContext(context.Background(), target, false, 4); err != nil {
		t.Fatalf("the URL probe on 443 was refused: %v", err)
	}
}

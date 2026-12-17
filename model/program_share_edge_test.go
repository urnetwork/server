package model

import (
	"slices"
	"testing"
)

// Names used by the fixed page are unavailable even before their first
// listener appears. Malformed hashes are reserved too.
func TestCustomHostRefusesProgramsLabel(t *testing.T) {
	for _, label := range []string{"programs-xzc4wjqf", "programs-short"} {
		if _, err := dnsCustomHostOwnerLabel(label+".example.test.", "example.test."); err == nil {
			t.Fatal("accepted a custom owner on a reserved host")
		}
	}
	if _, err := dnsCustomHostOwnerLabel("app.example.test.", "example.test."); err != nil {
		t.Fatal(err)
	}
}

// An ordinary standing endpoint may fit only because the fixed pages
// consume no units. The pages themselves must never be selected for a cut.
func TestDowngradeLeavesShareHost(t *testing.T) {
	names := []*TlsPublishedName{{Host: "programs-xzc4wjqf", Port: 443},
		{Host: "programs-234567ab.design", Port: 443}, {Host: "app", Port: 443}}
	if got := tlsDowngradeSuspendHosts(names, 1, DefaultTlsSuspensionSettings()); len(got) != 0 {
		t.Fatal("a share consumed an endpoint", got)
	}
	if got := tlsDowngradeSuspendHosts(names, 0, DefaultTlsSuspensionSettings()); !slices.Equal(got, []string{"app"}) {
		t.Fatal("wrong downgrade set", got)
	}
}

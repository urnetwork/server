// Verify share-host reservation, signed wildcard policy, downgrade and abuse scanning.
package model

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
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

// A verified network can serve the fixed page without a publish grant
// and without also publishing its apex.
func TestDnsEdgeWildcardForVerifiedNetwork(t *testing.T) {
	grants := dnsEdgeVerifiedZoneGrants(&DnsEdgePublished{ProgramSharesAllowed: true}, time.Unix(1800000000, 0), nil, true)
	if !grants.Network.Wildcard || grants.Network.Apex {
		t.Fatal(grants)
	}
}

// A disabled share policy cannot reserve the wildcard with a stale grant.
// An independent ordinary endpoint can still keep its records.
func TestDnsEdgeWildcardNotUnderOff(t *testing.T) {
	now := time.Unix(1800000000, 0)
	published := &DnsEdgePublished{ScopeLabels: []string{"design"}, Names: []*sidecar.AclPublishedName{
		{Host: "programs-xzc4wjqf", Port: 443}, {Host: "programs-xzc4wjqf.design", Port: 443}}}
	if got := dnsEdgeVerifiedZoneGrants(published, now, nil, true); got.Network.Wildcard || got.ScopeWildcards["design"] {
		t.Fatal(got)
	}
	published.Names = append(published.Names, &sidecar.AclPublishedName{Host: "app", Port: 443})
	if got := dnsEdgeVerifiedZoneGrants(published, now, nil, true); !got.Network.Wildcard || got.ScopeWildcards["design"] {
		t.Fatal(got)
	}
}

// Scope wildcards follow the verified network and the same sharing policy.
func TestDnsEdgeScopeWildcardForScopedShare(t *testing.T) {
	published := &DnsEdgePublished{ProgramSharesAllowed: true, ScopeLabels: []string{"design", "eng"}}
	grants := dnsEdgeVerifiedZoneGrants(published, time.Unix(1800000000, 0), nil, true)
	if !grants.ScopeWildcards["design"] || !grants.ScopeWildcards["eng"] || grants.ScopeWildcards["other"] {
		t.Fatal(grants)
	}
}

// With sharing off, a verified network's wildcard and its scopes' stand for the computers that may serve assistants,
// whose host no grant names; the apex stays the grants'. Unverified, or with a state read in part, nothing stands.
func TestDnsEdgeWildcardForTheComputersThatServeAssistants(t *testing.T) {
	now := time.Unix(1800000000, 0)
	published := &DnsEdgePublished{AssistantsAllowed: true, ScopeLabels: []string{"design", "eng"}}
	got := dnsEdgeVerifiedZoneGrants(published, now, nil, true)
	if !got.Network.Wildcard || got.Network.Apex || !got.ScopeWildcards["design"] || !got.ScopeWildcards["eng"] || len(got.ScopeWildcards) != 2 {
		t.Fatal(got)
	}
	if got := dnsEdgeVerifiedZoneGrants(published, now, nil, false); got.Network.Wildcard || got.ScopeWildcards["design"] {
		t.Fatal(got)
	}
	if DnsEdgePublishedOf(nil, nil, now).AssistantsAllowed || DnsEdgePublishedOf(nil, &sidecar.ConfigState{}, now).AssistantsAllowed {
		t.Fatal("a state that was not read lets computers serve")
	}
}

// Neither missing policy nor missing verification implies sharing.
func TestDnsEdgeUnverifiedZoneStaysEmpty(t *testing.T) {
	published := &DnsEdgePublished{ProgramSharesAllowed: true, ScopeLabels: []string{"design"}}
	now := time.Unix(1800000000, 0)
	if got := dnsEdgeVerifiedZoneGrants(published, now, nil, false); got.Network.Wildcard || got.ScopeWildcards["design"] {
		t.Fatal(got)
	}
	if got := dnsEdgeVerifiedZoneGrants(nil, now, nil, true); got.Network.Wildcard {
		t.Fatal(got)
	}
}

// The published-names pass needs only the listener's canonical host.
// Ordinary granted names come from the projection in a hosted network.
func TestAbuseScanNamesIncludeLiveShareHosts(t *testing.T) {
	want := []string{"tls/443/programs-xzc4wjqf", "tls/443/programs-xzc4wjqf.design"}
	names := append(slices.Clone(want), "tls/8443/programs-xzc4wjqf", "tls/443/programs-xzc4wjqf/path",
		"tls/443/programs-short", "tls/443/app", "smtp/25/mx")
	got := programShareLeases(names)
	if !slices.Equal(got, want) || len(names) != 7 {
		t.Fatal(got)
	}
}

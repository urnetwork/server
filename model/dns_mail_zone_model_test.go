//go:build sidecar_pending

package model

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// GET /network/dns names the zone that takes a domain's CNAMEs' place once the network has a key under the domain and
// its name servers answer such zones, says when the last check found it here, and leaves it out for a domain that is
// set by names.
func TestNetworkDnsNamesTheMailZoneItAnswers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newSmtpApiWorld(t, ctx)
		testSmtpVerifyDomain(ctx, world.networkId, testSmtpCustomDomain)
		change := func(sql string, arg string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, world.networkId, testSmtpCustomDomain, arg))
			})
		}
		change(`UPDATE network_domain SET acme_token = $3 WHERE network_id = $1 AND domain = $2`, strings.Repeat("a", 26))
		testSmtpCustomDomainTier(t, NetworkTierTeam)
		SetNetworkDomainResolver(newTestDomainResolver())
		t.Cleanup(func() { SetNetworkDomainResolver(nil) })
		settings := dnsservice.DefaultDnsSettings()
		settings.Delegated.Enabled = true
		previous := dnsZoneSettings
		dnsZoneSettings = func() *dnsservice.DnsSettings { return settings }
		t.Cleanup(func() { dnsZoneSettings = previous })
		zoneOf := func() *sidecar.DnsMailZone {
			view, err := GetNetworkDns(ctx, world.root, world.networkId)
			if err != nil || len(view.CustomDomains) != 1 {
				t.Fatalf("the network's dns: %+v, %v", view, err)
			}
			return view.CustomDomains[0].MailZone
		}

		if zone := zoneOf(); zone != nil {
			t.Fatalf("a zone before any key: %+v", zone)
		}
		if _, err := testSmtpPublishSigner(t, ctx, world.caller, newTestSmtpCustomDomainSigner(t, testSmtpCustomDomain)); err != nil {
			t.Fatal(err)
		}
		// what the customer types at its registrar has no final dot
		bareRoot := strings.TrimSuffix(world.root, ".")
		zone := zoneOf()
		if zone == nil || zone.Name != "ur._domainkey."+testSmtpCustomDomain || zone.Set ||
			!slices.Equal(zone.NameServers, []string{"ns1." + bareRoot, "ns2." + bareRoot}) {
			t.Fatalf("the zone: %+v", zone)
		}

		now := server.NowUtc()
		check := &mailDnsCheck{domain: testSmtpCustomDomain, kind: "custom", lastCheck: now, lastPass: &now}
		check.Owner, check.Type, check.State = zone.Name+".", "NS", "ok"
		store := func(state string) {
			check.State = state
			server.Tx(ctx, func(tx server.PgTx) { check.store(ctx, tx, world.networkId) })
		}
		if store("ok"); !zoneOf().Set {
			t.Error("a zone that the last check found here")
		}
		if store("missing"); zoneOf().Set {
			t.Error("a zone that the last check missed")
		}

		change(`UPDATE network_domain SET mail_delegation = $3 WHERE network_id = $1 AND domain = $2`, "cname")
		if zone := zoneOf(); zone != nil {
			t.Errorf("a domain that is set by names: %+v", zone)
		}
		change(`UPDATE network_domain SET mail_delegation = $3 WHERE network_id = $1 AND domain = $2`, "ns")
		settings.Delegated.Enabled = false
		if zone := zoneOf(); zone != nil {
			t.Errorf("a zone that no name server answers: %+v", zone)
		}
	})
}

//go:build sidecar_pending

package model

// The address of a name that went to another network (sidecar DESIGN-NAMES.md, S6 and S9): nobody ever gets a mail that was
// meant for the network before, and the address isn't the new network's before the old one's 90 days are over.

import (
	"context"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func TestNetworkNameAddressComesWithoutTheMail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		const name = "ravenwood"
		day := 24 * time.Hour
		// the holder has the name's address, with its mail
		holder := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		rename := func(networkId server.Id, name string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET network_name = $2 WHERE network_id = $1`, networkId, name))
			})
		}
		rename(holder.networkId, name)
		mail := func(world *testDnsRecordsWorld) {
			if _, err := EnableMail(ctx, world.networkId, world.root); err != nil {
				t.Fatal(err)
			}
			if _, err := DnsSetMailRecords(ctx, world.networkId, world.root, true); err != nil {
				t.Fatal(err)
			}
		}
		certified := func(world *testDnsRecordsWorld) {
			if _, err := world.claimAlias(ctx, name); err != nil {
				t.Fatal(err)
			}
			if _, err := DnsAliasCertified(ctx, world.root, world.networkId, name, server.NowUtc()); err != nil {
				t.Fatal(err)
			}
		}
		mail(holder)
		certified(holder)
		alias := name + "." + holder.root
		view, healthy := holder.view(t, ctx)
		requireDnsViewAnswer(t, view, healthy, alias, dns.TypeMX, dns.RcodeSuccess, "10 mx."+alias)

		// another network in the same root gets the name by its X account
		claimant := *holder
		claimant.networkId, claimant.apex = testDnsNetwork(t, ctx, holder.root)
		holder.abuse.Set(connect.Id(claimant.networkId), sidecar.AbuseStandingStandard, true)
		userId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET admin_user_id = $2 WHERE network_id = $1`, claimant.networkId, userId))
		})
		names := &testNetworkNames{
			ctx: ctx, now: server.NowUtc().Add(-120 * day), holderId: holder.networkId, claimantId: claimant.networkId,
			claimantSession: session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: claimant.networkId, UserId: userId}),
		}
		start := names.now
		claim := names.claim(t, names.proof(testNetworkNameXId, name), NetworkNameOfferHeld, NetworkNameReasonNone)
		names.now = start.Add(7 * day)
		names.check(t, claim, &NetworkNameXReading{Read: true, Handle: name})
		names.requireNames(t, claim.NextName, name)

		// for 90 days it is still the holder's, with its mail, and not the new network's
		view, healthy = holder.view(t, ctx)
		requireDnsViewAnswer(t, view, healthy, alias, dns.TypeMX, dns.RcodeSuccess, "10 mx."+alias)
		if count, _, err := TombstoneRetiredDnsAliases(ctx, start.Add(96*day)); err != nil || count != 0 {
			t.Fatalf("89 days after the move %d addresses ended, %v", count, err)
		}
		if _, err := claimant.claimAlias(ctx, name); err == nil {
			t.Fatal("the new network got an address that the old one still has")
		}
		if count, _, err := TombstoneRetiredDnsAliases(ctx, start.Add(97*day+time.Minute)); err != nil || count != 1 {
			t.Fatalf("90 days after the move %d addresses ended, %v", count, err)
		}

		// then the address is the new network's, and nobody's for mail
		mail(&claimant)
		certified(&claimant)
		view, healthy = holder.view(t, ctx)
		requireDnsViewAnswer(t, view, healthy, claimant.apex, dns.TypeMX, dns.RcodeSuccess, "10 mx."+claimant.apex)
		for _, host := range []string{alias, "maple-1234." + alias} {
			// it says so itself: "no mail here" (RFC 7505)
			requireDnsViewAnswer(t, view, healthy, host, dns.TypeMX, dns.RcodeSuccess, "0 .")
		}
		if moved := GetMovedNetworkNameAddresses(ctx, "", 10); len(moved) != 1 || moved[0].Name != name {
			t.Errorf("the moved addresses are %+v", moved)
		}
		if after := GetMovedNetworkNameAddresses(ctx, name, 10); len(after) != 0 {
			t.Errorf("after the last address come %+v", after)
		}

		// and a third network, with the name or without, gets it by no way
		third := *holder
		third.networkId, third.apex = testDnsNetwork(t, ctx, holder.root)
		holder.abuse.Set(connect.Id(third.networkId), sidecar.AbuseStandingStandard, true)
		if _, err := third.claimAlias(ctx, name); err == nil {
			t.Error("a third network claimed the address")
		}
	})
}

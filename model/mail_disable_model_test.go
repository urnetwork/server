//go:build sidecar_pending

package model

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// MAILDNS-2. Turning mail off puts the zone back to its mail-off set: the null MX at the apex and the wildcard, and no
// mail host, envelope, policy or receiver key left; the route and the status go with it, the key retires, a second
// disable writes nothing, and a later enable is a new one. A member who is no admin turns nothing off.
func TestMailDisableRestoresTheMailOffZone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, owner := newTestDomainTeam(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		off := testDnsZoneLines(t, ctx, root, apex)
		enabled, err := EnableMail(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		receiverId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			if _, err := UpsertMailHostKeyInTx(ctx, tx, &MailHostKey{
				NetworkId: networkId, Host: "mx", ReceiverSidecarId: receiverId, SpkiSha256: bytes.Repeat([]byte{7}, mailHostKeySpkiHashByteCount),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := DnsPutTlsaInTx(ctx, tx, networkId, root, "mx", nil); err != nil {
				t.Fatal(err)
			}
		}, server.TxReadCommitted)
		if lines := testDnsZoneLines(t, ctx, root, apex); slices.Equal(lines, off) {
			t.Fatal("the enable wrote no record")
		}

		member := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
		if err := DisableMail(member, root); !errors.Is(err, ErrMailDnsRefused) {
			t.Fatalf("a member turned mail off: %v", err)
		}
		if GetMailNetwork(ctx, networkId) == nil || testMailRoute(t, ctx, label) == nil {
			t.Fatal("a refused disable changed the network's mail")
		}

		if err := DisableMail(owner, root); err != nil {
			t.Fatal(err)
		}
		if lines := testDnsZoneLines(t, ctx, root, apex); !slices.Equal(lines, off) {
			t.Fatalf("mail off serves\n%v\nwant\n%v", lines, off)
		}
		if status, err := GetMailStatus(ctx, networkId); err != nil || status.Enabled || testMailRoute(t, ctx, label) != nil {
			t.Fatalf("mail off reads %+v, %v", status, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			for _, row := range getDnsZoneRowsInTx(ctx, conn, root, networkId) {
				if row.set.Type == dns.TypeTLSA {
					t.Errorf("a receiver's key is still published: %+v", row.set)
				}
			}
			published := 0
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM mail_host_key WHERE network_id = $1 AND state = $2`,
				networkId, string(MailHostKeyStatePublished)).Scan(&published))
			if published != 0 {
				t.Errorf("%d receiver keys are still published", published)
			}
		})

		state, err := GetDnsRootState(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if err := DisableMail(owner, root); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, state.Serial)
		again, err := EnableMail(ctx, networkId, root)
		if err != nil || !again.CreateTime.After(enabled.CreateTime) {
			t.Fatalf("a later enable %+v, %v", again, err)
		}
	})
}

// The person who turns mail off leaves as it commits. The network's mail is off, and its route goes with it at once
// rather than at the pass.
func TestMailDisableTakesTheRouteThoughItsPersonLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, owner := newTestDomainTeam(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		if testMailRoute(t, ctx, label) == nil {
			t.Fatal("the enable wrote no route")
		}

		leaving := session.NewLocalClientSession(ctx, "192.0.2.4:3000", owner.ByJwt)
		defer leaving.Cancel()
		Testing_DnsWriteBarrier = func(name string, barrierRoot string) {
			if name == DnsWriteBarrierAfter && barrierRoot == root {
				leaving.Cancel()
			}
		}
		defer func() { Testing_DnsWriteBarrier = nil }()
		if err := DisableMail(leaving, root); err != nil {
			t.Fatal(err)
		}
		if leaving.Ctx.Err() == nil {
			t.Fatal("the disable wrote no record, so its person never left")
		}
		if GetMailNetwork(ctx, networkId) != nil {
			t.Fatal("mail is still on")
		}
		if route := testMailRoute(t, ctx, label); route != nil {
			t.Fatalf("the network's mail is off and it still routes: %+v", route)
		}
	})
}

// A restoring root refuses the disable whole, so mail stays on in every table.
func TestMailDisableOnARestoringRootWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "mail-"+userId.String(), userId)
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
		t.Cleanup(owner.Cancel)
		if err := SetDnsRestoring(ctx, root, true); err != nil {
			t.Fatal(err)
		}
		if err := DisableMail(owner, root); err == nil {
			t.Fatal("a restoring root took the disable")
		}
		if GetMailNetwork(ctx, networkId) == nil {
			t.Fatal("a refused disable turned mail off")
		}
	})
}

//go:build sidecar_pending

// Trace public mail key observations through the current identity binding.
// The synthetic devices and domain never leave the isolated database.
package model

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// Store the two failed checks needed for a persistent finding.
func testMailDnsDeviceFinding(ctx context.Context, networkId server.Id, domain string, record MailRecord) {
	now := server.NowUtc()
	first := now.Add(-DefaultMailDnsSettings().FirstRetry)
	row := &mailDnsCheck{
		MailRecord: record, domain: domain, kind: "label",
		firstFail: &first, lastCheck: now, failCount: 2,
	}
	server.Tx(ctx, func(tx server.PgTx) {
		row.store(ctx, tx, networkId)
	})
}

// A sender may use a child client. Show the active source device, never the
// child name or an earlier binding. A member gets neither the name nor a fix.
func TestMailDnsSenderDevicePrompt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, owner := newTestDomainTeam(t, ctx)
		payTestTeam(t, ctx, networkId)
		root := testDnsRoot(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		domain := label + "." + strings.TrimSuffix(root, ".")
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "sam-laptop", "")
		child := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		Testing_CreateDevice(ctx, networkId, server.NewId(), child.ClientId, "child", "")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET source_client_id = $1 WHERE client_id = $2", clientId, child.ClientId))
		})
		if result, _ := BindSidecarIdentity(ctx, child, server.NowUtc()); result != SidecarBindAppended {
			t.Fatal("missing current sender")
		}
		key := &smtpedgeservice.SmtpDkimKey{
			Selector: "sender", Domain: domain, NetworkId: sidecar.Id(networkId),
			SidecarId: sidecar.Id(child.SidecarId), Algorithm: SmtpDkimAlgorithmRsaSha256, PublicKey: []byte("public fixture"),
		}
		if added, err := InsertSmtpDkimKey(ctx, key, server.NowUtc()); err != nil || !added {
			t.Fatalf("selector: %v", err)
		}
		record := MailRecord{Owner: key.Selector + "._domainkey." + domain + ".", Type: "TXT", State: "missing", Reason: "missing", Want: smtpDkimRecordValue(key.PublicKey)}
		testMailDnsDeviceFinding(ctx, networkId, domain, record)
		checkOwner := func(name string) {
			t.Helper()
			answer, err := GetMailRecords(owner, false, false, false)
			if err != nil || len(answer.Domains) != 1 || answer.Domains[0].Device != name || answer.Domains[0].Prompt != "fix" {
				t.Fatalf("unexpected sender prompt for %q: %v", name, err)
			}
		}
		checkOwner("sam-laptop")
		foreign, _ := newTestDomainTeam(t, ctx)
		foreignClient := server.NewId()
		Testing_CreateDevice(ctx, foreign, server.NewId(), foreignClient, "another team", "")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET source_client_id = $1 WHERE client_id = $2", foreignClient, child.ClientId))
		})
		checkOwner("")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET source_client_id = $1 WHERE client_id = $2", clientId, child.ClientId))
		})
		checkOwner("sam-laptop")
		for _, role := range []NetworkMemberRole{NetworkMemberRoleMember, NetworkMemberRoleNetworkAdmin} {
			member := newTestTeamMemberSession(t, ctx, networkId, role, false)
			answer, err := GetMailRecords(member, false, false, false)
			if err != nil || len(answer.Domains) != 1 || answer.Domains[0].Device != "" || answer.Domains[0].Prompt != "ask_admin" || len(answer.Fixes) > 0 {
				t.Fatalf("unexpected prompt for %s: %v", role, err)
			}
		}
		stale := record
		stale.Want = smtpDkimRecordValue([]byte("older fixture"))
		testMailDnsDeviceFinding(ctx, networkId, domain, stale)
		checkOwner("")
		testMailDnsDeviceFinding(ctx, networkId, domain, record)
		moved := testSidecarBindingRecord(t, networkId, child.SidecarId, child.IdentityPublicKey, 2)
		if result, _ := BindSidecarIdentity(ctx, moved, server.NowUtc()); result != SidecarBindAppended {
			t.Fatal("move failed")
		}
		checkOwner("")
		movedDevice := server.NewId()
		Testing_CreateDevice(ctx, networkId, movedDevice, moved.ClientId, "unsafe\nname", "")
		checkOwner("")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE device SET device_name = $1 WHERE device_id = $2", "new-laptop", movedDevice))
		})
		checkOwner("new-laptop")
		if !SetSidecarIdentityRevoked(ctx, moved.SidecarId, server.NowUtc()) {
			t.Fatal("revoke failed")
		}
		checkOwner("")
	})
}

// Two distinct receivers may publish the same hash and have the same name.
// One label would misidentify the device responsible for the whole set.
func TestMailDnsReceiverDevicePrompt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, owner := newTestDomainTeam(t, ctx)
		payTestTeam(t, ctx, networkId)
		root := testDnsRoot(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		domain := label + "." + strings.TrimSuffix(root, ".")
		digest := make([]byte, mailHostKeySpkiHashByteCount)
		digest[0] = 0xab
		record := MailRecord{Owner: dnsTlsaOwner("mx", domain+"."), Type: "TLSA", State: "wrong", Reason: "wrong", Want: "3 1 1 " + strings.ToUpper(hex.EncodeToString(digest))}
		testMailDnsDeviceFinding(ctx, networkId, domain, record)
		for _, expected := range []string{"receiver", ""} {
			binding := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
			Testing_CreateDevice(ctx, networkId, server.NewId(), binding.ClientId, "receiver", "")
			if result, _ := BindSidecarIdentity(ctx, binding, server.NowUtc()); result != SidecarBindAppended {
				t.Fatal("missing receiver binding")
			}
			server.Tx(ctx, func(tx server.PgTx) {
				key := &MailHostKey{NetworkId: networkId, ReceiverSidecarId: binding.SidecarId, Host: "mx", SpkiSha256: digest}
				if changed, err := UpsertMailHostKeyInTx(ctx, tx, key); err != nil || !changed {
					t.Fatalf("receiver key: %v", err)
				}
			})
			answer, err := GetMailRecords(owner, false, false, false)
			if err != nil || len(answer.Domains) != 1 || answer.Domains[0].Device != expected {
				t.Fatalf("unexpected receiver prompt for %q: %v", expected, err)
			}
		}
	})
}

//go:build sidecar_pending

package model

import (
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// MAILDNS-5. While either monitor reports that the names every network shares fail, a network with mail on reads the
// fault as the operators', with no fix; a network with mail off reads its own records alone. The report's end shows
// what the records say again, and a person's own fix is never hidden behind it.
func TestMailDnsSharedFaultReadsAsTheOperators(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		defer Testing_SetDnsUserRoot(root)()
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{}})
		job.Alarm = func(reason string, page bool) {}
		newNetwork := func(mail bool) (server.Id, *session.ClientSession) {
			networkId, userId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, "mail-"+userId.String(), userId)
			if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
			if mail {
				if _, err := EnableMail(ctx, networkId, root); err != nil {
					t.Fatal(err)
				}
			}
			now := server.NowUtc()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
				t.Fatal(err)
			}
			owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
			t.Cleanup(owner.Cancel)
			return networkId, owner
		}
		danaId, dana := newNetwork(true)
		_, quiet := newNetwork(false)
		prompt := func(who *session.ClientSession) string {
			t.Helper()
			answer, err := GetMailRecords(who, false, false, false)
			if err != nil || len(answer.Domains) != 1 || len(answer.Fixes) != 0 && answer.Domains[0].Prompt != "fix" {
				t.Fatalf("records %+v: %v", answer, err)
			}
			return answer.Domains[0].Prompt
		}
		put := func(source string, fault bool) {
			t.Helper()
			if err := PutMailDnsShared(ctx, root, source, fault); err != nil {
				t.Fatal(err)
			}
		}
		if got := prompt(dana); got != "hidden" {
			t.Fatalf("before any report: %s", got)
		}
		put(dnsservice.DnsCanarySourceOutside, true)
		if got := []string{prompt(dana), prompt(quiet)}; got[0] != "ours" || got[1] != "hidden" {
			t.Fatalf("with the outside monitor's report: %v", got)
		}
		put(dnsservice.DnsCanarySourceSite, false)
		if got := prompt(dana); got != "ours" {
			t.Fatalf("the other monitor took the report back: %s", got)
		}
		label := GetNetworkLabel(ctx, danaId, root)
		selector := MailRecord{Owner: "sel._domainkey." + label + "." + root, Type: "TXT", State: "missing", Reason: "missing", Want: "v=DKIM1; k=rsa; p=AA"}
		testMailDnsDeviceFinding(ctx, danaId, label+"."+root[:len(root)-1], selector)
		if got := prompt(dana); got != "fix" {
			t.Fatalf("her own fault behind the operators': %s", got)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_dns_check WHERE network_id=$1 AND owner=$2`, danaId, selector.Owner))
		})
		put(dnsservice.DnsCanarySourceOutside, false)
		if got := prompt(dana); got != "hidden" {
			t.Fatalf("once the monitor passed: %s", got)
		}
	})
}

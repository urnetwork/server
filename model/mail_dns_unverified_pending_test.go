//go:build sidecar_pending

package model

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// MAILDNS-2. An unverified network's zone has no MTA-STS record while mail is on, and the check says why with nothing
// asked of DNS, so its mail settings can offer Verify; once verified the record is one like any other, and with mail
// off it is not listed at all.
func TestMailDnsUnverifiedPolicyReadsByDesign(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, userId, apex := testDnsUnverifiedNetwork(t, ctx, root)
		// a read of it would answer as missing
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{"_mta-sts." + apex + " TXT": ""}})
		job.Alarm = func(reason string, page bool) {}
		policy := func() *mailDnsCheck {
			t.Helper()
			now := server.NowUtc()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
				t.Fatal(err)
			}
			var found *mailDnsCheck
			server.Tx(ctx, func(tx server.PgTx) {
				for _, row := range mailDnsRows(ctx, tx, networkId) {
					if row.Owner == "_mta-sts."+apex {
						found = row
					}
				}
			})
			return found
		}
		if row := policy(); row != nil {
			t.Fatalf("mail off lists the policy: %+v", row)
		}
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		if row := policy(); row == nil || row.State != "by_design" || row.Reason != mailDnsUnverified || row.Want != "" || row.prompt(job.Settings, true) != "hidden" {
			t.Fatalf("an unverified network's policy reads %+v", row)
		}
		testAddPasswordAuth(t, ctx, userId, UserAuthTypeEmail, true)
		if !UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("the network is not verified")
		}
		if row := policy(); row == nil || row.State == "by_design" || !strings.HasPrefix(row.Want, "v=STSv1; id=") {
			t.Fatalf("a verified network's policy reads %+v", row)
		}
	})
}

//go:build sidecar_pending

// Expose a synthetic verified Team to the external package that imports the
// real handlers. No production hook can override the zone or its authorities.
package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Owner and member credentials are for the same Team. Only the enrolled
// client may read its records and only the owner's account may grant consent.
type TestingMailDmarcDomain struct {
	Root      string
	Domain    string
	Owner     string
	Member    string
	Client    string
	networkId server.Id
	owner     *session.ClientSession
	member    *session.ClientSession
}

// The customer controls its public TXT. The service controls a separate
// report host and zone, whose contents come from the actual DNS projection.
func NewTestingMailDmarcDomain(t testing.TB) *TestingMailDmarcDomain {
	t.Helper()
	ctx := t.Context()
	root := testDnsRoot(t, ctx)
	settings := dnsservice.DefaultDnsSettings()
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	previous := dnsZoneSettings
	dnsZoneSettings = func() *dnsservice.DnsSettings { return settings }
	t.Cleanup(func() { dnsZoneSettings = previous })
	t.Cleanup(Testing_SetDnsUserRoot(root))
	domain := "shop-" + server.NewId().String()[:8] + ".example"
	networkId, owner, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
	member := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
	if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
		t.Fatal(err)
	}
	deviceId, clientId := server.NewId(), server.NewId()
	Testing_CreateDevice(ctx, networkId, deviceId, clientId, "mail", "mail")
	return &TestingMailDmarcDomain{
		Root: root, Domain: domain, networkId: networkId, owner: owner, member: member,
		Owner:  "Bearer " + owner.ByJwt.Testing_Sign(),
		Member: "Bearer " + member.ByJwt.Testing_Sign(),
		Client: "Bearer " + owner.ByJwt.Client(deviceId, clientId).Testing_Sign(),
	}
}

// Read the served TXT for a consent target from the current snapshot.
func (self *TestingMailDmarcDomain) Policy(t testing.TB, owner string) string {
	t.Helper()
	rows := testDnsSnapshotRows(t, t.Context(), self.Root)
	set := rows[dnsservice.DnsRecordKey{Owner: owner, Type: dns.TypeTXT}]
	return mailDnsValues(&set)
}

// Use the customer-supplied record only for its own name. A managed target
// must match the actual DNS row or the simulated edge outage becomes visible.
func (self *TestingMailDmarcDomain) Observe(t testing.TB, now time.Time, rrtype, value, target string, missingTarget bool) {
	t.Helper()
	host := &testingMailDmarcHost{
		fakeMailDnsHost: fakeMailDnsHost{values: map[string]string{"_dmarc." + self.Domain + ". " + rrtype: value}},
		target:          target,
	}
	if target != "" {
		served := self.Policy(t, target)
		if missingTarget {
			served = ""
		}
		host.values[target+" TXT"] = served
	}
	job := NewMailDnsJob(host)
	if err := job.check(t.Context(), self.networkId, self.Root, &MailDnsPass{Before: now}, now); err != nil {
		t.Fatal(err)
	}
	if missingTarget && host.targetReads != 1 || value != target && host.targetReads != 0 {
		t.Fatalf("%s %q requested its managed TXT %d times", rrtype, value, host.targetReads)
	}
}

// Count managed TXT observations independently of the CNAME.
type testingMailDmarcHost struct {
	fakeMailDnsHost
	target      string
	targetReads int
}

// A host lookup is always scoped to the network's own zone.
func (self *testingMailDmarcHost) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	if q.Kind == "label" && q.Owner == self.target && q.Type == "TXT" {
		self.targetReads++
	}
	return self.fakeMailDnsHost.ReadMailRecord(ctx, q)
}

// Supply the same fourteen-day two-reporter sample used by the schedule tests.
func (self *TestingMailDmarcDomain) Reports(t testing.TB, now time.Time, failing bool) {
	t.Helper()
	mailDnsScheduleReports(t, t.Context(), self.networkId, self.Domain, now, failing)
}

// Manual fallback cannot drop the customer's reporting addresses or supply
// an old policy when a fresh authoritative read is required.
func TestMailDnsDmarcManualConsent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := NewTestingMailDmarcDomain(t)
		now := server.NowUtc().Truncate(time.Microsecond)
		const original = "v=DMARC1; p=quarantine; rua=mailto:a@shop.example; ruf=mailto:f@shop.example"
		var manual *MailDnsConnectHost
		args := &MailDnsConnectArgs{Domain: world.Domain, Groups: []string{"dmarc"}}
		world.Observe(t, now.Add(-DefaultMailDnsSettings().StaleAfter-time.Minute), "TXT", original, "", false)
		if change, err := manual.Connect(args, world.owner, world.Root); !errors.Is(err, ErrMailDnsPending) || change != nil {
			t.Fatalf("stale manual response %+v %v", change, err)
		}
		world.Observe(t, now, "TXT", original, "", false)
		change, err := manual.Connect(args, world.owner, world.Root)
		if err != nil || len(change.Records) != 1 || change.ApplyUrl != "" ||
			change.Records[0].Want != original+"; adkim=s" || change.Records[0].Have != original {
			t.Fatalf("manual response %+v %v", change, err)
		}
	})
}

// Only an admin sees the policy comparison. The public observation and
// wrong state remain visible to a member, without changing the next read.
func TestMailDnsDmarcAdminNotice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := NewTestingMailDmarcDomain(t)
		now := server.NowUtc().Truncate(time.Microsecond)
		const current = "v=DMARC1; p=none; adkim=s"
		world.Observe(t, now.Add(-time.Minute), "TXT", "v=DMARC1; p=quarantine; adkim=s", "", false)
		world.Observe(t, now, "TXT", current, "", false)
		for _, who := range []*session.ClientSession{world.member, world.owner} {
			wantReason := ""
			if who == world.owner {
				wantReason = "dmarc_weakened"
			}
			answer, err := GetMailRecords(who, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, zone := range answer.Domains {
				for _, record := range zone.Records {
					if record.Owner == "_dmarc."+world.Domain+"." && record.Type == "TXT" {
						found = record.State == "wrong" && record.Reason == wantReason && record.Have == current
					}
				}
			}
			if !found {
				t.Fatalf("missing wrong state with reason %q", wantReason)
			}
		}
	})
}

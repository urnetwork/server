//go:build sidecar_pending

// Feed the reporting and DNS jobs against one verified domain's private database.
package model

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// Insert 14 complete reporting days from two independent reporters. The failing
// window includes ten unauthenticated messages at one prefix out of 140 messages.
func mailDnsScheduleReports(t testing.TB, ctx context.Context, networkId server.Id, domain string, now time.Time, failing bool) {
	t.Helper()
	reporters := []string{"first.example", "second.example"}
	for i := range 14 {
		report := smtpTestAggregate(reporters[i%2], smtpTestReportId(), sidecar.Id(networkId), 10)
		report.Day, report.ArrivalTime = smtpUtcDay(now).AddDate(0, 0, -i-1), now
		report.Counts[0].Domain = domain
		source := smtpedgeservice.SmtpDmarcSource{Domain: domain, Prefix: netip.MustParsePrefix("203.0.113.0/24"), MessageCount: 10, DkimPass: true}
		if i == 0 && failing {
			report.Counts[0].DkimPassCount = 0
			source.DkimPass = false
		}
		inserted, err := insertSmtpAggregate(ctx, report, networkId, []smtpedgeservice.SmtpDmarcSource{source})
		if err != nil || !inserted {
			t.Fatalf("report %d inserted %v, %v", i, inserted, err)
		}
	}
	server.Tx(ctx, func(tx server.PgTx) {
		sample := mailDmarcWindowInTx(ctx, tx, networkId, domain, now)
		if sample.days != 14 || sample.reporters != 2 || sample.messages != 140 ||
			failing && sample.failingCount != 10 || !failing && sample.failingCount != 0 {
			t.Fatalf("failing %v, unexpected coverage %+v", failing, sample)
		}
	})
}

// A real source holds enforcement before the first step, between steps and after
// reject. Clean windows advance exactly once and preserve the original subdomain floor.
func TestMailDnsScheduleManagement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		domain := "shop-" + server.NewId().String()[:8] + ".example"
		networkId, owner, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		settings := dnsservice.DefaultDnsSettings()
		settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
		previous := dnsZoneSettings
		dnsZoneSettings = func() *dnsservice.DnsSettings { return settings }
		t.Cleanup(func() { dnsZoneSettings = previous })
		if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		name := "_dmarc." + domain + "."
		host := &fakeMailDnsHost{values: map[string]string{name + " TXT": "v=DMARC1; p=none; sp=reject"}}
		job := NewMailDnsJob(host)
		check := func(at time.Time) {
			t.Helper()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: at}, at); err != nil {
				t.Fatal(err)
			}
		}
		check(server.NowUtc().Truncate(time.Microsecond))
		change, err := ManageMailDmarc(&MailDnsManageArgs{Domain: domain, Manage: true}, owner, root)
		if err != nil || len(change.Records) != 1 || change.Records[0].Type != "CNAME" {
			t.Fatalf("manage %+v, %v", change, err)
		}
		target := dnsservice.DnsRecordKey{Owner: change.Records[0].Want, Type: dns.TypeTXT}
		delete(host.values, name+" TXT")
		host.values[name+" CNAME"] = target.Owner
		var start time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
                SELECT dmarc_since FROM network_domain WHERE network_id=$1 AND domain=$2
            `, networkId, domain).Scan(&start))
		})
		serial := testDnsRootSerial(t, ctx, root)
		const failure = "unsigned 10 203.0.113.0/24"
		const window = 30 * 24 * time.Hour
		for _, point := range []struct {
			after       time.Duration
			addReports  bool
			stage, hold string
			since       time.Duration
			writes      uint64
		}{
			{stage: "none"},
			{after: window - time.Microsecond, stage: "none"},
			{after: window, addReports: true, stage: "none", hold: failure},
			{after: 2 * window, addReports: true, stage: "quarantine", since: 2 * window, writes: 1},
			{after: 3*window - time.Microsecond, stage: "quarantine", since: 2 * window, writes: 1},
			{after: 3 * window, addReports: true, stage: "quarantine", hold: failure, since: 2 * window, writes: 1},
			{after: 4 * window, addReports: true, stage: "reject", since: 4 * window, writes: 2},
			{after: 5 * window, addReports: true, stage: "reject", hold: failure, since: 4 * window, writes: 2},
		} {
			now := start.Add(point.after)
			if point.addReports {
				mailDnsScheduleReports(t, ctx, networkId, domain, now, point.hold != "")
			}
			check(now)
			answer, err := GetMailRecords(owner, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(answer.Domains, func(zone *MailDomain) bool { return zone.Domain == domain })
			if i < 0 {
				t.Fatal("verified domain disappeared")
			}
			zone := answer.Domains[i]
			if zone.Management != "managed" || zone.Stage != point.stage || zone.Hold != point.hold || zone.Since != start.Add(point.since).UnixMilli() {
				t.Fatalf("after %v: management %q stage %q hold %q since %d", point.after, zone.Management, zone.Stage, zone.Hold, zone.Since)
			}
			record := testDnsSnapshotRows(t, ctx, root)[target]
			served := mailDnsValues(&record)
			if !strings.Contains(served, "; p="+point.stage+";") || !strings.Contains(served, "; sp=reject") || !strings.Contains(served, "; adkim=s") {
				t.Fatalf("after %v: served policy does not preserve %q and the floor", point.after, point.stage)
			}
			requireDnsSerial(t, ctx, root, serial+point.writes)
		}
	})
}

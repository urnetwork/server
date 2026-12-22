//go:build sidecar_pending

// Run the mail records job on private stores with a controlled authoritative host.
package model

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// Sixty networks need the same repair across several batches. The breaker must page before
// a write for that kind, while an unrelated missing mail exchanger is repaired in the same pass.
func TestMailDnsScheduleBreaker(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		const count = 60
		apexes := make([]string, count)
		for i := range apexes {
			_, apexes[i] = testDnsNetwork(t, ctx, root)
		}
		job := NewMailDnsJob(&fakeMailDnsHost{})
		job.Settings.BatchSize = 17
		var pages []string
		job.Alarm = func(reason string, page bool) {
			if !page {
				t.Errorf("unexpected warning %s", reason)
			}
			pages = append(pages, reason)
		}
		run := func(now time.Time) map[string]bool {
			t.Helper()
			var pass *MailDnsPass
			// Each network can be backfilled, checked and repaired once, with two phase boundaries.
			for range 3*(count/job.Settings.BatchSize+1) + 2 {
				next, err := job.Run(ctx, root, pass, now)
				if err != nil {
					t.Fatal(err)
				}
				if next == nil {
					if pass == nil || !pass.Repair {
						t.Fatal("job ended before the repair phase")
					}
					return pass.Allowed
				}
				pass = next
			}
			t.Fatal("mail records pass did not finish")
			return nil
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		if allowed := run(now); len(allowed) != 0 || len(pages) != 0 {
			t.Fatalf("healthy pass: decisions %v, pages %v", allowed, pages)
		}
		serial := testDnsRootSerial(t, ctx, root)
		now = now.Add(time.Hour)
		var removed int64
		server.Tx(ctx, func(tx server.PgTx) {
			removed = server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_dns_record WHERE root=$1 AND
				  ((owner LIKE '*.%' AND rrtype=$2) OR (owner=$3 AND rrtype=$4))
			`, root, dns.TypeTXT, apexes[0], dns.TypeMX)).RowsAffected()
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET mail_records_due=$2 WHERE root=$1", root, now))
		})
		if removed != count+1 {
			t.Fatalf("fault removed %d records", removed)
		}
		allowed := run(now)
		if ok, found := allowed["*.TXT"]; !found || ok || !allowed["MX"] || !slices.Equal(pages, []string{"repair_breaker *.TXT 60"}) {
			t.Fatalf("decisions %v, pages %v", allowed, pages)
		}
		var observed int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(DISTINCT c.network_id) FROM mail_dns_check c
				JOIN network_dns_zone z USING (network_id)
				WHERE z.root=$1 AND c.last_check_time=$2 AND c.owner LIKE '*.%'
				  AND c.rrtype='TXT' AND c.state='missing' AND c.reason='hosted_drift'
				  AND c.repair_pass IS NULL AND c.fixed_by IS NULL
			`, root, now).Scan(&observed))
		})
		if observed != count {
			t.Fatalf("observed %d of %d missing wildcard records", observed, count)
		}
		rows := testDnsSnapshotRows(t, ctx, root)
		for _, apex := range apexes {
			if _, found := rows[dnsservice.DnsRecordKey{Owner: "*." + apex, Type: dns.TypeTXT}]; found {
				t.Fatalf("repaired a blocked wildcard at %s", apex)
			}
		}
		if mx := rows[dnsservice.DnsRecordKey{Owner: apexes[0], Type: dns.TypeMX}]; !slices.Equal(mx.Rdata, []string{"0 ."}) {
			t.Fatalf("independent repair: %+v", mx)
		}
		requireDnsSerial(t, ctx, root, serial+1)

		// the rota releases the kind for the count it read, and the next pass alone repairs it, in its batches
		later := now.Add(time.Minute)
		for _, refused := range []struct {
			kind     string
			networks int
		}{{kind: "*.TXT", networks: count - 1}, {kind: "MX", networks: count}, {kind: "elsewhere.TXT", networks: count}} {
			if due, err := ReleaseMailDnsRepairs(ctx, root, refused.kind, refused.networks, later, job.Settings); !errors.Is(err, ErrMailDnsRelease) || due != 0 {
				t.Fatalf("released %s for %d: %d, %v", refused.kind, refused.networks, due, err)
			}
		}
		if due, err := ReleaseMailDnsRepairs(ctx, root, "*.TXT", count, later, job.Settings); err != nil || due != count {
			t.Fatalf("released %d networks: %v", due, err)
		}
		pages = nil
		if allowed := run(later); !allowed["*.TXT"] || len(pages) != 0 {
			t.Fatalf("after the release: decisions %v, pages %v", allowed, pages)
		}
		rows = testDnsSnapshotRows(t, ctx, root)
		for _, apex := range apexes {
			if _, found := rows[dnsservice.DnsRecordKey{Owner: "*." + apex, Type: dns.TypeTXT}]; !found {
				t.Fatalf("the released pass left the wildcard at %s", apex)
			}
		}
		requireDnsSerial(t, ctx, root, serial+1+count)

		// the release was that pass's alone
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "DELETE FROM network_dns_record WHERE root=$1 AND owner LIKE '*.%' AND rrtype=$2", root, dns.TypeTXT))
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET mail_records_due=$2 WHERE root=$1", root, later))
		})
		if allowed := run(later.Add(time.Hour)); allowed["*.TXT"] || !slices.Equal(pages, []string{"repair_breaker *.TXT 60"}) {
			t.Fatalf("the same fault again: decisions %v, pages %v", allowed, pages)
		}
	})
}

// Losing a managed alias leaves the last policy in DNS. One failure stays quiet, two an hour
// apart surface the loss. Restoring the alias clears the hold and starts a fresh removal window.
func TestMailDnsScheduleLostCname(t *testing.T) {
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
		host := &fakeMailDnsHost{values: map[string]string{name + " TXT": "v=DMARC1; p=quarantine; sp=reject"}}
		job := NewMailDnsJob(host)
		check := func(now time.Time) {
			t.Helper()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
				t.Fatal(err)
			}
		}
		check(server.NowUtc().Truncate(time.Microsecond))
		change, err := ManageMailDmarc(&MailDnsManageArgs{Domain: domain, Manage: true}, owner, root)
		if err != nil || len(change.Records) != 1 || change.Records[0].Type != "CNAME" {
			t.Fatalf("management %+v, %v", change, err)
		}
		target := dnsservice.DnsRecordKey{Owner: change.Records[0].Want, Type: dns.TypeTXT}
		initial := testDnsSnapshotRows(t, ctx, root)[target]
		if len(initial.Rdata) != 1 || !strings.Contains(initial.Rdata[0], "p=quarantine") || !strings.Contains(initial.Rdata[0], "sp=reject") {
			t.Fatalf("initial policy %+v", initial)
		}
		serial := testDnsRootSerial(t, ctx, root)
		start := server.NowUtc().Truncate(time.Microsecond).Add(time.Hour)
		delete(host.values, name+" TXT")
		const secondLoss = 48 * time.Hour
		const expiry = secondLoss + 90*24*time.Hour
		for _, step := range []struct {
			elapsed time.Duration
			missing bool
			hold    string
			expired bool
		}{
			{},
			{elapsed: time.Hour, missing: true},
			{elapsed: 2*time.Hour - time.Microsecond, missing: true},
			{elapsed: 2 * time.Hour, missing: true, hold: "removed"},
			{elapsed: 24 * time.Hour},
			{elapsed: secondLoss, missing: true},
			{elapsed: secondLoss + time.Hour, missing: true, hold: "removed"},
			{elapsed: expiry - time.Microsecond, missing: true, hold: "removed"},
			{elapsed: expiry, missing: true, expired: true},
		} {
			host.values[name+" CNAME"] = target.Owner
			if step.missing {
				host.values[name+" CNAME"] = ""
			}
			check(start.Add(step.elapsed))
			answer, err := GetMailRecords(owner, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(answer.Domains, func(zone *MailDomain) bool { return zone.Domain == domain })
			if i < 0 {
				t.Fatal("verified domain disappeared")
			}
			zone := answer.Domains[i]
			served, present := testDnsSnapshotRows(t, ctx, root)[target]
			if step.expired {
				if present || zone.Management != "" {
					t.Fatalf("expired policy still present at %v", step.elapsed)
				}
				requireDnsSerial(t, ctx, root, serial+1)
				continue
			}
			if !present || !slices.Equal(served.Rdata, initial.Rdata) || zone.Management != "managed" || zone.Stage != "quarantine" || zone.Hold != step.hold {
				t.Fatalf("after %v: policy %+v, management %q, stage %q, hold %q", step.elapsed, served, zone.Management, zone.Stage, zone.Hold)
			}
			requireDnsSerial(t, ctx, root, serial)
		}
	})
}

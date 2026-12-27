//go:build sidecar_pending

// Check domain ownership, consent and retention against the linked mail DNS tables.
package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/urnetwork/server/session"
)

// Supply controlled values and an optional failure state to the record worker.
type fakeMailDnsHost struct {
	values map[string]string
	state  string
}

// Start with the expected value and substitute the configured observation for this question.
func (self *fakeMailDnsHost) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	answer := MailDnsObservation{State: "ok", Have: q.Want}
	if value, ok := self.values[q.Owner+" "+q.Type]; ok {
		answer.Have = value
		if value == "" {
			answer.State = "missing"
		} else if value != q.Want {
			answer.State = "wrong"
		}
	}
	if self.state != "" {
		answer.State = self.state
	}
	return MailDnsEvidence{Authorities: []MailDnsObservation{answer, answer}, Validators: [2]MailDnsObservation{answer, answer}}
}

// A stale source row takes one journal repair after backfill. A serving
// disagreement with the correct database row takes no journal serial.
func TestMailDnsJobRepairsOnlyItsRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		now := server.NowUtc().Truncate(time.Microsecond)
		reader := &fakeMailDnsHost{values: map[string]string{}}
		job := NewMailDnsJob(reader)
		var alarms []string
		job.Alarm = func(reason string, page bool) { alarms = append(alarms, reason) }
		pass, err := job.Run(ctx, root, nil, now)
		if err != nil || pass == nil {
			t.Fatalf("backfill %+v %v", pass, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_dns_record WHERE network_id=$1 AND root=$2 AND owner=$3 AND rrtype=$4
			`, networkId, root, "*."+apex, dns.TypeTXT))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_zone SET mail_records_due=$2 WHERE network_id=$1`, networkId, now))
		})
		for i := 0; i < 5 && pass != nil; i++ {
			pass, err = job.Run(ctx, root, pass, now)
			if err != nil {
				t.Fatal(err)
			}
		}
		if pass != nil {
			t.Fatal("bounded pass did not finish")
		}
		requireDnsSerial(t, ctx, root, 2)
		row := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: "*." + apex, Type: dns.TypeTXT}]
		if len(row.Rdata) != 1 || row.Rdata[0] != `"v=spf1 -all"` {
			t.Fatalf("wildcard repair %+v", row)
		}
		now = now.Add(25 * time.Hour)
		reader.values[apex+" MX"] = "10 other.example."
		if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, 2)
		if len(alarms) != 1 || alarms[0] != "edge_disagreement" {
			t.Fatalf("operator alarms %v", alarms)
		}
	})
}

// The database fails one network's repair. The pass tries it again, warns once at the second failure in a row, asks no
// one for anything until two checks an hour apart both found the record gone, and repairs it once the write goes through.
func TestMailDnsRepairWriteFails(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{}})
		var alarms []string
		job.Alarm = func(reason string, page bool) { alarms = append(alarms, fmt.Sprintf("%s %t", reason, page)) }
		run := func(pass *MailDnsPass, now time.Time) (*MailDnsPass, error) {
			t.Helper()
			for range 8 {
				next, err := job.Run(ctx, root, pass, now)
				if err != nil || next == nil {
					return next, err
				}
				pass = next
			}
			t.Fatal("bounded pass did not finish")
			return nil, nil
		}
		sql := func(statement string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, statement, args...)) })
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		if _, err := run(nil, now); err != nil {
			t.Fatal(err)
		}
		sql(`DELETE FROM network_dns_record WHERE network_id=$1 AND owner=$2 AND rrtype=$3`, networkId, "*."+apex, dns.TypeTXT)
		sql(`CREATE FUNCTION test_refuse_dns_record() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''synthetic write failure''; END'`)
		sql(`CREATE TRIGGER test_refuse_dns_record BEFORE INSERT ON network_dns_record FOR EACH ROW EXECUTE FUNCTION test_refuse_dns_record()`)
		prompt := func() string {
			t.Helper()
			rows := mailDnsRowsOf(ctx, networkId)
			for _, domain := range mailDnsDisplay(rows, true, job.Settings).Domains {
				if domain.Domain == strings.TrimSuffix(apex, ".") {
					return domain.Prompt
				}
			}
			return ""
		}
		for index, want := range []string{"hidden", "ours"} {
			now = now.Add(2 * time.Hour)
			sql(`UPDATE network_dns_zone SET mail_records_due=$2 WHERE network_id=$1`, networkId, now)
			alarms = nil
			pass, err := run(nil, now)
			for range 3 {
				if err == nil || pass == nil || !pass.Repair {
					t.Fatalf("a failed write gave pass %+v, %v", pass, err)
				}
				pass, err = run(pass, now)
			}
			if !slices.Equal(alarms, []string{"network_repair_failed false"}) || prompt() != want {
				t.Fatalf("after check %d the alarms are %v and the prompt %q", index+1, alarms, prompt())
			}
		}
		sql(`DROP TRIGGER test_refuse_dns_record ON network_dns_record`)
		now = now.Add(time.Minute)
		sql(`UPDATE network_dns_zone SET mail_records_due=$2 WHERE network_id=$1`, networkId, now)
		if pass, err := run(nil, now); err != nil || pass != nil || prompt() != "hidden" {
			t.Fatalf("after the fault: pass %+v, %v, prompt %q", pass, err, prompt())
		}
		if _, found := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: "*." + apex, Type: dns.TypeTXT}]; !found {
			t.Fatal("the record was not written again")
		}
	})
}

// The database refuses the repair of the network a pass comes to first. The pass repairs every other, tries that one
// NetworkTries times, warns once and ends without it, and its next check, within the first retry's wait, repairs it.
func TestMailDnsPassGoesPastAFailingNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		owners := map[server.Id]string{}
		networkIds := []server.Id{}
		for range 3 {
			networkId, apex := testDnsNetwork(t, ctx, root)
			owners[networkId] = "*." + apex
			networkIds = append(networkIds, networkId)
		}
		slices.SortFunc(networkIds, func(a server.Id, b server.Id) int { return strings.Compare(a.String(), b.String()) })
		refusedId := networkIds[0]
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{}})
		// a batch of one holds the refused network alone, whatever else is due
		job.Settings.BatchSize = 1
		var alarms []string
		job.Alarm = func(reason string, page bool) { alarms = append(alarms, fmt.Sprintf("%s %t", reason, page)) }
		run := func(now time.Time) (failedCount int) {
			t.Helper()
			var pass *MailDnsPass
			for range 40 {
				next, err := job.Run(ctx, root, pass, now)
				if err != nil {
					failedCount++
				}
				if next == nil {
					return failedCount
				}
				pass = next
			}
			t.Fatalf("the pass did not end: %+v", pass)
			return failedCount
		}
		sql := func(statement string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, statement, args...)) })
		}
		written := func(networkId server.Id) bool {
			_, found := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: owners[networkId], Type: dns.TypeTXT}]
			return found
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		if failedCount := run(now); failedCount != 0 {
			t.Fatalf("the first pass failed %d times", failedCount)
		}
		for _, networkId := range networkIds {
			sql(`DELETE FROM network_dns_record WHERE network_id=$1 AND owner=$2 AND rrtype=$3`, networkId, owners[networkId], dns.TypeTXT)
		}
		sql(fmt.Sprintf(`CREATE FUNCTION test_refuse_dns_network() RETURNS trigger LANGUAGE plpgsql AS
			$refuse$ BEGIN IF NEW.network_id = '%s' THEN RAISE EXCEPTION 'synthetic write failure'; END IF; RETURN NEW; END $refuse$`, refusedId))
		sql(`CREATE TRIGGER test_refuse_dns_network BEFORE INSERT ON network_dns_record FOR EACH ROW EXECUTE FUNCTION test_refuse_dns_network()`)
		now = now.Add(2 * time.Hour)
		sql(`UPDATE network_dns_zone SET mail_records_due=$2 WHERE root=$1`, root, now)
		if failedCount := run(now); failedCount != job.Settings.NetworkTries || !slices.Equal(alarms, []string{"network_repair_failed false"}) {
			t.Fatalf("the pass failed %d times and raised %v", failedCount, alarms)
		}
		for _, networkId := range networkIds {
			if written(networkId) != (networkId != refusedId) {
				t.Fatalf("after the pass the record of %s, of whom %s is refused: %t", networkId, refusedId, written(networkId))
			}
		}
		var due time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT mail_records_due FROM network_dns_zone WHERE network_id=$1`, refusedId).Scan(&due))
		})
		if !now.Before(due) || now.Add(job.Settings.FirstRetry).Before(due) {
			t.Fatalf("the refused network is due %v after the pass", due.Sub(now))
		}
		sql(`DROP TRIGGER test_refuse_dns_network ON network_dns_record`)
		alarms = nil
		if failedCount := run(now.Add(job.Settings.FirstRetry)); failedCount != 0 || len(alarms) != 0 || !written(refusedId) {
			t.Fatalf("after the fault the pass failed %d times, raised %v and left the record written %t", failedCount, alarms, written(refusedId))
		}

		// nor does any other wait for one whose zone's row takes no write, so that its next check cannot be put off either
		for _, networkId := range networkIds {
			sql(`DELETE FROM network_dns_record WHERE network_id=$1 AND owner=$2 AND rrtype=$3`, networkId, owners[networkId], dns.TypeTXT)
		}
		now = now.Add(4 * time.Hour)
		sql(`UPDATE network_dns_zone SET mail_records_due=$2 WHERE root=$1`, root, now)
		sql(`CREATE TRIGGER test_refuse_dns_network BEFORE UPDATE ON network_dns_zone FOR EACH ROW EXECUTE FUNCTION test_refuse_dns_network()`)
		if failedCount := run(now); failedCount != job.Settings.NetworkTries {
			t.Fatalf("with a zone's row that takes no write the pass failed %d times", failedCount)
		}
		for _, networkId := range networkIds {
			if written(networkId) != (networkId != refusedId) {
				t.Fatalf("after that pass the record of %s, of whom %s is refused: %t", networkId, refusedId, written(networkId))
			}
		}
		sql(`DROP TRIGGER test_refuse_dns_network ON network_dns_zone`)
		if failedCount := run(now.Add(job.Settings.PollInterval)); failedCount != 0 || !written(refusedId) {
			t.Fatalf("after that fault the pass failed %d times and left the record written %t", failedCount, written(refusedId))
		}
	})
}

// MAILDNS-6. A record that no check has read may still be denied out of a cache for the zone's negative TTL after its
// first write, so an answer without it reads as propagating until then, counts for no failure, and is asked for again at
// that window's end. Past it the absence is a fault, and two checks an hour apart make it the operators'.
func TestMailDnsNewRecordWaitsOutItsNegativeTtl(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		var created time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT create_time FROM network_dns_record WHERE network_id=$1 AND owner=$2 AND rrtype=$3
			`, networkId, apex, dns.TypeMX).Scan(&created))
		})
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{apex + " MX": ""}})
		job.Alarm = func(reason string, page bool) {}
		ttl := dnsZoneTtl()
		window := time.Duration(min(ttl.SoaMinimum, ttl.Ns)) * time.Second
		for _, step := range []struct {
			after     time.Duration
			state     string
			failCount int
			prompt    string
			// when the network is checked again, after created; 0 where the retries' jitter moves it
			due time.Duration
		}{
			{after: time.Second, state: "propagating", prompt: "hidden", due: window},
			{after: window, state: "missing", failCount: 1, prompt: "hidden"},
			{after: window + job.Settings.FirstRetry, state: "missing", failCount: 2, prompt: "ours"},
		} {
			now := created.Add(step.after)
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
				t.Fatal(err)
			}
			rows := mailDnsRowsOf(ctx, networkId)
			index := slices.IndexFunc(rows, func(row *mailDnsCheck) bool { return row.Owner == apex && row.Type == "MX" })
			if index < 0 || rows[index].State != step.state || rows[index].failCount != step.failCount || rows[index].prompt(job.Settings, true) != step.prompt {
				t.Fatalf("%v after its first write the record reads %+v", step.after, rows)
			}
			var due time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT mail_records_due FROM network_dns_zone WHERE network_id=$1 AND root=$2`, networkId, root).Scan(&due))
			})
			if step.due != 0 && !due.Equal(created.Add(step.due)) {
				t.Fatalf("%v after its first write the next check is %v after it, not %v", step.after, due.Sub(created), step.due)
			}
		}
	})
}

// A network's check rows, in a read of their own.
func mailDnsRowsOf(ctx context.Context, networkId server.Id) (rows []*mailDnsCheck) {
	server.Tx(ctx, func(tx server.PgTx) { rows = mailDnsRows(ctx, tx, networkId) })
	return rows
}

// Exercise verified team consent without making one network's source evidence visible to another.
func TestMailDnsVerifiedTeamConsentAndSourceIsolation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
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
		host := &fakeMailDnsHost{values: map[string]string{
			"_dmarc." + domain + ". TXT": "v=DMARC1; p=quarantine; sp=reject; rua=mailto:admin@shop.example",
		}}
		job := NewMailDnsJob(host)
		now := server.NowUtc().Truncate(time.Microsecond)
		if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
			t.Fatal(err)
		}
		args := &MailDnsManageArgs{Domain: domain, Manage: true}
		for _, role := range []NetworkMemberRole{NetworkMemberRoleMember, NetworkMemberRoleNetworkAdmin} {
			member := newTestTeamMemberSession(t, ctx, networkId, role, false)
			if _, err := ManageMailDmarc(args, member, root); !errors.Is(err, ErrMailDnsRefused) {
				t.Fatalf("role %s managed policy %v", role, err)
			}
		}
		change, err := ManageMailDmarc(args, owner, root)
		if err != nil || len(change.Records) != 1 || change.Records[0].Type != "CNAME" {
			t.Fatalf("management %+v %v", change, err)
		}
		for _, entry := range []struct {
			who   *session.ClientSession
			admin bool
		}{{owner, true}, {newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false), false}} {
			answer, err := GetMailRecords(entry.who, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			var visible *MailDomain
			for _, zone := range answer.Domains {
				if zone.Domain == domain {
					visible = zone
				}
			}
			if visible == nil {
				t.Fatal("verified custom domain not visible")
			}
			if entry.admin {
				if visible.Management != "managed" || visible.Stage != "quarantine" || visible.Since <= 0 || len(visible.History) != 1 || visible.History[0].Action != "manage.quarantine" {
					t.Fatal("current management or history missing")
				}
			} else if visible.Management != "" || visible.Stage != "" || visible.Since != 0 || visible.Hold != "" || len(visible.History) > 0 {
				t.Fatal("managed detail disclosed to a member")
			}
		}
		target := change.Records[0].Want
		served := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: target, Type: dns.TypeTXT}]
		if len(served.Rdata) != 1 || !strings.Contains(served.Rdata[0], "p=quarantine") || !strings.Contains(served.Rdata[0], "sp=reject") || !strings.Contains(served.Rdata[0], "@rpt.report.example") {
			t.Fatalf("served before consent %+v", served)
		}
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		connect := &MailDnsConnectHost{SigningKey: key, Discover: func(ctx context.Context, name string) (*MailDnsProvider, error) {
			if name != "_domainconnect."+domain {
				t.Fatalf("discovery %s", name)
			}
			return &MailDnsProvider{Id: "dns.example", Name: "Example DNS", Groups: []string{"delegate", "managed", "dmarc", "mx"}, ApplyBase: "https://consent.example", SupportsNs: true}, nil
		}}
		request := &MailDnsConnectArgs{Domain: domain, Groups: []string{"managed"}}
		var copyOnly *MailDnsConnectHost
		copyResult, err := copyOnly.Connect(request, owner, root)
		if err != nil || copyResult.ApplyUrl != "" || len(copyResult.Records) != 1 || copyResult.Records[0].Want != target {
			t.Fatalf("manual consent %+v %v", copyResult, err)
		}
		request.Groups = []string{"managed", "delegate"}
		owner.ClientAddress = "192.0.2.39:51301"
		signed, err := connect.Connect(request, owner, root)
		if err != nil || signed.Provider != "Example DNS" || len(signed.Records) != 0 || !strings.HasPrefix(signed.ApplyUrl, "https://consent.example/") {
			t.Fatalf("consent %+v %v", signed, err)
		}
		events := GetNetworkAdminEvents(ctx, networkId, 0, 0)
		if len(events) == 0 {
			t.Fatal("missing consent event")
		}
		event := events[len(events)-1]
		// QD-1975 keeps consent records in the existing I-13 event chain.
		record, err := json.Marshal(event)
		if err != nil || strings.Contains(string(record), domain) || strings.Contains(string(record), "192.0.2.39") || strings.Contains(string(record), "dns.example") {
			t.Fatalf("name or address in consent event %v %v", event, err)
		}
		if event.Action != "mail.records.connect.delegate.managed" || event.TargetKind != AdminEventTargetDomain || event.TargetId != nil || event.ActorKind != AdminEventActorUser || event.ActorId == nil || *event.ActorId != owner.ByJwt.UserId {
			t.Fatalf("consent event %+v", event)
		}
		request.Groups = []string{"dmarc"}
		if _, err := connect.Connect(request, owner, root); !errors.Is(err, ErrMailDnsRefused) {
			t.Fatalf("overwrote existing DMARC %v", err)
		}
		request.Groups = []string{"mx"}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE mail_dns_check SET state='wrong', have='10 other.example.'
				WHERE network_id=$1 AND domain=$2 AND rrtype='MX'
			`, networkId, domain))
		})
		if _, err := connect.Connect(request, owner, root); !errors.Is(err, ErrMailDnsRefused) {
			t.Fatalf("overwrote another mail service %v", err)
		}
		request.Domain = "other.example"
		if _, err := connect.Connect(request, owner, root); !errors.Is(err, ErrMailDnsRefused) {
			t.Fatalf("cross-domain apply %v", err)
		}
		report := smtpTestAggregate("reporter.example", smtpTestReportId(), sidecar.Id(networkId), 12)
		report.Day, report.ArrivalTime = now.AddDate(0, 0, -1), now
		report.Counts[0].Domain = domain
		sources := []smtpedgeservice.SmtpDmarcSource{
			{Domain: domain, Prefix: netip.MustParsePrefix("203.0.113.0/24"), MessageCount: 12},
			{Domain: domain, Prefix: netip.MustParsePrefix("2001:db8::/48"), MessageCount: 20, OverrideReason: "forwarded"},
			{Domain: "other.example", Prefix: netip.MustParsePrefix("203.0.113.0/24"), MessageCount: 200},
		}
		for _, expected := range []bool{true, false} {
			inserted, err := insertSmtpAggregate(ctx, report, networkId, sources)
			if err != nil || inserted != expected {
				t.Fatalf("insert %v %v", inserted, err)
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			got := mailDmarcWindowInTx(ctx, tx, networkId, domain, now)
			if got.messages != 32 || got.failingCount != 12 || got.failingPrefix != "203.0.113.0/24" {
				t.Fatalf("source window %+v", got)
			}
			if other := mailDmarcWindowInTx(ctx, tx, networkId, "other.example", now); other.messages != 0 {
				t.Fatalf("other domain %+v", other)
			}
		})
		args.Manage = false
		leaving, err := ManageMailDmarc(args, owner, root)
		if err != nil || leaving.Records[0].Type != "TXT" || strings.Contains(leaving.Records[0].Want, "@rpt.report.example") {
			t.Fatalf("stop %+v %v", leaving, err)
		}
		// End the cached CNAME only after the full configured observation period.
		job.Settings.PolicyObservation = 33 * time.Hour
		row := &mailDnsCheck{domain: domain, MailRecord: MailRecord{
			Owner: "_dmarc." + domain + ".", Type: "TXT", Have: leaving.Records[0].Want, State: "ok",
		}}
		start := server.NowUtc().Truncate(time.Microsecond)
		for _, point := range []struct {
			elapsed time.Duration
			want    string
		}{
			{elapsed: 0, want: "leaving"},
			{elapsed: 33*time.Hour - time.Microsecond, want: "leaving"},
			{elapsed: 33 * time.Hour, want: "off"},
		} {
			if err := job.settleMailDmarc(ctx, networkId, root, row, start.Add(point.elapsed)); err != nil {
				t.Fatal(err)
			}
			var state string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, "SELECT dmarc_management FROM network_domain WHERE network_id=$1 AND domain=$2", networkId, domain).Scan(&state))
			})
			if state != point.want {
				t.Fatalf("after %v got %q, want %q", point.elapsed, state, point.want)
			}
		}
	})
}

// The replacement advertises a minute. The old answer persists for two hours.
func TestMailDnsGraceReadsThePreviousAnswer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_dns_record SET ttl=7200
				WHERE network_id=$1 AND root=$2 AND owner=$3 AND rrtype=$4
			`, networkId, root, apex, dns.TypeMX))
			change := previousMailDnsInTx(ctx, tx, networkId, &dnsservice.DnsZoneWrite{
				Root: root, Upserts: []dnsservice.DnsRecordSet{{Owner: apex, Type: dns.TypeMX, Ttl: 60, Kind: dnsservice.DnsRecordKindSystem}},
			}, now)
			if change == nil || !change.due.Equal(now.Add(2*time.Hour)) {
				t.Fatalf("replacement grace %+v", change)
			}
		})
	})
}

// Only the owner or an authorized administrator may request a repair.
func TestMailDnsRepairRequiresAnOwnerOrAdministrator(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "mail-"+userId.String(), userId)
		if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
		t.Cleanup(owner.Cancel)
		if result, err := GetMailRecords(owner, true, true, true); err != nil || result == nil {
			t.Fatalf("personal owner %+v %v", result, err)
		}
		if _, err := GetMailRecords(owner, true, true, true); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, action := range testAdminEventActions(ctx, networkId) {
			if action == "mail.records.requested" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("replayed check wrote %d events", count)
		}
		team, teamOwner := newTestDomainTeam(t, ctx)
		for _, role := range []NetworkMemberRole{NetworkMemberRoleMember, NetworkMemberRoleNetworkAdmin} {
			member := newTestTeamMemberSession(t, ctx, team, role, false)
			if _, err := GetMailRecords(member, false, false, true); !errors.Is(err, ErrMailDnsRefused) {
				t.Fatalf("repair with role %s returned %v", role, err)
			}
		}
		if _, err := GetMailRecords(teamOwner, false, false, true); err != nil {
			t.Fatalf("team owner %v", err)
		}
	})
}

// Insert one dated source observation to test deletion and retention boundaries.
func testMailDnsSourceRow(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, day time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
        INSERT INTO smtp_dmarc_source (
            network_id, domain, day, reporter, source_prefix,
            dmarc_pass, dkim_pass, spf_pass, override_reason, message_count
        ) VALUES ($1,$2,$3,'reporter.example','203.0.113.0/24',false,false,false,'',12)
    `, networkId, domain, smtpUtcDay(day)))
}

// Check the source cutoff and the exceptions that keep rows under a hold.
func TestMailDnsSourceRetention(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		networkId, heldId := server.NewId(), server.NewId()
		cutoff := smtpUtcDay(now).AddDate(0, 0, -60)
		past := cutoff.AddDate(0, 0, -1)
		tlsTestPlaceHold(ctx, heldId, now.AddDate(-1, 0, 0), now.AddDate(1, 0, 0))
		server.Tx(ctx, func(tx server.PgTx) {
			testMailDnsSourceRow(ctx, tx, networkId, "domain.example", past)
			testMailDnsSourceRow(ctx, tx, networkId, "domain.example", cutoff)
			testMailDnsSourceRow(ctx, tx, heldId, "held.example", past)
		})
		result := RemoveExpiredSmtpRows(ctx, now, DefaultSmtpRetentionSettings())
		if result.More || result.RemovedCounts[RetentionTableSmtpDmarcSource] != 1 {
			t.Fatalf("source retention %+v", result)
		}
		server.Db(ctx, func(conn server.PgConn) {
			for id, day := range map[server.Id]time.Time{networkId: cutoff, heldId: past} {
				var count int
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM smtp_dmarc_source WHERE network_id=$1 AND day=$2`, id, day).Scan(&count))
				if count != 1 {
					t.Errorf("source rows at %v for %s = %d, want 1", day, id, count)
				}
			}
		})
	})
}

// The durable log remains private. B21 gets only the most recent thirty days on records it can still see.
func TestMailDnsAuditHistoryRetainsRepeatedRepairs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		key := mailDnsKey{domain: strings.TrimSuffix(apex, "."), owner: apex, rrtype: "MX"}
		target := mailDnsAuditTarget(networkId, key)
		snapshot := func() *MailRecords {
			return &MailRecords{Domains: []*MailDomain{{Domain: key.domain, Kind: "label", Records: []*MailRecord{{Owner: key.owner, Type: key.rrtype}}}}}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for i := 0; i < 2; i++ {
				mailDnsTargetEvent(ctx, tx, networkId, "repair", &target, nil)
			}
			mailDnsEvent(ctx, tx, networkId, "repair", nil)
			other := mailDnsAuditTarget(server.NewId(), key)
			mailDnsTargetEvent(ctx, tx, networkId, "repair", &other, nil)
			now := server.NowUtc().Add(time.Second)
			current := snapshot()
			current.recentChanges(ctx, tx, networkId, false, now)
			if rows := current.Domains[0].History; len(rows) != 2 || rows[0].Time < rows[1].Time || rows[0].Action != "repair" || rows[0].Owner != key.owner {
				t.Fatal("misattributed recent events")
			}
			expired := snapshot()
			expired.recentChanges(ctx, tx, networkId, true, now.AddDate(0, 0, 31))
			if len(expired.Domains[0].History) != 0 {
				t.Fatal("old event exposed")
			}
			legacy := snapshot()
			row := legacy.Domains[0].Records[0]
			row.FixedBy = "server"
			row.Fixed = now.AddDate(0, 0, 30).UnixMilli()
			legacy.recentChanges(ctx, tx, networkId, false, now.AddDate(0, 0, 31))
			if len(legacy.Domains[0].History) != 1 || legacy.Domains[0].History[0].Time != row.Fixed {
				t.Fatal("legacy repair proof was lost")
			}
		})
	})
}

// The old member id never inherits an administrator's later membership.
// Recheck the same proof before discovery as before writing.
func TestMailDnsProviderRechecksCurrentMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		domain := "identity-" + server.NewId().String()[:8] + ".example"
		network, owner, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		if _, err := EnsureNetworkLabel(ctx, network, root); err != nil {
			t.Fatal(err)
		}
		req := &MailDnsConnectArgs{Domain: domain, Groups: []string{"delegate"}}
		member := newTestTeamMemberSession(t, ctx, network, NetworkMemberRoleAdmin, false)
		calls := 0
		host := &MailDnsConnectHost{Discover: func(context.Context, string) (*MailDnsProvider, error) {
			calls++
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_member SET pending=true WHERE member_id=$1", *member.ByJwt.MemberId))
			})
			return nil, nil
		}}
		if _, err := host.Connect(req, member, root); !errors.Is(err, ErrMailDnsRefused) || calls != 1 {
			t.Fatalf("a changed membership survived discovery %v requests %d", err, calls)
		}
		if _, err := host.Connect(req, member, root); !errors.Is(err, ErrMailDnsRefused) || calls != 1 {
			t.Fatalf("a pending member discovered a DNS host %v requests %d", err, calls)
		}
		changed := server.NewId()
		owner.ByJwt.MemberId = &changed
		if _, err := host.Connect(req, owner, root); !errors.Is(err, ErrMailDnsRefused) || calls != 1 {
			t.Fatalf("a mismatched member discovered a DNS host %v requests %d", err, calls)
		}
		owner.ByJwt.MemberId = nil
		if _, err := host.Connect(req, owner, root); !errors.Is(err, ErrMailDnsRefused) || calls != 1 {
			t.Fatal("a Team credential lost its member binding")
		}
	})
}

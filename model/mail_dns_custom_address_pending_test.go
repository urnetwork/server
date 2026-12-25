//go:build sidecar_pending

// Test current custom host ownership, manual consent and withdrawal on the linked schema.
package model

import (
	"context"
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

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Drive the real copy path with an active router and a provider refusing NS.
// No signing key, provider action, inventory access or DNS transport is involved.
func TestMailDnsStrictManualConsent(t *testing.T) {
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
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		mx := "route." + domain
		now := server.NowUtc().Truncate(time.Microsecond)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET mail=true WHERE network_id=$1 AND root=$2", networkId, root))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_dns_custom_host(host,root,network_id,owner,state,caa_mode,create_time)
				VALUES ($1,$2,$3,$4,$5,$6,$7)
			`, mx, root, networkId, "mx."+apex, sidecar.DnsCustomHostStateActive, sidecar.DnsCustomHostModeStrong, now))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO smtp_dkim_key(selector,domain,network_id,sidecar_id,algorithm,public_key,state,publish_time)
				VALUES ('first',$1,$2,$3,$4,$5,$6,$7)
			`, domain, networkId, server.NewId(), SmtpDkimAlgorithmRsaSha256, []byte("fixture"), SmtpDkimKeyStatePublished, now))
		})
		reader := &fakeMailDnsHost{values: map[string]string{mx + ". A": "192.0.2.99"}}
		job := NewMailDnsJob(reader)
		job.Interfaces = func(port int) []server.ServicesMailInterface {
			if port != settings.Probe.SmtpPort {
				t.Fatal("inventory route changed")
			}
			return []server.ServicesMailInterface{
				{Ipv4: netip.MustParseAddr("192.0.2.1"), Ipv6: netip.MustParseAddr("2001:db8::1"), Router: true},
				{Ipv4: netip.MustParseAddr("192.0.2.2"), Ipv6: netip.MustParseAddr("2001:db8::2")},
			}
		}
		if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
			t.Fatal(err)
		}
		calls := 0
		connect := &MailDnsConnectHost{Discover: func(ctx context.Context, name string) (*MailDnsProvider, error) {
			calls++
			return &MailDnsProvider{Name: "Example", RefusesNs: true}, nil
		}}
		req := &MailDnsConnectArgs{Domain: domain, Groups: []string{"delegate"}}
		member := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
		if _, err := connect.Connect(req, member, root); !errors.Is(err, ErrMailDnsRefused) || calls != 0 {
			t.Fatal("unauthorized discovery")
		}
		for i := range 2 {
			change, err := connect.Connect(req, owner, root)
			if err != nil || change == nil || change.ApplyUrl != "" {
				t.Fatalf("manual fallback %d: %+v, %v", i, change, err)
			}
			want := map[string]string{
				mx + ". A":                     "192.0.2.1",
				"mta-sts." + domain + ". AAAA": "2001:db8::1\n2001:db8::2",
				"first.ur._domainkey." + domain + ". CNAME": "first._domainkey." + apex,
			}
			for _, record := range change.Records {
				if record.Type == "NS" || record.Owner == domain+"." {
					t.Fatalf("unexpected managed record %+v", record)
				}
				key := record.Owner + " " + record.Type
				if expected, ok := want[key]; ok {
					if record.Want != expected {
						t.Fatalf("%s copy %q", key, record.Want)
					}
					delete(want, key)
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing records %v", want)
			}
			connect.Discover = nil
		}
		server.Db(ctx, func(conn server.PgConn) {
			var mode string
			var checked *time.Time
			server.Raise(conn.QueryRow(ctx, `
				SELECT mail_delegation,mail_delegation_time FROM network_domain WHERE network_id=$1 AND domain=$2
			`, networkId, domain).Scan(&mode, &checked))
			if mode != "cname" || checked != nil {
				t.Fatal("consent established readiness")
			}
		})
		job.Interfaces = nil
		// Loss of the inventory requires a fresh poll after the successful one.
		now = now.Add(time.Microsecond)
		if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
			t.Fatal(err)
		}
		if change, err := connect.Connect(req, owner, root); !errors.Is(err, ErrMailDnsPending) || change != nil {
			t.Fatalf("partial strict copy %+v, %v", change, err)
		}
	})
}

// Allow an independent owner change while the DNS lookup is outside the transaction.
type mailDnsDepartureReader struct {
	count int
	read  func(MailDnsQuestion) MailDnsObservation
}

// Synthetic evidence never leaves this process.
func (self *mailDnsDepartureReader) ReadMailRecord(ctx context.Context, question MailDnsQuestion) MailDnsEvidence {
	self.count++
	answer := self.read(question)
	return MailDnsEvidence{Authorities: []MailDnsObservation{answer, answer}, Validators: [2]MailDnsObservation{answer, answer}}
}

// A removed CNAME leaves the admin list immediately but retains its managed
// owner for the normal cutoff. An intervening verification defeats a late reply.
func TestMailDnsDepartureOwnership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		domain := "shop-" + server.NewId().String()[:8] + ".example"
		networkId, owner, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		row := &mailDnsCheck{domain: domain, kind: "custom", lastCheck: now, departTime: &now, MailRecord: MailRecord{
			Owner: "_dmarc." + domain + ".", Type: "CNAME", Reason: "remove_delegation", State: "ok", Have: "other.example.",
		}}
		server.Tx(ctx, func(tx server.PgTx) {
			custom := mailDnsCustomInTx(ctx, tx, networkId, root, domain)
			row.Want = custom.managedOwner()
			server.Raise(custom.writePolicy(ctx, tx, "v=DMARC1; p=quarantine; adkim=s"))
			row.store(ctx, tx, networkId)
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=NULL WHERE network_id=$1 AND domain=$2", networkId, domain))
		}, server.TxReadCommitted)
		snapshot := &mailDnsSnapshot{networkId: networkId, root: root, checks: map[mailDnsKey]*mailDnsCheck{row.id(): row}}
		reader := &mailDnsDepartureReader{}
		job := NewMailDnsJob(reader)
		reader.read = func(q MailDnsQuestion) MailDnsObservation {
			if !q.Departed || q.Private || len(q.MxHosts) != 0 || q.Want != row.Want || q.Owner != row.Owner || q.Kind != "custom" {
				t.Fatalf("wrong scope %+v", q)
			}
			return MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "new.example."}
		}
		visible := func() bool {
			t.Helper()
			records, err := GetMailRecords(owner, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(records.Domains, func(d *MailDomain) bool {
				if d.Domain != domain {
					return false
				}
				if len(d.Records) != 1 || d.Records[0].Have != "" || !strings.HasSuffix(d.Records[0].Want, root) {
					t.Fatal("visible replacement target")
				}
				return true
			})
		}
		if !visible() {
			t.Fatal("missing removal notice")
		}
		read := reader.read
		reader.read = func(q MailDnsQuestion) MailDnsObservation {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=$3 WHERE network_id=$1 AND domain=$2", networkId, domain, now))
			})
			return read(q)
		}
		job.watchDepartures(ctx, snapshot, reader, now)
		job.watchDepartures(ctx, snapshot, reader, now)
		if reader.count != 1 || visible() {
			t.Fatal("queried or displayed a reverified domain")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=NULL WHERE network_id=$1 AND domain=$2", networkId, domain))
		})
		if !visible() {
			t.Fatal("late answer changed ownership")
		}
		reader.read = read
		job.watchDepartures(ctx, snapshot, reader, now)
		end := now.AddDate(0, 0, 90)
		job.watchDepartures(ctx, snapshot, reader, end)
		if reader.count != 2 || visible() {
			t.Fatal("removed owner still listed or queried after cutoff")
		}
		key := dnsservice.DnsRecordKey{Owner: row.Want, Type: dns.TypeTXT}
		if err := removeDepartedMailDomains(ctx, root, end.Add(-time.Microsecond), job.Settings.BatchSize); err != nil {
			t.Fatal(err)
		}
		if _, ok := testDnsSnapshotRows(t, ctx, root)[key]; !ok {
			t.Fatal("withdrew the managed target early")
		}
		tlsTestPlaceHold(ctx, networkId, now, end.Add(time.Hour))
		if err := removeDepartedMailDomains(ctx, root, end, job.Settings.BatchSize); err != nil {
			t.Fatal(err)
		}
		if _, ok := testDnsSnapshotRows(t, ctx, root)[key]; !ok {
			t.Fatal("withdrew the held target")
		}
		if err := removeDepartedMailDomains(ctx, root, end.Add(time.Hour), job.Settings.BatchSize); err != nil {
			t.Fatal(err)
		}
		if _, ok := testDnsSnapshotRows(t, ctx, root)[key]; ok {
			t.Fatal("failed to withdraw the expired target")
		}
	})
}

// Neither a former domain of a suspended network, whose zone takes no write, nor one whose removal the database fails
// holds back another's: the first stays out of the page until its zone is restored, the second's error is answered once
// the others are gone.
func TestMailDnsDepartureGoesPastAFailingDomain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		settings := DefaultMailDnsSettings()
		targets := map[server.Id]string{}
		networkIds := []server.Id{}
		for range 3 {
			domain := "shop-" + server.NewId().String()[24:] + ".example"
			networkId, _, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
			if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				custom := mailDnsCustomInTx(ctx, tx, networkId, root, domain)
				targets[networkId] = custom.managedOwner()
				server.Raise(custom.writePolicy(ctx, tx, "v=DMARC1; p=quarantine; adkim=s"))
				row := &mailDnsCheck{domain: domain, kind: "custom", lastCheck: now, departTime: &now, MailRecord: MailRecord{
					Owner: "_dmarc." + domain + ".", Type: "CNAME", Want: targets[networkId], Reason: "remove_delegation", State: "ok", Have: "other.example.",
				}}
				row.store(ctx, tx, networkId)
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=NULL WHERE network_id=$1 AND domain=$2", networkId, domain))
			}, server.TxReadCommitted)
			networkIds = append(networkIds, networkId)
		}
		slices.SortFunc(networkIds, func(a server.Id, b server.Id) int { return strings.Compare(a.String(), b.String()) })
		suspendedId, failingId, otherId := networkIds[0], networkIds[1], networkIds[2]
		if err := SuspendZone(ctx, suspendedId, "case", nil); err != nil {
			t.Fatal(err)
		}
		sql := func(statement string) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, statement)) })
		}
		sql(fmt.Sprintf(`CREATE FUNCTION test_refuse_departure() RETURNS trigger LANGUAGE plpgsql AS
			$refuse$ BEGIN IF OLD.network_id = '%s' THEN RAISE EXCEPTION 'synthetic removal failure'; END IF; RETURN OLD; END $refuse$`, failingId))
		sql(`CREATE TRIGGER test_refuse_departure BEFORE DELETE ON mail_dns_check FOR EACH ROW EXECUTE FUNCTION test_refuse_departure()`)
		// the former domains whose removal is still owed
		owed := func() (ids []server.Id) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT network_id FROM mail_dns_check WHERE network_id = ANY($1) AND depart_time IS NOT NULL ORDER BY network_id`, networkIds)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var id server.Id
						server.Raise(result.Scan(&id))
						ids = append(ids, id)
					}
				})
			})
			return ids
		}
		served := func(networkId server.Id) bool {
			_, found := testDnsSnapshotRows(t, ctx, root)[dnsservice.DnsRecordKey{Owner: targets[networkId], Type: dns.TypeTXT}]
			return found
		}
		end := now.AddDate(0, 0, settings.DepartureDays)
		if err := removeDepartedMailDomains(ctx, root, end, settings.BatchSize); err == nil || !strings.Contains(err.Error(), "synthetic removal failure") {
			t.Fatalf("a removal the database failed answered %v", err)
		}
		if !slices.Equal(owed(), []server.Id{suspendedId, failingId}) || served(otherId) || !served(failingId) {
			t.Fatalf("owed %v of %v; the last one's policy served %t, the failing one's %t", owed(), networkIds, served(otherId), served(failingId))
		}
		sql(`DROP TRIGGER test_refuse_departure ON mail_dns_check`)
		// a page of one is the failing one's: the suspended network before it takes no place in it
		if err := removeDepartedMailDomains(ctx, root, end, 1); err != nil || !slices.Equal(owed(), []server.Id{suspendedId}) || served(failingId) {
			t.Fatalf("after the fault: %v, owed %v, served %t", err, owed(), served(failingId))
		}
		if err := Restore(ctx, suspendedId, ""); err != nil || !served(suspendedId) {
			t.Fatalf("the restored zone serves its policy %t: %v", served(suspendedId), err)
		}
		if err := removeDepartedMailDomains(ctx, root, end, settings.BatchSize); err != nil || len(owed()) != 0 || served(suspendedId) {
			t.Fatalf("after the suspension: %v, owed %v, served %t", err, owed(), served(suspendedId))
		}
	})
}

// A domain that leaves keeps its managed policy for its own network, which may verify it again, and loses it once
// another network has verified the domain: the policy and the reports are the new owner's from then on (DESIGN section
// 15.9.1; MAILDNS-23).
func TestMailDnsMovedDomainDropsManagedPolicy(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		t.Cleanup(Testing_SetDnsUserRoot(root))
		domain, kept := "shop-"+server.NewId().String()[:8]+".example", "kept-"+server.NewId().String()[:8]+".example"
		domains := newTestDomains()
		networkId, owner, _ := newTestVerifiedDomain(t, ctx, domains, domain)
		if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		verify := func(name string, by *session.ClientSession) {
			t.Helper()
			added, err := domains.add(&NetworkDomainArgs{Domain: name}, by)
			if err != nil || added.Error != nil {
				t.Fatalf("add %s: %v %+v", name, err, added)
			}
			domains.resolver.set(NetworkDomainChallengeName(name), added.Domain.TxtValue)
			verified, err := domains.verify(&NetworkDomainArgs{Domain: name}, by)
			if err != nil || verified.Error != nil || !verified.Domain.Verified {
				t.Fatalf("verify %s: %v %+v", name, err, verified)
			}
		}
		verify(kept, owner)
		policyKeys := map[string]dnsservice.DnsRecordKey{}
		for _, name := range []string{domain, kept} {
			server.Tx(ctx, func(tx server.PgTx) {
				custom := mailDnsCustomInTx(ctx, tx, networkId, root, name)
				policyKeys[name] = dnsservice.DnsRecordKey{Owner: custom.managedOwner(), Type: dns.TypeTXT}
				server.Raise(custom.writePolicy(ctx, tx, "v=DMARC1; p=quarantine; adkim=s"))
				row := &mailDnsCheck{domain: name, kind: "custom", lastCheck: domains.nowTime(), MailRecord: MailRecord{
					Owner: "_dmarc." + name + ".", Type: "CNAME", State: "ok", Want: custom.managedOwner(),
				}}
				row.store(ctx, tx, networkId)
			}, server.TxReadCommitted)
			if removed, err := domains.remove(&NetworkDomainArgs{Domain: name}, owner); err != nil || !removed.Removed {
				t.Fatalf("remove %s: %v %+v", name, err, removed)
			}
		}
		answers := func(what string, name string, want bool) {
			t.Helper()
			if _, ok := testDnsSnapshotRows(t, ctx, root)[policyKeys[name]]; ok != want {
				t.Fatalf("%s: the managed policy of %s is there: %v", what, name, ok)
			}
		}
		answers("removed", domain, true)
		// its own network's return is no move
		verify(kept, owner)
		answers("verified by its own network again", kept, true)
		newTestVerifiedDomain(t, ctx, domains, domain)
		answers("verified by another network", domain, false)
		answers("another domain moved", kept, true)
	})
}

//go:build sidecar_pending

// Check due times through the private report store and a healthy job.
// No actual DNS server, provider or mailbox takes part in these checks.
package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A network's scheduled check and its separate explicit request timestamp.
type mailDnsReportSchedule struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	root      string
	manual    time.Time
}

// Replace only the fixture's deadlines. A later signal may advance them.
func (self *mailDnsReportSchedule) schedule(due time.Time) {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `
			UPDATE network_dns_zone SET mail_records_due=$3, mail_records_request=$4 WHERE network_id=$1 AND root=$2
		`, self.networkId, self.root, due, self.manual))
	})
}

// Read both fields independently so the automatic check cannot spend a
// person's explicit refresh or postpone an earlier scheduled job.
func (self *mailDnsReportSchedule) deadline() time.Time {
	self.t.Helper()
	var due, request time.Time
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `
			SELECT mail_records_due, mail_records_request FROM network_dns_zone WHERE network_id=$1 AND root=$2
		`, self.networkId, self.root).Scan(&due, &request))
	})
	if !request.Equal(self.manual) {
		self.t.Fatalf("manual request moved from %s to %s", self.manual, request)
	}
	return due
}

// Check one report deadline without sleeping or polling an actual worker.
func (self *mailDnsReportSchedule) expect(now, want time.Time, domains ...string) {
	self.t.Helper()
	var requests []*smtpedgeservice.SmtpAggregateCount
	for _, domain := range domains {
		requests = append(requests, &smtpedgeservice.SmtpAggregateCount{NetworkId: sidecar.Id(self.networkId), Domain: domain})
	}
	server.Tx(self.ctx, func(tx server.PgTx) {
		requestMailDnsSignalsInTx(self.ctx, tx, requests, now)
	}, server.TxReadCommitted)
	if got := self.deadline(); !got.Equal(want) {
		self.t.Fatalf("report for %v at %s scheduled %s, expected %s", domains, now, got, want)
	}
}

// A burst before a first pass stays due. After that pass another network's
// name cannot advance the job, and a new local domain can request it at once.
func TestMailDnsReportMinuteWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		domain := strings.TrimSuffix(apex, ".")
		otherId, otherApex := testDnsNetwork(t, ctx, root)
		now := server.NowUtc().Truncate(time.Microsecond)
		schedule := &mailDnsReportSchedule{t: t, ctx: ctx, networkId: networkId, root: root, manual: now.Add(-time.Hour)}
		later := now.Add(time.Hour)
		schedule.schedule(later)
		schedule.expect(now, later, strings.TrimSuffix(otherApex, "."))
		unverified := "unverified-" + otherId.String() + ".example"
		testDnsNetworkDomain(t, ctx, networkId, unverified, false)
		schedule.expect(now, later, unverified)
		schedule.expect(now, now, domain)
		schedule.expect(now.Add(time.Second), now, domain)
		job := NewMailDnsJob(&fakeMailDnsHost{})
		if err := job.check(ctx, networkId, root, &MailDnsPass{Before: now}, now); err != nil {
			t.Fatal(err)
		}
		schedule.schedule(later)
		next := now.Add(time.Minute)
		schedule.expect(now.Add(time.Second), next, domain)
		schedule.expect(now.Add(30*time.Second), next, "otter."+domain)
		schedule.expect(next, next, domain)
		schedule.schedule(later)
		schedule.expect(next, next, domain)
		schedule.schedule(later)
		schedule.expect(next.Add(time.Microsecond), next.Add(time.Microsecond), domain)
		schedule.schedule(now.Add(15 * time.Second))
		schedule.expect(now.Add(time.Second), now.Add(15*time.Second), domain)
		verified := "new-" + networkId.String() + ".example"
		testDnsNetworkDomain(t, ctx, networkId, verified, true)
		schedule.schedule(later)
		schedule.expect(now.Add(time.Second), next, domain)
		schedule.expect(now.Add(2*time.Second), now.Add(2*time.Second), verified)
		schedule.schedule(later)
		schedule.expect(now.Add(3*time.Second), now.Add(3*time.Second), domain, verified, domain)
	})
}

// Only a fresh eligible report advances a check. The report itself cannot
// manufacture a prompt or a failure on a previously healthy network.
func TestMailDnsReportInsertAndReplay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "signals-"+userId.String()[24:], userId)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		domain := label + "." + strings.TrimSuffix(root, ".")
		owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
		t.Cleanup(owner.Cancel)
		now := server.NowUtc().Truncate(time.Microsecond)
		job := NewMailDnsJob(&fakeMailDnsHost{})
		check := func(at time.Time) {
			t.Helper()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: at}, at); err != nil {
				t.Fatal(err)
			}
		}
		healthy := func() {
			t.Helper()
			result, err := GetMailRecords(owner, false, false, false)
			if err != nil || result == nil || len(result.Domains) == 0 || len(result.Fixes) != 0 {
				t.Fatalf("healthy check %+v %v", result, err)
			}
			for _, entry := range result.Domains {
				if entry.Prompt != "hidden" {
					t.Fatalf("a report prompted %s", entry.Prompt)
				}
			}
		}
		first := now.Add(-time.Hour)
		if err := job.write(ctx, networkId, root, &MailDnsPass{Before: first}, true, first); err != nil {
			t.Fatal(err)
		}
		check(first)
		healthy()
		schedule := &mailDnsReportSchedule{t: t, ctx: ctx, networkId: networkId, root: root, manual: now.Add(-time.Hour)}
		later := now.Add(time.Hour)
		schedule.schedule(later)
		store := NewSmtpEdgeStore(nil)
		report := smtpTestAggregate("reporter.example", smtpTestReportId(), sidecar.Id(networkId), 0)
		report.Kind = smtpedgeservice.SmtpAggregateKindTlsRpt
		report.Counts[0].Domain = domain
		report.Counts[0].PolicyType = "sts"
		report.Counts[0].FailureCount = 2
		if inserted, err := store.InsertAggregate(ctx, report); err != nil || !inserted || !schedule.deadline().Equal(later) {
			t.Fatalf("unspecified failure changed the schedule %t %v", inserted, err)
		}
		report.ReportId = smtpTestReportId()
		var tlsStore smtpedgeservice.SmtpTlsReportStore = store
		if inserted, err := tlsStore.InsertTlsAggregate(ctx, report, []bool{true}); err != nil || !inserted || !schedule.deadline().Before(later) {
			t.Fatalf("eligible policy %t %v", inserted, err)
		}
		healthy()
		schedule.schedule(later)
		if inserted, err := tlsStore.InsertTlsAggregate(ctx, report, []bool{true}); err != nil || inserted || !schedule.deadline().Equal(later) {
			t.Fatalf("replay rescheduled %t %v", inserted, err)
		}
		report = smtpTestAggregate("reporter.example", smtpTestReportId(), sidecar.Id(networkId), 3)
		report.Counts[0].Domain = domain
		if inserted, err := store.InsertAggregate(ctx, report); err != nil || !inserted || !schedule.deadline().Equal(later) {
			t.Fatalf("passing report changed the schedule %t %v", inserted, err)
		}
		report.ReportId = smtpTestReportId()
		report.Counts[0].DkimPassCount = 2
		if inserted, err := store.InsertAggregate(ctx, report); err != nil || !inserted || !schedule.deadline().Before(later) {
			t.Fatalf("alignment failure missed %t %v", inserted, err)
		}
		check(server.NowUtc())
		healthy()
		if _, err := GetMailRecords(owner, false, true, false); err != nil {
			t.Fatal(err)
		}
		var requested bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT mail_records_request >= $3 AND mail_records_due = mail_records_request
				FROM network_dns_zone WHERE network_id=$1 AND root=$2
			`, networkId, root, now).Scan(&requested))
		})
		if !requested {
			t.Fatal("automatic check consumed the manual request window")
		}
	})
}

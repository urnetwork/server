//go:build sidecar_pending

// The mail records check's fault-free twin on private stores (FS-151): networks whose records were lost and whose
// authorities lagged end in the same check state as networks that met no fault.
package model

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// Three networks on a root of their own, and the mail records job that keeps them.
type mailDnsTwin struct {
	root   string
	apexes []string
	host   *fakeMailDnsHost
	job    *MailDnsJob
	alarms []string
}

func newMailDnsTwin(t testing.TB, ctx context.Context) *mailDnsTwin {
	t.Helper()
	self := &mailDnsTwin{root: testDnsRoot(t, ctx), host: &fakeMailDnsHost{values: map[string]string{}}}
	for range 3 {
		_, apex := testDnsNetwork(t, ctx, self.root)
		self.apexes = append(self.apexes, apex)
	}
	self.job = NewMailDnsJob(self.host)
	self.job.Alarm = func(reason string, page bool) { self.alarms = append(self.alarms, reason) }
	return self
}

// One whole pass at now, with every network due.
func (self *mailDnsTwin) pass(t testing.TB, ctx context.Context, now time.Time) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET mail_records_due=$2 WHERE root=$1", self.root, now))
	})
	var pass *MailDnsPass
	// a backfill, a check and a repair of every network, with the phases' boundaries
	for range 3*(len(self.apexes)+1) + 2 {
		next, err := self.job.Run(ctx, self.root, pass, now)
		if err != nil {
			t.Fatal(err)
		}
		if next == nil {
			return
		}
		pass = next
	}
	t.Fatal("the mail records pass did not finish")
}

// What the root serves, by owner and type.
func (self *mailDnsTwin) serves(t testing.TB, ctx context.Context) map[dnsservice.DnsRecordKey]string {
	t.Helper()
	served := map[dnsservice.DnsRecordKey]string{}
	for key, set := range testDnsSnapshotRows(t, ctx, self.root) {
		served[key] = fmt.Sprintf("%d %s", set.Ttl, strings.Join(set.Rdata, " "))
	}
	return served
}

// What each check says, its network named by its place, so two roots' networks compare.
func (self *mailDnsTwin) checks(t testing.TB, ctx context.Context) []string {
	t.Helper()
	places := []string{}
	for i, apex := range self.apexes {
		places = append(places, apex, fmt.Sprintf("network-%d.", i))
	}
	neutral := strings.NewReplacer(append(places, self.root, "root.")...)
	checks := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT c.owner, c.rrtype, c.kind, c.state, c.reason, c.fail_count, c.first_fail_time IS NOT NULL
			FROM mail_dns_check c JOIN network_dns_zone z USING (network_id) WHERE z.root=$1
		`, self.root)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var owner, rrtype, kind, state, reason string
				var failCount int
				var failing bool
				server.Raise(result.Scan(&owner, &rrtype, &kind, &state, &reason, &failCount, &failing))
				checks = append(checks, fmt.Sprintf("%s %s %s %s %s %d %t", neutral.Replace(owner), rrtype, kind, state, reason, failCount, failing))
			}
		})
	})
	slices.Sort(checks)
	return checks
}

// One root's networks lose their wildcard text records and a mail exchanger, and its authorities still answer an old
// exchanger for an hour. The job repairs the rows and waits the lag out. Its networks then serve what they served before,
// and their checks stand as those of a root that met no fault.
func TestMailDnsScheduleTwin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		faulted, twin := newMailDnsTwin(t, ctx), newMailDnsTwin(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		both := func(at time.Time) {
			t.Helper()
			faulted.pass(t, ctx, at)
			twin.pass(t, ctx, at)
		}
		both(now)
		if have, want := faulted.checks(t, ctx), twin.checks(t, ctx); len(want) == 0 || !slices.Equal(have, want) {
			t.Fatalf("two healthy roots differ:\n%s\n\n%s", strings.Join(have, "\n"), strings.Join(want, "\n"))
		}
		before := faulted.serves(t, ctx)

		var removed int64
		server.Tx(ctx, func(tx server.PgTx) {
			removed = server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_dns_record WHERE root=$1 AND
				  ((owner LIKE '*.%' AND rrtype=$2) OR (owner=$3 AND rrtype=$4))
			`, faulted.root, dns.TypeTXT, faulted.apexes[0], dns.TypeMX)).RowsAffected()
		})
		if want := int64(len(faulted.apexes) + 1); removed != want {
			t.Fatalf("the fault removed %d records, not %d", removed, want)
		}
		lagging := faulted.apexes[1] + " MX"
		faulted.host.values[lagging] = "10 old.example."
		both(now.Add(time.Hour))
		if slices.Equal(faulted.checks(t, ctx), twin.checks(t, ctx)) {
			t.Fatal("the faults left no mark on the checks")
		}

		delete(faulted.host.values, lagging)
		// past the retries and what a resolver may still hold of the old records
		both(now.Add(2 * time.Hour))
		both(now.Add(2*time.Hour + faulted.job.Settings.GraceLimit + faulted.job.Settings.Daily))
		if have, want := faulted.checks(t, ctx), twin.checks(t, ctx); !slices.Equal(have, want) {
			t.Errorf("after the repairs the checks are\n%s\n\nand the twin's\n%s", strings.Join(have, "\n"), strings.Join(want, "\n"))
		}
		if after := faulted.serves(t, ctx); !maps.Equal(after, before) {
			t.Errorf("after the repairs the root serves\n%v\n\nand served\n%v", after, before)
		}
		if len(twin.alarms) != 0 || slices.ContainsFunc(faulted.alarms, func(reason string) bool { return strings.HasPrefix(reason, "repair_breaker") }) {
			t.Errorf("the twin raised %v, the faulted root %v", twin.alarms, faulted.alarms)
		}
	})
}

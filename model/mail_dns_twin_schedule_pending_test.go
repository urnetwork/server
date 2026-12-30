//go:build sidecar_pending

// FS-151's twin on real stores (DESIGN.md §22.8): two networks alike in everything but what goes wrong, checked by the
// same passes at the same times. One loses a row of its zone, then a record's change reaches one name server and one
// resolver an hour late, then nothing answers for a while. The other has none of it. Once the faults are over both
// networks' checks and zones say the same.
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

	"github.com/urnetwork/server"
)

// The world's name servers and resolvers as the checks read them: each answers what the zone says, but where a fault
// stands.
type mailDnsTwinHost struct {
	// "owner type" to the value the second name server and the second resolver still answer
	late map[string]string
	// apexes under which nothing answers
	silent map[string]bool
}

// See MailDnsReader.
func (self *mailDnsTwinHost) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	right := MailDnsObservation{State: "ok", Have: q.Want}
	evidence := MailDnsEvidence{Authorities: []MailDnsObservation{right, right}, Validators: [2]MailDnsObservation{right, right}}
	if old, held := self.late[q.Owner+" "+q.Type]; held {
		stale := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: old, ReplacedTtl: time.Hour}
		evidence.Authorities[1], evidence.Validators[1] = stale, stale
	}
	for apex := range self.silent {
		if strings.HasSuffix("."+q.Owner, "."+apex) {
			none := MailDnsObservation{State: "unreachable", Reason: "transport"}
			evidence = MailDnsEvidence{Authorities: []MailDnsObservation{none, none}, Validators: [2]MailDnsObservation{none, none}}
		}
	}
	return evidence
}

// One of the two networks.
type mailDnsTwin struct {
	id   server.Id
	apex string
}

// What the checks say of the network now, by record with its own apex left out: how it stands, and whether it still
// counts a failure. When each was last looked at and what was repaired are its history, which only one of the two has.
func (self *mailDnsTwin) checks(t testing.TB, ctx context.Context) map[string]string {
	t.Helper()
	checks := map[string]string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT owner, rrtype, kind, state, reason, want, have, fail_count, first_fail_time IS NULL, repair_kind IS NULL
			FROM mail_dns_check WHERE network_id = $1
		`, self.id)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var owner, recordType, kind, state, reason, want, have string
				var failCount int
				var unfailed, unrepaired bool
				server.Raise(result.Scan(&owner, &recordType, &kind, &state, &reason, &want, &have, &failCount, &unfailed, &unrepaired))
				checks[self.plain(owner+" "+recordType)] = self.plain(fmt.Sprintf("%s %s %s want %q have %q failures %d %t %t",
					kind, state, reason, want, have, failCount, unfailed, unrepaired))
			}
		})
	})
	return checks
}

// What the zone serves of the network now, its own apex left out.
func (self *mailDnsTwin) zone(t testing.TB, ctx context.Context, root string) map[string]string {
	t.Helper()
	zone := map[string]string{}
	for key, row := range testDnsSnapshotRows(t, ctx, root) {
		if key.Owner == self.apex || strings.HasSuffix(key.Owner, "."+self.apex) {
			zone[self.plain(fmt.Sprintf("%s %d", key.Owner, key.Type))] = self.plain(strings.Join(row.Rdata, "\n"))
		}
	}
	return zone
}

// text with the network's own apex, which no two networks share, as one word.
func (self *mailDnsTwin) plain(text string) string {
	return strings.ReplaceAll(text, strings.TrimSuffix(self.apex, "."), "APEX")
}

// The state of one record, "" where it is not checked.
func (self *mailDnsTwin) state(t testing.TB, ctx context.Context, owner string, recordType string) string {
	t.Helper()
	state := ""
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, "SELECT state FROM mail_dns_check WHERE network_id = $1 AND owner = $2 AND rrtype = $3", self.id, owner, recordType)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&state))
			}
		})
	})
	return state
}

// FS-151 with its fault-free twin, for a network that serves no mail and for one that does.
func TestMailDnsScheduleTwin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, mail := range []bool{false, true} {
			checkMailDnsTwins(t, mail)
		}
	})
}

// The schedule with both networks' mail off, or on.
func checkMailDnsTwins(t testing.TB, mail bool) {
	t.Helper()
	ctx := t.Context()
	root := testDnsRoot(t, ctx)
	open := func() *mailDnsTwin {
		networkId, apex := testDnsNetwork(t, ctx, root)
		if mail {
			if _, err := DnsSetMailRecords(ctx, networkId, root, true); err != nil {
				t.Fatal(err)
			}
		}
		return &mailDnsTwin{id: networkId, apex: apex}
	}
	faulted, twin := open(), open()
	if mail {
		// each zone's policy id is the second its mail went on: the twin takes the faulted one's, and writes its zone again
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_dns_zone SET mail_policy_change =
					(SELECT mail_policy_change FROM network_dns_zone WHERE root = $1 AND network_id = $2)
				WHERE root = $1 AND network_id = $3
			`, root, faulted.id, twin.id))
		})
		if _, err := DnsSetMailRecords(ctx, twin.id, root, true); err != nil {
			t.Fatal(err)
		}
	}
	host := &mailDnsTwinHost{late: map[string]string{}, silent: map[string]bool{}}
	job := NewMailDnsJob(host)
	// no device of either network is enrolled to be told of a key record
	job.KeyHint = func(context.Context, server.Id, time.Time) error { return nil }
	pages := []string{}
	job.Alarm = func(reason string, page bool) {
		if page {
			pages = append(pages, reason)
		}
	}
	// one whole pass over both networks at now
	pass := func(now time.Time) {
		t.Helper()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET mail_records_due = $2 WHERE root = $1", root, now))
		})
		var at *MailDnsPass
		for range 10 {
			next, err := job.Run(ctx, root, at, now)
			if err != nil {
				t.Fatal(err)
			}
			if at = next; at == nil {
				return
			}
		}
		t.Fatal("a pass over two networks did not end")
	}
	alike := func(when string) {
		t.Helper()
		had, want := faulted.checks(t, ctx), twin.checks(t, ctx)
		if len(want) == 0 {
			t.Fatalf("%s: the twin has no checks", when)
		}
		for _, record := range slices.Sorted(maps.Keys(want)) {
			if had[record] != want[record] {
				t.Errorf("%s, mail %t: %s stands as %q, and with no fault as %q", when, mail, record, had[record], want[record])
			}
		}
		if len(had) != len(want) {
			t.Errorf("%s, mail %t: %d checks, and with no fault %d", when, mail, len(had), len(want))
		}
		if had, want := faulted.zone(t, ctx, root), twin.zone(t, ctx, root); len(want) == 0 || !maps.Equal(had, want) {
			t.Errorf("%s, mail %t: the zone serves %v, and with no fault %v", when, mail, had, want)
		}
	}

	start := server.NowUtc().Truncate(time.Microsecond)
	pass(start)
	alike("before any fault")

	// a row of the zone is lost, and the same pass that finds it writes it again
	wildcard := "*." + faulted.apex
	server.Tx(ctx, func(tx server.PgTx) {
		if removed := server.RaisePgResult(tx.Exec(ctx, "DELETE FROM network_dns_record WHERE root = $1 AND owner = $2 AND rrtype = $3",
			root, wildcard, dns.TypeTXT)).RowsAffected(); removed != 1 {
			t.Fatalf("the fault removed %d rows", removed)
		}
	})
	if maps.Equal(faulted.zone(t, ctx, root), twin.zone(t, ctx, root)) {
		t.Fatal("CONTROL FAILED: the zone without its row serves what the twin's does")
	}
	at := start.Add(time.Hour)
	pass(at)
	if zone := faulted.zone(t, ctx, root); !maps.Equal(zone, twin.zone(t, ctx, root)) {
		t.Errorf("mail %t: the pass left the zone as %v", mail, zone)
	}

	// one name server a serial behind and one resolver with the old answer: the record waits, and nobody is told
	host.late[faulted.apex+" MX"] = "10 mx.old.example."
	at = at.Add(30 * time.Minute)
	pass(at)
	if state := faulted.state(t, ctx, faulted.apex, "MX"); state == "ok" || state == "" {
		t.Fatalf("CONTROL FAILED: a name server that is behind leaves the record %q", state)
	}
	if state := twin.state(t, ctx, twin.apex, "MX"); state != "ok" {
		t.Errorf("the twin's record is %q", state)
	}
	delete(host.late, faulted.apex+" MX")

	// then nothing answers for the network
	host.silent[faulted.apex] = true
	at = at.Add(30 * time.Minute)
	pass(at)
	if maps.Equal(faulted.checks(t, ctx), twin.checks(t, ctx)) {
		t.Fatal("CONTROL FAILED: a network that no name server answers for stands as its twin")
	}
	delete(host.silent, faulted.apex)

	// the faults are over, and a day's pass finds both alike
	pass(at.Add(25 * time.Hour))
	alike("after the faults")
	if len(pages) != 0 {
		t.Errorf("mail %t: one network's faults page the operators: %q", mail, pages)
	}
}

//go:build sidecar_pending

// Verify observation retention on isolated mail rows and the authenticated
// read. Neither a retry nor a recent failure authorizes a repair.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A commit after a DNS lookup invalidated the zone version must leave no
// partial history. A delayed older check cannot erase a committed recovery.
func TestMailDnsObservationCommit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		start := server.NowUtc().Truncate(time.Millisecond).Add(-time.Hour)
		changeVersion := true
		state := "wrong"
		reader := &mailDnsDepartureReader{read: func(q MailDnsQuestion) MailDnsObservation {
			if changeVersion {
				changeVersion = false
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, "UPDATE network_dns_zone SET version=version+1 WHERE network_id=$1 AND root=$2", networkId, root))
				})
			}
			if q.Owner == apex && q.Type == "MX" && state != "ok" {
				return MailDnsObservation{State: state, Have: "10 elsewhere.example."}
			}
			return MailDnsObservation{State: "ok", Have: q.Want}
		}}
		job := NewMailDnsJob(reader)
		job.Alarm = func(reason string, page bool) {}
		if _, err := job.Run(ctx, root, nil, start); err != nil {
			t.Fatal(err)
		}
		check := func(at time.Time, want int) {
			t.Helper()
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: at}, at); err != nil {
				t.Fatal(err)
			}
			server.Db(ctx, func(conn server.PgConn) {
				var count int
				server.Raise(conn.QueryRow(ctx, `
					SELECT count(*) FROM mail_dns_observation WHERE network_id=$1 AND owner=$2 AND rrtype='MX'
				`, networkId, apex).Scan(&count))
				if count != want {
					t.Fatalf("%v committed %d observations, wanted %d", at, count, want)
				}
			})
		}
		check(start, 0)
		if changeVersion {
			t.Fatal("worker did not perform the lookup")
		}
		check(start, 1)
		state = "ok"
		check(start, 1)
		check(start.Add(time.Microsecond-time.Nanosecond), 1)
		state = "unreachable"
		check(start.Add(time.Microsecond), 2)
		check(start.Add(time.Minute), 3)
		server.Db(ctx, func(conn server.PgConn) {
			var live, latest string
			server.Raise(conn.QueryRow(ctx, `
				SELECT c.state,o.result FROM mail_dns_check c JOIN mail_dns_observation o USING (network_id,domain,owner,rrtype)
				WHERE c.network_id=$1 AND c.owner=$2 AND c.rrtype='MX' ORDER BY o.checked_at DESC LIMIT 1
			`, networkId, apex).Scan(&live, &latest))
			if live != "wrong" || latest != "unreachable" {
				t.Fatalf("unavailable answer confused with retained alarm: %s %s", live, latest)
			}
		})
		state = "ok"
		check(start.Add(3*time.Minute), 4)
		state = "wrong"
		check(start.Add(2*time.Minute), 4)
		server.Db(ctx, func(conn server.PgConn) {
			var live string
			server.Raise(conn.QueryRow(ctx, "SELECT state FROM mail_dns_check WHERE network_id=$1 AND owner=$2 AND rrtype='MX'", networkId, apex).Scan(&live))
			if live != "ok" {
				t.Fatal("stale check overwrote the recovery")
			}
		})
		server.Tx(ctx, func(tx server.PgTx) {
			view := mailDnsDisplay(mailDnsRows(ctx, tx, networkId), true, job.Settings)
			view.recentChanges(ctx, tx, networkId, true, start.Add(4*time.Minute))
			var events []*MailRecordChange
			for _, zone := range view.Domains {
				for _, event := range zone.Observations {
					if event.Owner == apex && event.Type == "MX" {
						events = append(events, event)
					}
				}
			}
			if len(events) != 2 || events[0].Action != "check.ok" || events[1].Action != "check.unreachable" || events[1].Time != start.UnixMilli() {
				t.Fatal("wire lost the last answer in a millisecond or the recovery", events)
			}
		})
	})
}

// Compare before ranking. A classified policy warning between two wrong
// answers is a single ordinary problem for a member, even under a small cap.
func TestMailDnsObservationReader(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domain := "history-" + server.NewId().String()[:8] + ".example"
		networkId, owner, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		member := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
		now := server.NowUtc().Truncate(time.Millisecond)
		start := now.Add(-time.Hour)
		check := &mailDnsCheck{
			domain: domain, kind: "custom", lastCheck: now,
			MailRecord: MailRecord{Owner: "_dmarc." + domain + ".", Type: "TXT", State: "ok"},
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=$3 WHERE network_id=$1 AND domain=$2", networkId, domain, start))
			check.Want = "v=DMARC1; p=quarantine; adkim=s"
			check.store(ctx, tx, networkId)
			weaker := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "v=DMARC1; p=none; adkim=s"}
			judgeMailDmarc(check, &weaker)
			for i, finding := range []MailDnsObservation{
				{State: "missing"}, {State: "wrong"}, weaker,
				{State: "wrong"}, {State: "ok"}, {State: "ok"},
			} {
				var batch mailDnsOutcomes
				batch.add(check, finding)
				batch.store(ctx, tx, networkId, start.Add(time.Duration(i-1)*time.Minute))
			}
		})
		adminView, err := GetMailRecords(owner, false, false, false)
		if err != nil || len(adminView.Domains) != 1 {
			t.Fatal("missing owner view", err)
		}
		admin := adminView.Domains[0]
		if len(admin.Observations) != 4 || admin.Observations[2].Action != "check.dmarc_weakened" || len(admin.History) != 0 {
			t.Fatal("lost policy warning, revived earlier claim or invented audit entry", admin.Observations)
		}
		memberView, err := GetMailRecords(member, false, false, false)
		if err != nil || len(memberView.Domains) != 1 {
			t.Fatal("missing member view", err)
		}
		observations := memberView.Domains[0].Observations
		if len(observations) != 2 || observations[0].Action != "check.ok" || observations[1].Action != "check.wrong" ||
			observations[1].Time != start.UnixMilli() {
			t.Fatal("member learned a policy transition or lost the recovery", observations)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			settings := DefaultMailDnsSettings()
			settings.ObservationLimit = 2
			view := mailDnsDisplay([]*mailDnsCheck{check}, true, settings)
			settings.projectObservations(ctx, tx, networkId, view.visibleTargets(networkId), true, start, now)
			recent := view.Domains[0].Observations
			if len(recent) != 2 || recent[0].Action != "check.ok" || recent[1].Time != start.Add(2*time.Minute).UnixMilli() {
				t.Fatal("cap did not retain the latest changes", recent)
			}
			ambiguous := mailDnsDisplay([]*mailDnsCheck{check, check}, true, settings)
			ambiguous.recentChanges(ctx, tx, networkId, true, now)
			if len(ambiguous.Domains[0].Observations) != 0 {
				t.Fatal("ambiguous public owner received history")
			}
			departMailDomainInTx(ctx, tx, networkId, domain, now)
			var count int
			server.Raise(tx.QueryRow(ctx, "SELECT count(*) FROM mail_dns_observation WHERE network_id=$1", networkId).Scan(&count))
			if count != 0 {
				t.Fatal("departed domain retained observations")
			}
		})
	})
}

// Expiry is inclusive on reads and strict on deletes. A held network stays
// private even after the cutoff. An old writer may mark a departure alone.
func TestMailDnsObservationRetention(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		heldId, _ := testDnsNetwork(t, ctx, root)
		job := NewMailDnsJob(nil)
		job.Settings.BatchSize = 1
		now := server.NowUtc().Truncate(time.Millisecond)
		cutoff := now.AddDate(0, 0, -job.Settings.HistoryDays)
		testRetentionHold(t, ctx, heldId, cutoff, now.Add(time.Hour))
		check := &mailDnsCheck{domain: "zone.example", kind: "label", lastCheck: now, MailRecord: MailRecord{Owner: apex, Type: "MX", State: "wrong"}}
		server.Tx(ctx, func(tx server.PgTx) {
			for _, id := range []server.Id{networkId, heldId} {
				check.store(ctx, tx, id)
				for i, state := range []string{"wrong", "unreachable", "missing", "ok"} {
					var batch mailDnsOutcomes
					batch.add(check, MailDnsObservation{State: state})
					batch.store(ctx, tx, id, cutoff.Add(time.Duration(i-2)*time.Millisecond))
				}
			}
			view := mailDnsDisplay([]*mailDnsCheck{check}, true, job.Settings)
			view.recentChanges(ctx, tx, heldId, true, now)
			got := view.Domains[0].Observations
			if len(got) != 2 || got[1].Time != cutoff.UnixMilli() || got[1].Action != "check.missing" {
				t.Fatal("incorrect retention boundary", got)
			}
		})
		count := func(id server.Id, want int) {
			t.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				var got int
				server.Raise(conn.QueryRow(ctx, "SELECT count(*) FROM mail_dns_observation WHERE network_id=$1", id).Scan(&got))
				if got != want {
					t.Fatalf("kept %d observations, expected %d", got, want)
				}
			})
		}
		job.removeOldObservations(ctx, now)
		count(networkId, 2)
		count(heldId, 4)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE mail_dns_check SET kind='custom',depart_time=$2 WHERE network_id=$1", networkId, now))
			view := mailDnsDisplay(mailDnsRows(ctx, tx, networkId), true, job.Settings)
			view.recentChanges(ctx, tx, networkId, true, now)
			if len(view.Domains[0].Observations) != 0 {
				t.Fatal("old writer exposed departed history")
			}
		})
		job.removeOldObservations(ctx, now)
		count(networkId, 0)
		job.removeOldObservations(ctx, now.Add(time.Hour))
		count(heldId, 0)
	})
}

// Reusing a held parent after verification cannot revive its old history.
// The next sweep after release must preserve only the new claim's result.
func TestMailDnsObservationReverification(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domain := "again-" + server.NewId().String()[:8] + ".example"
		networkId, _, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		now := server.NowUtc().Truncate(time.Microsecond)
		release := now.Add(time.Hour)
		testRetentionHold(t, ctx, networkId, now, release)
		check := &mailDnsCheck{
			domain: domain, kind: "custom", lastCheck: now,
			MailRecord: MailRecord{Owner: domain + ".", Type: "MX", State: "wrong"},
		}
		server.Tx(ctx, func(tx server.PgTx) {
			check.store(ctx, tx, networkId)
			var before mailDnsOutcomes
			before.add(check, MailDnsObservation{State: "wrong"})
			before.store(ctx, tx, networkId, now)
			departMailDomainInTx(ctx, tx, networkId, domain, now.Add(time.Minute))
			check.lastCheck = now.Add(2 * time.Minute)
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_domain SET verify_time=$3 WHERE network_id=$1 AND domain=$2", networkId, domain, check.lastCheck))
			check.State = "missing"
			check.store(ctx, tx, networkId)
			var after mailDnsOutcomes
			after.add(check, MailDnsObservation{State: "missing"})
			after.store(ctx, tx, networkId, check.lastCheck)
		})
		job := NewMailDnsJob(nil)
		for i, at := range []time.Time{release.Add(-time.Microsecond), release} {
			job.removeOldObservations(ctx, at)
			server.Tx(ctx, func(tx server.PgTx) {
				var count int
				server.Raise(tx.QueryRow(ctx, "SELECT count(*) FROM mail_dns_observation WHERE network_id=$1", networkId).Scan(&count))
				view := mailDnsDisplay(mailDnsRows(ctx, tx, networkId), true, job.Settings)
				view.recentChanges(ctx, tx, networkId, true, at)
				observed := view.Domains[0].Observations
				if count != 2-i || len(observed) != 1 || observed[0].Action != "check.missing" {
					t.Fatalf("claim at %v retained %d checks, displayed %v", at, count, observed)
				}
			})
		}
	})
}

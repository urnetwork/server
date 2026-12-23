// The Pro (Founder) migrations (network_founder_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// Both are plain SQL migrations, the table before the cutoff that fills it,
// each registered once, after H3's WireGuard peer table (1023): the table is
// 1024 and the cutoff 1025. They were the list's head when they landed; the
// migrations appended since follow them, and a published version never moves.
func TestNetworkFounderMigrationsAreAppendedInOrder(t *testing.T) {
	schemaVersion := NetworkFounderSchemaMigrationVersion()
	cutoffVersion := NetworkFounderCutoffMigrationVersion()
	if schemaVersion < 1 || cutoffVersion != schemaVersion+1 || len(migrations) < cutoffVersion {
		t.Fatalf("Pro (Founder) migrations at %d and %d of %d", schemaVersion, cutoffVersion, len(migrations))
	}
	if AccountFeedbackEmailReasonSchemaVersion() >= schemaVersion {
		t.Fatalf("Pro (Founder) table %d is not after the feedback's email answer %d", schemaVersion, AccountFeedbackEmailReasonSchemaVersion())
	}
	if ProxyClientWgPeerMigrationVersion() >= schemaVersion {
		t.Fatalf("Pro (Founder) table %d is not after the hosted proxies' WireGuard peer table %d", schemaVersion, ProxyClientWgPeerMigrationVersion())
	}
	if schemaVersion != 1024 || cutoffVersion != 1025 {
		t.Fatalf("Pro (Founder) migrations at %d and %d, published as 1024 and 1025", schemaVersion, cutoffVersion)
	}
}

// The table is created only when absent, keyed by the network, with no data
// written, rewritten or removed.
func TestNetworkFounderSchemaIsAdditive(t *testing.T) {
	sql := networkFounderSchemaSql
	for _, marker := range []string{
		`CREATE TABLE IF NOT EXISTS network_founder (`,
		`network_id uuid NOT NULL,`,
		`state varchar(32) NOT NULL,`,
		`basis varchar(32) NOT NULL,`,
		`proxy_limit integer NOT NULL,`,
		`cutoff_time timestamp NOT NULL,`,
		`trial_end_time timestamp NULL,`,
		`lapse_start_time timestamp NULL,`,
		`PRIMARY KEY (network_id)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("Pro (Founder) table lacks %q", marker)
		}
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|DELETE|TRUNCATE|DROP|ALTER)\b`).MatchString(sql) {
		t.Error("the Pro (Founder) table migration writes or changes existing schema or data")
	}
}

// The cutoff migration fills the table as of 2026-12-06 00:00 UTC (owner,
// 2026-12-03: "Move the cutoff to 12-06"), whenever it runs: the fill reads no
// clock. Its one clock is the guard's, first, which refuses to run before that
// time on a database that holds supporter renewals, so an early run writes
// nothing.
func TestNetworkFounderCutoffSqlPinsDecember6(t *testing.T) {
	sql := NetworkFounderCutoffSql
	cutoff := `timestamp '2026-12-06 00:00:00'`
	for _, marker := range []string{
		`SELECT ` + cutoff + ` AS cutoff_time`,
		`IF now() AT TIME ZONE 'utc' < ` + cutoff + ` AND EXISTS (`,
		`SELECT 1 FROM subscription_renewal WHERE subscription_type = 'supporter'`,
		`RAISE EXCEPTION 'the Pro (Founder) cutoff runs only at or after % UTC`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("Pro (Founder) cutoff lacks %q", marker)
		}
	}
	// the cutoff CTE, the guard's test and its message
	if n := strings.Count(sql, cutoff); n != 3 {
		t.Errorf("Pro (Founder) cutoff names %s %d times, want 3", cutoff, n)
	}
	guardEnd := strings.Index(sql, "$network_founder_cutoff_guard$;")
	insert := strings.Index(sql, "INSERT INTO network_founder (")
	if guardEnd < 0 || insert < 0 || insert < guardEnd {
		t.Fatalf("the Pro (Founder) cutoff's guard (%d) does not come before its fill (%d)", guardEnd, insert)
	}
	if strings.Contains(sql[guardEnd:], "now()") {
		t.Error("the Pro (Founder) cutoff's fill reads the clock; only the guard may")
	}
}

// The cutoff the migration is built from is 2026-12-06 00:00 UTC, and the
// migration's SQL is exactly the guard and the fill at it: the same SQL the
// database tests run at their own cutoffs, but for the literal.
func TestNetworkFounderCutoffTimeIsDecember6(t *testing.T) {
	cutoffTime := NetworkFounderCutoffTime()
	if cutoffTime.Format(time.RFC3339Nano) != "2026-12-06T00:00:00Z" || cutoffTime.Location() != time.UTC {
		t.Fatalf("the Pro (Founder) cutoff is %s, want 2026-12-06T00:00:00Z", cutoffTime.Format(time.RFC3339Nano))
	}
	if NetworkFounderCutoffSql != networkFounderCutoffSqlAt(cutoffTime) {
		t.Error("the Pro (Founder) cutoff migration is not the guard and the fill at NetworkFounderCutoffTime")
	}
	if NetworkFounderCutoffSql != Testing_NetworkFounderCutoffSqlAt(time.Date(2026, time.December, 6, 0, 0, 0, 0, time.UTC)) {
		t.Error("the database tests' cutoff SQL at 2026-12-06 00:00 UTC is not the migration's")
	}
	fill := Testing_NetworkFounderCutoffFillSqlAt(cutoffTime)
	if !strings.HasSuffix(NetworkFounderCutoffSql, fill) || strings.Contains(fill, "RAISE EXCEPTION") || strings.Contains(fill, "now()") {
		t.Error("the database tests' fill is not the migration's fill without its guard")
	}
	// another cutoff is written to the microsecond
	other := time.Date(2026, time.November, 29, 2, 25, 0, 123456000, time.UTC)
	if !strings.Contains(Testing_NetworkFounderCutoffFillSqlAt(other), "SELECT timestamp '2026-11-29 02:25:00.123456' AS cutoff_time") {
		t.Error("a test cutoff is not written to the microsecond")
	}
}

// The cutoff writes only network_founder, once: it adds nothing while the
// table holds a row, so a second run never moves the cutoff or admits a
// network that paid after it. It reads only the supporter renewals whose
// window ended at most 30 days before the cutoff, the App Store ledger and
// the Stripe reconcile's credits, and every Founder keeps 1000, the Pro cap of
// the day.
func TestNetworkFounderCutoffWritesOnceAndOnlyFounders(t *testing.T) {
	sql := NetworkFounderCutoffSql
	for _, marker := range []string{
		`SELECT timestamp '2026-12-06 00:00:00' AS cutoff_time`,
		`INSERT INTO network_founder (`,
		`WHERE NOT EXISTS (SELECT 1 FROM network_founder)`,
		`ON CONFLICT (network_id) DO NOTHING`,
		`r.subscription_type = 'supporter' AND`,
		`r.start_time <= cutoff.cutoff_time AND`,
		`cutoff.cutoff_time - interval '30 days' < r.end_time`,
		`cutoff.cutoff_time < renewal.paid_end_time + interval '30 days' AND`,
		`cutoff.cutoff_time < trial.trial_end_time + interval '30 days' AND`,
		`NOT renewal.ended_early AND`,
		`event.event_time < timestamp '2026-11-16 15:45:00'`,
		`'active' AS state,`,
		`'paid' AS basis,`,
		`'pending_trial',`,
		`'trial_converted',`,
		`1000,`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("Pro (Founder) cutoff lacks %q", marker)
		}
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|DELETE|TRUNCATE|DROP|ALTER)\b`).MatchString(sql) {
		t.Error("the Pro (Founder) cutoff rewrites or removes data")
	}
	if inserts := regexp.MustCompile(`(?i)\bINSERT INTO (\w+)`).FindAllStringSubmatch(sql, -1); len(inserts) != 1 || inserts[0][1] != "network_founder" {
		t.Errorf("the Pro (Founder) cutoff inserts into %v", inserts)
	}
	for _, table := range regexp.MustCompile(`(?i)\bFROM (\w+)`).FindAllStringSubmatch(sql, -1) {
		switch table[1] {
		case "subscription_renewal", "payment_reconciliation_event", "reconcile_credited_invoice", "renewal", "paying", "trial", "pending", "network_founder", "cutoff":
		default:
			t.Errorf("the Pro (Founder) cutoff reads %s", table[1])
		}
	}
}

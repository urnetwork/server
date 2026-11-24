// The Pro (Founder) migrations (network_founder_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// Both are plain SQL migrations at the end of the list, the table before the
// cutoff that fills it, each registered once.
func TestNetworkFounderMigrationsAreAppendedInOrder(t *testing.T) {
	schemaVersion := NetworkFounderSchemaMigrationVersion()
	cutoffVersion := NetworkFounderCutoffMigrationVersion()
	if schemaVersion < 1 || cutoffVersion != schemaVersion+1 || len(migrations) < cutoffVersion {
		t.Fatalf("Pro (Founder) migrations at %d and %d of %d", schemaVersion, cutoffVersion, len(migrations))
	}
	if PriceTierEvidenceSchemaMigrationVersion() >= schemaVersion {
		t.Fatalf("Pro (Founder) table %d is not after the price tier evidence %d", schemaVersion, PriceTierEvidenceSchemaMigrationVersion())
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

// The cutoff writes only network_founder, once: it adds nothing while the
// table holds a row, so a second run never moves the cutoff or admits a
// network that paid after it. It reads only the supporter renewals whose
// window ended at most 30 days before its run time, the App Store ledger and
// the Stripe reconcile's credits, and every Founder keeps 1000, the Pro cap of
// the day.
func TestNetworkFounderCutoffWritesOnceAndOnlyFounders(t *testing.T) {
	sql := NetworkFounderCutoffSql
	for _, marker := range []string{
		`SELECT now() AT TIME ZONE 'utc' AS cutoff_time`,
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

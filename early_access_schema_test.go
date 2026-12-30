package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration makes one table and its index, each only when absent and under
// a lock bound set before them, and touches nothing that exists.
func TestEarlyAccessMigrationOnlyAddsItsTable(t *testing.T) {
	version := EarlyAccessMigrationVersion()
	if version <= ProviderEgressCountryTrialMigrationVersion() {
		t.Fatalf("the early access migration stands at %d, before one that was released", version)
	}
	sql := earlyAccessSchemaSql
	if strings.Count(sql, "CREATE TABLE IF NOT EXISTS network_early_access (") != 1 ||
		strings.Count(sql, "CREATE INDEX IF NOT EXISTS ") != 1 || strings.Count(sql, "CREATE ") != 2 {
		t.Fatal("the early access migration creates more or less than its table and index")
	}
	if !strings.HasPrefix(strings.TrimSpace(sql), "SET LOCAL lock_timeout = '5s';") {
		t.Fatal("the early access migration does not bound its lock wait first")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|DELETE|TRUNCATE|DROP)\b`).MatchString(sql) {
		t.Fatal("the early access migration touches more than its own new table")
	}
}

// The list says that a network asked, when, and how it got in. Whoever adds a
// column to it answers here why the list needs to know that.
func TestEarlyAccessTableKeepsNothingElseOfThePerson(t *testing.T) {
	columns := []string{}
	for _, match := range regexp.MustCompile(`(?m)^\t\t([a-z_]+) (?:uuid|varchar|timestamp|date)`).FindAllStringSubmatch(earlyAccessSchemaSql, -1) {
		columns = append(columns, match[1])
	}
	if got := strings.Join(columns, " "); got != "network_id program state request_time admit_time admit_path admit_run_date" {
		t.Fatalf("the waiting list's columns are %s", got)
	}
}

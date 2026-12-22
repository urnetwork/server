package monitort3

import (
	"errors"
	"strings"
	"testing"
)

// The administrator's URL is a test's own Postgres or refused, and a refusal never shows its password.
func TestT3MonitorAdminConfig(t *testing.T) {
	config, err := t3MonitorAdminConfig("postgres://admin:synthetic-word@127.0.0.1:55432/postgres?sslmode=disable", "test_database")
	if err != nil {
		t.Fatal(err)
	}
	if config.Host != "127.0.0.1" || config.Port != 55432 || config.User != "admin" || config.Database != "test_database" {
		t.Fatalf("the administrator connects to %s:%d/%s as %s", config.Host, config.Port, config.Database, config.User)
	}
	for _, refused := range []string{
		"postgres://admin:synthetic-word@127.0.0.1:5432/postgres",
		"postgres://admin:synthetic-word@127.0.0.1:6432/postgres",
		"postgres://admin:synthetic-word@[::1]:6400/postgres",
		"postgres://admin:synthetic-word@127.0.0.1/postgres",
		"postgres://admin:synthetic-word@192.0.2.10:55432/postgres",
		"postgres://admin:synthetic-word@database.example:55432/postgres",
		"postgres://admin:synthetic-word@127.0.0.1:port/postgres",
	} {
		if _, err := t3MonitorAdminConfig(refused, "test_database"); !errors.Is(err, ErrT3MonitorSourceAdminUrl) || strings.Contains(err.Error(), "synthetic-word") {
			t.Errorf("%s: %v", refused, err)
		}
	}
}

// Without an administrator the source has no role to take a grant from, and says so.
func TestT3MonitorSourceWithoutARole(t *testing.T) {
	source, err := NewT3MonitorSource(t.Context(), &T3MonitorSourceSettings{})
	if err != nil {
		t.Fatal(err)
	}
	if source.HasRole() {
		t.Fatal("a source with no administrator has a role")
	}
	if err := source.SetReadable(t.Context(), "compute_charge", false); !errors.Is(err, ErrT3MonitorSourceNoRole) {
		t.Fatal(err)
	}
	outage := errors.New("synthetic outage")
	source.SetOutage(outage)
	if _, err := source.PostgreSQL(t.Context(), "SELECT 1"); !errors.Is(err, outage) || len(source.Queries()) != 1 {
		t.Fatalf("%d queries: %v", len(source.Queries()), err)
	}
	if err := source.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

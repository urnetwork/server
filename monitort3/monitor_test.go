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
	if err := source.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A fault acts on the queries it names, in the order planned, as often as it was asked to, and counts them.
func TestT3MonitorSourceFaults(t *testing.T) {
	source, err := NewT3MonitorSource(t.Context(), &T3MonitorSourceSettings{})
	if err != nil {
		t.Fatal(err)
	}
	outage := errors.New("synthetic outage")
	charges := source.AddFault(T3MonitorFaultArgs{Part: "charges */", Count: 2, Err: outage})
	all := source.AddFault(T3MonitorFaultArgs{})
	for i, want := range []struct {
		query string
		err   error
	}{
		{query: "/* charges */ SELECT 1", err: outage},
		{query: "/* charges-schema */ SELECT 1", err: ErrT3MonitorFault},
		{query: "/* charges */ SELECT 1", err: outage},
		{query: "/* charges */ SELECT 1", err: ErrT3MonitorFault},
	} {
		if _, err := source.PostgreSQL(t.Context(), want.query); !errors.Is(err, want.err) {
			t.Errorf("query %d: %v, want %v", i+1, err, want.err)
		}
	}
	all.Clear()
	if source.take("SELECT 1") != nil || charges.ActedCount() != 2 || all.ActedCount() != 2 || len(source.Queries()) != 5 {
		t.Fatalf("the faults acted %d and %d times on %d queries", charges.ActedCount(), all.ActedCount(), len(source.Queries()))
	}
}

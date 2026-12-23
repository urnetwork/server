// The WireGuard peer migration (proxy_client_wg_peer_schema.go), read back from
// the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, and its version is its
// position.
func TestProxyClientWgPeerMigrationIsAppended(t *testing.T) {
	version := ProxyClientWgPeerMigrationVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != proxyClientWgPeerMigration {
		t.Fatalf("proxy client wg peer migration version %d is not its position", version)
	}
}

// The table is created only when absent, under a five-second lock bound set
// before it, with exactly its columns and keys; nothing existing is altered,
// rewritten, sampled or deleted.
func TestProxyClientWgPeerMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := proxyClientWgPeerMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`IF to_regclass('public.proxy_client_wg_peer') IS NULL THEN`,
		`CREATE TABLE proxy_client_wg_peer (`,
		`proxy_id uuid NOT NULL REFERENCES proxy_client(proxy_id) ON DELETE CASCADE,`,
		`client_public_key varchar(128) NOT NULL,`,
		`proxy_host varchar(128) NOT NULL,`,
		`block varchar(128) NOT NULL,`,
		`client_ipv4 bigint NOT NULL,`,
		`proxy_public_key varchar(128) NOT NULL,`,
		`preshared_key_sealed text NULL,`,
		`create_time timestamp NOT NULL,`,
		`expire_time timestamp NULL,`,
		`PRIMARY KEY (proxy_id, client_public_key),`,
		`UNIQUE (proxy_host, block, client_ipv4),`,
		`UNIQUE (proxy_host, block, client_public_key)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("proxy client wg peer migration lacks %q", marker)
		}
	}
	// no column keeps a private key or an unsealed secret
	if regexp.MustCompile(`(?i)private`).MatchString(sql) {
		t.Error("proxy client wg peer migration has a column for a private key")
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("proxy client wg peer migration bounds its lock wait after it creates the table")
	}
	withoutCascade := strings.ReplaceAll(sql, "ON DELETE CASCADE", "")
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|INDEX)\b`).MatchString(withoutCascade) {
		t.Error("proxy client wg peer migration touches more than its own new table")
	}
}

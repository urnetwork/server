package server

import (
	"context"
	"testing"
	"time"
)

func embedTermsAcceptanceTestInsert(t testing.TB, ctx context.Context, acceptanceId Id, clientIp string) {
	t.Helper()
	MaintenanceDb(ctx, func(conn PgConn) {
		RaisePgResult(conn.Exec(ctx, `
			INSERT INTO embed_terms_acceptance (acceptance_id, network_id, user_id, terms_version, terms_sha256, accept_time, client_ip)
			VALUES ($1, gen_random_uuid(), gen_random_uuid(), 'v1', repeat('0', 64), $2, $3)
		`, acceptanceId, time.Now().UTC(), clientIp))
	}, OptReadWrite(), OptNoRetry())
}

func embedTermsAcceptanceTestAddress(t testing.TB, ctx context.Context, acceptanceId Id) string {
	t.Helper()
	var clientIp string
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT client_ip FROM embed_terms_acceptance WHERE acceptance_id = $1`, acceptanceId).Scan(&clientIp))
	})
	return clientIp
}

// DB-backed, the root case of the owner's rule that the server stores no user
// IP: the migration clears an address an acceptance stored before it, and from
// then on an older writer that still sends the address stores none, on insert
// or on update.
func TestEmbedTermsAcceptanceKeepsNoAddress(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		version := EmbedTermsAcceptanceAddressMigrationVersion()
		if version == 0 {
			t.Fatal("the migration is not in the migration list")
		}
		ApplyDbMigrationsUpTo(ctx, version-1)
		before := NewId()
		embedTermsAcceptanceTestInsert(t, ctx, before, "192.0.2.10")
		if address := embedTermsAcceptanceTestAddress(t, ctx, before); address != "192.0.2.10" {
			t.Fatalf("before the migration the fixture stored %q", address)
		}

		ApplyDbMigrationsUpTo(ctx, version)
		if address := embedTermsAcceptanceTestAddress(t, ctx, before); address != "" {
			t.Fatalf("the migration kept the address %q", address)
		}
		after := NewId()
		embedTermsAcceptanceTestInsert(t, ctx, after, "2001:db8::10")
		if address := embedTermsAcceptanceTestAddress(t, ctx, after); address != "" {
			t.Fatalf("an insert after the migration stored %q", address)
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			RaisePgResult(conn.Exec(ctx, `UPDATE embed_terms_acceptance SET client_ip = '198.51.100.7' WHERE acceptance_id = $1`, after))
		}, OptReadWrite(), OptNoRetry())
		if address := embedTermsAcceptanceTestAddress(t, ctx, after); address != "" {
			t.Fatalf("an update after the migration stored %q", address)
		}
	})
}

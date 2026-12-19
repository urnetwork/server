//go:build sidecar_pending

// Apply the observation suffix on private fixtures with both check and history writers.
package server

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// The old writer keeps its exact column list. Applying the additive suffix
// creates no observations for older checks, even on a later state update.
func TestMailObservationMigrationPreservesCheckWriters(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		previous := SidecarMailObservationMigrationVersion() - len(sidecarMailObservationMigrations())
		if previous != SidecarMailPolicyMigrationVersion() {
			t.Fatal("observation suffix displaced its predecessor")
		}
		ApplyDbMigrationsUpTo(ctx, previous)
		id := NewId()
		write := func(rrtype string) {
			MaintenanceDb(ctx, func(conn PgConn) {
				RaisePgResult(conn.Exec(ctx, `
                    INSERT INTO mail_dns_check(network_id,domain,owner,rrtype,kind,state,reason,want,have,last_check_time,fail_count)
                    VALUES ($1,'fixture.example','fixture.example.',$2,'custom','ok','','','',now(),0)
                `, id, rrtype))
			}, OptReadWrite())
		}
		write("MX")
		ApplyDbMigrations(ctx)
		if got := DbVersion(ctx); got != MigrationCount() {
			t.Fatalf("version %d, expected %d", got, MigrationCount())
		}
		write("TXT")
		MaintenanceDb(ctx, func(conn PgConn) {
			tag := RaisePgResult(conn.Exec(ctx, `UPDATE mail_dns_check SET state='note' WHERE network_id=$1`, id))
			if tag.RowsAffected() != 2 {
				t.Error("an old row was lost or an old insert failed")
			}
			var count int
			Raise(conn.QueryRow(ctx, `SELECT count(*) FROM mail_dns_observation WHERE network_id=$1`, id).Scan(&count))
			if count != 0 {
				t.Fatal("a prior writer created inferred history")
			}
		}, OptReadWrite())
	})
}

// A separate private fixture exercises the actual FK and check constraint.
// Use independent auto-committed statements so an expected refusal cannot abort the next case.
func TestMailObservationKeyAndCascade(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		id, other := NewId(), NewId()
		when := time.Date(2026, time.December, 19, 12, 0, 0, 123000000, time.UTC)
		MaintenanceDb(ctx, func(conn PgConn) {
			for _, network := range []Id{id, other} {
				for _, rrtype := range []string{"MX", "TXT"} {
					RaisePgResult(conn.Exec(ctx, `
                        INSERT INTO mail_dns_check(network_id,domain,owner,rrtype,kind,state,reason,want,have,last_check_time,fail_count)
                        VALUES ($1,'fixture.example','fixture.example.',$2,'custom','ok','','','',$3,0)
                    `, network, rrtype, when))
				}
			}
			const insert = `INSERT INTO mail_dns_observation(network_id,domain,owner,rrtype,checked_at,result) VALUES($1,$2,$3,$4,$5,$6)`
			add := func(network Id, rrtype string, at time.Time, result string) {
				RaisePgResult(conn.Exec(ctx, insert, network, "fixture.example", "fixture.example.", rrtype, at, result))
			}
			results := []string{"ok", "propagating", "missing", "wrong", "unreachable", "bogus", "by_design", "note", "dmarc_weakened"}
			for index, value := range results {
				add(id, "MX", when.Add(time.Duration(index)*time.Millisecond), value)
			}
			add(id, "TXT", when, "note")
			add(other, "MX", when, "ok")
			reject := func(code string, network Id, domain, owner, rrtype string, at any, result any) {
				t.Helper()
				_, writeErr := conn.Exec(ctx, insert, network, domain, owner, rrtype, at, result)
				var pgErr *pgconn.PgError
				if !errors.As(writeErr, &pgErr) || pgErr.Code != code {
					t.Fatalf("expected SQLSTATE %s, got %v", code, writeErr)
				}
			}
			reject(pgerrcode.UniqueViolation, id, "fixture.example", "fixture.example.", "MX", when, "bogus")
			reject(pgerrcode.CheckViolation, id, "fixture.example", "fixture.example.", "MX", when.Add(time.Hour), "not_allowed")
			reject(pgerrcode.NotNullViolation, id, "fixture.example", "fixture.example.", "MX", nil, "ok")
			reject(pgerrcode.NotNullViolation, id, "fixture.example", "fixture.example.", "MX", when.Add(time.Hour), nil)
			reject(pgerrcode.ForeignKeyViolation, NewId(), "fixture.example", "fixture.example.", "MX", when, "ok")
			reject(pgerrcode.ForeignKeyViolation, id, "other.example", "fixture.example.", "MX", when, "ok")
			reject(pgerrcode.ForeignKeyViolation, id, "fixture.example", "other.example.", "MX", when, "ok")
			reject(pgerrcode.ForeignKeyViolation, id, "fixture.example", "fixture.example.", "A", when, "ok")
			count := func(network Id, rrtype string, want int) {
				t.Helper()
				var got int
				Raise(conn.QueryRow(ctx, `SELECT count(*) FROM mail_dns_observation WHERE network_id=$1 AND rrtype=$2`, network, rrtype).Scan(&got))
				if got != want {
					t.Fatalf("network %s type %s retained %d results, expected %d", network, rrtype, got, want)
				}
			}
			// A state-only write from an earlier binary is still legal. It
			// neither manufactures results nor detaches the existing history.
			RaisePgResult(conn.Exec(ctx, `UPDATE mail_dns_check SET state='wrong' WHERE network_id=$1 AND rrtype='MX'`, id))
			count(id, "MX", len(results))
			RaisePgResult(conn.Exec(ctx, `DELETE FROM mail_dns_check WHERE network_id=$1 AND domain='fixture.example' AND owner='fixture.example.' AND rrtype='MX'`, id))
			count(id, "MX", 0)
			count(id, "TXT", 1)
			count(other, "MX", 1)
		}, OptReadWrite())
	})
}

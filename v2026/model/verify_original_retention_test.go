package model

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The retention's 30 days are the guards' 30 days: the task selects by the
// same cutoff the guards admit a delete by.
func TestVerifyOriginalRetentionIsTheGuards(t *testing.T) {
	if VerifyOriginalRetention != 30*24*time.Hour {
		t.Fatalf("verify originals are kept %s, want 30 days", VerifyOriginalRetention)
	}
	if !strings.Contains(server.VerifyRetentionGuardBodySql(), "(now() AT TIME ZONE 'utc') - interval '30 days'") || !strings.Contains(verifyOriginalRetentionCutoffSql, "(now() AT TIME ZONE 'utc') - interval '30 days'") {
		t.Fatal("the retention's cutoff is not the guards'")
	}
}

// A signed original of a trail of its own, observed at observedTime, and its
// request index rows: the lookup its capture writes and a request row.
func testVerifyRetainedOriginalAt(t testing.TB, ctx context.Context, observedTime time.Time) server.Id {
	t.Helper()
	original, _ := testVerifySignedOriginal(t)
	body, err := DecodeVerifyOriginal(original)
	if err != nil {
		t.Fatal(err)
	}
	requestHash := make([]byte, 32)
	copy(requestHash, body.Trail.TrailId[:])
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO verify_original_transition(trail_id,previous_depth,observed_time,original_body,original_signature) VALUES($1,$2,$3,$4,$5)`, body.Trail.TrailId, body.PreviousDepth, observedTime.UTC(), original.Body, original.Signature))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO verify_original_request(request_hash,trail_id,previous_depth) VALUES($1,$2,$3)`, requestHash, body.Trail.TrailId, body.PreviousDepth))
	})
	return body.Trail.TrailId
}

// A completed trail created at createTime.
func testVerifyTrailAt(ctx context.Context, createTime time.Time) server.Id {
	trailId := server.NewId()
	completeTime := createTime.Add(time.Minute)
	InsertVerifyTrail(ctx, &VerifyTrailRow{
		TrailId: trailId, Vpk: bytes.Repeat([]byte{0x21}, ed25519.PublicKeySize), ServerKeyId: 7,
		ServerNonce: bytes.Repeat([]byte{0x22}, 16), Depth: 1, Status: VerifyTrailRowStatusComplete,
		HopsJson:   `[{"client_id":"` + server.NewId().String() + `","time_ms":1}]`,
		CreateTime: createTime.UTC(), CompleteTime: &completeTime,
	})
	return trailId
}

func testVerifyRetainedCount(ctx context.Context, table string, trailId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE trail_id = $1`, trailId).Scan(&count))
	})
	return
}

// The verify trails and original transitions, with their request index rows,
// were append-only and kept for good: every hop names a provider, when it was
// confirmed and a keyed hash of its egress prefix. They are kept 30 days, and
// deleted after that by the retention alone, in the order their references
// need; every other delete, every update and every truncate is still refused,
// and so is the retention's delete of a row within its 30 days (owner
// decision, 2026-12-12: "30 days").
func TestVerifyOriginalsAreDeletedAfter30DaysByTheRetentionAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		expired, kept := now.Add(-VerifyOriginalRetention-time.Hour), now.Add(-VerifyOriginalRetention+time.Hour)
		expiredOriginal, keptOriginal := testVerifyRetainedOriginalAt(t, ctx, expired), testVerifyRetainedOriginalAt(t, ctx, kept)
		expiredTrail, keptTrail := testVerifyTrailAt(ctx, expired), testVerifyTrailAt(ctx, kept)

		refused := func(retention bool, sql string, trailId server.Id) {
			t.Helper()
			args := []any{}
			if strings.Contains(sql, "$1") {
				args = append(args, trailId)
			}
			if recovered := server.HandleError(func() {
				server.Tx(ctx, func(tx server.PgTx) {
					if retention {
						server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.verify_retention = 'on'`))
					}
					server.RaisePgResult(tx.Exec(ctx, sql, args...))
				})
			}); recovered == nil {
				t.Fatalf("%q (retention %t) was not refused", sql, retention)
			}
		}
		deletes := []string{
			`DELETE FROM verify_original_request WHERE trail_id = $1`,
			`DELETE FROM verify_original_request_lookup WHERE trail_id = $1`,
		}
		for _, retention := range []bool{false, true} {
			// the request index rows first, as the transitions' delete needs
			for _, sql := range deletes {
				refused(retention, sql, keptOriginal)
				if !retention {
					refused(retention, sql, expiredOriginal)
				}
			}
			refused(retention, `UPDATE verify_original_request SET previous_depth = previous_depth WHERE trail_id = $1`, expiredOriginal)
			refused(retention, `UPDATE verify_original_request_lookup SET scope_json = scope_json WHERE trail_id = $1`, expiredOriginal)
			refused(retention, `UPDATE verify_original_transition SET observed_time = observed_time WHERE trail_id = $1`, expiredOriginal)
			refused(retention, `UPDATE verify_trail SET hops_json = hops_json WHERE trail_id = $1`, expiredTrail)
			refused(retention, `DELETE FROM verify_trail WHERE trail_id = $1`, keptTrail)
			if !retention {
				refused(retention, `DELETE FROM verify_trail WHERE trail_id = $1`, expiredTrail)
			}
			for _, table := range []string{"verify_trail", "verify_original_transition", "verify_original_request", "verify_original_request_lookup"} {
				refused(retention, `TRUNCATE `+table+` CASCADE`, server.Id{})
			}
		}

		removed := RemoveExpiredVerifyOriginals(ctx, 100)
		if removed != (VerifyOriginalRetentionResult{Requests: 1, Lookups: 1, Transitions: 1, Trails: 1}) {
			t.Fatalf("the retention removed %+v, want one row of each", removed)
		}
		for _, table := range []string{"verify_original_request", "verify_original_request_lookup", "verify_original_transition"} {
			if count := testVerifyRetainedCount(ctx, table, expiredOriginal); count != 0 {
				t.Errorf("%s keeps %d rows of a transition past 30 days", table, count)
			}
			if count := testVerifyRetainedCount(ctx, table, keptOriginal); count != 1 {
				t.Errorf("%s keeps %d rows of a transition within 30 days, want 1", table, count)
			}
		}
		if testVerifyRetainedCount(ctx, "verify_trail", expiredTrail) != 0 || testVerifyRetainedCount(ctx, "verify_trail", keptTrail) != 1 {
			t.Fatal("the retention did not delete the trail past 30 days alone")
		}
		if again := RemoveExpiredVerifyOriginals(ctx, 100); again != (VerifyOriginalRetentionResult{}) {
			t.Fatalf("a second run removed %+v", again)
		}
	})
}

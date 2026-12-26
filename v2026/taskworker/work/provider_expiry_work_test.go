package work

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Reports whether one row matching sql exists.
func providerExpiryTestExists(t testing.TB, sql string, args ...any) (exists bool) {
	t.Helper()
	server.Db(t.Context(), func(conn server.PgConn) {
		server.Raise(conn.QueryRow(t.Context(), sql, args...).Scan(&exists))
	})
	return
}

// The provider egress expiry also removes blackhole checks a week past their
// check and bandwidth reservations of buckets two days past, and keeps a check
// from three days ago, a reservation in the current bucket and one ahead.
func TestRemoveExpiredProviderEgressLocationsRemovesEndedChecksAndReservations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		checks := map[server.Id]bool{}
		for _, check := range []struct {
			age  time.Duration
			keep bool
		}{{8 * 24 * time.Hour, false}, {3 * 24 * time.Hour, true}, {time.Hour, true}} {
			clientId := server.NewId()
			checks[clientId] = check.keep
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO provider_blackhole_check (client_id, checked_at, ok, failure, update_time)
					VALUES ($1, $2, true, '', $2)
				`, clientId, now.Add(-check.age)))
			})
		}
		reservations := map[server.Id]bool{}
		for _, reservation := range []struct {
			bucketStart time.Time
			keep        bool
		}{{now.Add(-72 * time.Hour), false}, {now.Add(-time.Hour), true}, {now.Add(3 * time.Hour), true}} {
			reservationId := server.NewId()
			reservations[reservationId] = reservation.keep
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO provider_bandwidth_quota (provider_bandwidth_quota_id, client_id, byte_count, bucket_start, create_time)
					VALUES ($1, $2, 1024, $3, $4)
				`, reservationId, server.NewId(), reservation.bucketStart, now))
			})
		}

		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		if _, err := RemoveExpiredProviderEgressLocations(&RemoveExpiredProviderEgressLocationsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}

		for clientId, keep := range checks {
			if exists := providerExpiryTestExists(t, `SELECT EXISTS (SELECT 1 FROM provider_blackhole_check WHERE client_id = $1)`, clientId); exists != keep {
				t.Fatalf("blackhole check kept=%t, want kept=%t", exists, keep)
			}
		}
		for reservationId, keep := range reservations {
			if exists := providerExpiryTestExists(t, `SELECT EXISTS (SELECT 1 FROM provider_bandwidth_quota WHERE provider_bandwidth_quota_id = $1)`, reservationId); exists != keep {
				t.Fatalf("bandwidth reservation kept=%t, want kept=%t", exists, keep)
			}
		}
	})
}

// The extender latency sweep also removes each release ledger table past the
// window its reader counts it in, and keeps the rows inside it: a request (an
// identity and its vantage) past the policy's request window, an hour; a
// block report (a client) and a country's count of one past the blocked
// state's report window, a day; a country's count of a release past the
// 30-day client window and the day a count lasts to (owner, 2026-12-10: a
// client key is kept only for its short window, like the rate limits;
// 2026-12-11: a client's rows keep no country, and a country's counts no
// client); and, since receipts (owner, 2026-12-12), a release row of any epoch
// before the current one.
func TestRemoveOldExtenderLatenciesRemovesEndedReleaseLedger(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		epochMs := connect.ExtenderReleaseEpochTimeout.Milliseconds()
		epochStart := time.UnixMilli(now.UnixMilli() / epochMs * epochMs)
		type ledgerRow struct {
			existsSql string
			id        server.Id
			age       time.Duration
			keep      bool
		}
		rows := []ledgerRow{}
		for _, age := range []struct {
			duration    time.Duration
			keepRequest bool
			keepReport  bool
			keepRelease bool
		}{
			{30 * time.Minute, true, true, true},
			{2 * time.Hour, false, true, true},
			{23 * time.Hour, false, true, true},
			{25 * time.Hour, false, false, true},
			{29 * 24 * time.Hour, false, false, true},
			{40 * 24 * time.Hour, false, false, false},
		} {
			at := now.Add(-age.duration)
			requestId, releaseId, reportId := accountExpiryTestIdAt(at), accountExpiryTestIdAt(at), accountExpiryTestIdAt(at)
			// a count's id is random, so only its time places it
			releaseCountId, reportCountId := server.NewId(), server.NewId()
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_extender_release_country (count_id, extender_id, country_code, release_day)
					VALUES ($1, $2, 'us', $3)
				`, releaseCountId, server.NewId(), at))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_extender_block_country (count_id, extender_id, country_code, report_hour)
					VALUES ($1, $2, 'us', $3)
				`, reportCountId, server.NewId(), at))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_extender_release_request (request_id, identity, vantage, request_time)
					VALUES ($1, $2, 'test', $3)
				`, requestId, requestId.Bytes(), at))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_extender_release (release_id, extender_id, identity, country_code, epoch, release_time)
					VALUES ($1, $2, $3, 'us', 1, $4)
				`, releaseId, server.NewId(), releaseId.Bytes(), at))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_extender_block_report (report_id, extender_id, client_id, country_code, report_time)
					VALUES ($1, $2, $3, 'us', $4)
				`, reportId, server.NewId(), server.NewId(), at))
			})
			rows = append(rows,
				ledgerRow{`SELECT EXISTS (SELECT 1 FROM network_extender_release_request WHERE request_id = $1)`, requestId, age.duration, age.keepRequest},
				ledgerRow{`SELECT EXISTS (SELECT 1 FROM network_extender_release WHERE release_id = $1)`, releaseId, age.duration, age.keepRelease && !at.Before(epochStart)},
				ledgerRow{`SELECT EXISTS (SELECT 1 FROM network_extender_block_report WHERE report_id = $1)`, reportId, age.duration, age.keepReport},
				ledgerRow{`SELECT EXISTS (SELECT 1 FROM network_extender_release_country WHERE count_id = $1)`, releaseCountId, age.duration, age.keepRelease},
				ledgerRow{`SELECT EXISTS (SELECT 1 FROM network_extender_block_country WHERE count_id = $1)`, reportCountId, age.duration, age.keepReport},
			)
		}

		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		if _, err := RemoveOldExtenderLatencies(&RemoveOldExtenderLatenciesArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if exists := providerExpiryTestExists(t, row.existsSql, row.id); exists != row.keep {
				t.Fatalf("%s for a row %s old: kept=%t, want kept=%t", row.existsSql, row.age, exists, row.keep)
			}
		}
	})
}

// The hourly sweep removes the places the release before kept with the
// session uses in Redis, from 48 hours after the migrations, and only then
// (owner decision 27, 2026-12-11).
func TestRemoveOldExtenderLatenciesRemovesTheSessionUsePlaces(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		useKey := session.SessionKey(server.NewId(), "u:"+server.NewId().String())
		oldUse := `{"unix_time":1765400000,"city":"Pune","region":"Maharashtra","country":"India","country_code":"in","device_type":"android","app_version":"1.2.3","distribution":""}`
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, useKey, oldUse, time.Hour).Err())
		})
		readUse := func() (use session.SessionLastUsed) {
			t.Helper()
			server.Redis(ctx, func(r server.RedisClient) {
				value, err := r.Get(ctx, useKey).Result()
				server.Raise(err)
				server.Raise(json.Unmarshal([]byte(value), &use))
			})
			return
		}
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()

		// while the release before may run, the place stays
		result, err := RemoveOldExtenderLatencies(&RemoveOldExtenderLatenciesArgs{}, clientSession)
		if err != nil || result.ReplacedSessionUseCount != 0 {
			t.Fatalf("within the window %+v, %v", result, err)
		}
		if use := readUse(); use.Country != "India" {
			t.Fatalf("within the window the use became %+v", use)
		}

		var updated int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = LOCALTIMESTAMP - interval '49 hours' WHERE status = 'success' AND end_version_number = $1`, server.MailPolicyOutcomesSchemaVersion()))
			updated = tag.RowsAffected()
		})
		if updated == 0 {
			t.Fatal("the migration has no success row in migration_audit")
		}
		result, err = RemoveOldExtenderLatencies(&RemoveOldExtenderLatenciesArgs{}, clientSession)
		if err != nil || result.ReplacedSessionUseCount != 1 {
			t.Fatalf("after the window %+v, %v", result, err)
		}
		want := session.SessionLastUsed{UnixTime: 1765400000, DeviceType: "android", AppVersion: "1.2.3"}
		if use := readUse(); use != want {
			t.Fatalf("after the window the use is %+v, want %+v", use, want)
		}
	})
}

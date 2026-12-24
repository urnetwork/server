package session

// A session use a release before kept with its place loses the place after
// the deploy (owner decision 27, 2026-12-11): `bringyourctl db
// replace-kept-places` scans every master to the end, and the hourly sweep
// does the same once, a bounded slice a run, from 48 hours after the
// migrations. The use's time, device and expiry stay; a use that keeps no
// place, and a key that holds no use, are left as they are.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A registered session whose last use an earlier release recorded with its
// place.
func sessionUsePlacesTestOldUse(t testing.TB, ctx context.Context, now time.Time) (networkId server.Id, useKey string) {
	t.Helper()
	claims := sessionFixtureCredential(server.NewId(), now)
	if _, err := RegisterNetworkSession(ctx, claims, "password", nil, false, now); err != nil {
		t.Fatal(err)
	}
	earlier := SessionLastUsed{
		UnixTime:     now.Unix(),
		City:         "Pune",
		Region:       "Maharashtra",
		Country:      "India",
		CountryCode:  "in",
		DeviceType:   "android",
		AppVersion:   "1.2.3",
		Distribution: ClientDistributionPlay,
	}
	if err := writeSessionObservation(ctx, claims.NetworkId, *claims.SessionId, earlier, now); err != nil {
		t.Fatal(err)
	}
	return claims.NetworkId, SessionKey(claims.NetworkId, "u:"+claims.SessionId.String())
}

// The stored value and expiry (PEXPIRETIME, ms) of a key.
func sessionUsePlacesTestRead(t testing.TB, ctx context.Context, key string) (value string, expireTime int64) {
	t.Helper()
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		value, err = r.Get(ctx, key).Result()
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		expireTime, err = r.Do(ctx, "PEXPIRETIME", key).Int64()
		if err != nil {
			t.Fatal(err)
		}
	})
	return
}

// A use's stored value without its place, and everything else as it was.
func sessionUsePlacesTestCheckWithoutPlace(t testing.TB, ctx context.Context, key string, now time.Time, wantExpireTime int64) {
	t.Helper()
	value, expireTime := sessionUsePlacesTestRead(t, ctx, key)
	var use SessionLastUsed
	if err := json.Unmarshal([]byte(value), &use); err != nil {
		t.Fatalf("the use reads as %q: %v", value, err)
	}
	want := SessionLastUsed{UnixTime: now.Unix(), DeviceType: "android", AppVersion: "1.2.3", Distribution: ClientDistributionPlay}
	if use != want {
		t.Fatalf("the use is %+v, want %+v", use, want)
	}
	var keys map[string]any
	if err := json.Unmarshal([]byte(value), &keys); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"city", "region", "country", "country_code"} {
		if place, ok := keys[name]; !ok || place != "" {
			t.Fatalf("the use's %s = %#v, want an empty string", name, place)
		}
	}
	if expireTime <= 0 || expireTime != wantExpireTime {
		t.Fatalf("the use expires at %d, want %d as before", expireTime, wantExpireTime)
	}
}

// Sets when the mail policy's outcomes migration, the first of this release,
// completed.
func sessionUsePlacesTestMigratedAt(t testing.TB, ctx context.Context, sql string) {
	t.Helper()
	var updated int64
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, server.MailPolicyOutcomesSchemaVersion()))
		updated = tag.RowsAffected()
	})
	if updated == 0 {
		t.Fatal("the migration has no success row in migration_audit")
	}
}

// The command's pass: the use loses its place and keeps its time, device and
// expiry; a use that keeps none and a key that holds no use are not touched
// or counted; a second pass rewrites nothing.
func TestReplaceKeptSessionUsePlaces(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)

		networkId, oldKey := sessionUsePlacesTestOldUse(t, ctx, now)
		_, oldExpireTime := sessionUsePlacesTestRead(t, ctx, oldKey)

		// this release's use, and keys that match the pattern but hold no use
		newKey := SessionKey(networkId, "u:"+server.NewId().String())
		newUse, err := json.Marshal(SessionLastUsed{UnixTime: now.Unix(), DeviceType: "ios", AppVersion: "2.0.0"})
		if err != nil {
			t.Fatal(err)
		}
		junkKey := SessionKey(networkId, "u:junk")
		noTimeKey := SessionKey(networkId, "u:no-time")
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, newKey, newUse, time.Hour).Err())
			server.Raise(r.Set(ctx, junkKey, "not a use", time.Hour).Err())
			server.Raise(r.Set(ctx, noTimeKey, `{"city":"Pune"}`, time.Hour).Err())
		})

		settings := &SessionUsePlacesSettings{ScanCount: 1, PagePause: time.Millisecond}
		replacedCount, err := ReplaceKeptSessionUsePlaces(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		if replacedCount != 1 {
			t.Fatalf("replaced %d uses, want 1", replacedCount)
		}
		sessionUsePlacesTestCheckWithoutPlace(t, ctx, oldKey, now, oldExpireTime)
		for key, want := range map[string]string{newKey: string(newUse), junkKey: "not a use", noTimeKey: `{"city":"Pune"}`} {
			if value, _ := sessionUsePlacesTestRead(t, ctx, key); value != want {
				t.Fatalf("%s is %q, want %q as it was", key, value, want)
			}
		}

		// the sessions list, the use's reader, reads it
		var listed SessionLastUsed
		value, _ := sessionUsePlacesTestRead(t, ctx, oldKey)
		if err := json.Unmarshal([]byte(value), &listed); err != nil || listed.DeviceType != "android" {
			t.Fatalf("the rewritten use reads as %+v, %v", listed, err)
		}

		replacedCount, err = ReplaceKeptSessionUsePlaces(ctx, settings)
		if err != nil || replacedCount != 0 {
			t.Fatalf("a second pass replaced %d uses, %v", replacedCount, err)
		}
	})
}

// The job's pass: nothing while the release before may run; from 48 hours
// after the migration a slice a run, each run going on from where the one
// before stopped, until every master is done; then nothing again. A saved
// state of another process is not trusted.
func TestReplaceKeptSessionUsePlacesAfterTheMigration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)

		// paced: a bounded page, a pause after each, and a run well inside
		// the sweep's two minutes
		defaults := DefaultSessionUsePlacesSettings()
		if defaults.ScanCount <= 0 || 1000 < defaults.ScanCount || defaults.PagePause < 10*time.Millisecond || defaults.RunBudget <= 0 || time.Minute < defaults.RunBudget {
			t.Fatalf("the default settings %+v", defaults)
		}

		_, oldKey := sessionUsePlacesTestOldUse(t, ctx, now)
		oldValue, oldExpireTime := sessionUsePlacesTestRead(t, ctx, oldKey)
		// enough keys that the scan takes many pages of one
		server.Redis(ctx, func(r server.RedisClient) {
			for i := range 40 {
				server.Raise(r.Set(ctx, SessionKey(server.NewId(), fmt.Sprintf("u:%d", i)), `{"unix_time":1,"city":""}`, time.Hour).Err())
			}
		})
		settings := &SessionUsePlacesSettings{ScanCount: 1, PagePause: time.Millisecond, RunBudget: time.Nanosecond}

		// while the release before may run, nothing
		replacedCount, err := ReplaceKeptSessionUsePlacesAfterTheMigration(ctx, settings)
		if err != nil || replacedCount != 0 {
			t.Fatalf("within the window replaced %d uses, %v", replacedCount, err)
		}
		if value, _ := sessionUsePlacesTestRead(t, ctx, oldKey); value != oldValue {
			t.Fatalf("within the window the use became %q", value)
		}

		// a state saved by another process says the master is done; it is
		// scanned anyway
		server.Redis(ctx, func(r server.RedisClient) {
			nodes, err := sessionUsePlacesNodes(ctx, r)
			if err != nil || len(nodes) == 0 {
				t.Fatalf("masters %v, %v", nodes, err)
			}
			for _, node := range nodes {
				server.Raise(r.HSet(ctx, sessionUsePlacesStateKey, node.addr, "not-this-process "+sessionUsePlacesNodeDone).Err())
			}
		})

		sessionUsePlacesTestMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '49 hours'`)
		runCount := 0
		var totalCount int64
		for {
			var state map[string]string
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				state, err = r.HGetAll(ctx, sessionUsePlacesStateKey).Result()
				server.Raise(err)
			})
			if state[sessionUsePlacesDoneField] != "" {
				for field, progress := range state {
					if field != sessionUsePlacesDoneField && progress == "not-this-process "+sessionUsePlacesNodeDone {
						t.Fatalf("the master %s keeps the state of another process", field)
					}
				}
				break
			}
			if 10000 <= runCount {
				t.Fatalf("not done after %d runs: %v", runCount, state)
			}
			replacedCount, err := ReplaceKeptSessionUsePlacesAfterTheMigration(ctx, settings)
			if err != nil {
				t.Fatal(err)
			}
			totalCount += replacedCount
			runCount += 1
		}
		if totalCount != 1 {
			t.Fatalf("the runs replaced %d uses, want 1", totalCount)
		}
		if runCount < 2 {
			t.Fatalf("the scan finished in %d run, want a slice a run", runCount)
		}
		sessionUsePlacesTestCheckWithoutPlace(t, ctx, oldKey, now, oldExpireTime)

		// done: a use written with its place after that is the job's no more,
		// and the command's still
		_, lateKey := sessionUsePlacesTestOldUse(t, ctx, now)
		lateValue, lateExpireTime := sessionUsePlacesTestRead(t, ctx, lateKey)
		replacedCount, err = ReplaceKeptSessionUsePlacesAfterTheMigration(ctx, settings)
		if err != nil || replacedCount != 0 {
			t.Fatalf("after done the job replaced %d uses, %v", replacedCount, err)
		}
		if value, _ := sessionUsePlacesTestRead(t, ctx, lateKey); value != lateValue {
			t.Fatalf("after done the job rewrote the use as %q", value)
		}
		replacedCount, err = ReplaceKeptSessionUsePlaces(ctx, &SessionUsePlacesSettings{ScanCount: 1000, PagePause: time.Millisecond})
		if err != nil || replacedCount != 1 {
			t.Fatalf("the command replaced %d uses, %v", replacedCount, err)
		}
		sessionUsePlacesTestCheckWithoutPlace(t, ctx, lateKey, now, lateExpireTime)
	})
}

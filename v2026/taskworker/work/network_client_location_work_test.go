// The pace of the client location publication's task chain.
package work

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The time the pending publication is due.
func pendingClientLocationsRunAt(t testing.TB, tx server.PgTx) time.Time {
	t.Helper()
	var runAt time.Time
	server.Raise(tx.QueryRow(t.Context(), `SELECT run_at FROM pending_task WHERE run_once_key = '["update_client_locations"]'`).Scan(&runAt))
	return runAt
}

// A publication lives for 30 minutes, and each run reads every connected
// provider. A run that started its successor five seconds after its own end
// read them all several times a minute. DB-backed: the first run of a
// chain comes soon after its worker starts, and its post starts the next one a
// minute after this one started.
func TestUpdateClientLocationsRunsOnceAMinute(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		seedTime := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleUpdateClientLocations(clientSession, tx)
			if delay := pendingClientLocationsRunAt(t, tx).Sub(seedTime); 30*time.Second < delay {
				t.Fatalf("the first publication is due %s after its worker started, want within 30s", delay)
			}
			// the run below stands for the claimed one
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = '["update_client_locations"]'`))
		})

		earliestStart := server.NowUtc()
		result, err := UpdateClientLocations(&UpdateClientLocationsArgs{}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		latestStart := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			if err := UpdateClientLocationsPost(&UpdateClientLocationsArgs{}, result, clientSession, tx); err != nil {
				t.Fatal(err)
			}
			runAt := pendingClientLocationsRunAt(t, tx)
			if runAt.Before(earliestStart.Add(time.Minute)) || latestStart.Add(time.Minute).Before(runAt) {
				t.Fatalf("the next publication is due %s after this one started, want 1m", runAt.Sub(earliestStart))
			}
		})
	})
}

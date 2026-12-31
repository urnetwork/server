package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A user's report about a provider is kept a day and no longer, over more
// reports than one statement deletes; the ones the quorum still counts stay. One
// run deletes no more than its batches hold, and the next run goes on.
func TestProviderClientVerdictsGoAfterADay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultProviderClientVerdictRetentionSettings()
		settings.BatchCount = 10
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		providerId, reporterNetworkId := server.NewId(), server.NewId()
		add := func(age time.Duration) {
			AddProviderClientVerdict(ctx, &ProviderClientVerdict{
				ProviderClientId: providerId, ReporterNetworkId: reporterNetworkId,
				Reason: ProviderClientVerdictReasonNoReceiveAck, CreateTime: now.Add(-age),
			})
		}
		add(0)
		add(ProviderClientVerdictWindow - time.Second)
		add(settings.Retention)
		add(settings.Retention + time.Millisecond)
		olderCount := int64(2*settings.BatchCount + 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO provider_client_verdict (
					provider_client_id, reporter_network_id, reason, send_ack_count, send_ack_bytes, receive_ack_count, receive_ack_bytes, window_seconds, create_time
				)
				SELECT $1, $2, 'no-receive-ack', 0, 0, 0, 0, 0, $3::timestamp - n * interval '1 second' FROM generate_series(1, $4) AS n
			`, providerId, reporterNetworkId, now.Add(-2*settings.Retention), olderCount))
		})

		settings.MaxBatches = 2
		if removedCount := RemoveExpiredProviderClientVerdicts(ctx, now, settings); removedCount != olderCount-1 {
			t.Errorf("%d reports removed by two batches of %d", removedCount, settings.BatchCount)
		}
		if removedCount := RemoveExpiredProviderClientVerdicts(ctx, now, settings); removedCount != 2 {
			t.Errorf("%d reports removed by the next run, want the 2 left", removedCount)
		}

		var left int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM provider_client_verdict`).Scan(&left))
		})
		if counted := len(GetProviderClientVerdictsInWindow(ctx, providerId, now)); left != 3 || counted != 2 {
			t.Errorf("%d reports left, %d of them counted, want 3 and 2", left, counted)
		}
		if removedCount := RemoveExpiredProviderClientVerdicts(ctx, now, settings); removedCount != 0 {
			t.Errorf("%d more reports removed", removedCount)
		}
	})
}

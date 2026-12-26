package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func insertClientDataUsageRetentionTestRow(t testing.TB, ctx context.Context, clientId server.Id, networkId server.Id, periodStart time.Time, byteCount ByteCount) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_data_usage (client_id, period_start, network_id, used_byte_count, update_time)
			VALUES ($1, $2, $3, $4, $2)
		`, clientId, periodStart, networkId, byteCount))
	})
}

// The months of a client's usage rows, oldest first.
func clientDataUsageRetentionTestMonths(t testing.TB, ctx context.Context, clientId server.Id) []time.Time {
	t.Helper()
	months := []time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT period_start FROM network_client_data_usage WHERE client_id = $1 ORDER BY period_start`, clientId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var month time.Time
				server.Raise(rows.Scan(&month))
				months = append(months, month.UTC())
			}
		})
	})
	return months
}

// Pure: the retention keeps the current and the previous UTC month, also in a
// month's first second and across a year.
func TestClientDataUsageRetentionStart(t *testing.T) {
	cases := []struct {
		now   time.Time
		start time.Time
	}{
		{now: time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC), start: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		{now: time.Date(2027, 3, 1, 0, 0, 1, 0, time.UTC), start: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)},
		{now: time.Date(2027, 1, 31, 23, 59, 59, 0, time.UTC), start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if start := clientDataUsageRetentionStart(c.now); !start.Equal(c.start) {
			t.Errorf("at %s the retention starts %s, want %s", c.now, start, c.start)
		}
	}
}

// The root case (owner, 2026-12-16): the rollup's reap deletes every month
// before the previous one, keeps the current and previous months, and the
// Embed per-client cap still reads the current month's usage after it.
func TestClientDataUsageKeepsTheCurrentAndPreviousMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ResetClientDataCapState()
		now := server.NowUtc()
		current := clientDataCapMonthStart(now)
		previous := current.AddDate(0, -1, 0)

		network := newDataCapTestNetwork(ctx, "embed")
		clientId := network.provisionClient(t, "user:carol", nil)
		otherClientId := network.provisionClient(t, "user:dave", nil)
		for i, month := range []time.Time{current.AddDate(-1, -1, 0), current.AddDate(0, -2, 0), previous, current} {
			insertClientDataUsageRetentionTestRow(t, ctx, clientId, network.networkId, month, ByteCount(100*(i+1)))
		}
		insertClientDataUsageRetentionTestRow(t, ctx, otherClientId, network.networkId, current.AddDate(0, -3, 0), 7)

		reapClientDataUsage(ctx, now)

		months := clientDataUsageRetentionTestMonths(t, ctx, clientId)
		connect.AssertEqual(t, 2, len(months))
		connect.AssertEqual(t, true, months[0].Equal(previous))
		connect.AssertEqual(t, true, months[1].Equal(current))
		connect.AssertEqual(t, 0, len(clientDataUsageRetentionTestMonths(t, ctx, otherClientId)))

		// the cap reads this month's usage as before, and caps at its limit
		var used ByteCount
		server.Db(ctx, func(conn server.PgConn) {
			used = readClientDataUsage(ctx, conn, clientId, current)
		})
		connect.AssertEqual(t, ByteCount(400), used)
		result := setDataCapJson(t, network.apiKeySession, `{"client_id":"`+clientId.String()+`","monthly_byte_limit":300}`)
		connect.AssertEqual(t, ByteCount(400), result.MonthlyUsedByteCount)
		connect.AssertEqual(t, true, result.Capped)

		// a second reap has nothing left to delete
		reapClientDataUsage(ctx, now)
		connect.AssertEqual(t, 2, len(clientDataUsageRetentionTestMonths(t, ctx, clientId)))
	})
}

// A client the inactive reap removes takes its monthly usage with it; a live
// client keeps its own.
func TestReapedClientMonthlyUsageGoesWithItsClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		month := clientDataCapMonthStart(server.NowUtc())
		removedNetworkId, removedClientId := server.NewId(), server.NewId()
		Testing_CreateDevice(ctx, removedNetworkId, server.NewId(), removedClientId, "test", "test")
		liveNetworkId, liveClientId := server.NewId(), server.NewId()
		Testing_CreateDevice(ctx, liveNetworkId, server.NewId(), liveClientId, "test", "test")
		insertClientDataUsageRetentionTestRow(t, ctx, removedClientId, removedNetworkId, month, 10)
		insertClientDataUsageRetentionTestRow(t, ctx, liveClientId, liveNetworkId, month, 20)

		clientRemoved := retireRetiredHostedTestClient(t, removedNetworkId, removedClientId)
		reapNow := clientRemoved.Add(NetworkClientReapAfterDeactivate + time.Minute)
		RemoveDisconnectedNetworkClients(
			ctx,
			reapNow.Add(-8*time.Hour),
			reapNow.Add(-NetworkClientReapAfterDeactivate),
			clientRemoved.Add(-TopLevelClientIdleExpiration),
		)
		if retiredHostedTestClientExists(t, removedClientId) || !retiredHostedTestClientExists(t, liveClientId) {
			t.Fatal("the inactive reap did not remove exactly the removed client")
		}
		connect.AssertEqual(t, 0, len(clientDataUsageRetentionTestMonths(t, ctx, removedClientId)))
		connect.AssertEqual(t, 1, len(clientDataUsageRetentionTestMonths(t, ctx, liveClientId)))
	})
}

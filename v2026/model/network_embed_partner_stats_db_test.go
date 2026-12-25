package model

// The Embed partner stats against the database and redis
// (network_embed_partner_stats.go): who is a partner, its installations and
// users, its month bytes, and the rolling windows from the usage history. The
// refresh times are injected, so no test waits for a window.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A top-level or child client written directly, with its last-seen contract
// marker.
func testingInsertEmbedStatsClient(ctx context.Context, networkId server.Id, active bool, sourceClientId *server.Id, contractTime *time.Time) server.Id {
	clientId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (client_id, network_id, active, source_client_id, contract_time)
				VALUES ($1, $2, $3, $4, $5)
			`,
			clientId,
			networkId,
			active,
			sourceClientId,
			contractTime,
		))
	})
	return clientId
}

// Sets a client's usage of one UTC month, as the usage rollup writes it.
func testingSetEmbedStatsUsage(ctx context.Context, networkId server.Id, clientId server.Id, periodStart time.Time, byteCount ByteCount) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client_data_usage (client_id, period_start, network_id, used_byte_count, update_time)
				VALUES ($1, $2, $3, $4, $2)
				ON CONFLICT (client_id, period_start) DO UPDATE
				SET used_byte_count = $4
			`,
			clientId,
			periodStart,
			networkId,
			byteCount,
		))
	})
}

func testingInsertEmbedStatsRequest(ctx context.Context, status string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO embed_request (
					network_id, user_id, app_name, website, use_case,
					expected_monthly_users, expected_monthly_byte_count,
					request_time, update_time, status
				)
				VALUES ($1, $2, 'synthetic app', 'app.example', 'synthetic use', 10, 1000, $3, $3, $4)
			`,
			server.NewId(),
			server.NewId(),
			server.NowUtc(),
			status,
		))
	})
}

func testingSetEmbedEnableTime(ctx context.Context, networkId server.Id, enableTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_embed SET enable_time = $2 WHERE network_id = $1`, networkId, enableTime))
	})
}

func testingEmbedPartnerStat(t testing.TB, stats *EmbedPartnerStats, networkId server.Id) *EmbedPartnerStat {
	t.Helper()
	for _, partner := range stats.Partners {
		if partner.NetworkId == networkId {
			return partner
		}
	}
	t.Fatalf("partner %s is missing", networkId)
	return nil
}

// A partner is a network that was ever Embed-enabled. Its installations are
// the Embed client allowance population (active top-level clients, provider
// installs and hosted proxies left out), its users those with a contract in
// each window, and its month bytes every top-level client's usage of the
// current and the previous UTC month. Other networks, other months and child
// clients count nothing.
func TestEmbedPartnerStatsCountPartnersInstallationsUsersAndMonthBytes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := testingEmbedStatsTime("2030-04-10T12:00:00Z")
		monthStart := testingEmbedStatsTime("2030-04-01T00:00:00Z")
		previousMonthStart := testingEmbedStatsTime("2030-03-01T00:00:00Z")
		at := func(ago time.Duration) *time.Time {
			t := now.Add(-ago)
			return &t
		}

		partnerId := server.NewId()
		Testing_CreateNetwork(ctx, partnerId, "embed-stats-partner", server.NewId())
		connect.AssertEqual(t, EnableNetworkEmbed(ctx, partnerId, nil), nil)
		disabledId := server.NewId()
		Testing_CreateNetwork(ctx, disabledId, "embed-stats-disabled", server.NewId())
		connect.AssertEqual(t, EnableNetworkEmbed(ctx, disabledId, nil), nil)
		connect.AssertEqual(t, DisableNetworkEmbed(ctx, disabledId), nil)
		otherId := server.NewId()
		Testing_CreateNetwork(ctx, otherId, "embed-stats-other", server.NewId())

		user24h := testingInsertEmbedStatsClient(ctx, partnerId, true, nil, at(time.Hour))
		user7d := testingInsertEmbedStatsClient(ctx, partnerId, true, nil, at(3*24*time.Hour))
		testingInsertEmbedStatsClient(ctx, partnerId, true, nil, at(20*24*time.Hour))
		testingInsertEmbedStatsClient(ctx, partnerId, true, nil, nil)
		providerInstall := testingInsertEmbedStatsClient(ctx, partnerId, true, nil, at(time.Hour))
		hostedProxy := testingInsertEmbedStatsClient(ctx, partnerId, true, nil, at(time.Hour))
		inactive := testingInsertEmbedStatsClient(ctx, partnerId, false, nil, at(time.Hour))
		testingInsertEmbedStatsClient(ctx, partnerId, true, &user24h, at(time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_provider_intent (client_id, create_time) VALUES ($1, $2)`, providerInstall, now))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`, server.NewId(), hostedProxy, server.NewId()))
		})
		disabledUser := testingInsertEmbedStatsClient(ctx, disabledId, true, nil, at(time.Hour))
		otherClient := testingInsertEmbedStatsClient(ctx, otherId, true, nil, at(time.Hour))

		testingSetEmbedStatsUsage(ctx, partnerId, user24h, monthStart, 1000)
		testingSetEmbedStatsUsage(ctx, partnerId, user24h, previousMonthStart, 50)
		testingSetEmbedStatsUsage(ctx, partnerId, user7d, monthStart, 200)
		testingSetEmbedStatsUsage(ctx, partnerId, inactive, monthStart, 30)
		testingSetEmbedStatsUsage(ctx, partnerId, providerInstall, monthStart, 7)
		testingSetEmbedStatsUsage(ctx, partnerId, hostedProxy, previousMonthStart, 3)
		// a month no longer reported
		testingSetEmbedStatsUsage(ctx, partnerId, user24h, testingEmbedStatsTime("2030-02-01T00:00:00Z"), 100_000)
		testingSetEmbedStatsUsage(ctx, disabledId, disabledUser, monthStart, 11)
		testingSetEmbedStatsUsage(ctx, otherId, otherClient, monthStart, 99_999)

		testingInsertNetworkEmbedGrant(ctx, partnerId, Tib, monthStart, testingEmbedStatsTime("2031-01-01T00:00:00Z"))
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:             partnerId,
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: Gib,
			BalanceByteCount:      Gib,
			NetRevenue:            UsdToNanoCents(5),
		})
		// a paid balance that ended does not make the disabled partner paying
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:             disabledId,
			StartTime:             now.Add(-60 * 24 * time.Hour),
			EndTime:               now.Add(-30 * 24 * time.Hour),
			StartBalanceByteCount: Gib,
			BalanceByteCount:      Gib,
			NetRevenue:            UsdToNanoCents(5),
		})

		testingInsertEmbedStatsRequest(ctx, EmbedRequestPending)
		testingInsertEmbedStatsRequest(ctx, EmbedRequestPending)
		testingInsertEmbedStatsRequest(ctx, EmbedRequestApproved)
		testingInsertEmbedStatsRequest(ctx, EmbedRequestDeclined)

		stats := LoadEmbedPartnerStats(ctx, now, DefaultEmbedPartnerStatsSettings())
		connect.AssertEqual(t, stats.Time, now)
		connect.AssertEqual(t, len(stats.Partners), 2)
		connect.AssertEqual(t, stats.RequestCounts, map[string]int64{
			EmbedRequestPending:  2,
			EmbedRequestApproved: 1,
			EmbedRequestDeclined: 1,
			EmbedRequestAccepted: 0,
		})

		partner := testingEmbedPartnerStat(t, stats, partnerId)
		connect.AssertEqual(t, partner.NetworkName, "embed-stats-partner")
		connect.AssertEqual(t, partner.Enabled, true)
		connect.AssertEqual(t, partner.Pack, true)
		connect.AssertEqual(t, partner.Paying, true)
		connect.AssertEqual(t, partner.Installations, int64(4))
		connect.AssertEqual(t, partner.WindowUsers, map[string]int64{"24h": 1, "7d": 2, "30d": 3})
		connect.AssertEqual(t, partner.MonthByteCount, ByteCount(1000+200+30+7))
		connect.AssertEqual(t, partner.PreviousMonthByteCount, ByteCount(50+3))
		// enabled long before its first reading: no window is known yet
		connect.AssertEqual(t, partner.WindowByteCounts, map[string]ByteCount{})

		disabled := testingEmbedPartnerStat(t, stats, disabledId)
		connect.AssertEqual(t, disabled.Enabled, false)
		connect.AssertEqual(t, disabled.Pack, false)
		connect.AssertEqual(t, disabled.Paying, false)
		connect.AssertEqual(t, disabled.Installations, int64(1))
		connect.AssertEqual(t, disabled.WindowUsers, map[string]int64{"24h": 1, "7d": 1, "30d": 1})
		connect.AssertEqual(t, disabled.MonthByteCount, ByteCount(11))
	})
}

// The rolling windows follow the usage history: a partner first read just
// after its enable counts from that reading, a window's start between two
// readings interpolates, the month rollover carries the previous month's late
// bytes, and a history that restarts long after the enable knows no window.
func TestEmbedPartnerStatsWindowBytesFollowTheUsageHistory(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultEmbedPartnerStatsSettings()
		// readings a day apart still interpolate, so the test needs few refreshes
		settings.MaxReadingGap = 48 * time.Hour
		april := testingEmbedStatsTime("2030-04-01T00:00:00Z")
		may := testingEmbedStatsTime("2030-05-01T00:00:00Z")

		partnerId := server.NewId()
		Testing_CreateNetwork(ctx, partnerId, "embed-stats-history", server.NewId())
		connect.AssertEqual(t, EnableNetworkEmbed(ctx, partnerId, nil), nil)
		t0 := testingEmbedStatsTime("2030-04-29T10:00:00Z")
		testingSetEmbedEnableTime(ctx, partnerId, t0.Add(-10*time.Minute))
		clientId := testingInsertEmbedStatsClient(ctx, partnerId, true, nil, &t0)
		key := embedPartnerUsageKey(partnerId)
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, key).Err())
		})

		load := func(now time.Time) *EmbedPartnerStat {
			return testingEmbedPartnerStat(t, LoadEmbedPartnerStats(ctx, now, settings), partnerId)
		}
		all := func(byteCount ByteCount) map[string]ByteCount {
			return map[string]ByteCount{"24h": byteCount, "7d": byteCount, "30d": byteCount}
		}

		// the first reading, ten minutes after the enable: every window counts
		// from it
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, april, 100)
		connect.AssertEqual(t, load(t0).WindowByteCounts, all(0))

		t1 := t0.Add(15 * time.Minute)
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, april, 400)
		connect.AssertEqual(t, load(t1).WindowByteCounts, all(300))

		// a day later the 24h window starts on the reading at t1
		t2 := t1.Add(24 * time.Hour)
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, april, 1000)
		connect.AssertEqual(t, load(t2).WindowByteCounts, map[string]ByteCount{"24h": 600, "7d": 900, "30d": 900})

		// after the rollover April's late 100 bytes and May's 50 add up; the
		// 24h window starts 14h45m into the 24h between t1 and t2:
		// 300 + 600 * 14.75 / 24 = 668.75
		t3 := testingEmbedStatsTime("2030-05-01T01:00:00Z")
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, april, 1100)
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, may, 50)
		partner := load(t3)
		connect.AssertEqual(t, partner.MonthByteCount, ByteCount(50))
		connect.AssertEqual(t, partner.PreviousMonthByteCount, ByteCount(1100))
		connect.AssertEqual(t, partner.WindowByteCounts, map[string]ByteCount{"24h": 1050 - 669, "7d": 1050, "30d": 1050})

		var readingCount int64
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			readingCount, err = r.ZCard(ctx, key).Result()
			server.Raise(err)
		})
		connect.AssertEqual(t, readingCount, int64(4))

		// a lost history restarts long after the enable: no window is known
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, key).Err())
		})
		t4 := t3.Add(15 * time.Minute)
		testingSetEmbedStatsUsage(ctx, partnerId, clientId, may, 80)
		connect.AssertEqual(t, load(t4).WindowByteCounts, map[string]ByteCount{})
	})
}

// Each read reaches the large tables through an index on the partner's
// network, with sequential scans off and statistics of several networks, as
// the planner sees Main: the partner list looks up each partner's name, grant and
// paid balance by its network id (never a hashed subplan over every balance
// that covers now), the users read and the month read find the partner's
// clients by network id, and the month read each client's usage rows by the
// usage primary key.
func TestEmbedPartnerStatsReadsAreIndexBacked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		monthStart := clientDataCapMonthStart(now)
		var networkId server.Id
		for i := range 20 {
			networkId = server.NewId()
			Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("embed-stats-plan-%d", i), server.NewId())
			connect.AssertEqual(t, EnableNetworkEmbed(ctx, networkId, nil), nil)
			testingInsertNetworkEmbedGrant(ctx, networkId, Tib, monthStart, monthStart.AddDate(1, 0, 0))
			AddTransferBalance(ctx, &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(-time.Hour),
				EndTime:               now.Add(time.Hour),
				StartBalanceByteCount: Gib,
				BalanceByteCount:      Gib,
				NetRevenue:            UsdToNanoCents(5),
			})
			for range 10 {
				clientId := testingInsertEmbedStatsClient(ctx, networkId, true, nil, &now)
				testingSetEmbedStatsUsage(ctx, networkId, clientId, monthStart, 1)
			}
		}
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE network_embed, network_embed_grant, transfer_balance, network_client, network_client_data_usage`))
		})

		explain := func(sql string, args ...any) []string {
			plan := []string{}
			server.Db(ctx, func(conn server.PgConn) {
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(ctx)
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
				result, err := tx.Query(ctx, "EXPLAIN "+sql, args...)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var line string
						server.Raise(result.Scan(&line))
						plan = append(plan, line)
					}
				})
			})
			return plan
		}
		// the index condition of the scan of a table: the lines of its node up
		// to the next node, and for a bitmap heap scan those of its bitmap
		// index scan too
		indexCondition := func(plan []string, table string) string {
			for i, line := range plan {
				if !strings.Contains(line, " on "+table+" ") && !strings.HasSuffix(line, " on "+table) {
					continue
				}
				node := []string{line}
				bitmap := strings.Contains(line, "Bitmap Heap Scan")
				for _, next := range plan[i+1:] {
					if strings.Contains(next, "->") {
						if !bitmap || !strings.Contains(next, "Bitmap Index Scan") {
							break
						}
						bitmap = false
					}
					node = append(node, next)
				}
				joined := strings.Join(node, "\n")
				if strings.Contains(joined, "Index Cond:") {
					return joined
				}
				return ""
			}
			return ""
		}
		windowArgs := []any{networkId}
		for _, window := range EmbedPartnerStatsWindows() {
			windowArgs = append(windowArgs, now.Add(-window.Duration))
		}
		for _, c := range []struct {
			plan       []string
			conditions map[string]string
		}{
			{explain(embedPartnerListSql, now), map[string]string{
				"network":             "network_id = network_embed.network_id",
				"network_embed_grant": "network_id = network_embed.network_id",
				"transfer_balance":    "network_id = network_embed.network_id",
			}},
			{explain(embedPartnerUsersSql(EmbedPartnerStatsWindows()), windowArgs...), map[string]string{
				"network_client":                 "network_id = ",
				"network_client_provider_intent": "client_id = top_level.client_id",
				"proxy_device_config":            "client_id = top_level.client_id",
			}},
			{explain(embedPartnerMonthBytesSql, networkId, monthStart, monthStart.AddDate(0, -1, 0)), map[string]string{
				"network_client":            "network_id = ",
				"network_client_data_usage": "client_id = network_client.client_id",
			}},
		} {
			planText := strings.Join(c.plan, "\n")
			if strings.Contains(planText, "hashed SubPlan") {
				t.Errorf("the read hashes a subplan:\n%s", planText)
			}
			for table, condition := range c.conditions {
				if node := indexCondition(c.plan, table); !strings.Contains(node, condition) {
					t.Errorf("the read does not reach %s by %q:\n%s", table, condition, planText)
				}
			}
		}
	})
}

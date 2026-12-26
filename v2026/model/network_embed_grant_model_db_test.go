package model

// The Embed monthly data grant against the database: the ops command's commit
// enables Embed, sets the client allowance and grants the month at once; the
// sweep grants each later month once, the full amount and never more, with
// nothing carried over; concurrent grants of a month write one balance; a stop
// ends the term. The sweep's times are injected, so no test waits for a month.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// One Embed grant balance as the database holds it.
type testingEmbedGrantBalance struct {
	balanceId             server.Id
	startTime             time.Time
	endTime               time.Time
	startBalanceByteCount ByteCount
	balanceByteCount      ByteCount
	netRevenue            NanoCents
	subsidyNetRevenue     NanoCents
	pro                   bool
	paid                  bool
}

// The network's Embed grant balances, oldest first.
func testingEmbedGrantBalances(t testing.TB, ctx context.Context, networkId server.Id) []testingEmbedGrantBalance {
	t.Helper()
	balances := []testingEmbedGrantBalance{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					balance_id,
					start_time,
					end_time,
					start_balance_byte_count,
					balance_byte_count,
					net_revenue_nano_cents,
					subsidy_net_revenue_nano_cents,
					pro,
					paid
				FROM transfer_balance
				WHERE network_id = $1 AND grant_kind = $2
				ORDER BY start_time
			`,
			networkId,
			GrantKindEmbed,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var balance testingEmbedGrantBalance
				server.Raise(result.Scan(
					&balance.balanceId,
					&balance.startTime,
					&balance.endTime,
					&balance.startBalanceByteCount,
					&balance.balanceByteCount,
					&balance.netRevenue,
					&balance.subsidyNetRevenue,
					&balance.pro,
					&balance.paid,
				))
				balances = append(balances, balance)
			}
		})
	})
	return balances
}

// Writes an allowance row directly, for the sweep tests.
func testingInsertNetworkEmbedGrant(ctx context.Context, networkId server.Id, monthlyByteCount ByteCount, startTime time.Time, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_embed_grant (
					network_id,
					monthly_byte_count,
					start_time,
					end_time,
					create_time,
					update_time
				)
				VALUES ($1, $2, $3, $4, $3, $3)
			`,
			networkId,
			monthlyByteCount,
			startTime,
			endTime,
		))
	})
}

func testingEmbedGrantsOf(monthGrants []*NetworkEmbedMonthGrant, networkId server.Id) []*NetworkEmbedMonthGrant {
	matching := []*NetworkEmbedMonthGrant{}
	for _, monthGrant := range monthGrants {
		if monthGrant.NetworkId == networkId {
			matching = append(matching, monthGrant)
		}
	}
	return matching
}

// The commit enables Embed, sets the client allowance and the monthly
// allowance, and grants the current month at once: the full amount, free and
// not Pro, from the commit to the month's end plus the grace. A repeated
// commit of the same dry run, and the sweep in the same month, write nothing.
func TestNetworkEmbedStarterCommitGrantsTheMonthOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "embed-starter", server.NewId())
		args := NetworkEmbedStarterArgs{
			NetworkId:        networkId,
			Action:           NetworkEmbedStarterSet,
			MonthlyByteCount: Tib,
			Months:           12,
			ClientLimit:      100_000,
		}
		now := testingEmbedTime("2030-01-15T10:00:00Z")

		plan := PlanNetworkEmbedStarterAt(ctx, args, now)
		connect.AssertEqual(t, len(plan.Refusals), 0)
		connect.AssertEqual(t, plan.EmbedEnabled, false)
		connect.AssertEqual(t, plan.ClientLimitOverride, false)
		connect.AssertEqual(t, plan.Grant == nil, true)
		connect.AssertEqual(t, plan.GrantsMonth, true)
		// the dry run wrote nothing
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 0)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, networkId) == nil, true)

		committed, err := CommitNetworkEmbedStarterAt(ctx, args, plan.Digest, now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, committed.Committed, true)
		connect.AssertEqual(t, committed.AuditEventId != nil, true)
		if committed.MonthGrant == nil {
			t.Fatal("the commit did not grant the month")
		}

		embed := GetNetworkEmbed(ctx, networkId)
		connect.AssertEqual(t, embed.Enabled, true)
		connect.AssertEqual(t, embed.ClientLimit, 100_000)
		limit := GetNetworkTopLevelClientLimit(ctx, networkId)
		connect.AssertEqual(t, limit.Override, true)
		connect.AssertEqual(t, limit.Limit, 100_000)

		grant := GetNetworkEmbedGrant(ctx, networkId)
		connect.AssertEqual(t, grant.MonthlyByteCount, Tib)
		connect.AssertEqual(t, grant.StartTime.Equal(committed.Time), true)
		connect.AssertEqual(t, grant.EndTime.Equal(NetworkEmbedGrantTermEnd(committed.Time, 12)), true)
		monthStartTime, monthEndTime := EmbedGrantMonth(committed.Time)
		connect.AssertEqual(t, grant.CycleStartTime.Equal(monthStartTime), true)
		connect.AssertEqual(t, *grant.BalanceId, committed.MonthGrant.BalanceId)

		balances := testingEmbedGrantBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		balance := balances[0]
		connect.AssertEqual(t, balance.balanceId, committed.MonthGrant.BalanceId)
		connect.AssertEqual(t, balance.startTime.Equal(committed.Time), true)
		connect.AssertEqual(t, balance.endTime.Equal(monthEndTime.Add(EmbedGrantGrace)), true)
		connect.AssertEqual(t, balance.startBalanceByteCount, Tib)
		connect.AssertEqual(t, balance.balanceByteCount, Tib)
		connect.AssertEqual(t, balance.netRevenue, NanoCents(0))
		connect.AssertEqual(t, balance.subsidyNetRevenue, NanoCents(0))
		connect.AssertEqual(t, balance.pro, false)
		connect.AssertEqual(t, balance.paid, false)

		// the same dry run again: the state moved, nothing is written
		again, err := CommitNetworkEmbedStarterAt(ctx, args, plan.Digest, now.Add(time.Minute))
		connect.AssertEqual(t, err, ErrNetworkEmbedStarterDigestMismatch)
		connect.AssertEqual(t, again.Committed, false)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)

		// the sweep finds the month granted
		connect.AssertEqual(t, len(testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, now.Add(time.Hour)), networkId)), 0)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)

		// a fresh dry run in the same month changes the amount from the next
		// month and grants nothing now
		args.MonthlyByteCount = 2 * Tib
		rerunTime := testingEmbedTime("2030-01-20T00:00:00Z")
		rerun := PlanNetworkEmbedStarterAt(ctx, args, rerunTime)
		connect.AssertEqual(t, len(rerun.Refusals), 0)
		connect.AssertEqual(t, rerun.GrantsMonth, false)
		rerunCommitted, err := CommitNetworkEmbedStarterAt(ctx, args, rerun.Digest, rerunTime)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, rerunCommitted.MonthGrant == nil, true)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, networkId).MonthlyByteCount, 2*Tib)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, networkId).StartTime.Equal(grant.StartTime), true)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)

		// the next month is granted the new amount, once
		february := testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, testingEmbedTime("2030-02-01T00:00:00Z")), networkId)
		connect.AssertEqual(t, len(february), 1)
		connect.AssertEqual(t, february[0].BalanceByteCount, 2*Tib)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 2)

		// every commit left its audit event
		var auditCount int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT COUNT(*) FROM audit_network_event WHERE network_id = $1 AND event_type = $2`,
				networkId,
				AuditEventTypeNetworkEmbedStarter,
			).Scan(&auditCount))
		})
		connect.AssertEqual(t, auditCount, 2)
	})
}

// The sweep walks a term month by month: each month gets the full allowance
// once, from the month's start (the first from the term's start) to its end
// plus the grace, whatever the month before left unused, so nothing
// accumulates; after the term nothing more is granted.
func TestNetworkEmbedGrantSweepGrantsEachMonthOnceWithoutCarryOver(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "embed-sweep", server.NewId())
		termStartTime := testingEmbedTime("2030-01-15T10:00:00Z")
		termEndTime := NetworkEmbedGrantTermEnd(termStartTime, 3)
		connect.AssertEqual(t, termEndTime, testingEmbedTime("2030-04-01T00:00:00Z"))
		testingInsertNetworkEmbedGrant(ctx, networkId, 5*Gib, termStartTime, termEndTime)

		// before the term
		connect.AssertEqual(t, len(testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, testingEmbedTime("2030-01-15T09:59:59Z")), networkId)), 0)

		steps := []struct {
			now        string
			grants     int
			startTime  string
			endTime    string
			monthStart string
		}{
			{"2030-01-15T10:00:00Z", 1, "2030-01-15T10:00:00Z", "2030-02-01T01:00:00Z", "2030-01-01T00:00:00Z"},
			{"2030-01-31T23:59:59Z", 0, "", "", ""},
			{"2030-02-01T00:00:00Z", 1, "2030-02-01T00:00:00Z", "2030-03-01T01:00:00Z", "2030-02-01T00:00:00Z"},
			{"2030-02-01T00:30:00Z", 0, "", "", ""},
			{"2030-03-20T00:00:00Z", 1, "2030-03-01T00:00:00Z", "2030-04-01T01:00:00Z", "2030-03-01T00:00:00Z"},
			{"2030-04-01T00:00:00Z", 0, "", "", ""},
			{"2030-05-01T00:00:00Z", 0, "", "", ""},
		}
		for _, step := range steps {
			monthGrants := testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, testingEmbedTime(step.now)), networkId)
			connect.AssertEqual(t, len(monthGrants), step.grants)
			if step.grants == 0 {
				continue
			}
			monthGrant := monthGrants[0]
			connect.AssertEqual(t, monthGrant.BalanceByteCount, 5*Gib)
			connect.AssertEqual(t, monthGrant.StartTime.Equal(testingEmbedTime(step.startTime)), true)
			connect.AssertEqual(t, monthGrant.EndTime.Equal(testingEmbedTime(step.endTime)), true)
			connect.AssertEqual(t, monthGrant.MonthStartTime.Equal(testingEmbedTime(step.monthStart)), true)
			grant := GetNetworkEmbedGrant(ctx, networkId)
			connect.AssertEqual(t, grant.CycleStartTime.Equal(testingEmbedTime(step.monthStart)), true)
			connect.AssertEqual(t, *grant.BalanceId, monthGrant.BalanceId)
		}

		// three months, each exactly the allowance: January's unused data was
		// not added to February's grant
		balances := testingEmbedGrantBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(balances), 3)
		for _, balance := range balances {
			connect.AssertEqual(t, balance.startBalanceByteCount, 5*Gib)
			connect.AssertEqual(t, balance.balanceByteCount, 5*Gib)
			connect.AssertEqual(t, balance.pro, false)
			connect.AssertEqual(t, balance.paid, false)
		}
		// consecutive months overlap by exactly the grace
		for i := 1; i < len(balances); i += 1 {
			connect.AssertEqual(t, balances[i-1].endTime.Sub(balances[i].startTime), EmbedGrantGrace)
		}
	})
}

// Concurrent grants of one month write one balance: the row lock orders them,
// and the second finds the month granted.
func TestNetworkEmbedGrantConcurrentGrantsWriteOneBalance(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "embed-concurrent", server.NewId())
		termStartTime := testingEmbedTime("2030-06-01T00:00:00Z")
		testingInsertNetworkEmbedGrant(ctx, networkId, Tib, termStartTime, NetworkEmbedGrantTermEnd(termStartTime, 12))

		now := testingEmbedTime("2030-06-10T00:00:00Z")
		const concurrency = 8
		results := make([]*NetworkEmbedMonthGrant, concurrency)
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = grantNetworkEmbedMonth(ctx, networkId, now)
			}()
		}
		wg.Wait()
		granted := 0
		for _, monthGrant := range results {
			if monthGrant != nil {
				granted += 1
			}
		}
		connect.AssertEqual(t, granted, 1)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)
	})
}

// A stop ends the term now: this month's grant stays, and no later month is
// granted. A network deleted since the scan is granted nothing.
func TestNetworkEmbedStarterStopEndsTheTerm(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "embed-stop", server.NewId())
		set := NetworkEmbedStarterArgs{
			NetworkId:        networkId,
			Action:           NetworkEmbedStarterSet,
			MonthlyByteCount: 100 * Gib,
			Months:           6,
			ClientLimit:      500,
		}
		setTime := testingEmbedTime("2030-03-05T12:00:00Z")
		plan := PlanNetworkEmbedStarterAt(ctx, set, setTime)
		if _, err := CommitNetworkEmbedStarterAt(ctx, set, plan.Digest, setTime); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)

		stop := NetworkEmbedStarterArgs{NetworkId: networkId, Action: NetworkEmbedStarterStop}
		stopTime := testingEmbedTime("2030-03-10T12:00:00Z")
		stopPlan := PlanNetworkEmbedStarterAt(ctx, stop, stopTime)
		connect.AssertEqual(t, len(stopPlan.Refusals), 0)
		stopped, err := CommitNetworkEmbedStarterAt(ctx, stop, stopPlan.Digest, stopTime)
		if err != nil {
			t.Fatal(err)
		}
		grant := GetNetworkEmbedGrant(ctx, networkId)
		connect.AssertEqual(t, grant.EndTime.Equal(stopped.Time), true)
		// Embed and the client allowance stay
		connect.AssertEqual(t, GetNetworkEmbed(ctx, networkId).Enabled, true)
		connect.AssertEqual(t, GetNetworkTopLevelClientLimit(ctx, networkId).Limit, 500)

		_, monthEndTime := EmbedGrantMonth(stopped.Time)
		connect.AssertEqual(t, len(testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, monthEndTime), networkId)), 0)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, networkId)), 1)

		// a second stop is refused: nothing is running
		connect.AssertEqual(t, len(PlanNetworkEmbedStarterAt(ctx, stop, stopTime.Add(time.Minute)).Refusals), 1)

		// an allowance whose network is gone grants nothing
		goneNetworkId := server.NewId()
		termStartTime := testingEmbedTime("2030-06-01T00:00:00Z")
		testingInsertNetworkEmbedGrant(ctx, goneNetworkId, Tib, termStartTime, NetworkEmbedGrantTermEnd(termStartTime, 12))
		connect.AssertEqual(t, len(testingEmbedGrantsOf(Testing_GrantDueNetworkEmbedMonths(ctx, testingEmbedTime("2030-06-10T00:00:00Z")), goneNetworkId)), 0)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, goneNetworkId)), 0)
	})
}

// A set for a network that does not exist is refused and writes nothing.
func TestNetworkEmbedStarterRefusesAnUnknownNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		args := NetworkEmbedStarterArgs{
			NetworkId:        networkId,
			Action:           NetworkEmbedStarterSet,
			MonthlyByteCount: Tib,
			Months:           12,
			ClientLimit:      100_000,
		}
		now := testingEmbedTime("2030-01-15T10:00:00Z")
		plan := PlanNetworkEmbedStarterAt(ctx, args, now)
		connect.AssertEqual(t, plan.NetworkExists, false)
		connect.AssertEqual(t, len(plan.Refusals), 1)
		committed, err := CommitNetworkEmbedStarterAt(ctx, args, plan.Digest, now)
		connect.AssertEqual(t, err, ErrNetworkEmbedStarterRefused)
		connect.AssertEqual(t, committed.Committed, false)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, networkId) == nil, true)
		connect.AssertEqual(t, GetNetworkEmbed(ctx, networkId).EverEnabled, false)
	})
}

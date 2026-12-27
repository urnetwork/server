// The daily free grant to every network, in short transactions.
//
// Until 2026-12-22 the grant was one transaction: a scan of every network and
// one insert for each. On Main it grew to more than 20 minutes. It held back
// vacuum for the whole database, no network had the new day before its commit,
// and a failure lost all of it. The previous day's grant ends an hour after
// midnight (FreeGrantGrace), so a run that failed late left every network that
// lives on the free grant without data.
//
// Now a day is walked in network id order, a page of networks at a time. Each
// page is one transaction that locks the day's row
// (transfer_balance_grant_progress), grants the page and moves the day's
// cursor. So:
//   - a stopped run, or a commit whose answer was lost, goes on from the last
//     committed page, under any task or command;
//   - two runs at once take turns on the day's row, page by page;
//   - a day has one size, fixed when its row is made.
//
// The walk does not need its hour, so it rests between pages early in the day
// (FreeGrantSettings.RestWindow). At full speed it is a large share of the
// rows written just after midnight.
//
// No network gets a day twice. Every writer of the daily grant, the sign-up's
// included, goes through insertFreeGrantsInTx, which skips a network that holds
// a free grant of the day, and gives the grant a balance id derived from the
// network and the day (FreeGrantBalanceId), so the primary key decides between
// writers at the same moment. `bringyourctl balance grant` writes extra free
// grants on purpose: those start when they are given, not at the day's start.
//
// No network misses a day. After the granting pass, a second pass reads every
// network again and grants what is missing; only then is the day complete.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The passes of a day (transfer_balance_grant_progress.pass).
const (
	freeGrantPassGrant  = 1
	freeGrantPassRepair = 2
	freeGrantPassDone   = 3
)

type FreeGrantSettings struct {
	// The networks one transaction reads and grants. 5,000 is a second or two
	// of work, which bounds what a failure loses and how long a page holds back
	// vacuum. Less than 1 is 1.
	BatchNetworkCount int
	// How long a page waits for another run's page of the same day, or for an
	// earlier release's transaction with the same receipt. Past it the run
	// fails and its retry goes on. Non-positive: unbounded.
	LockTimeout time.Duration
	// The rest after a page, in multiples of the time the page took. At 1 the
	// walk works half of the time, and it gives way by itself when the database
	// is slow, since its pages then take longer. Non-positive: no rests.
	RestFactor float64
	// The longest rest, for a page that only waited for a lock. Non-positive:
	// no rests.
	MaxRest time.Duration
	// How long after the day's start the walk rests. After it the walk goes on
	// at full speed, so a slow day still completes well before the previous
	// day's grants end (FreeGrantGrace), and a day granted by hand later does not
	// rest at all. At 15 minutes a day that needs 19 at full speed needs about 27,
	// still less than the half hour after which the check looks
	// (controller.CheckFreeTransferBalancesDelay).
	// Non-positive: no rests.
	RestWindow time.Duration

	// Tests only: called after each committed page.
	afterBatch func(day *FreeGrantDay)
	// Tests only: the clock the pages are timed with, and the wait of a rest.
	// Nil: the real ones.
	now  func() time.Time
	rest func(ctx context.Context, rest time.Duration)
}

func DefaultFreeGrantSettings() *FreeGrantSettings {
	return &FreeGrantSettings{
		BatchNetworkCount: 5000,
		LockTimeout:       30 * time.Second,
		RestFactor:        1.0,
		MaxRest:           5 * time.Second,
		RestWindow:        15 * time.Minute,
	}
}

// The rest after a page that took pageDuration and ended at now, on the day that
// starts at startTime. Never past the end of the window.
func (self *FreeGrantSettings) restAfterPage(startTime time.Time, now time.Time, pageDuration time.Duration) time.Duration {
	rest := min(time.Duration(self.RestFactor*float64(pageDuration)), self.MaxRest, startTime.Add(self.RestWindow).Sub(now))
	return max(0, rest)
}

// One day of the free grant and how far it is.
type FreeGrantDay struct {
	StartTime time.Time
	EndTime   time.Time
	// What each network gets, and what a Seeker holder gets.
	ByteCount       ByteCount
	SeekerByteCount ByteCount
	// The networks the granting pass found that the day is for, and those it
	// granted. The rest held the day's grant already, from their sign-up.
	ScannedCount int64
	GrantedCount int64
	// The networks a later pass had to grant. Expected zero.
	RepairedCount int64
	// When both passes were first done.
	CompleteTime *time.Time

	pass            int
	cursorNetworkId server.Id
}

// Every network of the day was granted, and then read again.
func (self *FreeGrantDay) Complete() bool {
	return self.CompleteTime != nil
}

// One network's grant of a day.
type freeGrant struct {
	networkId server.Id
	byteCount ByteCount
}

// A protocol constant: another value gives every network a second id for the
// day it changes on.
const freeGrantBalanceIdNamespace = "urnetwork:free-grant-balance:v1"

// The balance id of a network's free grant of the day that starts at startTime.
// It is a ULID like any other balance id: the day's start in milliseconds, then
// 80 bits of a hash of the day and the network, so a day's rows stay together in
// the primary key. It is an identity, not a secret: it authorizes nothing.
func FreeGrantBalanceId(networkId server.Id, startTime time.Time) server.Id {
	var startMillis [8]byte
	binary.BigEndian.PutUint64(startMillis[:], uint64(startTime.UnixMilli()))

	message := append([]byte(freeGrantBalanceIdNamespace+"/"), startMillis[:]...)
	message = append(message, networkId.Bytes()...)
	sum := sha256.Sum256(message)

	return server.RequireIdFromBytes(append(startMillis[2:8:8], sum[:10]...))
}

// AddFreeTransferBalanceToAllNetworks grants the free-tier data allowance to every
// network, Pro included, for the window [startTime, endTime). The owner,
// 2026-11-11: "pro should get the 1tib per month plus the 30gb per day" (the
// monthly amount is pro.yml's 10 TiB), and "extend daily data in grace". So a
// network in a billing-grace hold or in a manual-payment grace, which keeps Pro
// but starts no cycle (PRO-GRANT-CYCLE.md), still gets the day's free data after
// its last cycle grant expires. Only a lag.dev guest, a prober shard's private
// network and a Team whose grant is in window are left out.
//
// The balance is unpaid and carries pro = false, so the free grant can never
// confer Pro. A Pro network spends it only after its paid Pro grants: paid Pro
// data funds first (transfer_balance_funding_order.go).
//
// It returns once the day is complete, and goes on from where an earlier run of
// the same day stopped. On a complete day a replay of the same run id does
// nothing; any other call reads every network again and grants only what is
// missing. A day keeps the amounts of its first call.
//
// An earlier release grants the whole day in one transaction, which this cannot
// see before its commit. Never call it while that release's task may be running
// (controller.RefreshFreeTransferBalancesIfIdle).
func AddFreeTransferBalanceToAllNetworks(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
	balanceByteCount ByteCount,
	runIds ...server.Id,
) *FreeGrantDay {
	return AddFreeTransferBalanceToAllNetworksWithSettings(
		ctx,
		startTime,
		endTime,
		balanceByteCount,
		DefaultFreeGrantSettings(),
		runIds...,
	)
}

// AddFreeTransferBalanceToAllNetworks at the given settings.
func AddFreeTransferBalanceToAllNetworksWithSettings(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
	balanceByteCount ByteCount,
	settings *FreeGrantSettings,
	runIds ...server.Id,
) *FreeGrantDay {
	// Seeker/Saga holders get their free daily data scaled (pro.yml seeker.data_multiplier).
	seekerByteCount := balanceByteCount
	if seekerMultiplier := Pro().SeekerDataMultiplier(); seekerMultiplier != 1.0 {
		seekerByteCount = ByteCount(float64(balanceByteCount) * seekerMultiplier)
	}

	day := beginFreeGrantDay(ctx, startTime, endTime, balanceByteCount, seekerByteCount, settings, runIds)
	if day.pass == freeGrantPassDone {
		return day
	}
	// the day's amounts, which may be older than the multiplier
	seekerNetworkIds := map[server.Id]bool{}
	if day.SeekerByteCount != day.ByteCount {
		seekerNetworkIds = GetAllSeekerHolders(ctx)
	}
	glog.Infof(
		"[sub]daily free grant %s: pass %d, %d networks scanned and %d granted so far\n",
		day.StartTime.Format(time.DateOnly),
		day.pass,
		day.ScannedCount,
		day.GrantedCount,
	)
	now := settings.now
	if now == nil {
		now = server.NowUtc
	}
	restFor := settings.rest
	if restFor == nil {
		restFor = func(ctx context.Context, rest time.Duration) {
			select {
			case <-ctx.Done():
				// the next page raises it
			case <-time.After(rest):
			}
		}
	}
	for day.pass != freeGrantPassDone {
		pageStartTime := now()
		day = grantFreeGrantBatch(ctx, startTime, seekerNetworkIds, settings)
		if settings.afterBatch != nil {
			settings.afterBatch(day)
		}
		if day.pass == freeGrantPassDone {
			break
		}
		pageEndTime := now()
		if rest := settings.restAfterPage(startTime, pageEndTime, pageEndTime.Sub(pageStartTime)); 0 < rest {
			restFor(ctx, rest)
		}
	}
	glog.Infof(
		"[sub]daily free grant %s complete: %d networks scanned, %d granted, %d repaired\n",
		day.StartTime.Format(time.DateOnly),
		day.ScannedCount,
		day.GrantedCount,
		day.RepairedCount,
	)
	return day
}

// Makes the day's row, or finds it, and records the run's receipt with it.
//
// The receipt is what an earlier release's worker reads
// (claimTransferGrantRunInTx): one that takes over this task grants nothing,
// where without it that worker would grant the whole day again.
func beginFreeGrantDay(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
	byteCount ByteCount,
	seekerByteCount ByteCount,
	settings *FreeGrantSettings,
	runIds []server.Id,
) (day *FreeGrantDay) {
	server.Tx(ctx, func(tx server.PgTx) {
		newRun := claimTransferGrantRunInTx(ctx, tx, GrantKindFree, startTime, endTime, runIds)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO transfer_balance_grant_progress (
					grant_kind,
					start_time,
					end_time,
					byte_count,
					seeker_byte_count,
					pass,
					cursor_network_id,
					scanned_count,
					granted_count,
					repaired_count,
					update_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 0, 0, 0, $8)
				ON CONFLICT (grant_kind, start_time) DO NOTHING
			`,
			GrantKindFree,
			startTime,
			endTime,
			byteCount,
			seekerByteCount,
			freeGrantPassGrant,
			server.Id{},
			server.NowUtc(),
		))
		day = lockFreeGrantDayInTx(ctx, tx, startTime)
		if day.pass == freeGrantPassDone && newRun {
			day.pass = freeGrantPassRepair
			day.cursorNetworkId = server.Id{}
			updateFreeGrantDayInTx(ctx, tx, day)
		}
	}, server.TxReadCommitted, server.TxLockTimeout(settings.LockTimeout))
	return
}

// Grants the day's next page of networks and moves the cursor, in one
// transaction. The day's row is locked first, so a page belongs to one run.
func grantFreeGrantBatch(
	ctx context.Context,
	startTime time.Time,
	seekerNetworkIds map[server.Id]bool,
	settings *FreeGrantSettings,
) (day *FreeGrantDay) {
	batchNetworkCount := max(1, settings.BatchNetworkCount)
	server.Tx(ctx, func(tx server.PgTx) {
		day = lockFreeGrantDayInTx(ctx, tx, startTime)
		if day.pass == freeGrantPassDone {
			// another run finished the day
			return
		}

		pageNetworkIds, eligibleNetworkIds := freeGrantPageInTx(ctx, tx, day.cursorNetworkId, batchNetworkCount)
		grants := []*freeGrant{}
		for _, networkId := range eligibleNetworkIds {
			byteCount := day.ByteCount
			if seekerNetworkIds[networkId] {
				byteCount = day.SeekerByteCount
			}
			grants = append(grants, &freeGrant{networkId: networkId, byteCount: byteCount})
		}
		grantedCount := int64(insertFreeGrantsInTx(ctx, tx, day.StartTime, day.EndTime, grants))

		if day.pass == freeGrantPassGrant {
			day.ScannedCount += int64(len(eligibleNetworkIds))
			day.GrantedCount += grantedCount
		} else {
			day.RepairedCount += grantedCount
			if 0 < grantedCount {
				glog.Errorf(
					"[sub]daily free grant %s: %d networks had no grant after the granting pass; granted now\n",
					day.StartTime.Format(time.DateOnly),
					grantedCount,
				)
			}
		}
		if len(pageNetworkIds) == batchNetworkCount {
			day.cursorNetworkId = pageNetworkIds[len(pageNetworkIds)-1]
		} else {
			// the last page of the pass
			day.pass += 1
			day.cursorNetworkId = server.Id{}
			if day.pass == freeGrantPassDone && day.CompleteTime == nil {
				completeTime := server.NowUtc()
				day.CompleteTime = &completeTime
			}
		}
		updateFreeGrantDayInTx(ctx, tx, day)
	}, server.TxReadCommitted, server.TxLockTimeout(settings.LockTimeout))
	return
}

// The next networks after the cursor in id order, and those of them the daily
// grant is for. The page is read by the primary key alone and only then checked,
// so the exclusions can never turn a page into a scan of every network.
func freeGrantPageInTx(
	ctx context.Context,
	tx server.PgTx,
	cursorNetworkId server.Id,
	networkCount int,
) (pageNetworkIds []server.Id, eligibleNetworkIds []server.Id) {
	args := []any{cursorNetworkId, networkCount}
	teamSql := ""
	if server.SidecarMg6Linked() {
		// A Team draws no free grant while its period's grant is in window
		// (QUOTA-M6-01): its grant is written before its invoice is paid
		// (RefreshTeamTransferBalances), so a Team is excluded by its in-window
		// team grant, read only for the few networks with a network_team row
		// (DESIGN.md 20.5). The free grant to Pro networks (owner, 2026-11-11)
		// does not reach a Team. A lapsed Team's grant has ended, so it draws
		// free grants as any network does.
		teamSql = ` AND
				NOT EXISTS (
					SELECT 1
					FROM network_team
					INNER JOIN transfer_balance team_balance ON
						team_balance.network_id = network_team.network_id AND
						team_balance.pro AND
						team_balance.tier = 'team' AND
						team_balance.start_time <= $3 AND
						$3 < team_balance.end_time
					WHERE network_team.network_id = page.network_id
				)`
		args = append(args, server.NowUtc())
	}
	result, err := tx.Query(
		ctx,
		`
			WITH page AS MATERIALIZED (
				SELECT network_id
				FROM network
				WHERE $1 < network_id
				ORDER BY network_id
				LIMIT $2
			)
			SELECT
				page.network_id,
				-- a lag.dev guest gets no free data (lag.dev/PLAN.md A1)
				NOT EXISTS (
					SELECT 1 FROM lag_guest
					WHERE lag_guest.network_id = page.network_id
				) AND
				-- a prober shard's private network is funded only by its
				-- own credit (BeginProberShard). A free grant there would
				-- be data no user owns, and the shard's cleanup refuses to
				-- remove a network that holds a second balance
				NOT EXISTS (
					SELECT 1 FROM prober_shard_run
					WHERE prober_shard_run.network_id = page.network_id
				)`+teamSql+` AS eligible
			FROM page
			ORDER BY page.network_id
		`,
		args...,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			var eligible bool
			server.Raise(result.Scan(&networkId, &eligible))
			pageNetworkIds = append(pageNetworkIds, networkId)
			if eligible {
				eligibleNetworkIds = append(eligibleNetworkIds, networkId)
			}
		}
	})
	return
}

// AddDailyFreeGrantInTx gives one network its free grant of the day that starts at
// startTime, for a network that need not wait for the next daily run. False when
// it holds the day's grant already, spent or not.
func AddDailyFreeGrantInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	byteCount ByteCount,
	startTime time.Time,
	endTime time.Time,
) (granted bool) {
	return 0 < insertFreeGrantsInTx(ctx, tx, startTime, endTime, []*freeGrant{
		{networkId: networkId, byteCount: byteCount},
	})
}

// The only writer of the daily free grant. Grants each network the day that
// starts at startTime unless it holds a free grant of that day, and returns how
// many it granted.
//
// Two checks, for two cases. The day's grants an earlier release wrote have
// random ids, so they are found by network and day. Two writers at the same
// moment see neither's row, so the fixed balance id lets the primary key decide.
//
// One statement for the page: the insert trigger of transfer_balance runs once
// per statement.
func insertFreeGrantsInTx(
	ctx context.Context,
	tx server.PgTx,
	startTime time.Time,
	endTime time.Time,
	grants []*freeGrant,
) (grantedCount int) {
	if len(grants) == 0 {
		return 0
	}
	balanceIds := []server.Id{}
	networkIds := []server.Id{}
	byteCounts := []int64{}
	for _, grant := range grants {
		balanceIds = append(balanceIds, FreeGrantBalanceId(grant.networkId, startTime))
		networkIds = append(networkIds, grant.networkId)
		byteCounts = append(byteCounts, int64(grant.byteCount))
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO transfer_balance (
				balance_id,
				network_id,
				start_time,
				end_time,
				start_balance_byte_count,
				net_revenue_nano_cents,
				subsidy_net_revenue_nano_cents,
				balance_byte_count,
				pro,
				grant_kind
			)
			SELECT
				free_grant.balance_id,
				free_grant.network_id,
				$4::timestamp,
				$5::timestamp,
				free_grant.byte_count,
				0,
				0,
				free_grant.byte_count,
				false,
				$6::varchar
			FROM unnest($1::uuid[], $2::uuid[], $3::bigint[]) AS free_grant(balance_id, network_id, byte_count)
			WHERE NOT EXISTS (
				SELECT 1
				FROM transfer_balance held
				WHERE
					held.network_id = free_grant.network_id AND
					held.pro = false AND
					held.start_time = $4::timestamp AND
					held.grant_kind = $6::varchar
			)
			ON CONFLICT (balance_id) DO NOTHING
		`,
		balanceIds,
		networkIds,
		byteCounts,
		startTime,
		endTime,
		GrantKindFree,
	))
	return int(tag.RowsAffected())
}

const freeGrantDaySelectSql = `
	SELECT
		start_time,
		end_time,
		byte_count,
		seeker_byte_count,
		pass,
		cursor_network_id,
		scanned_count,
		granted_count,
		repaired_count,
		complete_time
	FROM transfer_balance_grant_progress
`

// The one row of a freeGrantDaySelectSql query, nil when there is none.
func readFreeGrantDay(result server.PgResult, err error) (day *FreeGrantDay) {
	server.WithPgResult(result, err, func() {
		if result.Next() {
			day = &FreeGrantDay{}
			server.Raise(result.Scan(
				&day.StartTime,
				&day.EndTime,
				&day.ByteCount,
				&day.SeekerByteCount,
				&day.pass,
				&day.cursorNetworkId,
				&day.ScannedCount,
				&day.GrantedCount,
				&day.RepairedCount,
				&day.CompleteTime,
			))
		}
	})
	return
}

// The day's row, locked until the transaction ends.
func lockFreeGrantDayInTx(ctx context.Context, tx server.PgTx, startTime time.Time) *FreeGrantDay {
	return readFreeGrantDay(tx.Query(
		ctx,
		freeGrantDaySelectSql+"WHERE grant_kind = $1 AND start_time = $2 FOR UPDATE",
		GrantKindFree,
		startTime,
	))
}

// Writes the parts of the day a page moves. The caller holds the row's lock.
func updateFreeGrantDayInTx(ctx context.Context, tx server.PgTx, day *FreeGrantDay) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE transfer_balance_grant_progress
			SET
				pass = $3,
				cursor_network_id = $4,
				scanned_count = $5,
				granted_count = $6,
				repaired_count = $7,
				complete_time = $8,
				update_time = $9
			WHERE grant_kind = $1 AND start_time = $2
		`,
		GrantKindFree,
		day.StartTime,
		day.pass,
		day.cursorNetworkId,
		day.ScannedCount,
		day.GrantedCount,
		day.RepairedCount,
		day.CompleteTime,
		server.NowUtc(),
	))
}

// GetFreeGrantDay is the progress of the day that starts at startTime, nil when no
// run of this release has begun it.
func GetFreeGrantDay(ctx context.Context, startTime time.Time) (day *FreeGrantDay) {
	server.Db(ctx, func(conn server.PgConn) {
		day = readFreeGrantDay(conn.Query(
			ctx,
			freeGrantDaySelectSql+"WHERE grant_kind = $1 AND start_time = $2",
			GrantKindFree,
			startTime,
		))
	})
	return
}

// The latest complete day, nil when there is none.
func latestCompleteFreeGrantDay(ctx context.Context, conn server.PgConn) *FreeGrantDay {
	return readFreeGrantDay(conn.Query(
		ctx,
		freeGrantDaySelectSql+"WHERE grant_kind = $1 AND complete_time IS NOT NULL ORDER BY start_time DESC LIMIT 1",
		GrantKindFree,
	))
}

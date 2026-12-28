package model

import (
	"context"
	"github.com/urnetwork/sdk"
	"sort"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// All-time points leaderboard (android/POINTSLEADERBOARD.md).
//
// Every network with any points is ranked on three dimensions -- total points,
// completed operator payout periods ("blocks") with points, and the current
// streak of consecutive payout periods with points -- into a snapshot table that a
// rebuild task rewrites whenever points can have changed. A period whose
// operator block expired without its points is excused: a network without
// points in it keeps its streak through it (pointsStreaks). The latest period
// is pending until its block's award commits: a network without points in it
// keeps its current streak meanwhile (loadPointsPendingEpochs). Reads page the
// newest snapshot with a keyset cursor and join `network` for the name, the
// emoji tag and the two public flags, so a toggle shows on the next request
// rather than the next rebuild. Every ranked network is listed, so the list
// is one continuous sequence with no gaps; `points_leaderboard_public` only
// reveals the network's name (the row is otherwise anonymous), and the emoji
// tag shows on every row that set one. A toggle therefore never moves a row,
// it only names it.

const (
	PointsLeaderboardSortPoints = "points"
	PointsLeaderboardSortBlocks = "blocks"
	PointsLeaderboardSortStreak = "streak"
)

// PointsLeaderboardRetainedSnapshots is how many snapshots a rebuild keeps: the
// new one and its predecessor, so a cursor minted just before the rebuild still
// resolves to the rows it was paging.
const PointsLeaderboardRetainedSnapshots = 2

// PointsEpochWindow is one completed operator payout block's [Start, End)
// window. Epoch is retained as the API/storage field name for compatibility;
// it is the 1-based operator block number, not an ST chain epoch.
type PointsEpochWindow struct {
	Epoch uint64
	Start time.Time
	End   time.Time
}

type PointsLeaderboardSnapshot struct {
	SnapshotId            server.Id `json:"snapshot_id"`
	CreateTime            time.Time `json:"create_time"`
	LatestEpoch           uint64    `json:"latest_epoch"`
	TotalRanked           int64     `json:"total_ranked"`
	EpochMetricsAvailable bool      `json:"epoch_metrics_available"`
	// Approximation is set on a snapshot the rebuild returns, never stored or
	// read back: how many of its inputs earn in payout weeks.
	Approximation PointsLeaderboardApproximation `json:"-"`
}

// PointsLeaderboardEntry is one stored row. rank_* is the competition rank
// (1, 2, 2, 4); pos_* is the row_number of the same ordering, a total order
// the keyset cursor pages on.
type PointsLeaderboardEntry struct {
	NetworkId        server.Id
	TotalNanoPoints  NanoPoints
	BlocksWithPoints int
	Streak           int
	LongestStreak    int
	RankPoints       int64
	RankBlocks       int64
	RankStreak       int64
	PosPoints        int64
	PosBlocks        int64
	PosStreak        int64
}

// PointsLeaderboardRow is an entry joined with the network's display fields.
// `PointsLeaderboardPublic` is the switch that reveals the name on this
// board; `LeaderboardPublic` is the data leaderboard's own name switch and
// does not affect the points list.
type PointsLeaderboardRow struct {
	PointsLeaderboardEntry
	NetworkName             string
	EmojiTag                string
	LeaderboardPublic       bool
	PointsLeaderboardPublic bool
	ContainsProfanity       bool
}

// PointsNetworkInput is the per-network aggregate the ranking is computed from.
type PointsNetworkInput struct {
	NetworkId       server.Id
	TotalNanoPoints NanoPoints
	CreateTime      time.Time
	// EpochsWithPoints holds the operator payout blocks in which the network
	// earned points.
	EpochsWithPoints map[uint64]bool
}

// ComputePointsLeaderboard ranks the inputs. It is pure so the streak and
// rank rules are testable without a database. `excusedEpochs` are the epochs
// whose operator block the daily award recorded expired, and `pendingEpochs`
// the epochs whose block's award has not committed yet (pointsStreaks). Only
// the latest epoch can be pending: a pending epoch before it counts as any
// epoch. nil excuses or pends none, and an epoch outside the windows is
// ignored.
//
// The order per sort is the sdk's (ComparePointsLeaderboardKeys), the one
// definition shared with the view controller: points = (points, streak,
// blocks), blocks = (blocks, streak, points), streak = (streak, blocks,
// points), every key desc, then the network id asc -- a total order, so pages
// never overlap and every client renders the same sequence. The competition
// rank of an entry is the position of the first entry whose three values all
// tie with it (ComparePointsLeaderboardValues == 0).
func ComputePointsLeaderboard(
	inputs []PointsNetworkInput,
	windows []PointsEpochWindow,
	excusedEpochs map[uint64]bool,
	pendingEpochs map[uint64]bool,
) (entries []PointsLeaderboardEntry, latestEpoch uint64) {
	epochs := make([]uint64, 0, len(windows))
	for _, window := range windows {
		epochs = append(epochs, window.Epoch)
	}
	sort.Slice(epochs, func(i, j int) bool { return epochs[i] < epochs[j] })
	if 0 < len(epochs) {
		latestEpoch = epochs[len(epochs)-1]
	}
	latestPending := 0 < len(epochs) && pendingEpochs[latestEpoch]

	entries = make([]PointsLeaderboardEntry, 0, len(inputs))
	for _, input := range inputs {
		if input.TotalNanoPoints <= 0 {
			continue
		}
		blocks, streak, longest := pointsStreaks(input.EpochsWithPoints, epochs, excusedEpochs, latestPending)
		entries = append(entries, PointsLeaderboardEntry{
			NetworkId:        input.NetworkId,
			TotalNanoPoints:  input.TotalNanoPoints,
			BlocksWithPoints: blocks,
			Streak:           streak,
			LongestStreak:    longest,
		})
	}

	keyOf := func(e *PointsLeaderboardEntry) *sdk.PointsLeaderboardKey {
		return &sdk.PointsLeaderboardKey{
			NanoPoints: int64(e.TotalNanoPoints),
			Blocks:     int64(e.BlocksWithPoints),
			Streak:     int64(e.Streak),
			NetworkId:  e.NetworkId.String(),
		}
	}

	assign := func(
		sortBy string,
		set func(*PointsLeaderboardEntry, int64, int64),
	) {
		order := make([]*PointsLeaderboardEntry, len(entries))
		keys := make(map[*PointsLeaderboardEntry]*sdk.PointsLeaderboardKey, len(entries))
		for i := range entries {
			order[i] = &entries[i]
			keys[order[i]] = keyOf(order[i])
		}
		sort.SliceStable(order, func(i, j int) bool {
			return sdk.ComparePointsLeaderboardKeys(sortBy, keys[order[i]], keys[order[j]]) < 0
		})
		rank := int64(0)
		var previous *PointsLeaderboardEntry
		for i, entry := range order {
			position := int64(i + 1)
			if previous == nil || sdk.ComparePointsLeaderboardValues(sortBy, keys[previous], keys[entry]) != 0 {
				rank = position
				previous = entry
			}
			set(entry, rank, position)
		}
	}
	assign(
		PointsLeaderboardSortPoints,
		func(e *PointsLeaderboardEntry, rank int64, pos int64) { e.RankPoints, e.PosPoints = rank, pos },
	)
	assign(
		PointsLeaderboardSortBlocks,
		func(e *PointsLeaderboardEntry, rank int64, pos int64) { e.RankBlocks, e.PosBlocks = rank, pos },
	)
	assign(
		PointsLeaderboardSortStreak,
		func(e *PointsLeaderboardEntry, rank int64, pos int64) { e.RankStreak, e.PosStreak = rank, pos },
	)
	return entries, latestEpoch
}

// pointsStreaks walks the finalized epochs in order. The current streak is
// the run of consecutive epochs with points that ends at the latest finalized
// epoch (0 when the latest epoch has none and is neither excused nor
// pending); the longest streak is the best run anywhere.
//
// An excused epoch is one whose operator block the daily award recorded
// expired (OperatorBlockPointsExpiry): the block never gets its points, by our
// failure, not its providers' (owner decision 2026-11-14). A network without
// points in an excused epoch keeps its run through it: the epoch neither
// breaks the run nor adds to it, for the current streak and the longest alike.
// A network with points in an excused epoch, from any other source, counts it
// as any epoch with points, so no network gets a streak it did not earn.
//
// `latestPending` is set while the latest epoch's block waits for its award
// (loadPointsPendingEpochs, owner decision 2026-11-14): the block completes at
// its Sunday 00:00 UTC close, but its award commits about 12:00 UTC that day,
// or up to its expiry about three days later while the award keeps failing. A
// network without points in it, whose points there would come from the award,
// keeps its current streak meanwhile: the epoch neither breaks the run nor
// adds to it, and as the last epoch it joins no runs, so the longest streak is
// unaffected. Points in it from any other source count as in any epoch. Once
// the award commits the epoch counts as any; if it expires instead it is
// excused. Without excused epochs or a pending one the rule is the one before.
func pointsStreaks(epochsWithPoints map[uint64]bool, epochsAsc []uint64, excusedEpochs map[uint64]bool, latestPending bool) (blocks int, streak int, longest int) {
	run := 0
	for i, epoch := range epochsAsc {
		switch {
		case epochsWithPoints[epoch]:
			blocks += 1
			run += 1
			if longest < run {
				longest = run
			}
		case excusedEpochs[epoch]:
			// the run goes on through it, one shorter than if it had points
		case latestPending && i == len(epochsAsc)-1:
			// the run waits for the award
		default:
			run = 0
		}
	}
	// run is the trailing run: non-zero only when the latest epoch has points,
	// or is excused or pending after a run
	streak = run
	return
}

// RebuildPointsLeaderboard aggregates every network's points, ranks them and
// writes a new snapshot, pruning to the retained count. `windows` are the
// completed operator payout blocks (any order). Concurrent rebuilds serialize on an advisory
// lock at write time; each still produces a complete snapshot, so the worst
// case of a race is one extra snapshot that the next prune removes.
//
// Block metrics are available whenever a completed block exists (owner
// decision 2026-10-28). A payment the history rollup has not measured earns
// in its payout weeks (points_leaderboard_payout_weeks.go) instead of holding
// every network's Blocks and Streak back as unavailable, so no network with
// points in a completed block publishes a false zero. The returned snapshot's
// Approximation counts those inputs; stored rows replace them on later
// rebuilds as the rollup advances.
//
// The blocks the daily award recorded expired (operator_block_points_expired)
// excuse their epochs (pointsStreaks). The epochs are the operator blocks, so
// an expired block excuses its own epoch, the one whose window ends at the
// block's end and that its award's points would have counted in (an award's
// payments store its block, CommitOperatorBlockPoints). A record written after
// a rebuild changes the next one: the hourly rebuild reads it within the hour.
// The latest block is pending while its award has not committed and it is not
// recorded expired (loadPointsPendingEpochs); the award's commit triggers a
// rebuild (controller.AwardOperatorBlockPoints), which counts its points. An
// earning boundary that cannot be read, which stops the awards as well, leaves
// nothing pending: it is logged, and the rebuild ranks by the rule before
// rather than failing, as the served bytes rollup stops and not the rebuild.
func RebuildPointsLeaderboard(ctx context.Context, windows []PointsEpochWindow) (*PointsLeaderboardSnapshot, error) {
	blocks := make([]int64, len(windows))
	for i, window := range windows {
		blocks[i] = int64(window.Epoch)
	}
	excusedEpochs := map[uint64]bool{}
	for block, expired := range GetOperatorBlockPointsExpired(ctx, blocks) {
		if expired {
			excusedEpochs[uint64(block)] = true
		}
	}
	// before the points (loadPointsPendingEpochs)
	pendingEpochs, err := loadPointsPendingEpochs(ctx, windows, excusedEpochs)
	if err != nil {
		glog.Warningf("[points]no block is pending: the earning boundary cannot be read: %s\n", err)
		pendingEpochs = map[uint64]bool{}
	}
	inputs, err := loadPointsNetworkInputs(ctx, windows)
	if err != nil {
		return nil, err
	}
	// without a completed block nothing is approximate
	var approximation PointsLeaderboardApproximation
	if 0 < len(windows) {
		approximation, err = loadPointsLeaderboardApproximation(ctx, windows)
		if err != nil {
			return nil, err
		}
	}
	entries, latestEpoch := ComputePointsLeaderboard(inputs, windows, excusedEpochs, pendingEpochs)

	snapshot := &PointsLeaderboardSnapshot{
		SnapshotId:            server.NewId(),
		CreateTime:            server.NowUtc(),
		LatestEpoch:           latestEpoch,
		TotalRanked:           int64(len(entries)),
		EpochMetricsAvailable: 0 < len(windows),
		Approximation:         approximation,
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"network_points_leaderboard_rebuild",
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_points_leaderboard_snapshot
				(snapshot_id, create_time, latest_epoch, total_ranked, epoch_metrics_available)
				VALUES ($1, $2, $3, $4, $5)
			`,
			snapshot.SnapshotId,
			snapshot.CreateTime,
			int64(snapshot.LatestEpoch),
			snapshot.TotalRanked,
			snapshot.EpochMetricsAvailable,
		))
		const chunkSize = 5000
		for start := 0; start < len(entries); start += chunkSize {
			end := start + chunkSize
			if len(entries) < end {
				end = len(entries)
			}
			chunk := entries[start:end]
			networkIds := make([]string, len(chunk))
			totals := make([]int64, len(chunk))
			blocks := make([]int32, len(chunk))
			streaks := make([]int32, len(chunk))
			longests := make([]int32, len(chunk))
			rankPoints := make([]int64, len(chunk))
			rankBlocks := make([]int64, len(chunk))
			rankStreaks := make([]int64, len(chunk))
			posPoints := make([]int64, len(chunk))
			posBlocks := make([]int64, len(chunk))
			posStreaks := make([]int64, len(chunk))
			for i, entry := range chunk {
				networkIds[i] = entry.NetworkId.String()
				totals[i] = int64(entry.TotalNanoPoints)
				blocks[i] = int32(entry.BlocksWithPoints)
				streaks[i] = int32(entry.Streak)
				longests[i] = int32(entry.LongestStreak)
				rankPoints[i] = entry.RankPoints
				rankBlocks[i] = entry.RankBlocks
				rankStreaks[i] = entry.RankStreak
				posPoints[i] = entry.PosPoints
				posBlocks[i] = entry.PosBlocks
				posStreaks[i] = entry.PosStreak
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_points_leaderboard (
						snapshot_id,
						network_id,
						total_nano_points,
						blocks_with_points,
						streak,
						longest_streak,
						rank_points,
						rank_blocks,
						rank_streak,
						pos_points,
						pos_blocks,
						pos_streak
					)
					SELECT
						$1,
						t.network_id,
						t.total_nano_points,
						t.blocks_with_points,
						t.streak,
						t.longest_streak,
						t.rank_points,
						t.rank_blocks,
						t.rank_streak,
						t.pos_points,
						t.pos_blocks,
						t.pos_streak
					FROM unnest(
						$2::uuid[],
						$3::bigint[],
						$4::int[],
						$5::int[],
						$6::int[],
						$7::bigint[],
						$8::bigint[],
						$9::bigint[],
						$10::bigint[],
						$11::bigint[],
						$12::bigint[]
					) AS t(
						network_id,
						total_nano_points,
						blocks_with_points,
						streak,
						longest_streak,
						rank_points,
						rank_blocks,
						rank_streak,
						pos_points,
						pos_blocks,
						pos_streak
					)
				`,
				snapshot.SnapshotId,
				networkIds,
				totals,
				blocks,
				streaks,
				longests,
				rankPoints,
				rankBlocks,
				rankStreaks,
				posPoints,
				posBlocks,
				posStreaks,
			))
		}
		// prune to the retained snapshots (newest first)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_points_leaderboard
				WHERE snapshot_id NOT IN (
					SELECT snapshot_id FROM network_points_leaderboard_snapshot
					ORDER BY create_time DESC, snapshot_id DESC
					LIMIT $1
				)
			`,
			PointsLeaderboardRetainedSnapshots,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_points_leaderboard_snapshot
				WHERE snapshot_id NOT IN (
					SELECT snapshot_id FROM network_points_leaderboard_snapshot
					ORDER BY create_time DESC, snapshot_id DESC
					LIMIT $1
				)
			`,
			PointsLeaderboardRetainedSnapshots,
		))
	})
	return snapshot, nil
}

// The pending epochs: the latest completed block while it waits for its award
// (pointsStreaks). The daily award owes it its points, as it has traffic past
// the provider earning boundary, and has neither committed them nor recorded
// the block expired. A block completes at its Sunday 00:00 UTC close;
// the award commits about 12:00 UTC that day, or up to the block's expiry
// about three days later while it keeps failing (AwardDueOperatorBlockPoints).
// Only the latest completed block is ever pending: an older one without an
// award or an expiry record is overdue, or was left to the backfill, and
// counts as any block. Without an earning boundary there are no awards
// (payout plans award the points), and nothing is pending; an error is the
// boundary's, one that cannot be read. An expired block is excused instead
// (`excusedEpochs`).
//
// The award's record is read on the pool the points are then read from
// (loadPointsNetworkInputs). An award commits its record and its points in one
// transaction, so a block found awarded here has its points in that later
// read; an award that commits between the two reads leaves its block pending
// with its points, which count as any.
func loadPointsPendingEpochs(
	ctx context.Context,
	windows []PointsEpochWindow,
	excusedEpochs map[uint64]bool,
) (pendingEpochs map[uint64]bool, returnErr error) {
	pendingEpochs = map[uint64]bool{}
	if len(windows) == 0 {
		return pendingEpochs, nil
	}
	latestEpoch := uint64(0)
	for _, window := range windows {
		latestEpoch = max(latestEpoch, window.Epoch)
	}
	if excusedEpochs[latestEpoch] {
		return pendingEpochs, nil
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if transition == nil {
		return pendingEpochs, nil
	}
	block := int64(latestEpoch)
	if _, _, ok := OperatorBlockPointsWindow(block, transition.Cutoff); !ok {
		// all its traffic is before the boundary: no award owes it points
		return pendingEpochs, nil
	}
	awarded := map[int64]bool{}
	// stats read: tolerates replica delay
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		awarded = getOperatorBlockPointsAwardedInConn(ctx, conn, []int64{block})
	})
	if !awarded[block] {
		pendingEpochs[latestEpoch] = true
	}
	return pendingEpochs, nil
}

// loadPointsNetworkInputs reads every network's all-time total and, per
// completed operator payout block, whether it earned points there: from the
// payments' stored block rows, and the payout weeks of the payments the
// history rollup has not measured (pointsNetworkBlocksSql).
func loadPointsNetworkInputs(ctx context.Context, windows []PointsEpochWindow) (inputs []PointsNetworkInput, returnErr error) {
	byNetwork := map[server.Id]*PointsNetworkInput{}
	// stats read: tolerates replica delay
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					account_point.network_id,
					SUM(account_point.point_value)::bigint AS total_nano_points,
					network.create_time
				FROM account_point
				INNER JOIN network ON network.network_id = account_point.network_id
				GROUP BY account_point.network_id, network.create_time
				HAVING 0 < SUM(account_point.point_value)
			`,
		)
		server.WithPgResult(result, err, func() {
			if err != nil {
				returnErr = err
				return
			}
			for result.Next() {
				input := &PointsNetworkInput{
					EpochsWithPoints: map[uint64]bool{},
				}
				server.Raise(result.Scan(
					&input.NetworkId,
					&input.TotalNanoPoints,
					&input.CreateTime,
				))
				byNetwork[input.NetworkId] = input
			}
		})
	})
	if returnErr != nil {
		return nil, returnErr
	}
	if 0 < len(windows) && 0 < len(byNetwork) {
		epochs := make([]int64, len(windows))
		for i, window := range windows {
			epochs[i] = int64(window.Epoch)
		}
		server.ReplicaDb(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				pointsNetworkBlocksSql,
				epochs,
				SubnetBlockGenesis,
				int64(SubnetBlockDuration/time.Second),
			)
			server.WithPgResult(result, err, func() {
				if err != nil {
					returnErr = err
					return
				}
				for result.Next() {
					var epoch int64
					var networkId server.Id
					server.Raise(result.Scan(&epoch, &networkId))
					if input, ok := byNetwork[networkId]; ok {
						input.EpochsWithPoints[uint64(epoch)] = true
					}
				}
			})
		})
		if returnErr != nil {
			return nil, returnErr
		}
	}
	inputs = make([]PointsNetworkInput, 0, len(byNetwork))
	for _, input := range byNetwork {
		inputs = append(inputs, *input)
	}
	return inputs, nil
}

const pointsLeaderboardSnapshotSelect = `
	SELECT snapshot_id, create_time, latest_epoch, total_ranked, epoch_metrics_available
	FROM network_points_leaderboard_snapshot
`

func scanPointsLeaderboardSnapshot(result server.PgResult) *PointsLeaderboardSnapshot {
	snapshot := &PointsLeaderboardSnapshot{}
	var latestEpoch int64
	server.Raise(result.Scan(
		&snapshot.SnapshotId,
		&snapshot.CreateTime,
		&latestEpoch,
		&snapshot.TotalRanked,
		&snapshot.EpochMetricsAvailable,
	))
	snapshot.LatestEpoch = uint64(latestEpoch)
	return snapshot
}

// GetLatestPointsLeaderboardSnapshot is nil before the first rebuild.
func GetLatestPointsLeaderboardSnapshot(ctx context.Context) (snapshot *PointsLeaderboardSnapshot) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			pointsLeaderboardSnapshotSelect+`ORDER BY create_time DESC, snapshot_id DESC LIMIT 1`,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				snapshot = scanPointsLeaderboardSnapshot(result)
			}
		})
	})
	return
}

// GetPointsLeaderboardSnapshot is nil when the snapshot was pruned.
func GetPointsLeaderboardSnapshot(ctx context.Context, snapshotId server.Id) (snapshot *PointsLeaderboardSnapshot) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			pointsLeaderboardSnapshotSelect+`WHERE snapshot_id = $1`,
			snapshotId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				snapshot = scanPointsLeaderboardSnapshot(result)
			}
		})
	})
	return
}

func pointsLeaderboardPositionColumn(sortBy string) (string, bool) {
	switch sortBy {
	case PointsLeaderboardSortPoints:
		return "pos_points", true
	case PointsLeaderboardSortBlocks:
		return "pos_blocks", true
	case PointsLeaderboardSortStreak:
		return "pos_streak", true
	}
	return "", false
}

// A name that is hidden while its case is looked at (DESIGN-NAMES.md section 4) stands as one its network doesn't show.
var pointsLeaderboardRowSelect = `
	SELECT
		network_points_leaderboard.network_id,
		network_points_leaderboard.total_nano_points,
		network_points_leaderboard.blocks_with_points,
		network_points_leaderboard.streak,
		network_points_leaderboard.longest_streak,
		network_points_leaderboard.rank_points,
		network_points_leaderboard.rank_blocks,
		network_points_leaderboard.rank_streak,
		network_points_leaderboard.pos_points,
		network_points_leaderboard.pos_blocks,
		network_points_leaderboard.pos_streak,
		network.network_name,
		COALESCE(network.emoji_tag, ''),
		network.leaderboard_public,
		(network.points_leaderboard_public` + networkNameShownSql() + `),
		network.contains_profanity
	FROM network_points_leaderboard
	INNER JOIN network ON network.network_id = network_points_leaderboard.network_id
`

func scanPointsLeaderboardRow(result server.PgResult) *PointsLeaderboardRow {
	row := &PointsLeaderboardRow{}
	var total int64
	server.Raise(result.Scan(
		&row.NetworkId,
		&total,
		&row.BlocksWithPoints,
		&row.Streak,
		&row.LongestStreak,
		&row.RankPoints,
		&row.RankBlocks,
		&row.RankStreak,
		&row.PosPoints,
		&row.PosBlocks,
		&row.PosStreak,
		&row.NetworkName,
		&row.EmojiTag,
		&row.LeaderboardPublic,
		&row.PointsLeaderboardPublic,
		&row.ContainsProfanity,
	))
	row.TotalNanoPoints = NanoPoints(total)
	return row
}

// Position returns the row's position in the given sort.
func (self *PointsLeaderboardEntry) Position(sortBy string) int64 {
	switch sortBy {
	case PointsLeaderboardSortBlocks:
		return self.PosBlocks
	case PointsLeaderboardSortStreak:
		return self.PosStreak
	default:
		return self.PosPoints
	}
}

// GetPointsLeaderboardPage lists every ranked network of a snapshot after
// `afterPosition` in the given sort (0 = from the top), at most `limit` rows.
// Whether a row's name may be shown is the caller's to read from
// `PointsLeaderboardPublic`; nothing is filtered here.
// `sortBy` must be one of the PointsLeaderboardSort* constants.
func GetPointsLeaderboardPage(
	ctx context.Context,
	snapshotId server.Id,
	sortBy string,
	afterPosition int64,
	limit int,
) (rows []*PointsLeaderboardRow) {
	rows = []*PointsLeaderboardRow{}
	column, ok := pointsLeaderboardPositionColumn(sortBy)
	if !ok || limit <= 0 {
		return
	}
	// stats read: tolerates replica delay
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			pointsLeaderboardRowSelect+`
				WHERE
					network_points_leaderboard.snapshot_id = $1 AND
					$2 < network_points_leaderboard.`+column+`
				ORDER BY network_points_leaderboard.`+column+` ASC
				LIMIT $3
			`,
			snapshotId,
			afterPosition,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				rows = append(rows, scanPointsLeaderboardRow(result))
			}
		})
	})
	return
}

// GetPointsLeaderboardPageBefore lists the rows of a snapshot before
// `beforePosition` in the given sort, the `limit` closest ones, returned in
// ascending position order (the caller pages backward from a jumped-to
// window; see GetPointsLeaderboardPageFrom).
func GetPointsLeaderboardPageBefore(
	ctx context.Context,
	snapshotId server.Id,
	sortBy string,
	beforePosition int64,
	limit int,
) (rows []*PointsLeaderboardRow) {
	rows = []*PointsLeaderboardRow{}
	column, ok := pointsLeaderboardPositionColumn(sortBy)
	if !ok || limit <= 0 || beforePosition <= 1 {
		return
	}
	// stats read: tolerates replica delay
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			pointsLeaderboardRowSelect+`
				WHERE
					network_points_leaderboard.snapshot_id = $1 AND
					network_points_leaderboard.`+column+` < $2
				ORDER BY network_points_leaderboard.`+column+` DESC
				LIMIT $3
			`,
			snapshotId,
			beforePosition,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				rows = append(rows, scanPointsLeaderboardRow(result))
			}
		})
	})
	// the query walked backward; hand the rows back in list order
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return
}

// GetPointsLeaderboardPageFrom lists the rows of a snapshot from
// `fromPosition` (inclusive) in the given sort, at most `limit` rows: the
// page a seek to that position lands on.
func GetPointsLeaderboardPageFrom(
	ctx context.Context,
	snapshotId server.Id,
	sortBy string,
	fromPosition int64,
	limit int,
) (rows []*PointsLeaderboardRow) {
	if fromPosition < 1 {
		fromPosition = 1
	}
	return GetPointsLeaderboardPage(ctx, snapshotId, sortBy, fromPosition-1, limit)
}

// GetPointsLeaderboardNetworkRow is the network's own row in the snapshot;
// nil when the network has no points.
func GetPointsLeaderboardNetworkRow(
	ctx context.Context,
	snapshotId server.Id,
	networkId server.Id,
) (row *PointsLeaderboardRow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			pointsLeaderboardRowSelect+`
				WHERE
					network_points_leaderboard.snapshot_id = $1 AND
					network_points_leaderboard.network_id = $2
			`,
			snapshotId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row = scanPointsLeaderboardRow(result)
			}
		})
	})
	return
}

// NetworkPointsLeaderboardSettings are the network's own display settings.
type NetworkPointsLeaderboardSettings struct {
	NetworkName             string
	PointsLeaderboardPublic bool
	EmojiTag                string
}

func GetNetworkPointsLeaderboardSettings(ctx context.Context, networkId server.Id) (settings NetworkPointsLeaderboardSettings) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_name, points_leaderboard_public, COALESCE(emoji_tag, '')
				FROM network
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&settings.NetworkName,
					&settings.PointsLeaderboardPublic,
					&settings.EmojiTag,
				))
			}
		})
	})
	return
}

// SetNetworkPointsLeaderboardPublic is the points leaderboard opt-in.
func SetNetworkPointsLeaderboardPublic(ctx context.Context, networkId server.Id, isPublic bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network
				SET points_leaderboard_public = $1
				WHERE network_id = $2 AND points_leaderboard_public <> $1
			`,
			isPublic,
			networkId,
		))
		if tag.RowsAffected() == 1 {
			recordAccountChangeInTx(ctx, tx, networkId, AccountChangeTrail{
				Change: AccountChangePointsRankingVisibility,
				New:    accountChangeSwitch(isPublic),
			})
		}
	})
}

// SetNetworkEmojiTag stores an already-validated tag; "" clears it.
func SetNetworkEmojiTag(ctx context.Context, networkId server.Id, emojiTag string) {
	server.Tx(ctx, func(tx server.PgTx) {
		var value *string
		if emojiTag != "" {
			value = &emojiTag
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network
				SET emoji_tag = $1
				WHERE network_id = $2 AND emoji_tag IS DISTINCT FROM $1
			`,
			value,
			networkId,
		))
		if tag.RowsAffected() == 1 {
			recordAccountChangeInTx(ctx, tx, networkId, AccountChangeTrail{
				Change: AccountChangeEmojiTag,
				New:    emojiTag,
			})
		}
	})
}

// Testing_InsertAccountPoint writes an unlinked point row at an explicit
// posting time. It contributes to totals but has no provable earning block.
func Testing_InsertAccountPoint(ctx context.Context, networkId server.Id, nanoPoints NanoPoints, createTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO account_point (account_point_id, network_id, event, point_value, create_time)
				VALUES ($1, $2, $3, $4, $5)
			`,
			server.NewId(),
			networkId,
			AccountPointEventPayout,
			nanoPoints,
			createTime.UTC(),
		))
	})
}

// Testing_InsertAccountPointForBlock records a synthetic point award and its
// completed payment block with a separate posting time. It catches regressions
// that bucket points by the Sunday payout job instead of earned traffic.
func Testing_InsertAccountPointForBlock(
	ctx context.Context,
	networkId server.Id,
	nanoPoints NanoPoints,
	blockNumber uint64,
	posted time.Time,
) {
	Testing_InsertAccountPointForBlocks(ctx, networkId, nanoPoints, posted, blockNumber)
}

// A single payment can earn in several operator weeks. This synthetic helper
// keeps one point row and one payment while seeding all qualifying blocks.
func Testing_InsertAccountPointForBlocks(
	ctx context.Context,
	networkId server.Id,
	nanoPoints NanoPoints,
	posted time.Time,
	blockNumbers ...uint64,
) {
	planId := server.NewId()
	paymentId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO account_payment (
				payment_id, payment_plan_id, network_id, wallet_id,
				payout_byte_count, payout_nano_cents, min_sweep_time,
				create_time, block_rollup_complete
			) VALUES ($1, $2, $3, NULL, 1, 1, $4, $5, true)
		`, paymentId, planId, networkId, posted.UTC().Add(-time.Hour), posted.UTC()))
		for _, blockNumber := range blockNumbers {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO account_payment_block (payment_id, block_number)
				VALUES ($1, $2)
			`, paymentId, int64(blockNumber)))
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO account_point (
				account_point_id, network_id, event, point_value,
				payment_plan_id, account_payment_id, create_time
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, server.NewId(), networkId, AccountPointEventPayout, nanoPoints, planId, paymentId, posted.UTC()))
	})
}

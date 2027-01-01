package model

// Per-provider settled transfer, rolled up by UTC hour from the closed
// contracts, for the provider list's transfer column (statsProviders: GET
// /stats/providers and POST /stats/providers-last-n).
//
// The provider list summed its providers' contracts closed in its window
// straight from transfer_contract and contract_close
// (providerStatsTransferBytesSQL). For the two largest provider networks,
// about 133,000 and 136,000 active providers, that read took 66 to 118 s
// against the list's 2-minute fill budget, and at the 2026-12-11 peak (19 to
// 22Z, Main's primary at 62 to 70 busy cores) no fill finished. Each failed
// fill also held up to 2 minutes of heavy reads on Main.
//
// Now each UTC hour is summed once per destination client, after it can no
// longer gain a contract (ProviderTransferRollupSettings.RollDelay), into
// provider_transfer_day: one row per client and UTC day, holding one byte count
// per hour of the day. A list reads its window's hours from there, two rows per
// provider for a day's window, and never the contracts.
//
// What an hour holds: what the raw read sums for it, every contract whose
// close_time is in the hour with its destination's closed bytes (contract_close,
// party destination), at most the contract's size
// (contract_counted_byte_count.go), whether its outcome is claimed or not yet.
// Writers stamp close_time with the current time inside transactions that
// PostgreSQL ends at 15 minutes (the application roles' transaction_timeout,
// db_transaction_timeout.go), so an hour rolled RollDelay after its end already
// holds every contract that will ever be stamped in it. Only a contract closed without an outcome (a dispute) can still
// change: its outcome is claimed later with a fresh close_time, which moves it
// to the hour of its resolution, not yet rolled, and its bytes may be completed
// in the same transaction. Each hour keeps such contracts in
// provider_transfer_unresolved as it counted them, and every run takes back
// what moved or changed (repairProviderTransferUnresolved). A rolled hour so
// equals the raw read of its contracts as they stand, up to one run's delay for
// a dispute's resolution.
//
// Coverage: provider_transfer_hour has a row for every rolled hour. Each run
// rolls the hours due in the last BackfillDepth that are not rolled yet, newest
// first, so the first runs after a deploy are the backfill and later runs roll
// each hour as it falls due. An hour is walked in bounded keyset chunks, each
// in its own short read only transaction (the walk of TransferCloseByteSum,
// with each contract's destination), and written with its hour row in one
// transaction: an hour is rolled once, and a run that stops mid-hour writes
// nothing, so the next run walks that hour again.
//
// Reading: the provider list reads the rollup when its window is whole hours,
// at most MaxWindow, every hour of the window that ends at the newest rolled
// hour is rolled, and the newest rolled hour ended at most MaxFrontierAge ago.
// Its transfer column then covers the window's hours up to the newest rolled
// hour, which ended RollDelay to RollDelay and an hour before now; the list's
// other columns still end now. Otherwise, while the backfill has not reached the
// window or when the rollup has stalled, the list reads the contracts as
// before, so it never reports a partial window.
//
// Size: the rollup keeps what the list's callers read, a day's window, and no
// more. On Main (2026-12-13) each rolled hour added about 1.2 million day rows
// of 264 bytes, near 29 million a day. Retention keeps the current UTC day and
// the two before it, where it kept nine days for seven-day windows no caller
// sends. 95% of the day rows had bytes in one hour only and were never
// rewritten, so the table keeps a tenth of each page free for the rewrites
// (fillfactor 90, provider_transfer_rollup_schema.go), not half.

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The tunables of the rollup and of the provider list's read of it.
type ProviderTransferRollupSettings struct {
	// How long past its end an hour is rolled. Past the 15 minutes at which
	// PostgreSQL ends an application transaction, no transaction that stamped
	// a close time in the hour can still commit.
	RollDelay time.Duration
	// The provider list reads the rollup only while the newest rolled hour
	// ended at most this long ago: RollDelay, the hour a roll waits for its
	// hour to end, and the margin of a delayed run. A rollup that stalls
	// longer leaves the list on the raw read.
	MaxFrontierAge time.Duration
	// The hours due in this span that are not rolled yet are rolled, newest
	// first. It covers a day's window ending at the newest rolled hour, which
	// may lag the newest due hour by one, and an hour of margin.
	BackfillDepth time.Duration
	// The longest window the provider list reads from the rollup: the day its
	// callers ask for (GET /stats/providers, and POST /stats/providers-last-n
	// by default). A longer window reads the contracts, as before the rollup.
	MaxWindow time.Duration
	// How long rolled hours are kept, counted back from now and down to the
	// start of that UTC day (providerTransferRetentionCutoff): the longest
	// window, the frontier's age, and the rest of two days as margin for a
	// read in flight. Day rows are kept or removed whole, so two days keep the
	// current UTC day and the two before it.
	Retention time.Duration
	// Unresolved contracts one repair transaction rereads, at most; a
	// non-positive size is 1.
	RepairBatchSize int
	// Repair transactions one run runs, at most, which bounds the unresolved
	// contracts one run rereads.
	RepairBatchCount int
	// Clients one statement of an hour's write writes, at most; a
	// non-positive size is 1.
	WriteBatchSize int
	// Rows one retention statement deletes, at most; a non-positive size is 1.
	RetentionBatchSize int
	// Retention statements one run runs per table, at most.
	RetentionBatchCount int
	// One run starts no new hour after this long, and always rolls one: a
	// non-positive budget rolls one hour a run. An hour started runs to its
	// end, a few minutes on Main.
	RunBudget time.Duration
	// How soon a run that left nothing due schedules the next, for its
	// repairs; an hour falling due schedules it sooner.
	RepairInterval time.Duration
}

func DefaultProviderTransferRollupSettings() *ProviderTransferRollupSettings {
	return &ProviderTransferRollupSettings{
		RollDelay:      20 * time.Minute,
		MaxFrontierAge: 2 * time.Hour,
		BackfillDepth:  26 * time.Hour,
		MaxWindow:      24 * time.Hour,
		Retention:      2 * 24 * time.Hour,
		// disputes are rare; a run rereads at most 100,000
		RepairBatchSize:     1000,
		RepairBatchCount:    100,
		WriteBatchSize:      5000,
		RetentionBatchSize:  10000,
		RetentionBatchCount: 100,
		RunBudget:           20 * time.Minute,
		RepairInterval:      5 * time.Minute,
	}
}

// One walk chunk reads at most this many contracts, as TransferCloseByteSum's
// does. A literal in the statement, so a generic plan knows the limit.
const providerTransferRollupChunkSize = 2000

// The start of the UTC hour that contains t.
func providerTransferHourStart(t time.Time) time.Time {
	return t.UTC().Truncate(time.Hour)
}

// The end of the newest hour due at now: hours that end at or before it are
// rolled.
func providerTransferDueHourEnd(now time.Time, settings *ProviderTransferRollupSettings) time.Time {
	return providerTransferHourStart(now.Add(-settings.RollDelay))
}

// The 1-based index of an hour's byte count in its day row.
func providerTransferHourSlot(hourStart time.Time) int {
	return hourStart.UTC().Hour() + 1
}

// One run of the rollup task.
type ProviderTransferRollupResult struct {
	RolledHours     int `json:"rolled_hours"`
	RepairedCount   int `json:"repaired_count"`
	RemovedDayCount int `json:"removed_day_count"`
	// due hours the run left unrolled
	RemainingHours int `json:"remaining_hours"`
	// whether the older hours were held back for this run
	BackfillHeld bool `json:"backfill_held,omitempty"`
}

// One run: takes back what moved or changed among the counted unresolved
// contracts, rolls the due hours not yet rolled, newest first, until the run's
// budget, and removes what is past retention. Without backfill only the newest
// due hour is rolled, and the older ones wait for a later run. Not safe to run
// concurrently with itself; the task is RunOnce.
func RollupProviderTransfer(
	ctx context.Context,
	now time.Time,
	backfill bool,
	settings *ProviderTransferRollupSettings,
) *ProviderTransferRollupResult {
	started := time.Now()
	result := &ProviderTransferRollupResult{}
	result.RepairedCount = repairProviderTransferUnresolved(ctx, settings)

	newestHourStart := providerTransferDueHourEnd(now, settings).Add(-time.Hour)
	dueHours := providerTransferUnrolledHours(ctx, now, settings)
	for i, hourStart := range dueHours {
		if !backfill && !hourStart.Equal(newestHourStart) {
			result.RemainingHours = len(dueHours) - i
			result.BackfillHeld = true
			break
		}
		if 0 < i && settings.RunBudget <= time.Since(started) {
			result.RemainingHours = len(dueHours) - i
			break
		}
		if rollProviderTransferHour(ctx, hourStart, now, settings) {
			result.RolledHours += 1
		}
	}

	result.RemovedDayCount = removeOldProviderTransferRollup(ctx, now, settings)
	return result
}

// When the run after one that ended at now starts: at once while it left due
// hours it could roll, otherwise when the next hour falls due or after
// RepairInterval, whichever is first.
func NextProviderTransferRollupRunAt(
	now time.Time,
	result *ProviderTransferRollupResult,
	settings *ProviderTransferRollupSettings,
) time.Time {
	if 0 < result.RemainingHours && !result.BackfillHeld {
		return now
	}
	nextDueTime := providerTransferDueHourEnd(now, settings).Add(time.Hour).Add(settings.RollDelay)
	if repairTime := now.Add(settings.RepairInterval); repairTime.Before(nextDueTime) {
		return repairTime
	}
	return nextDueTime
}

// The hours due in the last BackfillDepth that are not rolled, newest first.
func providerTransferUnrolledHours(
	ctx context.Context,
	now time.Time,
	settings *ProviderTransferRollupSettings,
) []time.Time {
	dueHourEnd := providerTransferDueHourEnd(now, settings)
	firstHourStart := providerTransferHourStart(dueHourEnd.Add(-settings.BackfillDepth))
	rolledHourStarts := map[time.Time]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT hour_start
				FROM provider_transfer_hour
				WHERE $1 <= hour_start AND hour_start < $2
			`,
			firstHourStart,
			dueHourEnd,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var hourStart time.Time
				server.Raise(result.Scan(&hourStart))
				rolledHourStarts[hourStart.UTC()] = true
			}
		})
	})
	hourStarts := []time.Time{}
	for hourStart := dueHourEnd.Add(-time.Hour); !hourStart.Before(firstHourStart); hourStart = hourStart.Add(-time.Hour) {
		if !rolledHourStarts[hourStart] {
			hourStarts = append(hourStarts, hourStart)
		}
	}
	return hourStarts
}

// A closed contract the hour counted before its outcome was claimed.
type providerTransferUnresolvedContract struct {
	contractId server.Id
	clientId   server.Id
	byteCount  ByteCount
}

// One hour's sums, walked from its contracts.
type providerTransferHourSum struct {
	hourStart          time.Time
	clientIdByteCounts map[server.Id]ByteCount
	unresolved         []*providerTransferUnresolvedContract
	contractCount      int64
	byteCount          ByteCount
}

// Walks the hour and writes it, unless another run rolled it first. Reports
// whether this run wrote it.
func rollProviderTransferHour(
	ctx context.Context,
	hourStart time.Time,
	now time.Time,
	settings *ProviderTransferRollupSettings,
) bool {
	hourStart = providerTransferHourStart(hourStart)
	if now.Before(hourStart.Add(time.Hour).Add(settings.RollDelay)) {
		// not due: a contract may still be stamped in it
		return false
	}
	sum := walkProviderTransferHour(ctx, hourStart)
	written := writeProviderTransferHour(ctx, sum, now, settings)
	if written {
		glog.Infof(
			"[provider_transfer]rolled %s: %d contracts, %d bytes, %d clients, %d unresolved\n",
			hourStart.Format(time.RFC3339),
			sum.contractCount,
			sum.byteCount,
			len(sum.clientIdByteCounts),
			len(sum.unresolved),
		)
	}
	return written
}

// One keyset chunk of an hour's closed contracts: up to
// providerTransferRollupChunkSize contracts after the cursor ($1, $2) and
// before $3, in (close_time, contract_id) order, each with its destination
// client, whether its outcome is unclaimed, and its destination's closed bytes
// ($4 is the destination party), at most its size, 0 without a close. The first
// chunk starts at
// the hour's start with the minimum id, so it includes every contract closed
// exactly at the start.
//
// The keys are read as TransferCloseByteSum's are: each branch reads one
// close-time partial index in key order and stops at the chunk size, and the
// merge of the two keeps one key order, so an outcome claimed during the walk
// does not move a contract across the cursor. Each key's row is read for its
// destination.
func providerTransferRollupChunkSql(resume bool) string {
	afterOp := ">="
	if resume {
		afterOp = ">"
	}
	branch := func(outcomePredicate string, unresolved string) string {
		return fmt.Sprintf(`
				SELECT close_time, contract_id, destination_id, %s AS unresolved
				FROM transfer_contract
				WHERE
					%s AND
					(close_time, contract_id) %s ($1, $2) AND
					close_time < $3
				ORDER BY close_time, contract_id
				LIMIT %d
			`, unresolved, outcomePredicate, afterOp, providerTransferRollupChunkSize)
	}
	return fmt.Sprintf(`
		/* provider_transfer_rollup */
		WITH chunk AS MATERIALIZED (
			SELECT close_time, contract_id, destination_id, unresolved
			FROM (
				(%s)
				UNION ALL
				(%s)
			) closed
			ORDER BY close_time, contract_id
			LIMIT %d
		)
		SELECT
			chunk.close_time,
			chunk.contract_id,
			chunk.destination_id,
			chunk.unresolved,
			%s
		FROM chunk
		LEFT JOIN contract_close ON
			contract_close.contract_id = chunk.contract_id AND
			contract_close.party = $4
		ORDER BY chunk.close_time, chunk.contract_id
	`,
		branch("outcome IS NOT NULL", "false"),
		branch("outcome IS NULL AND close_time IS NOT NULL", "true"),
		providerTransferRollupChunkSize,
		contractCountedByteCountSql("contract_close.used_transfer_byte_count", contractSizeSql("contract_close.contract_id")),
	)
}

// Sums the hour's contracts per destination client, one chunk per read only
// transaction without JIT, so no statement or snapshot spans the hour.
func walkProviderTransferHour(ctx context.Context, hourStart time.Time) *providerTransferHourSum {
	type chunkContract struct {
		closeTime     time.Time
		contractId    server.Id
		destinationId server.Id
		unresolved    bool
		byteCount     ByteCount
	}

	sum := &providerTransferHourSum{
		hourStart:          hourStart,
		clientIdByteCounts: map[server.Id]ByteCount{},
		unresolved:         []*providerTransferUnresolvedContract{},
	}
	hourEnd := hourStart.Add(time.Hour)
	afterCloseTime := hourStart
	// the minimum id, so the first chunk includes every contract at the start
	afterContractId := server.Id{}
	resume := false
	for {
		var chunkContracts []*chunkContract
		// the close set or the previous close-time partials, decided before
		// the transaction acquires its connection
		statement := providerTransferRollupChunkStatement(ctx, hourStart, resume)
		server.Tx(ctx, func(tx server.PgTx) {
			// a retried transaction reads the chunk again
			chunkContracts = []*chunkContract{}
			server.RaisePgResult(tx.Exec(ctx, transferCloseByteChunkJitSql))
			result, err := tx.Query(
				ctx,
				statement,
				afterCloseTime,
				afterContractId,
				hourEnd,
				ContractPartyDestination,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					contract := &chunkContract{}
					server.Raise(result.Scan(
						&contract.closeTime,
						&contract.contractId,
						&contract.destinationId,
						&contract.unresolved,
						&contract.byteCount,
					))
					chunkContracts = append(chunkContracts, contract)
				}
			})
		}, server.TxReadCommitted, pgx.ReadOnly)

		for _, contract := range chunkContracts {
			if contract.byteCount < 0 || ByteCount(math.MaxInt64)-sum.byteCount < contract.byteCount {
				server.Raise(fmt.Errorf("invalid provider transfer byte sum"))
			}
			sum.contractCount += 1
			sum.byteCount += contract.byteCount
			// a return contract that no longer names its user went to no provider
			if 0 < contract.byteCount && contract.destinationId != (server.Id{}) {
				sum.clientIdByteCounts[contract.destinationId] += contract.byteCount
			}
			if contract.unresolved {
				sum.unresolved = append(sum.unresolved, &providerTransferUnresolvedContract{
					contractId: contract.contractId,
					clientId:   contract.destinationId,
					byteCount:  contract.byteCount,
				})
			}
		}
		// a short chunk read every remaining key at its snapshot
		if len(chunkContracts) < providerTransferRollupChunkSize {
			return sum
		}
		last := chunkContracts[len(chunkContracts)-1]
		afterCloseTime = last.closeTime
		afterContractId = last.contractId
		resume = true
	}
}

// One statement of an hour's write: the hour's slot ($2, 1-based) of each
// client's day row ($1), replaced, never added to; a new day row has zeros in
// its other hours. The hour's statements name each client once.
const providerTransferDayWriteSql = `
	INSERT INTO provider_transfer_day AS day_row (client_id, day, hour_byte_counts)
	SELECT
		client.client_id,
		$1::timestamp,
		array_fill(0::bigint, ARRAY[$2::integer - 1]) || client.byte_count || array_fill(0::bigint, ARRAY[24 - $2::integer])
	FROM unnest($3::uuid[], $4::bigint[]) AS client(client_id, byte_count)
	ON CONFLICT (client_id, day) DO UPDATE SET
		hour_byte_counts[$2::integer] = EXCLUDED.hour_byte_counts[$2::integer]
`

// Writes an hour's byte counts into its day rows, its unresolved contracts
// and its hour row, in one transaction. The hour row is claimed first: an hour
// another run has rolled is left as it is. Reports whether this call wrote it.
func writeProviderTransferHour(
	ctx context.Context,
	sum *providerTransferHourSum,
	now time.Time,
	settings *ProviderTransferRollupSettings,
) (written bool) {
	clientIds := []server.Id{}
	for clientId := range sum.clientIdByteCounts {
		clientIds = append(clientIds, clientId)
	}
	// in key order, so concurrent writers of a day would lock its rows in
	// one order
	slices.SortFunc(clientIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	day := startOfUtcDay(sum.hourStart)
	slot := providerTransferHourSlot(sum.hourStart)
	batchSize := max(1, settings.WriteBatchSize)

	server.Tx(ctx, func(tx server.PgTx) {
		written = false
		claimed := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO provider_transfer_hour (hour_start, roll_time, contract_count, byte_count)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (hour_start) DO NOTHING
			`,
			sum.hourStart,
			now,
			sum.contractCount,
			sum.byteCount,
		))
		if claimed.RowsAffected() == 0 {
			return
		}
		for i := 0; i < len(clientIds); i += batchSize {
			batchClientIds := clientIds[i:min(i+batchSize, len(clientIds))]
			byteCounts := make([]ByteCount, 0, len(batchClientIds))
			for _, clientId := range batchClientIds {
				byteCounts = append(byteCounts, sum.clientIdByteCounts[clientId])
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				providerTransferDayWriteSql,
				day,
				slot,
				idStrings(batchClientIds),
				byteCounts,
			))
		}
		for i := 0; i < len(sum.unresolved); i += batchSize {
			batch := sum.unresolved[i:min(i+batchSize, len(sum.unresolved))]
			contractIds := make([]server.Id, 0, len(batch))
			clientIds := make([]server.Id, 0, len(batch))
			byteCounts := make([]ByteCount, 0, len(batch))
			for _, contract := range batch {
				contractIds = append(contractIds, contract.contractId)
				clientIds = append(clientIds, contract.clientId)
				byteCounts = append(byteCounts, contract.byteCount)
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO provider_transfer_unresolved (contract_id, hour_start, client_id, byte_count)
					SELECT contract.contract_id, $1, contract.client_id, contract.byte_count
					FROM unnest($2::uuid[], $3::uuid[], $4::bigint[]) AS contract(contract_id, client_id, byte_count)
					ON CONFLICT (contract_id, hour_start) DO NOTHING
				`,
				sum.hourStart,
				idStrings(contractIds),
				idStrings(clientIds),
				byteCounts,
			))
		}
		written = true
	})
	return
}

// Rereads the counted unresolved contracts, at most RepairBatchCount batches
// in key order, and moves what changed into their hours: a contract no longer
// closed in its hour (its outcome claimed later, with a fresh close time) or
// gone gives back what it counted, and one still in its hour counts its
// current bytes. One whose outcome is claimed in its hour stops being
// watched. Each batch is one transaction with its day rows. Reports how many
// contracts were settled or changed.
func repairProviderTransferUnresolved(ctx context.Context, settings *ProviderTransferRollupSettings) (repairedCount int) {
	type watched struct {
		contractId server.Id
		hourStart  time.Time
		clientId   server.Id
		byteCount  ByteCount
	}
	type current struct {
		closeTime  *time.Time
		unresolved bool
		byteCount  ByteCount
	}
	type slotKey struct {
		clientId server.Id
		day      time.Time
		slot     int
	}

	batchSize := max(1, settings.RepairBatchSize)
	afterHourStart := time.Time{}
	afterContractId := server.Id{}
	for batchIndex := 0; batchIndex < settings.RepairBatchCount; batchIndex += 1 {
		batchCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			batchCount = 0
			watchedContracts := []*watched{}
			result, err := tx.Query(
				ctx,
				`
					SELECT contract_id, hour_start, client_id, byte_count
					FROM provider_transfer_unresolved
					WHERE (hour_start, contract_id) > ($1, $2)
					ORDER BY hour_start, contract_id
					LIMIT $3
					FOR UPDATE
				`,
				afterHourStart,
				afterContractId,
				batchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					contract := &watched{}
					server.Raise(result.Scan(&contract.contractId, &contract.hourStart, &contract.clientId, &contract.byteCount))
					contract.hourStart = contract.hourStart.UTC()
					watchedContracts = append(watchedContracts, contract)
				}
			})
			batchCount = len(watchedContracts)
			if batchCount == 0 {
				return
			}
			contractIds := []server.Id{}
			for _, contract := range watchedContracts {
				contractIds = append(contractIds, contract.contractId)
			}
			currentContracts := map[server.Id]*current{}
			result, err = tx.Query(
				ctx,
				`
					SELECT
						transfer_contract.contract_id,
						transfer_contract.close_time,
						transfer_contract.outcome IS NULL,
						`+contractCountedByteCountSql("contract_close.used_transfer_byte_count", "transfer_contract.transfer_byte_count")+`
					FROM transfer_contract
					LEFT JOIN contract_close ON
						contract_close.contract_id = transfer_contract.contract_id AND
						contract_close.party = $2
					WHERE transfer_contract.contract_id = ANY($1::uuid[])
				`,
				idStrings(contractIds),
				ContractPartyDestination,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var contractId server.Id
					contract := &current{}
					server.Raise(result.Scan(&contractId, &contract.closeTime, &contract.unresolved, &contract.byteCount))
					currentContracts[contractId] = contract
				}
			})

			slotDeltas := map[slotKey]ByteCount{}
			settledContractIds := []server.Id{}
			settledHourStarts := []time.Time{}
			changedContractIds := []server.Id{}
			changedHourStarts := []time.Time{}
			changedByteCounts := []ByteCount{}
			for _, contract := range watchedContracts {
				key := slotKey{
					clientId: contract.clientId,
					day:      startOfUtcDay(contract.hourStart),
					slot:     providerTransferHourSlot(contract.hourStart),
				}
				standing, ok := currentContracts[contract.contractId]
				inHour := ok && standing.closeTime != nil &&
					!standing.closeTime.Before(contract.hourStart) &&
					standing.closeTime.Before(contract.hourStart.Add(time.Hour))
				switch {
				case !inHour:
					// gone, or moved to the hour of its outcome
					slotDeltas[key] -= contract.byteCount
					settledContractIds = append(settledContractIds, contract.contractId)
					settledHourStarts = append(settledHourStarts, contract.hourStart)
				case !standing.unresolved:
					slotDeltas[key] += standing.byteCount - contract.byteCount
					settledContractIds = append(settledContractIds, contract.contractId)
					settledHourStarts = append(settledHourStarts, contract.hourStart)
				case standing.byteCount != contract.byteCount:
					slotDeltas[key] += standing.byteCount - contract.byteCount
					changedContractIds = append(changedContractIds, contract.contractId)
					changedHourStarts = append(changedHourStarts, contract.hourStart)
					changedByteCounts = append(changedByteCounts, standing.byteCount)
				}
			}

			slotKeys := []slotKey{}
			for key, delta := range slotDeltas {
				if delta != 0 {
					slotKeys = append(slotKeys, key)
				}
			}
			// in key order, as the hour's write locks its rows
			slices.SortFunc(slotKeys, func(a slotKey, b slotKey) int {
				if c := a.clientId.Cmp(b.clientId); c != 0 {
					return c
				}
				if c := a.day.Compare(b.day); c != 0 {
					return c
				}
				return a.slot - b.slot
			})
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for _, key := range slotKeys {
					delta := slotDeltas[key]
					if 0 < delta {
						batch.Queue(
							`
								INSERT INTO provider_transfer_day AS day_row (client_id, day, hour_byte_counts)
								VALUES (
									$1,
									$2,
									array_fill(0::bigint, ARRAY[$3::integer - 1]) || $4::bigint || array_fill(0::bigint, ARRAY[24 - $3::integer])
								)
								ON CONFLICT (client_id, day) DO UPDATE SET
									hour_byte_counts[$3::integer] = day_row.hour_byte_counts[$3::integer] + $4::bigint
							`,
							key.clientId,
							key.day,
							key.slot,
							delta,
						)
					} else {
						// the hour counted these bytes, so its day row has them,
						// unless retention removed it
						batch.Queue(
							`
								UPDATE provider_transfer_day
								SET hour_byte_counts[$3::integer] = hour_byte_counts[$3::integer] + $4::bigint
								WHERE client_id = $1 AND day = $2
							`,
							key.clientId,
							key.day,
							key.slot,
							delta,
						)
					}
				}
				if 0 < len(settledContractIds) {
					batch.Queue(
						`
							DELETE FROM provider_transfer_unresolved
							USING unnest($1::uuid[], $2::timestamp[]) AS settled(contract_id, hour_start)
							WHERE
								provider_transfer_unresolved.contract_id = settled.contract_id AND
								provider_transfer_unresolved.hour_start = settled.hour_start
						`,
						idStrings(settledContractIds),
						settledHourStarts,
					)
				}
				if 0 < len(changedContractIds) {
					batch.Queue(
						`
							UPDATE provider_transfer_unresolved
							SET byte_count = changed.byte_count
							FROM unnest($1::uuid[], $2::timestamp[], $3::bigint[]) AS changed(contract_id, hour_start, byte_count)
							WHERE
								provider_transfer_unresolved.contract_id = changed.contract_id AND
								provider_transfer_unresolved.hour_start = changed.hour_start
						`,
						idStrings(changedContractIds),
						changedHourStarts,
						changedByteCounts,
					)
				}
			})
			repairedCount += len(settledContractIds) + len(changedContractIds)
			last := watchedContracts[len(watchedContracts)-1]
			afterHourStart = last.hourStart
			afterContractId = last.contractId
		})
		if batchCount < batchSize {
			break
		}
	}
	return
}

// The start of the oldest UTC day the rollup keeps at now: the day rows of
// earlier days, and the hours and unresolved contracts before it, are removed.
func providerTransferRetentionCutoff(now time.Time, settings *ProviderTransferRollupSettings) time.Time {
	return startOfUtcDay(now.Add(-settings.Retention))
}

// Removes the day rows, hour rows and unresolved contracts past Retention, in
// bounded batches: at most RetentionBatchCount statements of
// RetentionBatchSize rows a table, each in its own transaction, and the next
// run goes on where this one stopped. The space they free is reused in place
// by later rows. Reports the day rows removed.
func removeOldProviderTransferRollup(
	ctx context.Context,
	now time.Time,
	settings *ProviderTransferRollupSettings,
) (removedDayCount int) {
	cutoff := providerTransferRetentionCutoff(now, settings)
	batchSize := max(1, settings.RetentionBatchSize)
	remove := func(sql string) (removedCount int) {
		for i := 0; i < settings.RetentionBatchCount; i += 1 {
			var batchCount int64
			server.Tx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, sql, cutoff, batchSize))
				batchCount = tag.RowsAffected()
			})
			removedCount += int(batchCount)
			if batchCount < int64(batchSize) {
				return
			}
		}
		return
	}
	// the hours first, so no read finds a removed day's hour still rolled
	remove(`
		DELETE FROM provider_transfer_hour
		WHERE hour_start IN (
			SELECT hour_start FROM provider_transfer_hour
			WHERE hour_start < $1
			LIMIT $2
		)
	`)
	remove(`
		DELETE FROM provider_transfer_unresolved
		WHERE (contract_id, hour_start) IN (
			SELECT contract_id, hour_start FROM provider_transfer_unresolved
			WHERE hour_start < $1
			LIMIT $2
		)
	`)
	removedDayCount = remove(`
		DELETE FROM provider_transfer_day
		WHERE (client_id, day) IN (
			SELECT client_id, day FROM provider_transfer_day
			WHERE day < $1
			LIMIT $2
		)
	`)
	return
}

// The provider list's read of the rollup: per provider, the settled transfer
// bytes of the window's whole hours that end at the newest rolled hour. The
// providers are read as the raw reads' are (providerStatsProviderArraySql), so
// a large provider array reaches the day rows' index as an executor
// parameter.
const providerTransferRollupBytesSql = `
	SELECT day_row.client_id, COALESCE(SUM(hour.byte_count), 0)::bigint
	FROM (SELECT $1::uuid[] AS client_ids OFFSET 0) provider
	CROSS JOIN LATERAL (
		SELECT client_id, day, hour_byte_counts
		FROM provider_transfer_day
		WHERE client_id = ANY(provider.client_ids) AND $2 <= day AND day < $3
		OFFSET 0
	) day_row
	CROSS JOIN LATERAL unnest(day_row.hour_byte_counts) WITH ORDINALITY AS hour(byte_count, slot)
	WHERE
		$4 <= day_row.day + make_interval(hours => (hour.slot - 1)::integer) AND
		day_row.day + make_interval(hours => (hour.slot - 1)::integer) < $5
	GROUP BY day_row.client_id
`

// The settled transfer bytes per provider over the window's whole hours that
// end at the newest rolled hour, or false when the rollup does not cover that
// window: a window not of whole hours or longer than MaxWindow, a newest
// rolled hour older than MaxFrontierAge, or an hour of the window not rolled.
// idStrs are the providers in uuid order (providerStatsIdStrings).
func readProviderTransferRollup(
	ctx context.Context,
	conn server.PgConn,
	idStrs []string,
	window time.Duration,
	now time.Time,
	settings *ProviderTransferRollupSettings,
) (map[server.Id]int64, bool) {
	if window < time.Hour || settings.MaxWindow < window || window%time.Hour != 0 {
		return nil, false
	}
	windowHourCount := int64(window / time.Hour)
	var frontier *time.Time
	var rolledHourCount int64
	server.Raise(conn.QueryRow(
		ctx,
		`
			SELECT
				newest.hour_end,
				(
					SELECT count(*)
					FROM provider_transfer_hour
					WHERE
						newest.hour_end - make_interval(hours => $1::integer) <= hour_start AND
						hour_start < newest.hour_end
				)
			FROM (
				SELECT max(hour_start) + interval '1 hour' AS hour_end
				FROM provider_transfer_hour
			) newest
		`,
		windowHourCount,
	).Scan(&frontier, &rolledHourCount))
	if frontier == nil {
		return nil, false
	}
	windowEnd := frontier.UTC()
	if windowEnd.Before(now.Add(-settings.MaxFrontierAge)) || now.Before(windowEnd) || rolledHourCount != windowHourCount {
		return nil, false
	}
	windowStart := windowEnd.Add(-window)

	byteCounts := map[server.Id]int64{}
	result, err := conn.Query(
		ctx,
		providerTransferRollupBytesSql,
		idStrs,
		startOfUtcDay(windowStart),
		startOfUtcDay(windowEnd.Add(-time.Hour)).Add(24*time.Hour),
		windowStart,
		windowEnd,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			var byteCount int64
			server.Raise(result.Scan(&clientId, &byteCount))
			byteCounts[clientId] = byteCount
		}
	})
	return byteCounts, true
}

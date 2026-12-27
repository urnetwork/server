// Current settlements append independent consumption records. PostgreSQL credit
// catches up in bounded batches; Redis continues to reserve the consumed bytes
// until a batch commits. Lost callbacks cannot erase or repeat a durable debit.
//
// Each release after a commit is release-debited on the balance's seven keys
// (DESIGN-DETAILS 13.2.2): in the script that removes the debited contract's
// token it lowers the balance's floor to the balance the debit left, read with
// RETURNING in the debit's statement, so an edge lease's older reading of the
// balance can never grant what this debit consumed.
package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server"
)

const TransferDebitShardCount = 16

// The debit flush's tunables. defaultTransferDebitFlushSettings is the one
// source of their values; a test replaces them through a private context
// seam (transferDebitFlushSettingsKey), which production contexts never carry.
type transferDebitFlushSettings struct {
	// The whole budget of one page: its oldest-age samples, its key reads and
	// its visits. The task's MaxTime (settlement_chain_cadence.go) is above it,
	// and a run starts another page only while its MaxTime keeps this much
	// (taskworker/work/transfer_debit_work.go).
	PageTimeout time.Duration
	// The journal rows one batch applies, releases in Redis and deletes.
	BatchSize int
	// The batches one visit of a balance flushes at most. A balance with a full
	// batch flushes again in the same visit, under the visit's one admission of
	// its owner, so one very large payer's grant releases its reservations at
	// the rate it admits them instead of one batch per traversal; the cap and
	// BatchMargin keep the page's later balances and its deadline intact.
	BatchesPerVisit int
	// The page time one batch needs for its apply, its Redis release and its
	// cleanup. A page starts another balance, and a visit another batch, only
	// while the page keeps this much, and a visit's wait for its owner leaves
	// it. A page that went on into balances with less failed one of them at its
	// deadline, mid-admission or mid-release, and ended with it (2026-11-28).
	BatchMargin time.Duration
	// The longest a visit waits in its balance owner's lock queue
	// (server.QueuedOwnedRun), within what the page keeps past BatchMargin.
	OwnerWait time.Duration
	// The bound of one batch's Redis release, within the page's.
	RedisReleaseTimeout time.Duration
	// A page whose shard's oldest pending debit is at least StaleAge old first
	// visits that debit's balance (a stale visit), for at most StaleBatches
	// batches and only while the page keeps StaleReserve for its fair
	// traversal, which then goes on from its cursor as before. The fair
	// traversal alone visits a balance once per pass over the shard, at most
	// BatchesPerVisit batches: a grant that journals more than that per pass
	// falls behind without bound, and its backlog lengthens every pass
	// (2026-11-29, shard 1: one Pro grant journaled ~100 debits/s while a pass
	// over ~1,700 balances took ~2 minutes, at most 8,192 debits a pass).
	StaleAge     time.Duration
	StaleBatches int
	StaleReserve time.Duration
	// The ttl a release lowers a balance's floor with (DESIGN-DETAILS 13.2.2):
	// DefaultLeaseReservationSettings' FloorTtl.
	FloorTtl time.Duration
	// An owner turn of deadline closes, once its closes commit, flushes the
	// grants it journaled debits on, still as their owner
	// (flushTransferDebitsInOwnerTurn): at most TurnBatches batches, and
	// another one only while less than TurnBudget has passed since its first.
	// A turn holds its grants' owner for its whole transaction, and a paid
	// grant's turns can each outlast the flush's OwnerWait and follow each
	// other with no gap: the flush then never got the owner, its pending rows
	// slowed each turn's journal reads, and the turns grew longer still
	// (2026-11-25, 2026-11-28, 2026-12-16). The turns now drain the journal
	// they and the grant's settlements fill.
	TurnBatches int
	TurnBudget  time.Duration
}

func defaultTransferDebitFlushSettings() *transferDebitFlushSettings {
	return &transferDebitFlushSettings{
		PageTimeout:         15 * time.Second,
		BatchSize:           512,
		BatchesPerVisit:     16,
		BatchMargin:         5 * time.Second,
		OwnerWait:           5 * time.Second,
		RedisReleaseTimeout: time.Second,
		// the WARN band of the debit writeback lag (monitor/SIGNALS.md)
		StaleAge:     60 * time.Second,
		StaleBatches: 8,
		StaleReserve: 10 * time.Second,
		FloorTtl:     DefaultLeaseReservationSettings().FloorTtl,
		// up to 2,048 debits a turn, many times what one grant journals while
		// a turn holds it (about 100 a second at most on Main, 2026-11-29)
		TurnBatches: 4,
		TurnBudget:  time.Second,
	}
}

// A private test seam replaces the settings. Production contexts carry none.
type transferDebitFlushSettingsKey struct{}

func transferDebitFlushSettingsOf(ctx context.Context) *transferDebitFlushSettings {
	if settings, ok := ctx.Value(transferDebitFlushSettingsKey{}).(*transferDebitFlushSettings); ok {
		return settings
	}
	return defaultTransferDebitFlushSettings()
}

// The whole budget of one FlushTransferDebits page, for a caller that runs
// pages one after another within a budget of its own.
func TransferDebitFlushPageTimeout(ctx context.Context) time.Duration {
	return transferDebitFlushSettingsOf(ctx).PageTimeout
}

// The page may start another batch: it is live and, when it has a deadline,
// at least the batch margin remains.
func transferDebitPageHasTime(bounded context.Context, settings *transferDebitFlushSettings) bool {
	if bounded.Err() != nil {
		return false
	}
	deadline, ok := bounded.Deadline()
	return !ok || settings.BatchMargin <= time.Until(deadline)
}

var errTransferDebitPageDeadline = errors.New("transfer debit page deadline")

// The bound of a page's stale visit: the page's deadline less what the fair
// traversal keeps past one batch's margin, so that transferDebitPageHasTime,
// the owner wait and the batches' statements under it leave the fair traversal
// StaleReserve.
func transferDebitStaleBound(bounded context.Context, settings *transferDebitFlushSettings) (context.Context, context.CancelFunc) {
	if deadline, ok := bounded.Deadline(); ok {
		return context.WithDeadline(bounded, deadline.Add(settings.BatchMargin-settings.StaleReserve))
	}
	return context.WithCancel(bounded)
}

// A visit that finds its grant's owner held waits for it in the owner's lock
// queue instead of skipping the grant at once. A deadline close holds the
// owner for a whole turn, and its turns can follow each other with no gap, so
// a flush that only probed found the owner held on every pass and its grant's
// debits and reservations stayed pending for hours (2026-11-25). Queued, the
// visit is admitted when the current turn releases the owner, ahead of the
// next turn, and keeps the owner for all of its batches (server.QueuedOwnedRun).
// A flush that admitted the owner again for each batch's apply and for its
// cleanup waited behind two turns per batch: on 2026-11-28 a Pro grant's
// visits drained a few batches each while it admitted more, and its oldest
// debit aged a second per second. The wait is at most OwnerWait, and none
// once the page has no more than BatchMargin left; a visit still refused
// skips the grant as before.
func transferDebitOwnerWaitAt(ctx context.Context, settings *transferDebitFlushSettings, now time.Time) time.Duration {
	wait := settings.OwnerWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, deadline.Sub(now)-settings.BatchMargin)
	}
	return max(0, wait)
}

// The admitted owner of one visit (ownTransferDebitBalance), which every batch
// of the visit's balance runs its transactions on.
type transferDebitVisitKey struct{}

type transferDebitVisit struct {
	balanceId server.Id
	run       *server.PgOwnedRun
}

// Runs visit under one admission of the balance's owner, queued for a bounded
// time and then held until visit returns, so owners whose turns follow each
// other with no gap make the visit wait for one turn, not for two per batch.
// visit's context carries the admitted owner to flushTransferDebitBalance.
// False means the owner stayed held and visit did not run. The wait holds no
// row or key, and the visit's transactions take the owner before the grant
// row, as every owner does, so a waiting visit cannot join a deadlock.
func ownTransferDebitBalance(ctx context.Context, balanceId server.Id, visit func(context.Context)) (admitted bool, returnErr error) {
	settings := transferDebitFlushSettingsOf(ctx)
	var phase server.DbPhaseObservation
	server.HandleError(func() {
		key := transferBalanceOwnershipKeys([]server.Id{balanceId})[0]
		admitted = server.QueuedOwnedRun(ctx, key, transferDebitOwnerWaitAt(ctx, settings, time.Now()), func(run *server.PgOwnedRun) {
			visit(context.WithValue(ctx, transferDebitVisitKey{}, &transferDebitVisit{balanceId: balanceId, run: run}))
		}, &phase)
	}, func(err error) {
		returnErr = err
		transferDebitFlushPhaseErrors.WithLabelValues(transferDebitFlushFailurePhase("apply", phase.Phase())).Inc()
	})
	if !admitted && returnErr == nil {
		transferDebitResults.WithLabelValues("busy").Inc()
	}
	return
}

// The balance of a shard's oldest pending debit and that debit's age, as the
// page's sample read them (readTransferDebitOldestAges).
type transferDebitOldestPending struct {
	balanceId server.Id
	age       time.Duration
}

// Samples the shard's oldest pending debit, for its age gauge and the page's
// stale visit, and, when the page starts a pass over the shard (release), the
// oldest debit awaiting its Redis release. Each read starts at the shard's
// remembered lower bound of create_time (subscription_transfer_debit_age.go),
// so the pending read steps over little. The release read still passes every
// pending row newer than its bound, since the flush may apply any of them, so
// behind a pending backlog it passes the whole backlog. When every page read
// it, on 2026-11-29, it was 1.3 s of each of shard 1's ~3 s pages: every pass
// took longer, more balances journaled debits before the pass reached them,
// and the pass took longer still. Its gauge now changes once per pass; the
// monitor reads both states itself.
func sampleTransferDebitOldest(ctx context.Context, conn server.PgConn, shard int, release bool) (oldest *transferDebitOldestPending) {
	label := strconv.Itoa(shard)
	ages := readTransferDebitOldestAges(ctx, conn, shard, release)
	if ages.pending.found {
		oldest = &transferDebitOldestPending{balanceId: ages.pending.balanceId, age: time.Duration(ages.pending.age * float64(time.Second))}
	}
	transferDebitOldestAge.WithLabelValues(label, "pending").Set(ages.pending.age)
	if release {
		transferDebitOldestAge.WithLabelValues(label, "redis_release").Set(ages.applied.age)
	}
	transferDebitSampleTime.WithLabelValues(label).SetToCurrentTime()
	return
}

func transferDebitShard(balanceId server.Id) int { return int(balanceId[15]) % TransferDebitShardCount }

var transferDebitResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_transfer_debit_flush_total",
	Help: "Asynchronous payer debit batches by finite result; not contract throughput or provider payout.",
}, []string{"result"})

var transferDebitFlushPhaseErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_transfer_debit_flush_phase_errors_total",
	Help: "Recovered per-balance flush errors by last entered apply, Redis release or cleanup phase. A commit error leaves the durable outcome unknown.",
}, []string{"phase"})

var transferDebitOldestAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_transfer_debit_oldest_seconds", Help: "Oldest retained debit age by bounded worker partition; includes committed records awaiting Redis release.",
}, []string{"shard", "state"})
var transferDebitSampleTime = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_transfer_debit_sample_timestamp_seconds", Help: "Last successful oldest-debit observation, including empty partitions.",
}, []string{"shard"})

var transferDebitActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "urnetwork_transfer_debit_flush_active", Help: "Current bounded debit worker owners by partition and reporting process."}, []string{"shard"})
var transferDebitCompleteTime = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "urnetwork_transfer_debit_complete_timestamp_seconds", Help: "Last debit-worker completion without a failed balance; busy balances can remain pending."}, []string{"shard"})

func init() {
	prometheus.MustRegister(transferDebitResults, transferDebitFlushPhaseErrors, transferDebitOldestAge, transferDebitSampleTime, transferDebitActive, transferDebitCompleteTime)
}

type TransferDebitFlushResult struct {
	LastBalanceId *server.Id `json:"last_balance_id,omitempty"`
	Balances      int        `json:"balances"`
	Applied       int        `json:"applied"`
	Released      int        `json:"released"`
	Busy          int        `json:"busy"`
	Failed        int        `json:"failed"`
	More          bool       `json:"more"`
}

type transferDebit struct {
	contractId server.Id
	amount     ByteCount
	applied    bool
}

// Operations belong to one bounded traversal. The public worker supplies the
// real indexed lookup and durable financial owner; no shared mutable hooks exist.
type transferDebitPageOperations struct {
	nextBalance func(context.Context, int, *server.Id) *server.Id
	// One batch of a balance (flushTransferDebitBalance).
	flushBalance func(context.Context, server.Id) (int, int, bool, error)
	// Runs one visit's batches under one admission of the balance's owner
	// (ownTransferDebitBalance); false when the owner stayed held. Nil runs a
	// visit's batches without one, as scripted traversals do.
	ownBalance func(context.Context, server.Id, func(context.Context)) (bool, error)
	// The shard's oldest pending debit as the page's sample read it, nil for
	// none; a stale one gets a stale visit first (transferDebitFlushSettings).
	oldestPending *transferDebitOldestPending
}

// Advance by balance key rather than repeatedly retrying one busy oldest grant.
// Each next-key lookup is one index seek, each grant has one finite journal page.
// The task persists LastBalanceId; reaching the end restarts on the next cadence.
func FlushTransferDebits(ctx context.Context, shard int, after *server.Id, maxBalances int) (result TransferDebitFlushResult, returnErr error) {
	if shard < 0 || shard >= TransferDebitShardCount || maxBalances < 1 || maxBalances > 64 {
		return result, fmt.Errorf("invalid debit flush limit")
	}
	label := strconv.Itoa(shard)
	transferDebitActive.WithLabelValues(label).Inc()
	defer func() {
		transferDebitActive.WithLabelValues(label).Dec()
		if returnErr == nil && result.Failed == 0 {
			transferDebitCompleteTime.WithLabelValues(label).SetToCurrentTime()
		}
	}()
	bounded, cancel := context.WithTimeoutCause(ctx, transferDebitFlushSettingsOf(ctx).PageTimeout, errTransferDebitPageDeadline)
	defer cancel()
	server.HandleError(func() {
		var oldest *transferDebitOldestPending
		server.Db(bounded, func(conn server.PgConn) {
			oldest = sampleTransferDebitOldest(bounded, conn, shard, after == nil)
		})
		var err error
		result, err = flushTransferDebitPage(ctx, bounded, shard, after, maxBalances, transferDebitPageOperations{
			nextBalance: nextTransferDebitBalance, flushBalance: flushTransferDebitBalance, ownBalance: ownTransferDebitBalance,
			oldestPending: oldest,
		})
		server.Raise(err)
	}, func(err error) { returnErr = err })
	if returnErr != nil {
		transferDebitResults.WithLabelValues("error").Inc()
	}
	return
}

// This indexed read has its own checkout; the previous balance's financial
// commit and Redis release have finished before the next key is requested.
func nextTransferDebitBalance(ctx context.Context, shard int, after *server.Id) (next *server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		query := `SELECT balance_id FROM transfer_debit_journal WHERE shard=$1 ORDER BY balance_id LIMIT 1`
		args := []any{shard}
		if after != nil {
			query = `SELECT balance_id FROM transfer_debit_journal WHERE shard=$1 AND balance_id>$2 ORDER BY balance_id LIMIT 1`
			args = append(args, *after)
		}
		rows, err := conn.Query(ctx, query, args...)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var id server.Id
				server.Raise(rows.Scan(&id))
				next = &id
			}
		})
	})
	return
}

// Persist only visited balance keys. Per-balance failures retain their existing
// fair-cursor policy; the durable journal remains the accounting replay fence.
func flushTransferDebitPage(ctx, bounded context.Context, shard int, after *server.Id, maxBalances int,
	operations transferDebitPageOperations) (result TransferDebitFlushResult, returnErr error) {
	settings := transferDebitFlushSettingsOf(bounded)
	pageExpiredAfterProgress := func() bool {
		return result.LastBalanceId != nil && bounded.Err() != nil &&
			context.Cause(bounded) == errTransferDebitPageDeadline && ctx.Err() == nil
	}
	// After a balance, a page whose own deadline keeps less than one batch's
	// margin starts no other: a balance started then met the page's deadline
	// in its admission or its Redis release and failed (2026-11-28, after a
	// hot grant's visit used most of a page), which ended the page, delayed
	// its successor and left that balance for the next traversal.
	pageSpentAfterProgress := func() bool {
		if pageExpiredAfterProgress() {
			return true
		}
		deadline, ok := bounded.Deadline()
		return result.LastBalanceId != nil && bounded.Err() == nil && ok && time.Until(deadline) < settings.BatchMargin
	}
	// One visit of a balance: at most maxBatches batches under one admission
	// of its owner, the next batch only after a full, released, uncontended
	// one and while visitBound keeps one batch's margin. Its accounting goes
	// to the page's result; the cursor is the caller's.
	visitBalance := func(visitBound context.Context, balanceId server.Id, maxBatches int) (err error) {
		var applied, released, last int
		var busy bool
		visit := func(visitCtx context.Context) {
			for batches := 0; batches == 0 || err == nil && !busy && last == settings.BatchSize &&
				batches < maxBatches && transferDebitPageHasTime(visitBound, settings); batches++ {
				var batchApplied int
				batchApplied, last, busy, err = operations.flushBalance(visitCtx, balanceId)
				applied += batchApplied
				released += last
			}
		}
		if operations.ownBalance == nil {
			visit(visitBound)
		} else if admitted, ownErr := operations.ownBalance(visitBound, balanceId, visit); ownErr != nil {
			if err == nil {
				err = ownErr
			}
		} else if !admitted {
			busy = true
		}
		if err != nil {
			result.Failed++
			transferDebitResults.WithLabelValues("error").Inc()
		}
		if last == settings.BatchSize {
			result.More = true
		}
		result.Balances++
		result.Applied += applied
		result.Released += released
		if busy {
			result.Busy++
		}
		return
	}
	server.HandleError(func() {
		// A stale oldest debit's balance first, within a bound that keeps
		// StaleReserve of the page: its owner wait, its batches and their
		// statements all end that much before the page's deadline. It moves
		// no cursor, and its failure, counted as any balance's, does not end
		// the page, so the fair traversal still goes on past a balance that
		// keeps failing.
		if stale := operations.oldestPending; stale != nil && settings.StaleAge <= stale.age && 0 < settings.StaleBatches {
			func() {
				staleBound, cancel := transferDebitStaleBound(bounded, settings)
				defer cancel()
				if transferDebitPageHasTime(staleBound, settings) {
					if err := visitBalance(staleBound, stale.balanceId, settings.StaleBatches); err != nil && ctx.Err() != nil {
						server.Raise(ctx.Err())
					}
				}
			}()
		}
		for range maxBalances {
			// The previous balance finished. A page that cannot finish another
			// batch visits no other key; hand the cursor back to the task.
			if pageSpentAfterProgress() {
				result.More = true
				return
			}
			next := operations.nextBalance(bounded, shard, after)
			if next == nil {
				result.LastBalanceId = nil
				return
			}
			err := visitBalance(bounded, *next, settings.BatchesPerVisit)
			result.LastBalanceId = next
			after = next
			if err != nil {
				// Persist this cursor before another slow failure can consume the
				// owner deadline. The next cadence starts after the failed grant.
				if ctx.Err() != nil {
					server.Raise(ctx.Err())
				}
				return
			}
		}
		result.More = true
	}, func(err error) { returnErr = err })
	// A next-key checkout/read can exhaust the page after earlier balances
	// committed. Return that prefix for the task post instead of replaying its
	// old cursor through task failure backoff. No unvisited key is acknowledged.
	if returnErr != nil && pageExpiredAfterProgress() && isSettlementPageCancellation(returnErr) {
		result.More = true
		returnErr = nil
	}
	return
}

// Operation names are assigned by the flush itself. The transaction owner sets
// its phase at the actual boundary, including immediately before Commit.
func transferDebitFlushFailurePhase(operation string, phase server.DbOperationPhase) string {
	switch operation {
	case "redis_release":
		return "redis_release"
	case "apply", "cleanup":
	default:
		return "unknown"
	}
	switch phase {
	case server.DbOperationOwnershipConfiguration:
		return operation + "_configuration"
	case server.DbOperationOwnershipAcquire, server.DbOperationAcquire:
		return operation + "_acquire"
	case server.DbOperationAdmission:
		return operation + "_admission"
	case server.DbOperationSessionSetup:
		return operation + "_session_setup"
	case server.DbOperationBegin:
		return operation + "_begin"
	case server.DbOperationCallback:
		return operation + "_callback"
	case server.DbOperationCommit:
		return operation + "_commit"
	case server.DbOperationAcknowledged, server.DbOperationPostCommit:
		return operation + "_after_commit"
	default:
		return operation + "_unknown"
	}
}

// One batch of a balance: the apply, the Redis release and the cleanup, all
// under one admission of the balance's owner. Inside a visit of the balance
// (ownTransferDebitBalance) the batch runs on the visit's admitted owner;
// alone it admits the owner itself, as a visit of one batch. An owner still
// held after the bounded wait leaves the journal for the next fair traversal.
func flushTransferDebitBalance(ctx context.Context, balanceId server.Id) (appliedCount, releasedCount int, busy bool, returnErr error) {
	if visit, ok := ctx.Value(transferDebitVisitKey{}).(*transferDebitVisit); ok && visit.balanceId == balanceId {
		return flushTransferDebitBatch(ctx, visit.run, balanceId)
	}
	admitted, err := ownTransferDebitBalance(ctx, balanceId, func(visitCtx context.Context) {
		appliedCount, releasedCount, busy, returnErr = flushTransferDebitBalance(visitCtx, balanceId)
	})
	if err != nil {
		return 0, 0, false, err
	}
	if !admitted {
		return 0, 0, true, nil
	}
	return
}

// The batches an owner turn of deadline closes runs on its admitted run once
// its closes commit (reconcileContractOwnerBatchAtDeadline): each is one batch
// of the flush, its apply, Redis release and cleanup, on the turn's run, which
// owns every grant of balanceIds as a flush visit owns its one grant. A grant
// goes on to another batch only after a full, uncontended one, as in a visit.
// The turn runs at most TurnBatches batches, another only while less than
// TurnBudget has passed since its first, and none after a failed one. The
// owner turn and the flush exclude each other through the grant's owner, the
// applied flag keeps a retried or interrupted batch from debiting twice, and
// a row this leaves applied is released and deleted by the next batch of
// either.
func flushTransferDebitsInOwnerTurn(ctx context.Context, run *server.PgOwnedRun, balanceIds []server.Id) (appliedCount, releasedCount int, returnErr error) {
	settings := transferDebitFlushSettingsOf(ctx)
	var started time.Time
	batches := 0
	for _, balanceId := range balanceIds {
		for {
			if settings.TurnBatches <= batches || 0 < batches && settings.TurnBudget <= time.Since(started) {
				return
			}
			if batches == 0 {
				started = time.Now()
			}
			batches++
			applied, released, busy, err := flushTransferDebitBatch(ctx, run, balanceId)
			appliedCount += applied
			releasedCount += released
			if err != nil {
				transferDebitResults.WithLabelValues("error").Inc()
				returnErr = err
				return
			}
			if busy || released < settings.BatchSize {
				break
			}
		}
	}
	return
}

// Settles the escrow rows of a batch's contracts, bound to the days of the
// batch (contract_id_day_bound.go): each contract id comes from the unnested
// rows, so without the bound even a custom plan keeps every escrow partition.
var transferDebitSettleEscrowsSql = `UPDATE transfer_escrow AS escrow
       SET settled=true,settle_time=COALESCE(escrow.settle_time,clock_timestamp() AT TIME ZONE 'UTC'),payout_byte_count=entry.amount
       FROM unnest($2::uuid[],$3::bigint[]) AS entry(contract_id,amount)
       WHERE escrow.balance_id=$1 AND escrow.contract_id=entry.contract_id AND ` + contractIdDaysBoundSql("escrow.contract_id") + `
           AND escrow.redis_reserved AND NOT escrow.settled`

// One batch on the balance owner's admitted run. Owning the run, the batch
// never waits between its apply and its cleanup, and no other owner of the
// grant runs between them. SKIP LOCKED keeps the compatibility guard against
// older writers that lack that ownership. No Redis I/O occurs while
// PostgreSQL rows are locked: the run's session holds only the owner during
// the release. An ambiguous SQL commit is safe: a retry observes applied=true
// before attempting another debit.
func flushTransferDebitBatch(ctx context.Context, run *server.PgOwnedRun, balanceId server.Id) (appliedCount, releasedCount int, busy bool, returnErr error) {
	settings := transferDebitFlushSettingsOf(ctx)
	var records []transferDebit
	// What the debit left, or the balance read when the rows were applied
	// before; each release lowers the floor to it, a negative balance as 0.
	var balanceByteCount int64
	committed := false
	operation := "apply"
	var phase server.DbPhaseObservation
	server.HandleError(func() {
		run.Tx(ctx, func(tx server.PgTx) {
			records = nil
			appliedCount = 0
			busy = false
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL statement_timeout='2s'; SET LOCAL lock_timeout='250ms'`))
			var found bool
			rows, err := tx.Query(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id=$1 FOR NO KEY UPDATE SKIP LOCKED`, balanceId)
			server.WithPgResult(rows, err, func() {
				if rows.Next() {
					server.Raise(rows.Scan(&balanceByteCount))
					found = true
				}
			})
			if !found {
				// A deleted balance is an invariant failure, not permission to discard debt.
				var exists bool
				server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM transfer_balance WHERE balance_id=$1)`, balanceId).Scan(&exists))
				if !exists {
					server.Raise(fmt.Errorf("pending debit balance is missing"))
				}
				busy = true
				return
			}
			rows, err = tx.Query(ctx, `SELECT contract_id,debit_byte_count,applied FROM transfer_debit_journal
       WHERE balance_id=$1 ORDER BY contract_id LIMIT $2 FOR UPDATE SKIP LOCKED`, balanceId, settings.BatchSize)
			var amount ByteCount
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var record transferDebit
					server.Raise(rows.Scan(&record.contractId, &record.amount, &record.applied))
					if !record.applied {
						if record.amount > math.MaxInt64-amount {
							break
						}
						amount += record.amount
						appliedCount++
					}
					records = append(records, record)
				}
			})
			if len(records) == 0 {
				return
			}
			ids := make([]server.Id, 0, len(records))
			amounts := make([]ByteCount, 0, len(records))
			for _, record := range records {
				ids = append(ids, record.contractId)
				amounts = append(amounts, record.amount)
			}
			if amount > 0 {
				debited := false
				rows, err := tx.Query(ctx, `UPDATE transfer_balance SET balance_byte_count=balance_byte_count-$2 WHERE balance_id=$1 RETURNING balance_byte_count`, balanceId, amount)
				server.WithPgResult(rows, err, func() {
					if rows.Next() {
						server.Raise(rows.Scan(&balanceByteCount))
						debited = true
					}
				})
				if !debited {
					server.Raise(fmt.Errorf("debit balance disappeared"))
				}
			}
			// Repair a lost metadata post from durable consumption, independently of
			// payout eligibility. Retention may already have removed the contract row.
			server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(transferDebitSettleEscrowsSql, ids...), balanceId, ids, amounts))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_debit_journal SET applied=true WHERE balance_id=$1 AND contract_id=ANY($2) AND NOT applied`, balanceId, ids))
		}, server.TxReadCommitted, &phase)
		operation = ""
		committed = true
		if busy {
			transferDebitResults.WithLabelValues("busy").Inc()
			return
		}
		if len(records) == 0 {
			return
		}
		transferDebitResults.WithLabelValues("committed").Inc()
		// A partially executed Redis pipeline is replayable. Keep ALL applied rows
		// until every release was acknowledged; the applied flag prevents re-debit.
		bounded, cancel := context.WithTimeout(ctx, settings.RedisReleaseTimeout)
		defer cancel()
		floorByteCount := strconv.FormatInt(max(balanceByteCount, 0), 10)
		floorMs := max(settings.FloorTtl.Milliseconds(), 1)
		// no preflight PING, as for redisContractReservation, and outside a transaction
		operation = "redis_release"
		server.Raise(server.RedisWithDeadline(bounded, func(r server.RedisClient) error {
			calls := make([]server.RedisScriptCall, 0, len(records))
			for _, record := range records {
				calls = append(calls, server.RedisScriptCall{
					Script: redisContractReservationRedisScript,
					Keys:   redisLeaseReservationKeys(balanceId),
					Args:   []any{"release-debited", record.contractId.String(), floorByteCount, "0", redisContractReservationLease.Milliseconds(), floorMs},
				})
			}
			// a release that got NOSCRIPT did not run, and is sent once more as text
			_, err := server.RedisPipelinedScripts(bounded, r, calls)
			return err
		}, server.OptRedisNoPreflight(), server.OptRedisKeepLateReplies()))
		operation = ""
		ids := make([]server.Id, 0, len(records))
		for _, record := range records {
			ids = append(ids, record.contractId)
		}
		// The run still holds the owner, so no other admitted pass holds these
		// applied rows. A failed cleanup leaves them applied; the retained
		// journal makes the later release/deletion replay safe without another
		// financial debit.
		operation = "cleanup"
		phase = server.DbPhaseObservation{}
		var deletedCount int
		run.Tx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_debit_journal WHERE balance_id=$1 AND contract_id=ANY($2) AND applied`, balanceId, ids))
			deletedCount = int(tag.RowsAffected())
		}, server.TxReadCommitted, &phase)
		releasedCount = deletedCount
		operation = ""
		transferDebitResults.WithLabelValues("released").Inc()
	}, func(err error) {
		returnErr = err
		transferDebitFlushPhaseErrors.WithLabelValues(transferDebitFlushFailurePhase(operation, phase.Phase())).Inc()
		if !committed {
			// An unacknowledged commit is reconciled by the next journal read.
			// It must not be reported as an observed committed debit.
			appliedCount = 0
		}
	})
	return
}

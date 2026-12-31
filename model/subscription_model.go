package model

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"time"

	// "crypto/rand"
	// "encoding/hex"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	// "maps"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A count of bytes: operator-core's, an alias of int64 (owner decision 251).
type ByteCount = operator.ByteCount

const Kib = ByteCount(1024)
const Mib = ByteCount(1024 * 1024)
const Gib = ByteCount(1024 * 1024 * 1024)
const Tib = ByteCount(1024 * 1024 * 1024 * 1024)

// What a new contract row writes to transfer_contract.priority. The column
// held the payer's paid status, for the old idea that paid traffic earned the
// provider more and should be prioritized. That no longer holds (owner
// decision, 2026-12-08), so no contract carries paid status and nothing reads
// the column. Zero is no priority, where the column's default (100) would read
// as paid. A post-deployment cleanup migration drops the column, with the
// indexes that include it, once no running release writes it.
const retiredContractPriority = 0

// Closed contracts that remain safely unplanned after this long expire. Active
// and ambiguous processor payments are protected independently of age.
const StragglerContractExpiration = 300 * 24 * time.Hour

// A completed payment discharges its contracts this long after it completed
// (the contract horizon reaper's payment_recent rule;
// BackfillCompletedContractReapTime stamps complete_time plus this)
const CompletedContractExpiration = 7 * 24 * time.Hour

// Per-phase wall-clock budget for the contract reaper's straggler assignment
// and delete passes. A large one-time backlog drains over many 30-min runs
// instead of one unbounded transaction; steady state finishes well under it. A
// var (not const) so tests can inject a tiny budget to exercise the
// mid-backlog stop.
var reaperRunBudget = 5 * time.Minute

// Wall clock for one RemoveCompletedContracts run, after which its delete pass
// starts no batch. The task's MaxTime is 30 minutes, and a run that reaches it
// is canceled: its batch in flight rolls back, its Post does not run, and it
// retries within seconds. The earlier passes take about ten minutes at most
// (one 50,000-contract assign batch past its five-minute budget), so this
// leaves the delete pass its own budget and the run ten minutes of margin. A
// var so tests can spend it.
var removeCompletedContractsRunBudget = 20 * time.Minute

func ByteCountHumanReadable(count ByteCount) string {
	trimFloatString := func(value float64, precision int, suffix string) string {
		s := fmt.Sprintf("%."+strconv.Itoa(precision)+"f", value)
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
		return s + suffix
	}

	if 1024*1024*1024*1024 <= count {
		return trimFloatString(
			float64(1000*count/(1024*1024*1024*1024))/1000.0,
			2,
			"tib",
		)
	} else if 1024*1024*1024 <= count {
		return trimFloatString(
			float64(1000*count/(1024*1024*1024))/1000.0,
			2,
			"gib",
		)
	} else if 1024*1024 <= count {
		return trimFloatString(
			float64(1000*count/(1024*1024))/1000.0,
			2,
			"mib",
		)
	} else if 1024 <= count {
		return trimFloatString(
			float64(1000*count/(1024))/1000.0,
			2,
			"kib",
		)
	} else {
		return fmt.Sprintf("%db", count)
	}
}

func ParseByteCount(humanReadable string) (ByteCount, error) {
	humanReadableLower := strings.ToLower(humanReadable)
	tibLower := "tib"
	gibLower := "gib"
	mibLower := "mib"
	kibLower := "kib"
	bLower := "b"
	if strings.HasSuffix(humanReadableLower, tibLower) {
		countFloat, err := strconv.ParseFloat(
			humanReadableLower[0:len(humanReadableLower)-len(tibLower)],
			64,
		)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countFloat * 1024 * 1024 * 1024 * 1024), nil
	} else if strings.HasSuffix(humanReadableLower, gibLower) {
		countFloat, err := strconv.ParseFloat(
			humanReadableLower[0:len(humanReadableLower)-len(gibLower)],
			64,
		)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countFloat * 1024 * 1024 * 1024), nil
	} else if strings.HasSuffix(humanReadableLower, mibLower) {
		countFloat, err := strconv.ParseFloat(
			humanReadableLower[0:len(humanReadableLower)-len(mibLower)],
			64,
		)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countFloat * 1024 * 1024), nil
	} else if strings.HasSuffix(humanReadableLower, kibLower) {
		countFloat, err := strconv.ParseFloat(
			humanReadableLower[0:len(humanReadableLower)-len(kibLower)],
			64,
		)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countFloat * 1024), nil
	} else if strings.HasSuffix(humanReadableLower, bLower) {
		countFloat, err := strconv.ParseFloat(
			humanReadableLower[0:len(humanReadableLower)-len(bLower)],
			64,
		)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countFloat), nil
	} else {
		countInt, err := strconv.ParseInt(humanReadableLower, 10, 63)
		if err != nil {
			return ByteCount(0), err
		}
		return ByteCount(countInt), nil
	}
}

// server's money unit, 10^9 to the US dollar: operator-core's, an alias of int64 (owner decision 251).
type NanoCents = operator.NanoCents

// One USD is 1e9 nano cents, and 1e6 micro-USD (USDC's atomic unit).
const (
	nanoCentsPerUsd NanoCents = 1_000_000_000
	microUsdPerUsd  int64     = 1_000_000
)

func UsdToNanoCents(usd float64) NanoCents {
	return NanoCents(math.Round(usd * float64(nanoCentsPerUsd)))
}

func NanoCentsToUsd(nanoCents NanoCents) float64 {
	return float64(nanoCents) / float64(nanoCentsPerUsd)
}

// The part of a paid period's revenue that falls on length, to the nearest nano cent, where
// paidLength is the period's. In whole numbers: a float64 loses a nano cent also over the whole
// period.
func paidRevenueShare(netRevenue NanoCents, length time.Duration, paidLength time.Duration) NanoCents {
	if netRevenue <= 0 || length <= 0 || paidLength <= 0 {
		return 0
	}
	share := new(big.Int).Mul(big.NewInt(netRevenue), big.NewInt(int64(length)))
	share.Add(share, big.NewInt(int64(paidLength/2)))
	return share.Div(share, big.NewInt(int64(paidLength))).Int64()
}

// The part of a paid period's revenue that falls from start to end, both within the period: what
// falls on the period up to end, less what falls on it up to start. So parts that follow each other
// through the whole period add up to its revenue.
func paidPeriodRevenue(netRevenue NanoCents, periodStart time.Time, periodEnd time.Time, start time.Time, end time.Time) NanoCents {
	paidLength := periodEnd.Sub(periodStart)
	return paidRevenueShare(netRevenue, end.Sub(periodStart), paidLength) -
		paidRevenueShare(netRevenue, start.Sub(periodStart), paidLength)
}

// NanoCentsToMicroUsd is an amount in micro-USD, exact in integers and
// rounded toward zero.
func NanoCentsToMicroUsd(nanoCents NanoCents) int64 {
	return nanoCents / (nanoCentsPerUsd / microUsdPerUsd)
}

type NanoPoints = int64

// 1 point = 1_000_000 nano points

func PointsToNanoPoints(points float64) NanoPoints {
	return NanoPoints(math.Round(float64(points) * 1_000_000))
}

func NanoPointsToPoints(nanoPoints NanoPoints) int {
	return int(math.Round(float64(nanoPoints) / 1_000_000))
}

// 12 months
// const BalanceCodeDuration = 365 * 24 * time.Hour

// up to 16MiB
const AcceptableTransfersByteDifference = 16 * 1024 * 1024

const ProviderRevenueShare float64 = 0.5

const MaxSubscriptionPaymentIdsPerHour = 5

type TransferPair struct {
	A server.Id
	B server.Id
}

func NewUnorderedTransferPair(a server.Id, b server.Id) TransferPair {
	// store in ascending order
	if a.Less(b) {
		return TransferPair{
			A: a,
			B: b,
		}
	} else {
		return TransferPair{
			A: b,
			B: a,
		}
	}
}

// the escrow model has been updated so that:
//   - `transfer_balance` tracks unspent credit; settlement debits it atomically
//     with the contract outcome
//   - the net balance in a `transfer_escrow` is tracked approximately in redis `netEscrowKey`
//     Because redis is not atomic with Postgres, the value in the `netEscrowKey` will
//     eventually be consistent with the real value, but may be off by some amount at any given time.
//
// The hash tag is per balance so the counters spread across cluster slots.
// A previous format, `{escrow}net_<balanceId>`, put every counter under one
// shared tag (a single slot/node hot spot); keys in that old format are
// abandoned-but-finite and can be removed with a one-time scan-delete.
//
// Every write site also gives the counter a ttl (see `netEscrowEndTimeSlack`
// and `netEscrowFallbackTtl`), so a counter that outlives its balance -- for
// example when the `RemoveCompletedContracts` delete is missed -- expires on
// its own instead of accumulating without bound. A missing counter reads as
// zero for approximate balance display. Admission locks database balances and
// reads durable reservations, so cache loss cannot authorize more credit. The
// reconcile task re-derives the displayed value from postgres
// (see `ReconcileNetEscrow`).
// netEscrowMirrorTimeout bounds a detached mirror update so a wedged redis
// cannot retain the goroutine.
const netEscrowMirrorTimeout = 60 * time.Second

// netEscrowMirrorCtx detaches a net escrow mirror update from the caller's
// request context.
//
// By the time a mirror update runs, its reservation (or settlement) is already
// committed in postgres, so the update is not optional work the caller may
// cancel — it is the second half of a write that has already happened. Binding
// it to the caller meant a client that disconnected in that window silently
// lost it: the redis call fails with a non-retryable context error, the post
// goroutine's HandleError swallows the panic, and the counter is permanently
// wrong. A lost increment drives the counter negative and over-reports
// available balance; a lost decrement inflates it and hides balance until a
// reconcile (the "insufficient balance" lockup). Values are preserved; only
// cancellation is dropped.
func netEscrowMirrorCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), netEscrowMirrorTimeout)
}

func netEscrowKey(balanceId server.Id) string {
	return fmt.Sprintf("{escrow_%s}net", balanceId)
}

// netEscrowEndTimeSlack extends the precise counter deadline past the balance
// `end_time`. The counter is only meaningful while the balance is active; the
// slack covers contracts that straddle the end of the balance window.
const netEscrowEndTimeSlack = 30 * 24 * time.Hour

// netEscrowFallbackTtl bounds every counter, including balances whose durable
// end_time is intentionally many years away. A missing counter reads as zero;
// the recurring reconcile compares it with PostgreSQL reservations and
// recreates it, so Redis never needs to retain the mirror for the balance's
// complete lifetime.
const netEscrowFallbackTtl = 90 * 24 * time.Hour

func netEscrowExpiration(now time.Time, balanceEndTime time.Time) time.Time {
	preciseExpiration := balanceEndTime.Add(netEscrowEndTimeSlack)
	rollingExpiration := now.Add(netEscrowFallbackTtl)
	if rollingExpiration.Before(preciseExpiration) {
		return rollingExpiration
	}
	return preciseExpiration
}

type TransferBalance struct {
	BalanceId             server.Id `json:"balance_id"`
	NetworkId             server.Id `json:"network_id"`
	StartTime             time.Time `json:"start_time"`
	EndTime               time.Time `json:"end_time"`
	StartBalanceByteCount ByteCount `json:"start_balance_byte_count"`
	// how much money the platform made after subtracting fees
	NetRevenue        NanoCents `json:"net_revenue_nano_cents"`
	SubsidyNetRevenue NanoCents `json:"subsidy_net_revenue_nano_cents,omitempty"`
	BalanceByteCount  ByteCount `json:"balance_byte_count"`
	PurchaseToken     string    `json:"purchase_token,omitempty"`
	// Paid means the balance carries revenue. It is NOT the same as Pro: a data
	// code is paid but data-only.
	Paid bool `json:"paid,omitempty"`
	// Pro means the balance carries the Pro entitlement. A network is Pro iff it
	// has an in-window balance with this set -- see pro_model.go.
	Pro bool `json:"pro,omitempty"`
	// the recurring grant that wrote the balance, GrantKindNone for any other
	// balance. Read by the balance summary (see SupersededGrants).
	GrantKind GrantKind `json:"-"`
	// what open contracts reserve from the balance, already subtracted from
	// BalanceByteCount (see applyActiveTransferEscrow)
	reservedByteCount ByteCount
}

func GetActiveTransferBalances(ctx context.Context, networkId server.Id) []*TransferBalance {
	transferBalances := getActiveTransferBalancesWithoutDrain(ctx, networkId)
	// an acceptance-test drain reads as zero available (see test_balance_drain_model.go)
	applyTestBalanceDrain(transferBalances, IsTestBalanceDrainActive(ctx, networkId))
	return transferBalances
}

func getActiveTransferBalancesWithoutDrain(ctx context.Context, networkId server.Id) []*TransferBalance {
	var transferBalances []*TransferBalance
	server.Db(ctx, func(conn server.PgConn) {
		transferBalances = getActiveTransferBalanceRows(ctx, conn, networkId)
	})
	applyActiveTransferEscrow(ctx, transferBalances)
	return transferBalances
}

const activeTransferBalanceSql = `
                SELECT
                    balance_id,
                    start_time,
                    end_time,
                    start_balance_byte_count,
                    net_revenue_nano_cents,
                    balance_byte_count,
                    paid,
                    pro,
                    COALESCE(grant_kind, '')
                FROM transfer_balance
                WHERE
                    network_id = $1 AND
                    active = true AND
                    start_time <= $2 AND $2 < end_time
            `

// Share the balance query with transaction owners without acquiring another
// pool connection while they hold a row lock.
func getActiveTransferBalanceRows(ctx context.Context, query server.PgCanQuery, networkId server.Id) []*TransferBalance {
	transferBalances := []*TransferBalance{}
	result, err := query.Query(
		ctx,
		activeTransferBalanceSql,
		networkId,
		server.NowUtc(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			transferBalance := &TransferBalance{
				NetworkId: networkId,
			}
			server.Raise(result.Scan(
				&transferBalance.BalanceId,
				&transferBalance.StartTime,
				&transferBalance.EndTime,
				&transferBalance.StartBalanceByteCount,
				&transferBalance.NetRevenue,
				&transferBalance.BalanceByteCount,
				&transferBalance.Paid,
				&transferBalance.Pro,
				&transferBalance.GrantKind,
			))
			transferBalances = append(transferBalances, transferBalance)
		}
	})
	return transferBalances
}

// Preserve the existing per-balance escrow clamp and fail closed on Redis
// errors. Ordinary reads release PostgreSQL before fetching this mirror.
func applyActiveTransferEscrow(ctx context.Context, transferBalances []*TransferBalance) {
	server.Redis(ctx, func(r server.RedisClient) {
		netEscrowCmds := map[server.Id]*redis.StringCmd{}
		approxCmds := map[server.Id]*redis.StringCmd{}
		// the net escrow keys use per-balance hash tags (different slots), so
		// use a plain pipeline, which auto-routes per slot on cluster; a tx
		// pipeline would be cross-slot
		_, pipelineErr := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, transferBalance := range transferBalances {
				netEscrowCmds[transferBalance.BalanceId] = pipe.Get(ctx, netEscrowKey(transferBalance.BalanceId))
				approxCmds[transferBalance.BalanceId] = pipe.Get(ctx, redisContractReservationKeys(transferBalance.BalanceId)[0])
			}
			return nil
		})
		if pipelineErr != nil && !errors.Is(pipelineErr, redis.Nil) {
			server.Raise(pipelineErr)
		}
		for _, transferBalance := range transferBalances {
			netEscrowCmd := netEscrowCmds[transferBalance.BalanceId]
			netEscrowBalanceByteCount, commandErr := netEscrowCmd.Int64()
			if errors.Is(commandErr, redis.Nil) {
				netEscrowBalanceByteCount = 0
			} else {
				server.Raise(commandErr)
			}
			netEscrowBalanceByteCount = max(int64(0), netEscrowBalanceByteCount)
			transferBalance.BalanceByteCount = max(0, transferBalance.BalanceByteCount-ByteCount(netEscrowBalanceByteCount))
			approx, err := approxCmds[transferBalance.BalanceId].Int64()
			if err != nil && !errors.Is(err, redis.Nil) {
				server.Raise(err)
			}
			transferBalance.BalanceByteCount = max(0, transferBalance.BalanceByteCount-max(0, approx))
			transferBalance.reservedByteCount = ByteCount(netEscrowBalanceByteCount) + ByteCount(max(0, approx))
		}
	})
}

func GetActiveTransferBalanceByteCount(ctx context.Context, networkId server.Id) ByteCount {
	net := ByteCount(0)
	for _, transferBalance := range GetActiveTransferBalances(ctx, networkId) {
		net += transferBalance.BalanceByteCount
	}
	return net
}

// Testing_NetEscrowByteCount reads the raw redis net escrow counter for a
// balance without clamping, so tests can assert exact reconciliation (drift in
// either direction) after all contracts for the balance settle.
func Testing_NetEscrowByteCount(ctx context.Context, balanceId server.Id) ByteCount {
	var byteCount ByteCount
	server.Redis(ctx, func(r server.RedisClient) {
		if v, err := r.Get(ctx, netEscrowKey(balanceId)).Int64(); err == nil {
			byteCount = ByteCount(v)
		}
		if v, err := r.Get(ctx, redisContractReservationKeys(balanceId)[0]).Int64(); err == nil {
			byteCount += v
		}
	})
	return byteCount
}

// Testing_DeleteNetEscrow removes the redis net escrow counter for a balance,
// simulating lost mirrored state.
func Testing_DeleteNetEscrow(ctx context.Context, balanceId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		r.Del(ctx, netEscrowKey(balanceId))
	})
}

// ReconcileNetEscrow compares the redis net escrow counters for all current
// transfer balances, and for every other balance that still owns open escrow,
// against the postgres source of truth and, when apply is true, corrects their
// drift. It returns the drift it found per network either way. It is the
// operator's complete check; the scheduled task runs ReconcileCachedNetEscrow.
//
// The counter remains an approximate mirror between a PostgreSQL commit and
// its cache post. A crashed post can leave it behind until this reconciliation
// runs; the bounded counter ttl alone does not repair that drift. Drift affects
// approximate balance readers only. Admission uses locked database credit and
// durable reservations instead of granting authority to the cache.
//
// The reserved bytes for a balance is the sum of its escrow rows whose contract
// is still open. `transfer_contract.outcome` is claimed atomically in the
// settle transaction (`claimContractOutcomeInTx`), so `outcome IS NULL` is the
// reliable signal that a reservation is live -- unlike `transfer_escrow.settled`,
// which is itself set in a best-effort post and can leak. A disputed contract
// (`outcome` still null, generated `open` false) still holds its reservation, so
// it is matched by `outcome IS NULL` and would be missed by `open`.
//
// Each bounded PostgreSQL page reads reservations and their durable revisions
// in one statement snapshot. Redis accepts only the same or a newer revision.
// Create, settle and quarantine posts use this same idempotent publisher: a
// delayed post or stale page cannot undo a newer mirror, and a missed post is
// repaired without adding or subtracting a reservation twice.
//
// Drift is the signed difference (previous counter minus reconciled value)
// summed per network. Positive drift means the counter was over-reserved -- the
// direction that starves the available balance and produces spurious
// "Insufficient balance". Only networks with nonzero net drift are returned.
func ReconcileNetEscrow(ctx context.Context, apply bool) (driftByNetworkId map[server.Id]ByteCount, balanceCount int) {
	return reconcileNetEscrow(ctx, server.NowUtc(), apply, false, true, newNetEscrowReconcileRound())
}

// ReconcileCachedNetEscrow repairs scheduled mirror drift using a durable
// snapshot only when its revision matches the same-statement source revision.
// Revision triggers invalidate legacy changes; misses retain exact census
// while their live legacy history fits its bound, and are otherwise deferred
// (see netEscrowReconcileCandidateLimit) without a publication or drift.
// Fleet repair never writes the cache. Operators use ReconcileNetEscrow for an independent
// exact audit, including detection of a corrupted same-revision cache entry.
//
// A scheduled pass checks the current balances only, so its work follows them
// and not every balance that ever ended. Only a balance that is active and
// inside its window is read through its counter: the available balance
// (applyActiveTransferEscrow) and the admission of a contract
// (escrowTransferBalanceSql, redisGrantSelectedCurrent) select no other. The
// counter of an ended balance therefore changes no answer and no admission, its
// contracts' settlements publish it from PostgreSQL, and it expires
// netEscrowEndTimeSlack after the balance's end. A balance becomes current again
// when a refund or a clawback is reversed and its end is put back; the next round
// checks it then, so a counter that was wrong while the balance was ended stays
// wrong until that round reaches it.
//
// This is one whole round. The scheduled task checks the same balances over as
// many runs as it needs (ReconcileCachedNetEscrowAfter).
func ReconcileCachedNetEscrow(ctx context.Context) (driftByNetworkId map[server.Id]ByteCount, balanceCount int) {
	return reconcileNetEscrow(ctx, server.NowUtc(), true, true, false, newNetEscrowReconcileRound())
}

// Large enough that a sweep of mostly-empty balances takes few round trips,
// and still a bounded Redis/SQL payload.
const netEscrowReconcilePageBalanceCount = 10000

// The callers retain page-local authority and the same Redis revision fence.
// Only scheduled repair may reuse the durable snapshot cache. With noncurrent,
// the balances that are not current at now and still own open escrow are
// checked after the current ones. run bounds the current balances' part.
func reconcileNetEscrow(ctx context.Context, now time.Time, apply, useCache, noncurrent bool, run *netEscrowReconcileRun) (driftByNetworkId map[server.Id]ByteCount, balanceCount int) {
	driftByNetworkId = map[server.Id]ByteCount{}

	// visit every active balance -- the same set `createTransferEscrowInTx`
	// reads -- paginated by balance_id (the primary key) so the scan is bounded.
	batchSize := run.pageBalanceCount
	type balanceRow struct {
		balanceId server.Id
		networkId server.Id
	}
	cursor := run.after
	deferredCount := 0
	for {
		rows := []balanceRow{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
                    SELECT balance_id, network_id
                    FROM transfer_balance
                    WHERE
                        active = true AND
                        start_time <= $1 AND $1 < end_time AND
                        balance_id > $2
                    ORDER BY balance_id
                    LIMIT $3
                `,
				now,
				cursor,
				batchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row balanceRow
					server.Raise(result.Scan(&row.balanceId, &row.networkId))
					rows = append(rows, row)
				}
			})
		})
		if len(rows) == 0 {
			break
		}
		balanceIds := make([]server.Id, len(rows))
		for i, row := range rows {
			balanceIds[i] = row.balanceId
		}
		// Read reservations immediately before correcting this page. A durable
		// cached amount is exact only at the revision read in the same statement;
		// stale or missing amounts retain the per-balance history fallback. Never
		// move this above pagination and recreate a stale global snapshot.
		pending, deferred := readReconcileNetEscrowSnapshots(ctx, balanceIds, useCache)
		reconciled := withoutNetEscrowBalances(balanceIds, deferred)
		drift := reconcileNetEscrowBatch(ctx, pending, reconciled, apply)
		for _, row := range rows {
			driftByNetworkId[row.networkId] += drift[row.balanceId]
		}
		balanceCount += len(reconciled)
		deferredCount += len(deferred)
		cursor = rows[len(rows)-1].balanceId
		if len(rows) < batchSize || run.endAt(cursor) {
			break
		}
	}

	// A balance stops being available at end_time, but its contracts are closed
	// only after a grace period and can remain open longer when the close worker
	// is backlogged. The operator's check covers those live reservations too, so
	// that it reports every counter that differs from PostgreSQL. No settlement
	// depends on it: each publishes an absolute amount at its own revision, so a
	// lost create mirror cannot drive the counter negative.
	//
	// Check non-current balances in bounded primary-key pages. Every candidate
	// advances the cursor, including pages with no live escrow. An existence
	// check stops at the first live witness instead of grouping every unsettled
	// row; zero-byte and Redis-owned witnesses still allow stale legacy mirrors
	// to be cleared without changing their separate reservation owner.
	cursor = server.Id{}
	for noncurrent {
		rows := []balanceRow{}
		candidateCount := 0
		nextCursor := cursor
		server.Tx(ctx, func(tx server.PgTx) {
			// A transaction retry must restart from the same input cursor and
			// discard any rows returned by its previous attempt.
			pageRows := []balanceRow{}
			pageCount := 0
			pageCursor := cursor
			configureNetEscrowReservationPageTimeout(ctx, tx, netEscrowReservationPageStatementTimeout)
			result, err := tx.Query(
				ctx,
				netEscrowNoncurrentOpenBalancePageSQL,
				now,
				cursor,
				batchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row balanceRow
					var hasOpenEscrow bool
					server.Raise(result.Scan(&row.balanceId, &row.networkId, &hasOpenEscrow))
					pageCount++
					pageCursor = row.balanceId
					if hasOpenEscrow {
						pageRows = append(pageRows, row)
					}
				}
			})
			rows, candidateCount, nextCursor = pageRows, pageCount, pageCursor
		}, server.TxReadCommitted, pgx.ReadOnly)
		cursor = nextCursor
		if len(rows) == 0 {
			if candidateCount < batchSize {
				break
			}
			continue
		}
		balanceIds := make([]server.Id, len(rows))
		for i, row := range rows {
			balanceIds[i] = row.balanceId
		}
		pending, deferred := readReconcileNetEscrowSnapshots(ctx, balanceIds, useCache)
		reconciled := withoutNetEscrowBalances(balanceIds, deferred)
		drift := reconcileNetEscrowBatch(ctx, pending, reconciled, apply)
		for _, row := range rows {
			driftByNetworkId[row.networkId] += drift[row.balanceId]
		}
		balanceCount += len(reconciled)
		deferredCount += len(deferred)
		if candidateCount < batchSize {
			break
		}
	}
	if 0 < deferredCount {
		glog.Infof("[sm]reconcile net escrow deferred %d balances over the %d-row live legacy census bound\n",
			deferredCount, netEscrowReconcileCandidateLimit)
	}

	for networkId, drift := range driftByNetworkId {
		if drift == 0 {
			delete(driftByNetworkId, networkId)
		}
	}

	return
}

// A live zero-byte or Redis-owned row remains a cleanup witness for a stale
// legacy mirror. Preserve that lifecycle set, but stop at the first live row
// rather than aggregating all unsettled history. The escrow and contract
// boundaries prevent stale statistics from replacing either key lookup with
// a scan of unrelated history. Disputes hold their reservation until outcome
// is non-NULL, even though their generated open flag is false.
const netEscrowOpenBalanceWitnessSQL = `
    EXISTS (
        SELECT 1
        FROM (
            SELECT contract_id
            FROM transfer_escrow
            WHERE transfer_escrow.balance_id = transfer_balance.balance_id AND
                transfer_escrow.settled = false
            OFFSET 0
        ) AS selected_escrow
        INNER JOIN LATERAL (
            SELECT outcome FROM transfer_contract
            WHERE contract_id = selected_escrow.contract_id
            OFFSET 0
        ) AS transfer_contract ON transfer_contract.outcome IS NULL
    )
`

// Page candidate balances before testing their witnesses. LIMIT after a
// GROUP BY bounded output only: discovery could still join millions of native
// or zero-byte rows for a single balance before returning the first page.
// Returning the witness flag also lets an empty candidate page advance the
// caller's cursor without reconciling balances that have no live reservation.
const netEscrowNoncurrentOpenBalancePageSQL = `
    SELECT transfer_balance.balance_id, transfer_balance.network_id,
        ` + netEscrowOpenBalanceWitnessSQL + ` AS has_open_escrow
    FROM (
        SELECT balance_id, network_id
        FROM transfer_balance
        WHERE
            NOT (
                transfer_balance.active = true AND
                transfer_balance.start_time <= $1 AND $1 < transfer_balance.end_time
            ) AND
            transfer_balance.balance_id > $2
        ORDER BY transfer_balance.balance_id
        LIMIT $3
    ) AS transfer_balance
    ORDER BY transfer_balance.balance_id
`

// ReconcileNetEscrowForNetwork reconciles the redis net escrow counters for one
// network's current balances plus any non-current balance that still owns open
// escrow. See [ReconcileNetEscrow]; this is the targeted form used to
// immediately clear (or, with apply false, just measure) drift on a single
// affected network. The returned drift is the signed total over the network's
// balances (previous counters minus reconciled values).
func ReconcileNetEscrowForNetwork(ctx context.Context, networkId server.Id, apply bool) (driftByteCount ByteCount, balanceCount int) {
	now := server.NowUtc()

	balanceIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT balance_id
                FROM transfer_balance
                WHERE
                    network_id = $1 AND
                    active = true AND
                    start_time <= $2 AND $2 < end_time
            `,
			networkId,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var balanceId server.Id
				server.Raise(result.Scan(&balanceId))
				balanceIds = append(balanceIds, balanceId)
			}
		})
	})
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT transfer_balance.balance_id
                FROM transfer_balance
                WHERE
                    transfer_balance.network_id = $1 AND
                    NOT (
                        transfer_balance.active = true AND
                        transfer_balance.start_time <= $2 AND $2 < transfer_balance.end_time
                    ) AND `+netEscrowOpenBalanceWitnessSQL+`
                ORDER BY transfer_balance.balance_id
            `,
			networkId,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var balanceId server.Id
				server.Raise(result.Scan(&balanceId))
				balanceIds = append(balanceIds, balanceId)
			}
		})
	})
	if len(balanceIds) == 0 {
		return
	}

	const batchSize = 10000
	for start := 0; start < len(balanceIds); start += batchSize {
		end := min(start+batchSize, len(balanceIds))
		batch := balanceIds[start:end]
		pending := openEscrowReservedForBalances(ctx, batch)
		drift := reconcileNetEscrowBatch(ctx, pending, batch, apply)
		for _, d := range drift {
			driftByteCount += d
		}
	}
	return driftByteCount, len(balanceIds)
}

// openEscrowReservedForBalances returns the current reserved (open-contract)
// escrow bytes for exactly one bounded balance page. The partial unsettled
// balance index is a required part of this algorithm.
//
// Keep the requested balances as the outer relation and OFFSET 0 as an
// optimization boundary. On the billion-row production table PostgreSQL 18.4
// estimates a 10,000-value ANY predicate broadly enough to choose a parallel
// sequential scan of all transfer_escrow history for every page, even though
// most active balances have no historical escrow rows. The lateral lookup
// makes the intended bound structural: each requested balance gets one range
// scan of transfer_escrow_unsettled_balance_contract, and no page can become a
// whole transfer_escrow scan merely because statistics or table size change.
//
// outcome IS NULL remains the authoritative live-reservation predicate.
// settled is changed only after claimContractOutcomeInTx commits a non-NULL
// outcome, so an open contract's escrow is necessarily unsettled. The reverse
// is intentionally not assumed: the best-effort settled post can be missed and
// leave closed escrow rows unsettled. `settled = false` is therefore a safe
// partial-index prefilter only while the outcome join remains in this query.
// Zero-byte anchors cannot affect SUM. Reject them inside the same boundary
// before spending a contract lookup on every retained control connection.
// Keep the contract lookup inside its own key boundary too. False-zero
// outcome-index statistics can otherwise turn that join into repeated scans
// of unrelated unresolved contracts while an admission holds its grant locks.
// Apply outcome outside this boundary so it cannot replace the exact lookup
// with a global partial-index scan; disputed unresolved contracts still count.
// Fence the two metadata lookups as well: stale estimates can otherwise turn
// even a late ten-balance page into full balance and revision table scans.
const netEscrowReservationPageSQL = `
    SELECT requested_balance.balance_id,
        COALESCE(revision.revision, 0),
        CASE WHEN balance.balance_id IS NULL THEN 0 ELSE reserved.byte_count END,
        balance.end_time
    FROM unnest($1::uuid[]) AS requested_balance(balance_id)
    LEFT JOIN LATERAL (
        SELECT revision
        FROM transfer_balance_net_escrow_revision
        WHERE balance_id = requested_balance.balance_id
        OFFSET 0
    ) AS revision ON true
    LEFT JOIN LATERAL (
        SELECT balance_id, end_time
        FROM transfer_balance
        WHERE balance_id = requested_balance.balance_id
        OFFSET 0
    ) AS balance ON true
    CROSS JOIN LATERAL (
        SELECT COALESCE(SUM(selected_escrow.balance_byte_count), 0) AS byte_count
        FROM (
            SELECT transfer_escrow.contract_id, transfer_escrow.balance_byte_count
            FROM transfer_escrow
            WHERE transfer_escrow.balance_id = requested_balance.balance_id AND
                transfer_escrow.settled = false AND
                transfer_escrow.balance_byte_count <> 0 AND NOT transfer_escrow.redis_reserved
            OFFSET 0
        ) AS selected_escrow
        INNER JOIN LATERAL (
            SELECT outcome FROM transfer_contract
            WHERE contract_id = selected_escrow.contract_id
            OFFSET 0
        ) AS transfer_contract ON transfer_contract.outcome IS NULL
    ) AS reserved
`

// The healthy bounded-lateral page completes below one second, and the prior
// degraded implementation averaged about seven seconds. Two minutes leaves a
// wide load margin while remaining far inside the task's 30-minute client-side
// deadline and the monitor's overrun boundary. PostgreSQL must own this fence:
// a dead taskworker cannot send a context cancellation for detached work.
const netEscrowReservationPageStatementTimeout = 2 * time.Minute

// Captures the one transaction-local configuration operation used by the
// production PgTx and deterministic recorder.
type netEscrowReservationPageConfigurer interface {
	Exec(context.Context, string, ...any) (server.PgTag, error)
}

// Applies the server-side fence only to the transaction containing one page;
// generic-plan JIT compilation can dominate this bounded census. Keep both
// settings local so pooled sessions retain their configured timeout and JIT.
func configureNetEscrowReservationPageTimeout(
	ctx context.Context,
	tx netEscrowReservationPageConfigurer,
	timeout time.Duration,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT set_config('statement_timeout', $1, true), set_config('jit', 'off', true)`,
		strconv.FormatInt(timeout.Milliseconds(), 10)+"ms",
	))
}

func openEscrowReservedForBalances(ctx context.Context, balanceIds []server.Id) map[server.Id]netEscrowSnapshot {
	pending := map[server.Id]netEscrowSnapshot{}
	if len(balanceIds) == 0 {
		return pending
	}
	server.Tx(ctx, func(tx server.PgTx) {
		configureNetEscrowReservationPageTimeout(ctx, tx, netEscrowReservationPageStatementTimeout)
		pending = readNetEscrowSnapshots(ctx, tx, balanceIds)
	}, server.TxReadCommitted, pgx.ReadOnly)
	return pending
}

// Reuses the bounded reservation census inside the caller's transaction. For
// admission this statement must follow the balance locks, so read committed
// observes reservations committed by a creator that held those locks first.
func readNetEscrowSnapshots(ctx context.Context, query server.PgCanQuery, balanceIds []server.Id) map[server.Id]netEscrowSnapshot {
	pending := map[server.Id]netEscrowSnapshot{}
	if len(balanceIds) == 0 {
		return pending
	}
	result, err := query.Query(ctx, netEscrowReservationPageSQL, balanceIds)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			var snapshot netEscrowSnapshot
			server.Raise(result.Scan(&balanceId, &snapshot.revision, &snapshot.reserved, &snapshot.endTime))
			if snapshot.revision < 0 || snapshot.reserved < 0 {
				server.Raise(fmt.Errorf("invalid net escrow snapshot for balance %s", balanceId))
			}
			pending[balanceId] = snapshot
		}
	})
	return pending
}

// AddTransferBalanceInTx adds a balance, taking the Pro entitlement from
// transferBalance.Pro.
//
// Pro is set EXPLICITLY here rather than left to the column default (which is true,
// so that the migration keeps existing subscribers Pro). Relying on the default would
// mean any new caller silently grants Pro -- which is exactly how a data-only
// purchase could end up upgrading a network for free. Callers must say what they mean:
// subscription activation sets Pro: true, and data purchases leave it false.
func AddTransferBalanceInTx(ctx context.Context, tx server.PgTx, transferBalance *TransferBalance) {
	balanceId := server.NewId()

	server.RaisePgResult(tx.Exec(
		ctx,
		`
                INSERT INTO transfer_balance (
                    balance_id,
                    network_id,
                    start_time,
                    end_time,
                    start_balance_byte_count,
                    balance_byte_count,
                    net_revenue_nano_cents,
                    purchase_token,
                    subsidy_net_revenue_nano_cents,
                    pro
                )
                VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
            `,
		balanceId,
		transferBalance.NetworkId,
		transferBalance.StartTime,
		transferBalance.EndTime,
		transferBalance.StartBalanceByteCount,
		transferBalance.BalanceByteCount,
		transferBalance.NetRevenue,
		transferBalance.PurchaseToken,
		transferBalance.SubsidyNetRevenue,
		transferBalance.Pro,
	))

	transferBalance.BalanceId = balanceId
	if transferBalance.Pro {
		// paid again in its window: a downgrade's grace ends in this transaction
		endPaidNetworkDowngradeGraceInTx(ctx, tx, transferBalance.NetworkId)
	}
}

func AddTransferBalance(ctx context.Context, transferBalance *TransferBalance) {
	server.Tx(ctx, func(tx server.PgTx) {
		AddTransferBalanceInTx(ctx, tx, transferBalance)
	})

	if transferBalance.Pro {
		// The balance is committed, so refresh the entitlement cache HERE rather than
		// making every caller remember to. A Pro balance that does not read as Pro
		// until the cache expires is exactly the flaky upgrade we are avoiding: the
		// "false" cached before the purchase would keep being served, leaving a user
		// who just paid on the free plan for up to ProCacheTtl.
		//
		// Callers that add a Pro balance inside their OWN tx (AddTransferBalanceInTx,
		// AddProTransferBalanceInTx) must do this themselves once it commits.
		UpdateProNetwork(ctx, transferBalance.NetworkId)
	}
}

// TODO GetLastTransferData returns the transfer data with
// 1. the given purhase record
// 2. that starte before and ends after sub.ExpiryTime
// TODO with the max end time
// TODO if none, return err
func GetOverlappingTransferBalance(ctx context.Context, purchaseToken string, expiryTime time.Time) (balanceId server.Id, returnErr error) {
	return GetOverlappingTransferBalanceInConn(nil, ctx, purchaseToken, expiryTime)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetOverlappingTransferBalanceInConn(connOwner server.PgConn, ctx context.Context, purchaseToken string, expiryTime time.Time) (balanceId server.Id, returnErr error) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		balanceId, returnErr = getOverlappingTransferBalance(conn, ctx, purchaseToken, expiryTime)
	})

	return
}

// GetOverlappingTransferBalanceInTx is the in-tx variant, for callers that gate a
// credit on the check and need the check and the credit in ONE transaction (the
// Play renewal path re-checks under an advisory lock before crediting).
func GetOverlappingTransferBalanceInTx(tx server.PgTx, ctx context.Context, purchaseToken string, expiryTime time.Time) (balanceId server.Id, returnErr error) {
	return getOverlappingTransferBalance(tx, ctx, purchaseToken, expiryTime)
}

// overlappingBalanceQuerier is the intersection of PgConn and PgTx this query
// needs, so the Db and InTx variants can share one implementation.
type overlappingBalanceQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// A credit for the expiry, from any balance of the purchase token that covers it.
// A grace period's hold (HasPlayGraceHoldInTx) covers an expiry without having
// credited it: the charge that recovers the subscription can land an expiry
// inside the hold's window, and it is owed its credit. The window a purchase moved
// with (RehomePlayPurchaseEntitlementInTx) records no revenue either, but its paid
// end says that its period was credited.
func getOverlappingTransferBalance(conn overlappingBalanceQuerier, ctx context.Context, purchaseToken string, expiryTime time.Time) (balanceId server.Id, returnErr error) {
	result, err := conn.Query(
		ctx,
		`
                SELECT
                    balance_id
                FROM transfer_balance balance
                WHERE
                    balance.purchase_token = $1 AND
                    $2 < balance.end_time AND
                    balance.start_time <= $2 AND
                    NOT (
                        balance.start_balance_byte_count = 0 AND
                        EXISTS (
                            SELECT 1
                            FROM subscription_renewal renewal
                            WHERE
                                renewal.network_id = balance.network_id AND
                                renewal.purchase_token = balance.purchase_token AND
                                renewal.start_time = balance.start_time AND
                                renewal.end_time = balance.end_time AND
                                renewal.net_revenue_nano_cents = 0 AND
                                renewal.paid_end_time IS NULL
                        )
                    )
                ORDER BY balance.end_time DESC
                LIMIT 1
            `,
		purchaseToken,
		expiryTime,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&balanceId))
		} else {
			returnErr = errors.New("Overlapping transfer balance not found.")
		}
	})

	return
}

// Whether the network already holds Pro for this exact window with a billing
// grace period's zero-byte marker (controller appleHoldGraceEntitlementInTx).
// App Store balances carry no purchase token, so the network and the window
// name it.
func HasAppleGraceHoldInTx(tx server.PgTx, ctx context.Context, networkId server.Id, startTime time.Time, endTime time.Time) (held bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT 1
		FROM transfer_balance
		WHERE
			network_id = $1 AND
			start_time = $2 AND
			end_time = $3 AND
			pro AND
			start_balance_byte_count = 0
		LIMIT 1
		`,
		networkId,
		startTime,
		endTime,
	)
	server.WithPgResult(result, err, func() {
		held = result.Next()
	})
	return
}

// Whether the purchase already holds Pro for this exact window with a grace period's zero-byte marker
// (controller playHoldGraceEntitlementInTx).
func HasPlayGraceHoldInTx(tx server.PgTx, ctx context.Context, purchaseToken string, startTime time.Time, endTime time.Time) (held bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT 1
		FROM transfer_balance
		WHERE
			purchase_token = $1 AND
			start_time = $2 AND
			end_time = $3 AND
			pro AND
			start_balance_byte_count = 0
		LIMIT 1
		`,
		purchaseToken,
		startTime,
		endTime,
	)
	server.WithPgResult(result, err, func() {
		held = result.Next()
	})
	return
}

// The end of the network's Play purchase's hold that is open at now, the latest
// when there are several, locked for the caller's tx: a renewal row of the
// purchase's window with no revenue and no paid end (controller
// playHoldEntitlementLockedInTx). open is false when no hold is open. A hold
// that ended is history and is never extended.
func GetOpenPlayHoldEndTimeInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
	startTime time.Time,
	now time.Time,
) (endTime time.Time, open bool) {
	result, err := tx.Query(
		ctx,
		`
		/* play-open-hold */
		SELECT end_time
		FROM subscription_renewal
		WHERE
			network_id = $1 AND
			subscription_type = $2 AND
			market = $3 AND
			purchase_token = $4 AND
			start_time = $5 AND
			net_revenue_nano_cents = 0 AND
			paid_end_time IS NULL AND
			$6 < end_time
		ORDER BY end_time DESC
		LIMIT 1
		FOR UPDATE
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketGoogle,
		purchaseToken,
		startTime,
		now,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&endTime))
			open = true
		}
	})
	return
}

// Moves the network's Play purchase's hold that ends at endTime, and the
// zero-byte Pro marker of the same window, to end at newEndTime, in the
// caller's tx under the purchase's lock. A window keeps one hold row however
// often Play moves the expiry: a row per move put several open rows on one
// window, and ending the purchase moved them all to the same end, which the
// renewal key refuses. The marker carries no bytes and no revenue, so no
// escrow, debit or settlement writer holds it, and it moves without balance
// ownership, as a new hold's marker is written without it. extended is false
// when no hold row moved, or a row of the window already ends at newEndTime, or
// the hold had no marker to move.
func ExtendPlayHoldInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
	startTime time.Time,
	endTime time.Time,
	newEndTime time.Time,
) (extended bool) {
	renewalTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		/* play-hold-extend */
		UPDATE subscription_renewal AS renewal
		SET end_time = $7
		WHERE
			renewal.network_id = $1 AND
			renewal.subscription_type = $2 AND
			renewal.market = $3 AND
			renewal.purchase_token = $4 AND
			renewal.start_time = $5 AND
			renewal.end_time = $6 AND
			renewal.net_revenue_nano_cents = 0 AND
			renewal.paid_end_time IS NULL AND
			NOT EXISTS (
				SELECT 1
				FROM subscription_renewal AS other
				WHERE
					other.network_id = $1 AND
					other.subscription_type = $2 AND
					other.end_time = $7 AND
					other.start_time = $5 AND
					other.market = $3
			)
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketGoogle,
		purchaseToken,
		startTime,
		endTime,
		newEndTime,
	))
	if renewalTag.RowsAffected() == 0 {
		return false
	}
	markerTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		/* play-hold-marker-extend */
		UPDATE transfer_balance
		SET end_time = $5
		WHERE
			network_id = $1 AND
			purchase_token = $2 AND
			start_time = $3 AND
			end_time = $4 AND
			pro AND
			start_balance_byte_count = 0 AND
			net_revenue_nano_cents = 0 AND
			subsidy_net_revenue_nano_cents = 0
		`,
		networkId,
		purchaseToken,
		startTime,
		endTime,
		newEndTime,
	))
	return 0 < markerTag.RowsAffected()
}

// How many of a Play purchase's latest credited windows
// GetPlayPurchaseCreditEndTimesInTx reads: decades of monthly renewals, each
// with a day Play added before it.
const playPurchaseCreditEndTimesLimit = 1000

// GetPlayPurchaseCreditEndTimesInTx is the end of each Pro window the
// network's Play purchase was credited, oldest first, up to the latest
// playPurchaseCreditEndTimesLimit. The Play credit gate reads it before the
// next credit is added, to tell a newly charged window from one Play only
// moved, which grants nothing (controller playCreditWindowInTx).
//
// It reads the purchase's subscription_renewal rows, which nothing prunes.
// Its transfer_balance rows are no history: RemoveCompletedContracts deletes
// a balance 7 days after it ends, so a trial converting after an account hold
// or a renewal after a week of Play's pending days would be measured from a
// partial history. A hold records no revenue and is left out: a grace
// period's, or a day Play added while a charge was pending. So is a row an end
// path cut (a refund, a revocation, a terminal poll): it no longer holds the
// window it was credited for, and a later credit of that window is owed
// again. A credit since paid_end_time ends a day past it; a cut row ends
// sooner. An older row has no paid end, and one cut within a day of its start
// ends before its start plus the day. A data plan's credit writes no renewal
// row, so it has no history here (GetPlayPurchaseDataCreditEndTimesInTx).
func GetPlayPurchaseCreditEndTimesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, purchaseToken string) []time.Time {
	endTimes := []time.Time{}
	if purchaseToken == "" {
		return endTimes
	}
	result, err := tx.Query(
		ctx,
		`
		/* play-purchase-credit-end-times */
		SELECT end_time
		FROM subscription_renewal
		WHERE
			network_id = $1 AND
			subscription_type = $2 AND
			market = $3 AND
			purchase_token = $4 AND
			0 < net_revenue_nano_cents AND
			CASE
				WHEN paid_end_time IS NULL THEN start_time + $6::interval < end_time
				ELSE paid_end_time + $6::interval <= end_time
			END
		ORDER BY end_time DESC
		LIMIT $5
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketGoogle,
		purchaseToken,
		playPurchaseCreditEndTimesLimit,
		playCreditGraceInterval(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var endTime time.Time
			server.Raise(result.Scan(&endTime))
			endTimes = append(endTimes, endTime.UTC())
		}
	})
	slices.Reverse(endTimes)
	return endTimes
}

// The day a Play credit's window runs past the store's expiry
// (controller.SubscriptionGracePeriod), as a SQL interval.
func playCreditGraceInterval() string {
	return fmt.Sprintf("%d seconds", int64(legacyRenewalStoreGrace/time.Second))
}

// GetPlayPurchaseDataCreditEndTimesInTx is the end of each window the
// network's Play purchase of a data plan was credited, oldest first, up to the
// latest playPurchaseCreditEndTimesLimit: the data balances the purchase
// carries. A data plan writes no renewal row, so these are its only history,
// and RemoveCompletedContracts deletes each 7 days after it ends. That still
// holds the window before a day Play adds while a renewal's charge is
// pending, which ends a day past that window's expiry, so the credit gate can
// tell the day from the charge that follows it (controller
// playCreditWindowInTx); a purchase whose balances are all gone reads as
// new, and its next window is credited. A balance an end path cut within a
// day of its start holds no window and is left out, as in
// GetPlayPurchaseCreditEndTimesInTx.
func GetPlayPurchaseDataCreditEndTimesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, purchaseToken string) []time.Time {
	endTimes := []time.Time{}
	if purchaseToken == "" {
		return endTimes
	}
	result, err := tx.Query(
		ctx,
		`
		/* play-purchase-data-credit-end-times */
		SELECT end_time
		FROM transfer_balance
		WHERE
			network_id = $1 AND
			purchase_token = $2 AND
			NOT pro AND
			0 < start_balance_byte_count AND
			start_time + $4::interval < end_time
		ORDER BY end_time DESC
		LIMIT $3
		`,
		networkId,
		purchaseToken,
		playPurchaseCreditEndTimesLimit,
		playCreditGraceInterval(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var endTime time.Time
			server.Raise(result.Scan(&endTime))
			endTimes = append(endTimes, endTime.UTC())
		}
	})
	slices.Reverse(endTimes)
	return endTimes
}

func AddBasicTransferBalanceInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	transferBalance ByteCount,
	startTime time.Time,
	endTime time.Time,
) (returnErr error) {
	balanceId := server.NewId()

	// pro = false: an unpaid, data-only balance. It must never confer Pro -- see
	// pro_model.go. It records no grant kind, so it is for balances that are not a
	// recurring grant (prober credit, fixtures); the daily free grant and referral
	// bonuses use AddGrantTransferBalanceInTx.
	_, err := tx.Exec(
		ctx,
		`
                INSERT INTO transfer_balance (
                    balance_id,
                    network_id,
                    start_time,
                    end_time,
                    start_balance_byte_count,
                    net_revenue_nano_cents,
                    balance_byte_count,
                    pro
                )
                VALUES ($1, $2, $3, $4, $5, $6, $5, false)
            `,
		balanceId,
		networkId,
		startTime,
		endTime,
		transferBalance,
		NanoCents(0),
	)
	// a failed insert aborts the caller's transaction, so it raises rather
	// than leave the caller to commit a rollback
	server.Raise(err)
	return
}

// add balance to a network at no cost
// AddProTransferBalanceInTx grants one network a Pro balance for the window. The
// balance carries pro = true, which is what confers the Pro entitlement -- see
// pro_model.go. The caller must refresh the Pro cache (UpdateProNetwork) once the
// tx commits, so the upgrade is visible immediately.
//
// It records no grant kind: it is for a Pro balance bought for its own window
// (x402's month, which carries its own data and is not a Pro grant cycle). The
// cycle grants (GrantProCycleInTx) record kind pro.
func AddProTransferBalanceInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	transferBalance ByteCount,
	startTime time.Time,
	endTime time.Time,
) (returnErr error) {
	balanceId := server.NewId()

	_, err := tx.Exec(
		ctx,
		`
                INSERT INTO transfer_balance (
                    balance_id,
                    network_id,
                    start_time,
                    end_time,
                    start_balance_byte_count,
                    net_revenue_nano_cents,
                    balance_byte_count,
                    pro
                )
                VALUES ($1, $2, $3, $4, $5, $6, $5, true)
            `,
		balanceId,
		networkId,
		startTime,
		endTime,
		transferBalance,
		NanoCents(0),
	)
	// a failed insert aborts the caller's transaction, so it raises rather
	// than leave the caller to commit a rollback
	server.Raise(err)
	// paid again in its window: a downgrade's grace ends in this transaction
	endPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
	return
}

func AddBasicTransferBalance(
	ctx context.Context,
	networkId server.Id,
	transferBalance ByteCount,
	startTime time.Time,
	endTime time.Time,
) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = AddBasicTransferBalanceInTx(
			tx,
			ctx,
			networkId,
			transferBalance,
			startTime,
			endTime,
		)
	})

	return
}

// this finds networks with no entries in transfer_balance
// this is potentially different than networks with zero transfer balance.
// A lag.dev guest has none and is never given one (lag.dev/PLAN.md A1).
func FindNetworksWithoutTransferBalance(ctx context.Context) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    network.network_id
                FROM network
                WHERE NOT EXISTS (
                    SELECT 1 FROM transfer_balance
                    WHERE transfer_balance.network_id = network.network_id
                ) AND NOT EXISTS (
                    SELECT 1 FROM lag_guest
                    WHERE lag_guest.network_id = network.network_id
                )
            `,
		)

		networkIds = []server.Id{}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

type ContractOutcome = string

const (
	ContractOutcomeSettled                      ContractOutcome = "settled"
	ContractOutcomeDisputeResolvedToSource      ContractOutcome = "dispute_resolved_to_source"
	ContractOutcomeDisputeResolvedToDestination ContractOutcome = "dispute_resolved_to_destination"
)

// errContractAlreadySettled distinguishes a benign duplicate close from
// malformed settlement and conflicting terminal outcomes. The expiry sweep
// can select an open contract immediately before a live close settles it; that
// race is successful convergence once the sweep verifies the terminal row and
// removes the stale stream entry.
var errContractAlreadySettled = errors.New("Contract already closed with outcome settled")

// Identity, not diagnostic text, authorizes the bounded disputed-row retry.
var errContractInsufficientEscrow = errors.New("Escrow does not have enough value to pay out the full amount.")

// A fresh existing row was read after the attempt; no stream cleanup ran.
type forceCloseNonfinalError struct {
	disputed bool
}

// Preserve the existing diagnostic while keeping verifier authority private.
func (self *forceCloseNonfinalError) Error() string {
	return "contract remained non-final after force-close attempt"
}

// Terminal settlement of a newly created dispute rejected only its escrow
// guard, then one fresh read verified that the row remained disputed/nonfinal.
type forceCloseDisputeRejectionError struct {
	cause error
}

// Retain the settlement failure and its independent verification together.
func (self *forceCloseDisputeRejectionError) Error() string { return self.cause.Error() }

// Do not hide either cause from the batch or task's ordinary error inspection.
func (self *forceCloseDisputeRejectionError) Unwrap() error { return self.cause }

// The bounded batch completed with only verified accounting rejections: either
// a still-reserved dispute or a refused close's fallback verified terminal.
// This is still a failure; full causes and unresolved reservations remain.
type ForceCloseAccountingError struct {
	cause                               error
	verifiedCloseCount                  int64
	accountingRejectionCount            int64
	quarantinedAccountingRejectionCount int64
}

// Keep the durable error text unchanged.
func (self *ForceCloseAccountingError) Error() string { return self.cause.Error() }

// Preserve every original failure for ordinary error inspection.
func (self *ForceCloseAccountingError) Unwrap() error { return self.cause }

// Counts fresh terminal verification followed by successful stream cleanup,
// including the separately reported subset closed by the fallback.
func (self *ForceCloseAccountingError) VerifiedCloseCount() int64 { return self.verifiedCloseCount }

// Counts still-reserved disputed rows, never successful closes.
func (self *ForceCloseAccountingError) AccountingRejectionCount() int64 {
	return self.accountingRejectionCount
}

// Subset of verified closes that retained a rejected report and paid nothing;
// terminal progress is not authority to report successful financial settlement.
func (self *ForceCloseAccountingError) QuarantinedAccountingRejectionCount() int64 {
	return self.quarantinedAccountingRejectionCount
}

// Only a complete, bounded single-cause chain preserves sentinel authority.
// Truncated, cyclic, nil, and multi-error graphs cannot authorize an outcome.
func isOnlyContractError(err error, expected error) bool {
	causes := server.InspectErrorCauses(err)
	if !causes.Complete || causes.NilBranches != 0 {
		return false
	}
	for _, cause := range causes.Nodes {
		if _, multiple := cause.Err.(interface{ Unwrap() []error }); multiple {
			return false
		}
		if cause.Leaf {
			return cause.Err == expected
		}
	}
	return false
}

// Only the exact settled duplicate can skip malformed-contract quarantine.
func isOnlyContractAlreadySettled(err error) bool {
	return isOnlyContractError(err, errContractAlreadySettled)
}

// Every phase must be accounted for separately, not found somewhere in a join.
func isForceCloseAccountingRejection(closeErr error, quarantineErr error, cleanupErr error) bool {
	if quarantineErr != nil {
		return false
	}
	if closeErr == nil {
		rejection, ok := cleanupErr.(*forceCloseDisputeRejectionError)
		return ok && rejection != nil && rejection.cause != nil
	}
	if !isOnlyContractError(closeErr, errContractInsufficientEscrow) {
		return false
	}
	verification, ok := cleanupErr.(*forceCloseNonfinalError)
	return ok && verification != nil && verification.disputed
}

// Only this attempt's successful fallback claim, complete posts and fresh
// terminal/stream verification authorize progress despite the exact escrow
// guard. A concurrent terminal row alone cannot donate quarantine authority.
func isForceCloseQuarantinedAccountingRejection(closeErr error, quarantineClaimed bool, quarantineErr error, cleanupErr error) bool {
	return quarantineClaimed && quarantineErr == nil && cleanupErr == nil &&
		isOnlyContractError(closeErr, errContractInsufficientEscrow)
}

// Only the exact guard permits one post-failure read. Missing, changed, or
// unavailable state preserves ordinary failure; cancellation invalidates even
// a positive verifier result. No financial operation is retried here.
func finishForceCloseDisputeSettlement(ctx context.Context, settleErr error, verify func() error) error {
	if !isOnlyContractError(settleErr, errContractInsufficientEscrow) {
		return settleErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(settleErr, ctxErr)
	}
	verificationErr := verify()
	joined := errors.Join(settleErr, verificationErr)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(joined, ctxErr)
	}
	verification, ok := verificationErr.(*forceCloseNonfinalError)
	if ok && verification != nil && verification.disputed {
		return &forceCloseDisputeRejectionError{cause: joined}
	}
	return joined
}

func finishForceCloseContract(closeErr error, quarantine func() error, cleanup func() error) error {
	alreadySettled := isOnlyContractAlreadySettled(closeErr)
	// A busy financial/publication owner retains the original settlement. Its
	// scheduling refusal cannot authorize the malformed contract's fallback,
	// even if that owner has already released before the next branch runs.
	ownershipBusy := isOnlyContractError(closeErr, errTransferBalanceOwnershipBusy)
	if closeErr != nil && !alreadySettled && !ownershipBusy && forceCloseErrorAllowsQuarantine(closeErr) {
		closeErr = errors.Join(closeErr, quarantine())
	}

	// A live close may settle a contract after the sweep selected its open
	// snapshot. Accept only that exact terminal outcome, and only when the
	// independent final-state check and stream cleanup both succeeded.
	cleanupErr := cleanup()
	if cleanupErr == nil && alreadySettled {
		return nil
	}
	return errors.Join(closeErr, cleanupErr)
}

type ContractParty = string

const (
	ContractPartySource      ContractParty = "source"
	ContractPartyDestination ContractParty = "destination"
	ContractPartyCheckpoint  ContractParty = "checkpoint"
)

type TransferEscrow struct {
	ContractId          server.Id
	CompanionContractId *server.Id
	ExpirationTime      time.Time
	TransferByteCount   ByteCount
	Balances            []*TransferEscrowBalance
}

type TransferEscrowBalance struct {
	BalanceId        server.Id
	BalanceByteCount ByteCount
}

// ContractParticipant is one service client whose hop carries a contract's
// traffic. The payer/origin endpoint is not a participant; the opposite
// endpoint (egress) is, along with every intermediary attached to the
// contract's stream and the provider client of every extender party. Every hop
// has equal weight, so one client appears at most once whatever its roles.
type ContractParticipant struct {
	ClientId  server.Id
	NetworkId server.Id
}

// SetContractStream durably associates a contract with its Redis stream and
// records the stream's intermediary contract participants. Participants are
// keyed by stream id rather than contract id so companion contracts, which do
// not repeat the intermediary list, settle against the same participant set.
// The first network snapshot survives retries and later membership changes.
//
// The contract row is written only when it does not already carry the stream:
// a contract whose insert bound this stream (contract_stream_binding.go) is
// not written again, and a repeated association is not rewritten. Only a
// contract without a stream, or with the stream its insert bound before the
// joined stream changed, gets the stream id here.
func SetContractStream(
	ctx context.Context,
	contractId server.Id,
	streamId server.Id,
	intermediaryIds []server.Id,
) (returnErr error) {
	ctx = providerWorkSessionContext(ctx)
	defer server.EnterContractCreationStage(ctx, server.ContractStageStream)()
	// Join callers do not carry the original path. Recover it from the Redis
	// contract marking while it is present, both to populate a newly joined
	// contract and to backfill streams created before participant persistence
	// was deployed. Once recorded below, settlement no longer depends on Redis.
	if intermediaryIds == nil {
		markedStreamId, streamKey, ok := GetStream(ctx, contractId)
		if ok {
			if markedStreamId != streamId {
				return fmt.Errorf(
					"Contract Redis stream %s does not match requested stream %s: %s",
					markedStreamId.String(),
					streamId.String(),
					contractId.String(),
				)
			}
			intermediaryIds = streamKey.IntermediaryIds()
		}
	}
	intermediaryIds = slices.Clone(intermediaryIds)
	slices.SortFunc(intermediaryIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	intermediaryIds = slices.Compact(intermediaryIds)

	boundStreamId := boundContractStreamId(ctx, contractId)
	bound := boundStreamId != nil && *boundStreamId == streamId
	if bound && len(intermediaryIds) == 0 && providerWorkSessionSourceFromContext(ctx) == nil {
		// the insert wrote the stream, and there are no participants or
		// provider work to record
		return
	}

	// set by a relayed contract's bind, run after the commit (no Redis inside a transaction)
	var releaseRelayed func()
	server.Tx(ctx, func(tx server.PgTx) {
		releaseRelayed = nil
		participantNetworks := map[server.Id]server.Id{}
		if 0 < len(intermediaryIds) {
			// Retries own the retained identity even after directory removal.
			// Only a first-seen participant needs a current directory entry.
			result, err := tx.Query(
				ctx,
				`
					SELECT client_id, network_id
					FROM contract_participant
					WHERE stream_id = $1 AND client_id = ANY($2)
					UNION ALL
					SELECT client_id, network_id
					FROM network_client
					WHERE client_id = ANY($2) AND NOT EXISTS (
						SELECT 1 FROM contract_participant
						WHERE stream_id = $1 AND client_id = network_client.client_id
					)
				`,
				streamId,
				intermediaryIds,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var networkId server.Id
					server.Raise(result.Scan(&clientId, &networkId))
					participantNetworks[clientId] = networkId
				}
			})
			if len(participantNetworks) != len(intermediaryIds) {
				missingIds := []string{}
				for _, clientId := range intermediaryIds {
					if _, ok := participantNetworks[clientId]; !ok {
						missingIds = append(missingIds, clientId.String())
					}
				}
				returnErr = fmt.Errorf("Contract intermediary clients do not exist: %s", strings.Join(missingIds, ", "))
				return
			}
		}

		if !bound {
			// $3 is the stream id the insert bound, replaced when the joined
			// stream changed after the read before the creation transaction
			var payerNetworkId, companionContractId *server.Id
			var sourceNetworkId, destinationNetworkId server.Id
			var sourceId, destinationId server.Id
			var transferByteCount ByteCount
			var createTime time.Time
			changed := false
			rows, err := tx.Query(
				ctx,
				`
					UPDATE transfer_contract
					SET stream_id = $2
					WHERE
						contract_id = $1 AND
						stream_id IS DISTINCT FROM $2 AND
						(stream_id IS NULL OR stream_id = $3)
					RETURNING payer_network_id, source_network_id, destination_network_id,
						transfer_byte_count, companion_contract_id, create_time, source_id, destination_id
				`,
				contractId,
				streamId,
				boundStreamId,
			)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					changed = true
					server.Raise(rows.Scan(&payerNetworkId, &sourceNetworkId, &destinationNetworkId,
						&transferByteCount, &companionContractId, &createTime, &sourceId, &destinationId))
				}
			})
			// DESIGN.md 20.6: a relayed contract later bound to a P2P stream
			// returns all of its reservation, after the commit, and counts what
			// our relay carries of it from here on
			if changed && relayedContractCandidate(payerNetworkId, sourceNetworkId, destinationNetworkId, transferByteCount, companionContractId) {
				var hasEscrow bool
				server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transfer_escrow WHERE contract_id = $1)`, contractId).Scan(&hasEscrow))
				if !hasEscrow {
					payer, created := *payerNetworkId, createTime
					releaseRelayed = func() {
						openRelayCarried(ctx, contractId, sourceId, destinationId)
						releaseRelayedContractReservations(ctx, contractId, payer, created)
					}
				}
			}
			if !changed {
				// already associated: nothing to write
				var associated bool
				err := tx.QueryRow(
					ctx,
					`SELECT COALESCE(stream_id = $2, false) FROM transfer_contract WHERE contract_id = $1`,
					contractId,
					streamId,
				).Scan(&associated)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					server.Raise(err)
				}
				if !associated {
					returnErr = fmt.Errorf("Contract not found or already belongs to another stream: %s", contractId.String())
					return
				}
			}
		}

		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for _, clientId := range intermediaryIds {
				batch.Queue(
					`
						INSERT INTO contract_participant (
							stream_id,
							client_id,
							network_id
						)
						VALUES ($1, $2, $3)
						ON CONFLICT (stream_id, client_id) DO NOTHING
					`,
					streamId,
					clientId,
					participantNetworks[clientId],
				)
			}
		})
		providerWorkAttachStreamInTx(ctx, tx, contractId, streamId)
	})
	if releaseRelayed != nil && returnErr == nil {
		releaseRelayed()
	}

	return
}

// Writes the extender parties of a new contract (connect/EXTENDER.md J2): the
// distinct active extenders tagged on the currently connected connections of
// the source client, as party source, and those of the destination client, as
// party destination. The extender's own
// provider client and network are copied in, so settlement never joins the
// directory. Zero rows is the normal case, and a contract need not have
// carried its data over the extender -- every active extender of an endpoint
// counts, which is fuzzy per contract but averages to the right allocation.
//
// Only a tag that can be a relay is a party (owner, 2026-11-11: "Any contract
// that comes from an extender should treat the extender as a 1/n party on the
// contract", and only contracts actually relayed through an extender earn that
// share). A connection is tagged by its caller address alone (J1), so a client
// on the extender's own address is tagged as if the extender carried it. Three
// kinds of tag carry nothing, and are no party, so they take no hop share in
// settlement and count in no extender statistic, every one of which reads
// these rows:
//   - the extender's own network's: the extender's own provider client, whose
//     platform connection leaves from the extender's address, and the clients
//     of its network packed behind that address. On 2026-11-11 these were 72%
//     and 22% of the rows (research extender-health-2026-11-11 §1.3). A share
//     of its own client collapsed into the endpoint's and moved nothing, while
//     one of another of its clients moved a consumer's provider's half to the
//     consumer's own network, or split a provider's share inside its network.
//   - a public provider's: a provider that provides publicly dials the
//     platform directly on every transport (J4), so a public provider tagged
//     with an extender is one on the extender's address, which the extender
//     does not relay. The public mode is its ProvideModePublic key
//     (setProvideMode in the sdk), which no consumer's client holds.
//   - an extender reached over the webrtc carrier alone, tagged on a client
//     that holds no connection elsewhere: an address with no tcp, quic or dns
//     carrier is no first contact (ExtenderAddressFirstContact), since the
//     carrier signals through the dialer's own connection to the platform
//     (S8), and a window client is derived from the client that signals. So
//     an endpoint whose every connected connection, and whose source client's
//     every one, arrived through the extender shares its address -- a host
//     behind the same nat -- and was carried by no one. On 2026-11-16 one such
//     extender was a party to every contract of 84 clients of two other
//     networks behind its address, on a release that cannot dial the webrtc
//     carrier. A connection through another extender is a path the endpoint
//     signals over, and so is an untagged one. The rule holds only while the
//     extender has an active address listing webrtc and none that is a first
//     contact (ExtenderAddressSignaledOnly), so a tcp extender, and one whose
//     addresses all lapsed, are judged as before.
//
// A cross-network tag of any other client stays a party: a client relayed by
// another network's extender reaches the platform from the extender's
// address, which is what the tag sees. Such a client behind the address of an
// extender that is a first contact is still tagged as a relay; the connection
// carries nothing that tells the two apart.
//
// The two branches carry different party values so they cannot collide, and
// each is distinct in itself, so several connections of one client through one
// extender are one row.
//
// create_time is copied from the contract, not defaulted: the hourly counts of
// connect/EXTENDER.md M3 bucket these rows by create_time and the contracts by
// theirs, so the two must be the same instant to the microsecond. The contract
// writes its own create_time from clock_timestamp(), which the column's
// DEFAULT now() -- the transaction start -- would only approximate, and a
// transaction that straddles an hour boundary would put the contract and its
// parties in different buckets. The join is on the transfer_contract row this
// same transaction inserted just above, so it is a primary key lookup that
// always hits; a contract that somehow is not there gets no party rows rather
// than a null create_time.
//
// The endpoint's network is the contract's own source or destination network,
// and its public provide key is read by the provide_key primary key, so the
// first two exclusions add one key lookup per tagged endpoint and nothing for
// the untagged ones, which are nearly all. The third reads the extender's
// address rows by their primary key's extender id, at most two, and only for
// an extender reached over the webrtc carrier alone the endpoint's and its
// source client's connections, by
// network_client_connection_client_id_connected_extender_id.
//
// $1 contract, $2 source client, $3 destination client, $4 source party,
// $5 destination party.
//
// The join of the contract is bound to its day (contract_id_day_bound.go);
// callers render it with the contract's id.
//
// Nearly every contract has no such endpoint and gets no row, so a creation
// first asks for the endpoints alone and sends the insert only for those it
// was given (contract_extender_endpoints.go). A prober shard's creation sends
// this statement, whose reply carries its completion clock.
var contractExtenderInsertSql = contractExtenderInsertFromSql(contractExtenderEndpointsSql("$2", "$3", "$4", "$5"), "$4")

// The insert for the endpoints (extender_id, party, client_id) a query names.
func contractExtenderInsertFromSql(endpointsSql string, sourceParty string) string {
	return boundContractIdEqualities(`
	INSERT INTO contract_extender (
		contract_id,
		extender_id,
		party,
		client_id,
		network_id,
		create_time
	)
	SELECT
		transfer_contract.contract_id,
		endpoint.extender_id,
		endpoint.party,
		network_extender.client_id,
		network_extender.network_id,
		transfer_contract.create_time
	FROM (`+endpointsSql+`) AS endpoint
	INNER JOIN network_extender ON
		network_extender.extender_id = endpoint.extender_id AND
		network_extender.active
	INNER JOIN transfer_contract ON
		transfer_contract.contract_id = $1
	WHERE
		-- the extender's own network relays nothing to itself: its own
		-- provider client, and the clients of its network behind its address
		network_extender.network_id <> CASE
			WHEN endpoint.party = `+sourceParty+`::varchar THEN transfer_contract.source_network_id
			ELSE transfer_contract.destination_network_id
		END AND
		-- a public provider dials the platform directly (J4)
		NOT EXISTS (
			SELECT 1
			FROM provide_key
			WHERE
				provide_key.client_id = endpoint.client_id AND
				provide_key.provide_mode = `+contractExtenderPublicProvideModeSql+`
		) AND
		-- an extender reached over the webrtc carrier alone carries only a
		-- client that signaled it from a connection elsewhere (S8)
		(
			NOT EXISTS (
				SELECT 1
				FROM network_extender_address
				WHERE
					network_extender_address.extender_id = endpoint.extender_id AND
					network_extender_address.active AND
					network_extender_address.carriers ~ '`+contractExtenderWebRtcCarriersSql+`'
			) OR
			EXISTS (
				SELECT 1
				FROM network_extender_address
				WHERE
					network_extender_address.extender_id = endpoint.extender_id AND
					network_extender_address.active AND
					network_extender_address.carriers ~ '`+contractExtenderFirstContactCarriersSql+`'
			) OR
			EXISTS (
				SELECT 1
				FROM network_client_connection
				WHERE
					network_client_connection.client_id = endpoint.client_id AND
					network_client_connection.connected AND
					network_client_connection.extender_id IS DISTINCT FROM endpoint.extender_id
			) OR
			EXISTS (
				SELECT 1
				FROM network_client
				INNER JOIN network_client_connection ON
					network_client_connection.client_id = network_client.source_client_id AND
					network_client_connection.connected AND
					network_client_connection.extender_id IS DISTINCT FROM endpoint.extender_id
				WHERE network_client.client_id = endpoint.client_id
			)
		)
`, "transfer_contract.contract_id = $1", 1)
}

// The ProvideModePublic key that marks a public provider in
// contractExtenderInsertSql, as the literal the statement compares
// provide_key.provide_mode with. A constant statement cannot format the mode
// in, so TestContractExtenderPublicProvideModeIsTheModel pins this to it.
const contractExtenderPublicProvideModeSql = "3"

// The carriers patterns contractExtenderInsertSql matches an extender's
// address rows with, as the literals the statement holds: an address that
// lists webrtc, and one that is a first contact. A constant statement cannot
// format the model's patterns in, so
// TestContractExtenderCarriersPatternsAreTheModels pins these to
// extenderWebRtcCarriersPattern and extenderFirstContactCarriersPattern.
const (
	contractExtenderWebRtcCarriersSql       = "(^|,)webrtc(,|$)"
	contractExtenderFirstContactCarriersSql = "(^|,)(tcp|quic|dns)(,|$)"
)

// MinShrinkContractTransferByteCount is the floor for shrink-to-fit escrow.
// When the payer's available balance is below the requested contract size but
// at least min(requested, MinShrinkContractTransferByteCount), the contract is
// granted for the available balance instead of failing with "Insufficient
// balance". Clients size their send capacity from the signed
// `StoredContract.TransferByteCount`, so a smaller grant is transparent to them.
// The floor matches the client's initial contract size, so a granted contract
// always fits at least one message.
const MinShrinkContractTransferByteCount = Mib

// grantTransferEscrowByteCount decides the contract size granted for a request
// of `requestedByteCount` when `availableByteCount` can be escrowed for it.
// A request the balance covers is granted as is. Otherwise the contract
// shrinks to fit the available balance, provided that is at least
// min(requested, MinShrinkContractTransferByteCount); below the floor the
// request is refused (`ok` false). The grant never exceeds the available
// balance, and a zero-byte request is always granted as zero bytes.
func grantTransferEscrowByteCount(
	requestedByteCount ByteCount,
	availableByteCount ByteCount,
) (grantedByteCount ByteCount, ok bool) {
	if requestedByteCount <= availableByteCount {
		return requestedByteCount, true
	}
	if availableByteCount < min(requestedByteCount, MinShrinkContractTransferByteCount) {
		return 0, false
	}
	// shrink to fit
	return availableByteCount, true
}

// Ordinary payers reserve from their available grants in the funding order:
// paid Pro grants first, then the earliest expiry
// (transfer_balance_funding_order.go). The persisted
// internal prober first tries a bounded whole-request free grant. Both paths
// hold balance locks through commit for positive-byte admission and read
// reservations afterward in read committed, so a lock wait cannot authorize
// already-reserved credit.
// Zero-byte contracts read the grant that funds first, their anchor, without
// taking financial locks; their client lifecycle fences precede this read.
// A positive request larger than the available balance is granted for the
// available balance when it is at least the shrink floor (see
// grantTransferEscrowByteCount); the returned escrow's TransferByteCount is the
// granted size on both the Redis and the PostgreSQL admission path. A positive
// Redis-admitted request reserved before this transaction began; here it is
// only published, with SQL alone.
func createTransferEscrowInTx(
	ctx context.Context,
	tx server.PgTx,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	payerNetworkId server.Id,
	contractTransferByteCount ByteCount,
	companionContractId *server.Id,
) (transferEscrow *TransferEscrow, posts []func() any, returnErr error) {
	ctx = providerWorkSessionContext(ctx)
	if admission := redisAdmissionFromContext(ctx); admission != nil && contractTransferByteCount > 0 {
		// The drain and data-cap refusals preceded its pending reservation,
		// made before this transaction began (reserveRedisTransferEscrowBeforeTx).
		return createRedisTransferEscrowInTx(ctx, tx, admission, sourceNetworkId, sourceId,
			destinationNetworkId, destinationId, payerNetworkId, contractTransferByteCount, companionContractId)
	}
	// an acceptance-test drain refuses like an empty balance, on both the Redis
	// and the PostgreSQL admission path. The allowlist is checked in memory, so
	// other payers add no query here.
	if 0 < contractTransferByteCount {
		if err := testBalanceDrainEscrowError(
			testBalanceDrainActive(ctx, tx, payerNetworkId, server.NowUtc()),
			contractTransferByteCount,
		); err != nil {
			return nil, nil, err
		}
		// a paying client at a data cap refuses the same way, on both paths
		// (network_client_data_cap_model.go). The capped set is checked in
		// memory, so payers in networks without a capped client add no query.
		payerClientId := sourceId
		if sourceNetworkId != payerNetworkId {
			payerClientId = destinationId
		}
		if err := clientDataCapEscrowError(ctx, tx, payerNetworkId, payerClientId, contractTransferByteCount, server.NowUtc()); err != nil {
			return nil, nil, err
		}
	}
	// *important note* this function is one of the hotspots in the system,
	// since it is called before every transfer pair.
	// a small regression here can cause a backlog in the overall throughput of the network.
	// You must make sure the queries here are optimized correctly.
	// TODO we need better performance regression tools to measure small regressions in hotspots like this

	// note it is possible to create a contract with `contractTransferByteCount = 0`
	if contractTransferByteCount < 0 {
		return nil, nil, fmt.Errorf("negative contract transfer byte count")
	}
	shardDeadline, err := validateProberShardPayerInTx(ctx, tx, sourceNetworkId, destinationNetworkId, payerNetworkId)
	if err != nil {
		return nil, nil, err
	}
	if contractTransferByteCount == 0 {
		if err := lockActiveContractClientsInTx(ctx, tx, sourceNetworkId, sourceId, destinationNetworkId, destinationId); err != nil {
			return nil, nil, err
		}
	}

	contractId := server.NewId()

	type escrow = escrowTransferBalance

	now := server.NowUtc()

	// add up the balance_byte_count until >= contractTransferByteCount
	// if not enough, shrink to fit or error (see grantTransferEscrowByteCount)
	balanceEscrows := map[server.Id]*escrow{}

	// attempt to split up across remaining transfer balances

	// Reverse companions still use the payer-side client to spread independent
	// prober allocations. Ordinary payers and zero-byte anchors keep their order.
	payerClientId := sourceId
	if sourceNetworkId != payerNetworkId {
		payerClientId = destinationId
	}
	orderedTransferBalances := loadTransferEscrowBalances(ctx, tx, payerNetworkId, payerClientId, now, contractTransferByteCount)
	// Waiting for a payer's grant must not retain provider/client row locks
	// and block unrelated connection refreshes or lifecycle changes. Revalidate
	// both endpoints after the financial wait, retaining the locks through commit.
	if 0 < contractTransferByteCount {
		if err := lockActiveContractClientsInTx(ctx, tx, sourceNetworkId, sourceId, destinationNetworkId, destinationId); err != nil {
			return nil, nil, err
		}
		// Client-lock waits can outlive a grant even though its row stayed
		// locked and unchanged. Keep the final positive-byte eligibility check
		// after that wait; zero anchors preserve their original snapshot order.
		now = server.NowUtc()
		orderedTransferBalances = slices.DeleteFunc(orderedTransferBalances, func(balance *escrow) bool {
			return balance.startTime.After(now) || !now.Before(balance.endTime)
		})
	}

	// paid Pro grants first, then the earliest expiry
	// (transfer_balance_funding_order.go), and behind the escrow_draw_order
	// gate DESIGN.md 20.9's one order, the credit line last
	// (escrow_draw_order.go). With the gate off no loader reads the flag, so
	// this is main's funding order (compareTransferBalanceFunding).
	slices.SortFunc(orderedTransferBalances, escrowDrawCompare)

	netEscrowBalanceByteCount := ByteCount(0)

	for _, transferBalance := range orderedTransferBalances {
		// Active balances can be fully reserved by open contracts. They
		// must not create empty rows or refresh mirrors.
		if 0 < contractTransferByteCount && transferBalance.balanceByteCount == 0 {
			continue
		}
		escrowBalanceByteCount := min(
			contractTransferByteCount-netEscrowBalanceByteCount,
			transferBalance.balanceByteCount,
		)

		balanceEscrows[transferBalance.balanceId] = &escrow{
			balanceId:        transferBalance.balanceId,
			paid:             transferBalance.paid,
			balanceByteCount: escrowBalanceByteCount,
			// carried to stamp the net escrow counter ttl in the redis post
			endTime:     transferBalance.endTime,
			reservation: transferBalance.reservation,
		}
		netEscrowBalanceByteCount += escrowBalanceByteCount
		if contractTransferByteCount <= netEscrowBalanceByteCount {
			// we have enough balances for this escrow
			break
		}
	}

	// The loop drew every available byte when the balances fall short, so a
	// shrunk grant equals the escrow rows' sum.
	grantedTransferByteCount, ok := grantTransferEscrowByteCount(contractTransferByteCount, netEscrowBalanceByteCount)
	if !ok {
		returnErr = fmt.Errorf("Insufficient balance (%d).", netEscrowBalanceByteCount)
		return
	}
	// the contract row, escrow rows, mirror and returned escrow all carry the
	// granted size, which may be smaller than the request (shrink to fit)
	contractTransferByteCount = grantedTransferByteCount

	// Revision triggers serialize per balance. Keep multi-balance reservations
	// in the same order as settlement and reconciliation revision updates.
	balanceIds := make([]server.Id, 0, len(balanceEscrows))
	for balanceId := range balanceEscrows {
		balanceIds = append(balanceIds, balanceId)
	}
	slices.SortFunc(balanceIds, func(a, b server.Id) int { return a.Cmp(b) })
	if err := validateProberShardAdmissionDeadlineInTx(ctx, tx, shardDeadline); err != nil {
		return nil, nil, err
	}
	companionOriginIsSource, err := validateCompanionContractExpirationInTx(ctx, tx, companionContractId, shardDeadline)
	if err != nil {
		return nil, nil, err
	}
	pending := make(map[server.Id]netEscrowSnapshot, len(balanceIds))
	if 0 < contractTransferByteCount {
		for _, balanceId := range balanceIds {
			escrow := balanceEscrows[balanceId]
			snapshot := escrow.reservation
			snapshot.revision += 2
			snapshot.reserved += escrow.balanceByteCount
			pending[balanceId] = snapshot
		}
	}
	streamId := bindContractStreamAtInsert(ctx, contractId)
	var expirationTime time.Time
	var completedAt *time.Time
	var extenders *contractExtenderEndpoints
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		for _, balanceId := range balanceIds {
			escrow := balanceEscrows[balanceId]
			batch.Queue(
				`
	                INSERT INTO transfer_escrow (
	                    contract_id,
	                    balance_id,
	                    balance_byte_count
	                )
	                VALUES ($1, $2, $3)
	            `,
				contractId,
				balanceId,
				escrow.balanceByteCount,
			)
		}

		batch.Queue(
			`
	            WITH creation_clock AS MATERIALIZED (
	                SELECT clock_timestamp() AT TIME ZONE 'UTC' AS create_time
	            )
	            INSERT INTO transfer_contract (
	                contract_id,
	                source_network_id,
	                source_id,
	                destination_network_id,
	                destination_id,
	                transfer_byte_count,
	                companion_contract_id,
	                payer_network_id,
	                usage_origin_is_source,
	                create_time,
	                priority,
	                expiration_time,
	                stream_id
	            )
	            SELECT
	                $1, $2, $3, $4, $5, $6, $7, $8, COALESCE($12::boolean, $7::uuid IS NULL),
	                create_time, $9,
	                date_trunc('milliseconds', create_time) + $10 * INTERVAL '1 millisecond',
	                $11
	            FROM creation_clock
	            RETURNING expiration_time
	        `,
			contractId,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			contractTransferByteCount,
			companionContractId,
			payerNetworkId,
			retiredContractPriority,
			DefaultContractExpiration.Milliseconds(),
			streamId,
			// a companion serves the endpoint its origin contract serves, and
			// a normalized same-network companion keeps its destination as
			// its usage origin (subscription_network_escrow.go)
			contractUsageOriginInsertArg(ctx, sourceNetworkId, destinationNetworkId, companionContractId, companionOriginIsSource),
		).QueryRow(func(row pgx.Row) error { return row.Scan(&expirationTime) })

		if 0 < contractTransferByteCount {
			if shardDeadline == nil {
				extenders = queueContractExtenderEndpoints(batch, sourceId, destinationId)
			} else {
				// before the statement below, whose reply is the completion clock
				batch.Queue(renderContractIdDays(contractExtenderInsertSql, contractId), contractId, sourceId, destinationId, ContractPartySource, ContractPartyDestination)
			}
			// The same commit publishes only the exact expected revision. A
			// legacy or concurrent writer leaves a miss rather than stale credit.
			completedAt = queueContractPublicationClock(batch, netEscrowPublishAdmissionCacheSQL, netEscrowPublishAdmissionCacheCompletionClockSql,
				shardDeadline, netEscrowAdmissionCacheArgs(pending, balanceIds)...)
		} else {
			extenders, completedAt = queueContractExtenderPublication(batch, contractId, sourceId, destinationId, shardDeadline)
		}
	})
	requireContractPublicationDeadline(shardDeadline, completedAt)
	extenders.insertInTx(ctx, tx, contractId)
	server.AddTxCommitCount(tx, &contractOpenedCounter, 1)
	providerWorkRetainReservationInTx(ctx, tx, contractId)
	contractHoleEventInTx(ctx, tx, contractId, sourceId, destinationId, "create", expirationTime)

	if 0 < contractTransferByteCount {
		// The escrow insert and subsequent open-contract insert each advance
		// this balance's revision once. Validate that exact committed state in
		// the post before reusing the census already performed under its lock.
		// RunPosts may run callbacks concurrently; only its synchronous caller
		// owns the joined post_commit timing span.
		postCtx := server.WithoutContractCreationTiming(ctx)
		posts = append(posts, func() any {
			publishCreatedNetEscrow(postCtx, contractId, pending, balanceIds)
			return nil
		})
	}

	balances := []*TransferEscrowBalance{}
	for balanceId, escrow := range balanceEscrows {
		balance := &TransferEscrowBalance{
			BalanceId:        balanceId,
			BalanceByteCount: escrow.balanceByteCount,
		}
		balances = append(balances, balance)
	}

	transferEscrow = &TransferEscrow{
		ContractId:          contractId,
		CompanionContractId: companionContractId,
		ExpirationTime:      expirationTime,
		TransferByteCount:   contractTransferByteCount,
		Balances:            balances,
	}

	return
}

type contractClientLifecycle struct {
	networkId server.Id
	active    bool
}

func lockActiveContractClientsInTx(
	ctx context.Context,
	tx server.PgTx,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
) error {
	defer server.EnterContractCreationStage(ctx, server.ContractStageClientFence)()
	providerWorkLockEndpointsInTx(ctx, tx, sourceId, destinationId)
	clientIds := []server.Id{sourceId}
	if destinationId != sourceId {
		clientIds = append(clientIds, destinationId)
	}
	slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})

	// Contract creations share these rows with each other and with non-key
	// writes such as auth and contract time stamps. Deactivation and DELETE
	// must wait: every lifecycle writer locks its rows FOR UPDATE before it
	// writes (TestNetworkClientLifecycleWritesFollowExplicitRowLocks), which
	// conflicts with this lock. Stable order prevents opposite-direction
	// contracts from acquiring the same pair in opposite orders.
	clientLifecycles := map[server.Id]contractClientLifecycle{}
	result, err := tx.Query(
		ctx,
		`
			/* contract_lifecycle_write_boundary */
			SELECT client_id, network_id, active, source_client_id
			FROM network_client
			WHERE client_id = ANY($1)
			ORDER BY client_id
			FOR KEY SHARE
		`,
		clientIds,
	)
	server.Raise(err)
	defer result.Close()
	for result.Next() {
		var clientId server.Id
		var lifecycle contractClientLifecycle
		var sourceClientId *server.Id
		server.Raise(result.Scan(&clientId, &lifecycle.networkId, &lifecycle.active, &sourceClientId))
		clientLifecycles[clientId] = lifecycle
		// the contract-usage stamp after commit keys its gate by this identity
		rememberContractClientTopLevel(clientId, sourceClientId)
	}
	server.Raise(result.Err())

	sourceLifecycle, sourceFound := clientLifecycles[sourceId]
	if !sourceFound || !sourceLifecycle.active || sourceLifecycle.networkId != sourceNetworkId {
		return ErrActiveClientNotFound
	}
	destinationLifecycle, destinationFound := clientLifecycles[destinationId]
	if !destinationFound || !destinationLifecycle.active || destinationLifecycle.networkId != destinationNetworkId {
		return ErrContractDestinationInactive
	}
	return nil
}

// renaming of `CreateTransferEscrow` since contract is the top level concept
func CreateContract(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
) (contractId server.Id, transferEscrow *TransferEscrow, returnErr error) {
	transferEscrow, returnErr = CreateTransferEscrow(
		ctx,
		sourceNetworkId,
		sourceId,
		destinationNetworkId,
		destinationId,
		contractTransferByteCount,
	)
	if transferEscrow != nil {
		contractId = transferEscrow.ContractId
	}
	return
}

func CreateTransferEscrow(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
) (transferEscrow *TransferEscrow, returnErr error) {
	// Keep one authority, including absence, across admission recovery reruns.
	ctx = providerWorkSessionContext(ctx)
	transferEscrow, returnErr = runRedisContractAdmission(ctx, func(ctx context.Context) (*TransferEscrow, error) {
		return createTransferEscrow(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, contractTransferByteCount)
	})
	// source is payer
	requestPayerDueContractCloseAfterRefusal(ctx, sourceNetworkId, returnErr)
	return
}

// Shared transaction owner; public entry points always supply Redis admission.
// Raw contexts retain the legacy ledger path for compatibility and recovery controls.
func createTransferEscrow(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
) (transferEscrow *TransferEscrow, returnErr error) {
	defer recoverContractPublicationDeadline(&transferEscrow, &returnErr)
	// Direct owners also resolve optional file and key work before acquiring pg.
	ctx = providerWorkSessionContext(ctx)
	var posts []func() any

	// source is payer
	ctx, finishReservation, err := reserveRedisTransferEscrowBeforeTx(ctx, sourceNetworkId, sourceId,
		destinationNetworkId, destinationId, sourceNetworkId, contractTransferByteCount)
	if err != nil {
		return nil, err
	}
	defer finishReservation()
	if err := transferEscrowTx(ctx, sourceNetworkId, contractTransferByteCount, func(tx server.PgTx) {
		transferEscrow, posts, returnErr = createTransferEscrowInTx(
			ctx,
			tx,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			// source is payer
			sourceNetworkId,
			contractTransferByteCount,
			nil,
		)
	}); err != nil {
		return nil, err
	}

	if returnErr != nil {
		return
	}
	leavePosts := server.EnterContractCreationStage(ctx, server.ContractStagePostCommit)
	notifyCommittedContractOrigin(ctx, sourceId, destinationId)
	server.RunPosts(ctx, posts...)
	leavePosts()
	defer server.EnterContractCreationStage(ctx, server.ContractStageClientStamp)()
	// the source is the paying side: count its top-level identity in the
	// block users stat
	StampTopLevelClientContractTime(ctx, sourceId)
	return
}

// renaming of `CreateCompanionTransferEscrow` since contract is the top level concept
func CreateCompanionContract(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	originContractTimeout time.Duration,
) (contractId server.Id, transferEscrow *TransferEscrow, returnErr error) {
	transferEscrow, returnErr = CreateCompanionTransferEscrow(
		ctx,
		sourceNetworkId,
		sourceId,
		destinationNetworkId,
		destinationId,
		contractTransferByteCount,
		originContractTimeout,
	)
	if transferEscrow != nil {
		contractId = transferEscrow.ContractId
	}
	return
}

// ErrMissingCompanionOrigin: a companion contract request arrived before any
// open origin contract in the opposite direction exists. At cold start this
// is an ORDERING RACE, not a terminal condition: both sides bring their
// sessions up simultaneously and the encryption control carrier requests its
// companion contract at session setup, frequently beating the peer's origin
// creation by milliseconds. The controller retries this case briefly (see
// nextContract) because the client cannot: every contract failure reaches the
// client collapsed into InsufficientBalance, and the client's blind
// CreateContractTimeout retry loop turned this race into a 30s sequence
// starve (observed 12 times per full test-suite run; also the mechanism that
// manufactured dead-on-arrival multiclient window clients).
var ErrMissingCompanionOrigin = fmt.Errorf("Missing origin contract for companion.")

// Any open or lingering contract in the reverse direction, plain or companion:
// the union of the plain and the chained origin selections in
// createCompanionTransferEscrow, which differ only in companion_contract_id.
// $1 and $2 are the origin's source and destination, the companion's reverse;
// $3 is the earliest close time of a lingering origin. Like those selections,
// the open branch is bounded by the contract id (see unexpiredContractIdAge),
// and the closed branch reads the pair's lingering contract ids from the side
// table, then each contract by its primary key (contractOriginLingerClosedSql),
// so each reads only the pair's recent contracts.
var companionOriginExistsSql = `
	SELECT EXISTS (
		SELECT 1 FROM transfer_contract
		WHERE
			-- equivalent to the generated open flag but opaque to legacy
			-- false-zero open/outcome indexes
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			-- ids lead with their creation millisecond: an unexpired
			-- contract's id is at least this bound
			` + unexpiredContractIdBoundSql("contract_id") + ` AND
			COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
			source_id = $1 AND
			destination_id = $2
	) OR EXISTS (
		SELECT 1 FROM ` + contractOriginLingerClosedSql + ` AS closed_origin
	)
`

// A companion whose forward contract passed its deadline has no origin, and
// old clients keep asking for it. Deciding that absence inside the write
// transaction cost BEGIN, both origin reads and COMMIT; this is one statement
// outside any transaction block. It has the visibility of the transaction's
// first read, since each read committed statement takes a fresh snapshot. A
// true result is only a hint and takes no lock: the origin selection that
// follows reads it again, and the transaction rechecks its deadline after the
// client lifecycle fence, as before. companion_contract_id has no foreign key,
// so the companion insert never locked its origin row either.
func companionOriginExists(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
	originContractTimeout time.Duration,
) (exists bool) {
	existsSql := companionOriginExistsSql
	if !contractOriginLingerReads.ready(ctx) {
		existsSql = legacyCompanionOriginExistsSql
	}
	server.Db(ctx, func(conn server.PgConn) {
		leaveRead := server.BeginContractCompanionOriginRead(ctx, server.ContractCompanionOriginPrecheck)
		defer leaveRead()
		// the origin direction is reversed
		server.Raise(conn.QueryRow(
			ctx,
			unexpiredContractDaysAt(server.NowUtc()).render(existsSql),
			destinationId,
			sourceId,
			server.NowUtc().Add(-originContractTimeout),
		).Scan(&exists))
	})
	return
}

// One read-only statement, the one the companion write path starts with, for
// a caller that decides an absent origin before its other reads. A true result
// is only a hint: the write path selects the origin again.
func CompanionOriginExists(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
	originContractTimeout time.Duration,
) bool {
	return companionOriginExists(ctx, sourceId, destinationId, originContractTimeout)
}

// The internal prober owns its return-path reservation ramp as well as its
// outgoing ramp. A provider's defaults must not reserve a larger companion
// against that account than the probe's own origin ramp. The earliest origin
// remains the stream anchor, while a newer eligible origin may raise the
// probe's reservation size. Ordinary accounts retain asymmetric request sizes.
//
// A companion's destination pays it, as the source of the plain origin it
// answers, except a reply carrier: a companion whose origin is itself a
// companion. Its payer is the payer of that reverse anchor when that is the
// carrier's own source, the network whose forward contract the chain answers
// (see createCompanionTransferEscrow).
func CreateCompanionTransferEscrow(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	originContractTimeout time.Duration,
) (transferEscrow *TransferEscrow, returnErr error) {
	// Recovery reruns and payer handoffs retain the operation's pinned source.
	ctx = providerWorkSessionContext(ctx)
	transferEscrow, returnErr = runRedisContractAdmission(ctx, func(ctx context.Context) (*TransferEscrow, error) {
		return createCompanionTransferEscrow(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId, contractTransferByteCount, originContractTimeout)
	})
	// The destination pays a companion, except a reply carrier's handed-off
	// payer, its source, whose own forward refusals request its drain.
	requestPayerDueContractCloseAfterRefusal(ctx, destinationNetworkId, returnErr)
	return
}

// Shared transaction owner; public entry points always supply Redis admission.
// Raw contexts retain the legacy ledger path for compatibility and recovery controls.
func createCompanionTransferEscrow(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	originContractTimeout time.Duration,
) (transferEscrow *TransferEscrow, returnErr error) {
	defer recoverContractPublicationDeadline(&transferEscrow, &returnErr)
	// Direct callers must not load or verify an optional file while holding pg.
	ctx = providerWorkSessionContext(ctx)
	// An absent origin is decided by one read-only statement, before the
	// payer's turn and before any transaction. Only when an origin exists
	// is it selected, on the payer's turn and again outside any transaction,
	// and the read committed write transaction rechecks its deadline after
	// the client lifecycle fence. Selecting it inside that transaction cost
	// two statements of pooler server time, and the selection decides the
	// payer and the clamp that the Redis reservation preceding the
	// transaction needs.
	if !companionOriginExists(ctx, sourceId, destinationId, originContractTimeout) {
		server.RecordContractCompanionOriginOutcome(ctx, server.ContractCompanionOriginMissing)
		return nil, ErrMissingCompanionOrigin
	}
	var posts []func() any
	payerNetworkId := destinationNetworkId
	requestedBytes := contractTransferByteCount
	var inheritedPayer *server.Id
	var companionContractId *server.Id
	var proberReservationByteCount *ByteCount
	// The closed origin arms read the side table once it is complete, and
	// their previous statements before (contract_origin_linger.go). Decided
	// before the payer's turn and any connection.
	lingerReads := contractOriginLingerReads.ready(ctx)
	// Each read is an autocommit statement, so no transaction is open across
	// the selection, the payer handoff or the reservation. Like any read
	// committed statement it reads the latest committed origins.
	selectOrigin := func(conn server.PgCanQuery) {
		// A payer handoff must re-read the current origin, without retaining
		// the previous selection's clamp or payer.
		companionContractId, proberReservationByteCount, inheritedPayer = nil, nil, nil
		// the selection's unexpired contract days
		days := unexpiredContractDaysAt(server.NowUtc())
		// find the earliest open transfer contract in the opposite direction
		// with null companion_contract_id
		// there can be many companion contracts for an original contract

		// Only the clamped request is consumed below. If the chosen anchor
		// already covers it, a larger prober maximum cannot change admission.
		// Keep the full eligible maximum for every request above that anchor.
		leavePlainOriginRead := server.BeginContractCompanionOriginRead(ctx, server.ContractCompanionPlainOrigin)
		defer leavePlainOriginRead()
		var result server.PgResult
		var err error
		if lingerReads {
			result, err = conn.Query(
				ctx,
				days.render(`
                SELECT contract_id,
                    CASE WHEN transfer_byte_count >= $5::bigint THEN NULL
                    WHEN EXISTS (SELECT 1 FROM prober_identity WHERE singleton AND network_id = $4
                        UNION ALL SELECT 1 FROM prober_shard_run WHERE network_id = $4)
                    THEN GREATEST(transfer_byte_count, (
                        SELECT max(transfer_byte_count)
                        FROM (
                            SELECT transfer_byte_count FROM transfer_contract
                            WHERE
                                (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                `+unexpiredContractIdBoundSql("contract_id")+` AND
                                COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                source_id = $1 AND destination_id = $2 AND
                                companion_contract_id IS NULL
                            UNION ALL
                            SELECT transfer_byte_count FROM `+contractOriginLingerClosedSql+` AS closed_origin
                            WHERE companion_contract_id IS NULL
                        ) AS eligible_probe_origins
                    )) END AS prober_reservation_byte_count
                FROM (
                    (
                        SELECT contract_id, create_time, transfer_byte_count
                        FROM transfer_contract
                        WHERE
							-- The CASE is equivalent to the generated open flag but
							-- opaque to legacy false-zero open/outcome indexes.
							(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                            -- ids lead with their creation millisecond: an
                            -- unexpired contract's id is at least this bound
                            `+unexpiredContractIdBoundSql("contract_id")+` AND
                            COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                            source_id = $1 AND
                            destination_id = $2 AND
                            companion_contract_id IS NULL
                        ORDER BY create_time ASC
                        LIMIT 1
                    )

                    UNION ALL

                    (
                        SELECT contract_id, create_time, transfer_byte_count
                        FROM (
                            SELECT contract_id, create_time, transfer_byte_count
                            FROM `+contractOriginLingerClosedSql+` AS lingering_origin
                            WHERE companion_contract_id IS NULL
                            -- read the pair's lingering rows whole: no
                            -- ordered scan of another index may serve the LIMIT
                            OFFSET 0
                        ) AS closed_origin
                        ORDER BY create_time ASC
                        LIMIT 1
                    )

                    -- the two branches are disjoint on open, so the global
                    -- earliest is the earlier of each branch's earliest; each
                    -- inner query is bounded (the open pair partial indexes
                    -- bounded by the contract id, and the side table's pair
                    -- range with each contract's primary key), which keeps
                    -- the planner off the create_time full scan
                    ORDER BY create_time ASC
                    LIMIT 1
                ) AS earliest_origin
            `),
				// note the origin direction is reversed
				destinationId,
				sourceId,
				server.NowUtc().Add(-originContractTimeout),
				destinationNetworkId,
				requestedBytes,
			)
		} else {
			result, err = conn.Query(
				ctx,
				days.render(legacyCompanionPlainOriginSql),
				// note the origin direction is reversed
				destinationId,
				sourceId,
				server.NowUtc().Add(-originContractTimeout),
				destinationNetworkId,
				requestedBytes,
			)
		}
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&companionContractId, &proberReservationByteCount))
			}
		})
		leavePlainOriginRead()

		if companionContractId == nil {
			// Fall back to a companion contract as the origin anchor. In an
			// asymmetric relationship every return-direction contract is
			// itself a companion (the return side has no plain contract path
			// by definition), and the ONLY companion-on-companion requester
			// is the forward side's TLS-server EncryptedControl reply
			// carrier (EncryptionControlUseCompanion): its reply direction
			// mirrors the peer's companion-carried return direction. With
			// plain-origin-only matching that carrier can never open — a
			// deadlock that EncryptionModeRequired surfaces as a hard
			// establishment failure (Opportunistic silently downgraded the
			// peer's direction to plaintext instead, which is how it went
			// unnoticed). Plain origins stay preferred; the chain is bounded
			// in practice at depth two (a reply carrier answering a return
			// direction).
			//
			// A reply carrier is paid by the payer of its exact reverse
			// anchor when that payer is the carrier's own source: the network
			// whose forward contract the anchor answers, which pays the
			// forward contract and its return companions, so it pays the
			// carrier too. Under destination payment the carrier billed the
			// provider's network, and one provider fleet's free grant held
			// escrow for every client of its providers until it refused them
			// all (2026-11-25). The requester can make only its own network
			// pay: any other anchor payer, or networks other than this
			// request's reversed, leave the destination paying, as does a
			// chain within one network, which that network pays either way.
			// The shard fence still admits a private shard's reply only with
			// the shard as its payer.
			leaveFallbackOriginRead := server.BeginContractCompanionOriginRead(ctx, server.ContractCompanionFallbackOrigin)
			defer leaveFallbackOriginRead()
			var result server.PgResult
			var err error
			if lingerReads {
				result, err = conn.Query(
					ctx,
					days.render(`
                    SELECT contract_id,
                        CASE WHEN transfer_byte_count >= $7::bigint THEN NULL
                        WHEN EXISTS (SELECT 1 FROM prober_identity WHERE singleton AND network_id = $4
                            UNION ALL SELECT 1 FROM prober_shard_run WHERE network_id = $4)
                        THEN GREATEST(transfer_byte_count, (
                            SELECT max(transfer_byte_count)
                            FROM (
                                SELECT transfer_byte_count, payer_network_id,
                                    source_network_id, destination_network_id
                                FROM transfer_contract
                                WHERE
                                    (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                    `+unexpiredContractIdBoundSql("contract_id")+` AND
                                    COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                    source_id = $1 AND destination_id = $2 AND
                                    companion_contract_id IS NOT NULL
                                UNION ALL
                                SELECT transfer_byte_count, payer_network_id,
                                    source_network_id, destination_network_id
                                FROM `+contractOriginLingerClosedSql+` AS closed_companion_origin
                                WHERE companion_contract_id IS NOT NULL
                                -- Filter private ownership outside the pair boundary;
                                -- false-zero stats must not substitute a payer scan.
                                OFFSET 0
                            ) AS eligible_probe_companion_origins
                            WHERE ($4::uuid <> $5 OR (payer_network_id = $4 AND
                                source_network_id = $6 AND destination_network_id = $5))
                        )) END AS prober_reservation_byte_count,
                        -- between two networks a reply carrier inherits its
                        -- exact reverse anchor's payer, this request's source;
                        -- a zero escrow anchor's would-be payer is its
                        -- destination
                        CASE WHEN $5::uuid <> $6
                            AND (payer_network_id IS NULL OR payer_network_id = $5)
                            AND source_network_id = $6 AND destination_network_id = $5
                        THEN $5::uuid END AS inherited_payer
                    FROM (
                        (
                            SELECT contract_id, create_time, transfer_byte_count,
                                payer_network_id, source_network_id, destination_network_id
                            FROM transfer_contract
                            WHERE
								-- Keep both generic open and outcome-null partial
								-- indexes ineligible for this pair lookup.
								(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                -- ids lead with their creation millisecond: an
                                -- unexpired contract's id is at least this bound
                                `+unexpiredContractIdBoundSql("contract_id")+` AND
                                COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                source_id = $1 AND
                                destination_id = $2 AND
                                companion_contract_id IS NOT NULL
                            ORDER BY create_time ASC
                            LIMIT 1
                        )

                        UNION ALL

                        (
                            SELECT contract_id, create_time, transfer_byte_count,
                                payer_network_id, source_network_id, destination_network_id
                            FROM (
                                SELECT contract_id, create_time, transfer_byte_count,
                                    payer_network_id, source_network_id, destination_network_id
                                FROM `+contractOriginLingerClosedSql+` AS lingering_companion_origin
                                WHERE companion_contract_id IS NOT NULL
                                OFFSET 0
                            ) AS closed_companion_origin
                            ORDER BY create_time ASC
                            LIMIT 1
                        )

                        ORDER BY create_time ASC
                        LIMIT 1
                    ) AS earliest_companion_origin
                `),
					destinationId,
					sourceId,
					server.NowUtc().Add(-originContractTimeout),
					payerNetworkId,
					sourceNetworkId,
					destinationNetworkId,
					requestedBytes,
				)
			} else {
				result, err = conn.Query(
					ctx,
					days.render(legacyCompanionChainedOriginSql),
					destinationId,
					sourceId,
					server.NowUtc().Add(-originContractTimeout),
					payerNetworkId,
					sourceNetworkId,
					destinationNetworkId,
					requestedBytes,
				)
			}
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&companionContractId, &proberReservationByteCount, &inheritedPayer))
				}
			})
			leaveFallbackOriginRead()
		}
	}
	originOutcome := server.ContractCompanionOriginError
	defer func() { server.RecordContractCompanionOriginOutcome(ctx, originOutcome) }()
	// The stream state the insert binds is read before the payer's turn,
	// holding no connection, and the origin is selected only after it
	// (contract_stream_binding.go).
	resolveContractStreamBinding(ctx)
	// A ledger request selects the origin it funds only once admitted to
	// the payer's turn. The origin, its payer or the preferred anchor may
	// change during the wait, so an observation from before it never
	// authorizes the funding after it.
	release, err := acquireTransferEscrowTurn(ctx, payerNetworkId, requestedBytes)
	if err != nil {
		return nil, err
	}
	defer release()
	server.Db(ctx, func(conn server.PgConn) {
		selectOrigin(conn)
	})
	if companionContractId != nil && inheritedPayer != nil && payerNetworkId != *inheritedPayer {
		// Hand off to the true payer before reserving its credit: give back
		// this payer's turn, wait for the true payer's, and select again
		// once admitted to it.
		server.RecordContractCompanionOriginOutcome(ctx, server.ContractCompanionOriginPayerHandoff)
		release()
		payerNetworkId = *inheritedPayer
		release, err = acquireTransferEscrowTurn(ctx, payerNetworkId, requestedBytes)
		if err != nil {
			return nil, err
		}
		defer release()
		server.Db(ctx, func(conn server.PgConn) {
			selectOrigin(conn)
		})
	}

	if companionContractId == nil {
		originOutcome = server.ContractCompanionOriginMissing
		return nil, ErrMissingCompanionOrigin
	}
	if inheritedPayer != nil && payerNetworkId != *inheritedPayer || payerNetworkId != destinationNetworkId && inheritedPayer == nil {
		return nil, errors.New("companion origin payer changed")
	}
	if proberReservationByteCount != nil {
		contractTransferByteCount = min(contractTransferByteCount, *proberReservationByteCount)
	}

	ctx, finishReservation, err := reserveRedisTransferEscrowBeforeTx(ctx, sourceNetworkId, sourceId,
		destinationNetworkId, destinationId, payerNetworkId, contractTransferByteCount)
	if err != nil {
		return nil, err
	}
	defer finishReservation()
	transferEscrowTxInTurn(ctx, func(tx server.PgTx) {
		transferEscrow, posts, returnErr = createTransferEscrowInTx(
			ctx,
			tx,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			payerNetworkId,
			contractTransferByteCount,
			companionContractId,
		)
		if returnErr == nil {
			originOutcome = server.ContractCompanionOriginFound
		}
	})
	// the turn ends with the transaction, before any post-commit work
	release()

	if returnErr != nil {
		return
	}
	leavePosts := server.EnterContractCreationStage(ctx, server.ContractStagePostCommit)
	notifyCommittedContractOrigin(ctx, sourceId, destinationId)
	server.RunPosts(ctx, posts...)
	leavePosts()
	defer server.EnterContractCreationStage(ctx, server.ContractStageClientStamp)()
	// Stamp the identity that actually funded this contract.
	if inheritedPayer != nil && payerNetworkId == sourceNetworkId {
		StampTopLevelClientContractTime(ctx, sourceId)
	} else {
		StampTopLevelClientContractTime(ctx, destinationId)
	}
	return
}

// contract_ids ordered by create time with:
// - at least `contractTransferByteCount` available
// - not closed by any party
// - with transfer escrow
// - unexpired, so inside the contract id bound (unexpiredContractIdAge), which
// each joined table repeats
//
// Create time alone orders them. The payer's paid status ordered them first,
// for the old idea that paid traffic earned the provider more and should be
// prioritized, which no longer holds.
func GetOpenTransferEscrowsOrderedByCreateTime(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
) []*TransferEscrow {
	transferEscrows := []*TransferEscrow{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			unexpiredContractDaysAt(server.NowUtc()).render(`
                SELECT

                    transfer_contract.contract_id,
                    transfer_contract.transfer_byte_count

                FROM transfer_contract

                -- the bound is part of the join: a close row of a contract
                -- inside the bound is inside it too, so the anti-join is
                -- unchanged, and PostgreSQL does not carry an inequality
                -- across the join equality
                LEFT OUTER JOIN contract_close ON
                    contract_close.contract_id = transfer_contract.contract_id AND
                    `+unexpiredContractIdBoundSql("contract_close.contract_id")+`

                INNER JOIN transfer_escrow ON
                    transfer_escrow.contract_id = transfer_contract.contract_id AND
                    `+unexpiredContractIdBoundSql("transfer_escrow.contract_id")+`

                WHERE
					-- This is equivalent to the generated-open expression but
					-- remains opaque to false-zero legacy partial indexes.
					(CASE WHEN transfer_contract.outcome IS NULL THEN transfer_contract.dispute = false ELSE false END) AND
                    -- ids lead with their creation millisecond: an unexpired
                    -- contract's id is at least this bound
                    `+unexpiredContractIdBoundSql("transfer_contract.contract_id")+` AND
                    COALESCE(transfer_contract.expiration_time, transfer_contract.create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                    transfer_contract.source_id = $1 AND
                    transfer_contract.destination_id = $2 AND
                    transfer_contract.transfer_byte_count <= $3 AND
                    contract_close.contract_id IS NULL

                ORDER BY transfer_contract.create_time ASC
            `),
			sourceId,
			destinationId,
			contractTransferByteCount,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var contractId server.Id
				var transferByteCount ByteCount
				server.Raise(result.Scan(&contractId, &transferByteCount))
				transferEscrow := &TransferEscrow{
					ContractId:        contractId,
					TransferByteCount: transferByteCount,
				}
				transferEscrows = append(transferEscrows, transferEscrow)
			}
		})
	})

	return transferEscrows
}

func GetTransferEscrow(ctx context.Context, contractId server.Id) (transferEscrow *TransferEscrow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    transfer_byte_count

                FROM transfer_contract
                WHERE
                    contract_id = $1
            `,
			contractId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				transferEscrow = &TransferEscrow{}
				server.Raise(result.Scan(
					&transferEscrow.TransferByteCount,
				))
			}
		})
		if transferEscrow == nil {
			// not found
			return
		}

		result, err = conn.Query(
			ctx,
			`
                SELECT
                    balance_id,
                    balance_byte_count

                FROM transfer_escrow
                WHERE
                    contract_id = $1
            `,
			contractId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				balance := &TransferEscrowBalance{}
				server.Raise(result.Scan(
					&balance.BalanceId,
					&balance.BalanceByteCount,
				))
				transferEscrow.Balances = append(transferEscrow.Balances, balance)
			}
		})
	})

	return
}

// Creates a contract without escrow or payer, which settles through the
// no-escrow path with no debit or payout. Contract creation no longer takes
// it: network and friends-and-family contracts escrow from their source's
// balance (subscription_network_escrow.go), and only an exhausted payer while
// the degradation valve is open gets a free contract
// (subscription_zero_escrow.go). It remains the creator of the no-escrow
// contracts that tests and fixtures need, such as the network contracts that
// were still open when escrow took over.
func CreateContractNoEscrow(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
) (contractId server.Id, returnErr error) {
	return CreateContractNoEscrowWithUsageOrigin(ctx, sourceNetworkId, sourceId,
		destinationNetworkId, destinationId, contractTransferByteCount, true)
}

// Records an explicit service origin, as a same-network companion normalized
// to a network contract needs (WithContractUsageOrigin is the escrowed
// equivalent). The funding mode never determines usage.
func CreateContractNoEscrowWithUsageOrigin(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	usageOriginIsSource bool,
) (contractId server.Id, returnErr error) {
	contractId, _, returnErr = CreateContractNoEscrowWithExpiration(ctx, sourceNetworkId, sourceId,
		destinationNetworkId, destinationId, contractTransferByteCount, usageOriginIsSource)
	return
}

// Returns the INSERT's immutable database deadline only after its transaction
// commits. The usage origin is independent of the no-escrow funding mode.
func CreateContractNoEscrowWithExpiration(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	usageOriginIsSource bool,
) (contractId server.Id, expirationTime time.Time, returnErr error) {
	// Pin before acquisition so transaction retries reuse even an absent source.
	ctx = providerWorkSessionContext(ctx)
	// the stream state the insert binds is read before the transaction
	// (contract_stream_binding.go)
	resolveContractStreamBinding(ctx)
	return createContractNoEscrowResolved(ctx, sourceNetworkId, sourceId, destinationNetworkId, destinationId,
		contractTransferByteCount, usageOriginIsSource, nil)
}

// CreateContractNoEscrowWithExpiration once its stream binding is resolved, for a caller that read
// it to decide the path (ReserveRelayedContract). payerNetworkId is a relayed contract's payer, nil
// for none.
func createContractNoEscrowResolved(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	usageOriginIsSource bool,
	payerNetworkId *server.Id,
) (contractId server.Id, expirationTime time.Time, returnErr error) {
	leaveTransaction := server.EnterContractCreationStage(ctx, server.ContractStageTransaction)
	server.Tx(ctx, func(tx server.PgTx) {
		contractId, expirationTime, returnErr = createContractNoEscrowForPayerInTx(
			ctx,
			tx,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			contractTransferByteCount,
			usageOriginIsSource,
			payerNetworkId,
		)
	}, server.TxReadCommitted)
	leaveTransaction()
	if returnErr != nil {
		return
	}
	// a contract without a payer is still contract-creating usage: count the
	// source's top-level identity in the block users stat
	leavePosts := server.EnterContractCreationStage(ctx, server.ContractStagePostCommit)
	notifyCommittedContractOrigin(ctx, sourceId, destinationId)
	leavePosts()
	defer server.EnterContractCreationStage(ctx, server.ContractStageClientStamp)()
	StampTopLevelClientContractTime(ctx, sourceId)
	return
}

// Returns the attempt's INSERT result; the caller owns the commit boundary.
func createContractNoEscrowInTx(
	ctx context.Context,
	tx server.PgTx,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	usageOriginIsSource bool,
) (contractId server.Id, expirationTime time.Time, returnErr error) {
	return createContractNoEscrowForPayerInTx(ctx, tx, sourceNetworkId, sourceId, destinationNetworkId, destinationId,
		contractTransferByteCount, usageOriginIsSource, nil)
}

// createContractNoEscrowInTx's with a payer in the row, which is what names a relayed contract
// (relayedContractCandidate). Nil for none.
func createContractNoEscrowForPayerInTx(
	ctx context.Context,
	tx server.PgTx,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount ByteCount,
	usageOriginIsSource bool,
	payerNetworkId *server.Id,
) (contractId server.Id, expirationTime time.Time, returnErr error) {
	ctx = providerWorkSessionContext(ctx)
	// A shard-owned probe always pays from its private grant. Ordinary network
	// and friends-and-family contracts keep their existing no-payer behavior.
	if _, err := validateProberShardPayerInTx(ctx, tx, sourceNetworkId, destinationNetworkId, server.Id{}); err != nil {
		return server.Id{}, time.Time{}, err
	}
	if err := lockActiveContractClientsInTx(
		ctx,
		tx,
		sourceNetworkId,
		sourceId,
		destinationNetworkId,
		destinationId,
	); err != nil {
		return server.Id{}, time.Time{}, err
	}

	// the hour, or sooner for a Service contract whose pair's grant ends first
	// (sidecar_service_contract.go); NULL caps nothing
	deadline := contractDeadlineFor(ctx)
	contractId = server.NewId()
	streamId := bindContractStreamAtInsert(ctx, contractId)
	server.Raise(tx.QueryRow(
		ctx,
		`
	            WITH creation_clock AS MATERIALIZED (
	                SELECT clock_timestamp() AT TIME ZONE 'UTC' AS create_time
	            )
                INSERT INTO transfer_contract (
                    contract_id,
                    source_network_id,
                    source_id,
                    destination_network_id,
                    destination_id,
                    transfer_byte_count,
                    usage_origin_is_source,
                    create_time,
                    expiration_time,
                    stream_id,
                    payer_network_id
                )
	            SELECT
	                $1, $2, $3, $4, $5, $6, $7,
	                create_time, LEAST(date_trunc('milliseconds', create_time) + $8 * INTERVAL '1 millisecond', $10::timestamp),
	                $9, $11
	            FROM creation_clock
	            RETURNING expiration_time
	        `,
		contractId,
		sourceNetworkId,
		sourceId,
		destinationNetworkId,
		destinationId,
		contractTransferByteCount,
		usageOriginIsSource,
		DefaultContractExpiration.Milliseconds(),
		streamId,
		deadline,
		payerNetworkId,
	).Scan(&expirationTime))
	readContractExtenderEndpointsInTx(ctx, tx, sourceId, destinationId).insertInTx(ctx, tx, contractId)
	server.AddTxCommitCount(tx, &contractOpenedCounter, 1)
	providerWorkRetainReservationInTx(ctx, tx, contractId)
	contractHoleEventInTx(ctx, tx, contractId, sourceId, destinationId, "create", expirationTime)
	return
}

// Accept a legacy report, then attempt ordinary settlement once both parties
// are final or admitted report ordering permits checkpoint completion (see
// settleContractWithOptions). Id-less checkpoints retain their largest
// observed increment, rather than summing ambiguous retries. This may
// undercount distinct work; callers with stable identities use
// CloseContractWithReport for exact counts. The final increment is added
// once. A nil error may acknowledge a checkpoint or dispute; expiration has
// the stronger terminal guarantee documented on ReconcileContractAtDeadline.
func CloseContract(
	ctx context.Context,
	contractId server.Id,
	clientId server.Id,
	usedTransferByteCount ByteCount,
	checkpoint bool,
) error {
	_, err := CloseContractUsage(ctx, contractId, clientId, usedTransferByteCount, checkpoint)
	return err
}

// Return only the bytes this legacy delivery actually committed, including
// when subsequent settlement fails. Retries and already-final parties add zero.
func CloseContractUsage(ctx context.Context, contractId, clientId server.Id,
	usedTransferByteCount ByteCount, checkpoint bool,
) (ByteCount, error) {
	_, added, err := closeContractReport(ctx, contractId, clientId, usedTransferByteCount, checkpoint, nil, false)
	return added, err
}

// Accepts a legacy report from connect control without a report id. A sender's
// zero acknowledged-byte final while the receiver has not reported settles,
// as an identified report's does (owner, 2026-10-28). Internal callers of
// CloseContract keep the two-final rule.
func CloseClientContractUsage(ctx context.Context, contractId, clientId server.Id,
	usedTransferByteCount ByteCount, checkpoint bool,
) (ByteCount, error) {
	_, added, err := closeContractReport(ctx, contractId, clientId, usedTransferByteCount, checkpoint, nil, true)
	return added, err
}

// CloseContractReport acknowledges an exact logical report once. A retry may
// resume settlement after the report commit without repeating its increment.
// The caller must preserve reportId across transport retries; equal-sized
// independent checkpoints have different identities.
func CloseContractReport(
	ctx context.Context,
	contractId, clientId server.Id,
	usedTransferByteCount ByteCount,
	checkpoint bool,
	reportId server.Id,
) (bool, error) {
	if reportId == (server.Id{}) {
		return false, fmt.Errorf("invalid close report identity")
	}
	applied, _, err := closeContractReport(ctx, contractId, clientId, usedTransferByteCount, checkpoint, &reportId, false)
	return applied, err
}

// Commit report admission before attempting the independently retryable settlement.
func closeContractReport(
	ctx context.Context,
	contractId, clientId server.Id,
	usedTransferByteCount ByteCount,
	checkpoint bool,
	reportId *server.Id,
	clientReport bool,
) (applied bool, addedByteCount ByteCount, returnErr error) {
	if usedTransferByteCount < 0 {
		return false, 0, fmt.Errorf("Invalid used transfer byte count: %d", usedTransferByteCount)
	}

	terminalReplay := false
	completion := contractCheckpointNoCompletion
	settlementUnready := false
	server.Tx(ctx, func(tx server.PgTx) {
		var added contractCloseReportIncrement
		var reportCompletion contractCheckpointCompletion
		applied, terminalReplay, added, reportCompletion, settlementUnready, returnErr = applyContractCloseReportOrderInTx(ctx, tx, contractId, clientId, usedTransferByteCount, checkpoint, reportId, nil, clientReport)
		addedByteCount = added.countedByteCount
		completion = contractCheckpointNoCompletion
		if returnErr != nil {
			return
		}
		switch reportCompletion {
		case contractCheckpointAfterSenderFinal:
			// An applied id-less report may be a retransmission of an earlier
			// one, sent before the sender's final. Only a report that raised the
			// party's retained count was never applied before, so only that one
			// can be ordered after the sender's final. One that adds nothing
			// leaves the contract to the receiver's next report or the expiry
			// task.
			if reportId != nil || 0 < added.byteCount {
				completion = reportCompletion
			}
		case contractSenderFinalAfterCheckpoint:
			// a party's final applies once, so it is never a retransmission
			completion = reportCompletion
		case contractSenderZeroFinalUnreported:
			// Client-origin zero finals settle under the accepted policy.
			// Internal legacy callers keep the two-final rule.
			if reportId != nil || clientReport {
				completion = reportCompletion
			}
		}
	}, server.TxReadCommitted, server.OptNoRetry())

	if terminalReplay {
		return
	}
	if returnErr != nil {
		return
	}
	if settlementUnready {
		// The applied report's locked snapshot proves it cannot settle. The
		// opposing report will see this commit and own any later settlement.
		returnErr = ctx.Err()
		return
	}

	closed, completedCheckpoint, err := settleReportedContract(ctx, contractId, completion)
	if err != nil {
		returnErr = err
		return
	}
	if closed && !completedCheckpoint {
		RemoveFromStream(ctx, contractId)
	}
	return
}

// Receipt publication and the existing close increment share this transaction.
// Splitting the owner from settlement also permits exact crash/rollback controls.
func applyContractCloseReportInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, usedTransferByteCount ByteCount,
	checkpoint bool, reportId *server.Id,
) (applied, terminalReplay bool, returnErr error) {
	return applyContractCloseReportWithExpiryInTx(ctx, tx, contractId, clientId, usedTransferByteCount, checkpoint, reportId, nil)
}

// Only the expiry owner with a retained original proof may finalize a disputed
// report. It uses the same increments, receipts and transport revocation owner.
func applyContractCloseReportWithExpiryInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, usedTransferByteCount ByteCount,
	checkpoint bool, reportId *server.Id, expiry *contractExpiryState,
) (applied, terminalReplay bool, returnErr error) {
	applied, terminalReplay, _, returnErr = applyContractCloseReportUsageInTx(ctx, tx, contractId, clientId, usedTransferByteCount, checkpoint, reportId, expiry)
	return
}

// A close the server writes for one named party: the expiry sweep's missing
// peer or finalized checkpoint, and a report owner's completion of the
// receiver. A self-pair (source_id = destination_id) has one client for both
// parties, so its client id resolves only to the source
// (applyContractCloseReportOrderInTx); naming the party is what lets the
// server write the destination's close. clientId must still be that party's
// client.
func applyContractPartyCloseReportInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, party ContractParty, usedTransferByteCount ByteCount,
	checkpoint bool, expiry *contractExpiryState,
) (applied, terminalReplay bool, returnErr error) {
	if party != ContractPartySource && party != ContractPartyDestination {
		return false, false, fmt.Errorf("invalid contract party: %s", party)
	}
	applied, terminalReplay, _, _, _, returnErr = applyContractCloseReportPartyOrderInTx(ctx, tx, contractId, clientId, party, usedTransferByteCount, checkpoint, nil, expiry, false)
	return
}

// The contract lock serializes each report and its returned accounting delta.
// A legacy checkpoint establishes a lower bound, not an identifiable increment.
// Mixed transports take max(legacy bound, sum of identified checkpoints), since
// either route may have stripped the identity from the same logical operation.
// Existing pre-upgrade totals are retained as a floor, never rewritten as proof.
// Cache the identified sum with the aggregate. Only an old/uninitialized writer
// state needs a receipt scan; ordinary admission stays constant work per report.
func applyContractCloseReportUsageInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, usedTransferByteCount ByteCount,
	checkpoint bool, reportId *server.Id, expiry *contractExpiryState,
) (applied, terminalReplay bool, addedByteCount ByteCount, returnErr error) {
	var added contractCloseReportIncrement
	applied, terminalReplay, added, _, _, returnErr = applyContractCloseReportOrderInTx(ctx, tx, contractId, clientId, usedTransferByteCount, checkpoint, reportId, expiry, false)
	return applied, terminalReplay, added.byteCount, returnErr
}

// What an applied report added to its party's close.
type contractCloseReportIncrement struct {
	byteCount ByteCount
	// the part within the contract's size, for a total of transferred bytes
	countedByteCount ByteCount
}

// applyContractCloseReportOrderInTx's lock of the contract row, which orders
// the contract's reports, bound to the contract's day (contract_id_day_bound.go).
var lockContractForCloseReportOrderSql = `
	SELECT
		source_id,
		destination_id,
		outcome,
		dispute,
		close_time,
		transfer_byte_count
	FROM transfer_contract
	WHERE
		contract_id = $1 AND
		` + contractIdDaysBoundSql("contract_id") + `
	FOR UPDATE
`

// applyContractCloseReportOrderInTx's read of a report it may have applied,
// bound to the contract's day.
var contractCloseReportOrderPriorSql = `
	SELECT used_transfer_byte_count, checkpoint
	FROM contract_close_report
	WHERE contract_id = $1 AND party = $2 AND report_id = $3 AND
		` + contractIdDaysBoundSql("contract_id") + `
`

// Also retains the applied report's completion decision. Legacy client reports
// may authorize zero-final completion; internal legacy closes may not.
// The client id names the party: the source when it is the source's client,
// else the destination. A self-pair's client is both, so its reports all
// apply to the source.
func applyContractCloseReportOrderInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, usedTransferByteCount ByteCount,
	checkpoint bool, reportId *server.Id, expiry *contractExpiryState,
	clientReport bool,
) (applied, terminalReplay bool, added contractCloseReportIncrement, completion contractCheckpointCompletion, settlementUnready bool, returnErr error) {
	return applyContractCloseReportPartyOrderInTx(ctx, tx, contractId, clientId, "", usedTransferByteCount, checkpoint, reportId, expiry, clientReport)
}

// requestedParty, when set, is the party the report applies to, and clientId
// must be that party's client; empty resolves the party from the client id.
func applyContractCloseReportPartyOrderInTx(ctx context.Context, tx server.PgTx,
	contractId, clientId server.Id, requestedParty ContractParty, usedTransferByteCount ByteCount,
	checkpoint bool, reportId *server.Id, expiry *contractExpiryState,
	clientReport bool,
) (applied, terminalReplay bool, added contractCloseReportIncrement, completion contractCheckpointCompletion, settlementUnready bool, returnErr error) {
	if expiry != nil && (!expiry.usageUnverifiedRetained || expiry.contractId != contractId) {
		return false, false, contractCloseReportIncrement{}, contractCheckpointNoCompletion, false, fmt.Errorf("expiry report continuation lacks retained ownership")
	}
	found := false
	var sourceId server.Id
	var destinationId server.Id
	var outcome *ContractOutcome
	var dispute bool
	var closeTime *time.Time
	var capacity ByteCount
	var party ContractParty

	result, err := tx.Query(
		ctx,
		renderContractIdDays(lockContractForCloseReportOrderSql, contractId),
		contractId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			found = true
			server.Raise(result.Scan(&sourceId, &destinationId, &outcome, &dispute, &closeTime, &capacity))
			switch {
			case requestedParty == ContractPartySource && clientId == sourceId:
				party = ContractPartySource
			case requestedParty == ContractPartyDestination && clientId == destinationId:
				party = ContractPartyDestination
			case requestedParty != "":
			case clientId == sourceId:
				party = ContractPartySource
			case clientId == destinationId:
				party = ContractPartyDestination
			}
		}
	})

	if !found {
		returnErr = fmt.Errorf("Contract not found: %s", contractId.String())
		return
	}
	if party == "" {
		returnErr = fmt.Errorf("Client is not a party to the contract: %s %s %s->%s", contractId.String(), clientId.String(), sourceId.String(), destinationId.String())
		return
	}
	if reportId != nil {
		var priorBytes ByteCount
		var priorCheckpoint bool
		foundReport := false
		rows, err := tx.Query(ctx, renderContractIdDays(contractCloseReportOrderPriorSql, contractId), contractId, party, *reportId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&priorBytes, &priorCheckpoint))
				foundReport = true
			}
		})
		if foundReport {
			if priorBytes != usedTransferByteCount || priorCheckpoint != checkpoint {
				returnErr = fmt.Errorf("close report identity payload conflicts")
			} else {
				terminalReplay = outcome != nil || dispute
				if !priorCheckpoint || terminalReplay {
					contractHoleEventInTx(ctx, tx, contractId, sourceId, destinationId, "remove")
				}
			}
			return
		}
	}
	if outcome != nil {
		returnErr = newContractResolvedCloseError(party, *outcome, closeTime,
			fmt.Sprintf("%s %s %s->%s", contractId.String(), clientId.String(), sourceId.String(), destinationId.String()))
		return
	}
	if dispute && expiry == nil {
		returnErr = fmt.Errorf("Contract in dispute: %s %s %s->%s", contractId.String(), clientId.String(), sourceId.String(), destinationId.String())
		return
	}

	applied, added, completion, settlementUnready = applyLockedContractCloseReportInTx(ctx, tx, contractId, sourceId, destinationId, party, capacity, usedTransferByteCount, checkpoint, reportId, clientReport)
	return
}

// applyLockedContractCloseReportInTx's statement. Each read of the contract's
// closes and reports is bound to the contract's day (contract_id_day_bound.go),
// so the statement plans and locks one partition of each table, in a generic
// plan as in a custom one.
var applyLockedContractCloseReportSql = boundContractIdEqualities(`WITH prior AS MATERIALIZED (
		SELECT used_transfer_byte_count,legacy_checkpoint_byte_count,identified_checkpoint_byte_count
		FROM contract_close WHERE contract_id=$1 AND party=$2
	), identified AS MATERIALIZED (
		SELECT CASE WHEN identified_checkpoint_byte_count IS NOT NULL
			AND used_transfer_byte_count = greatest(COALESCE(legacy_checkpoint_byte_count,0), identified_checkpoint_byte_count)
			THEN identified_checkpoint_byte_count
			ELSE (SELECT COALESCE(sum(used_transfer_byte_count),0)::bigint FROM contract_close_report
				WHERE contract_id=$1 AND party=$2 AND checkpoint)
			END AS byte_count FROM prior
	), completion AS MATERIALIZED (
		SELECT CASE
			WHEN $2=$9 AND $5 AND EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$8 AND NOT checkpoint)
				AND (NOT $6 OR greatest(COALESCE((SELECT byte_count FROM identified),0), $3::bigint)
					> COALESCE((SELECT used_transfer_byte_count FROM prior),0)) THEN $10::smallint
			WHEN $2=$8 AND NOT $5 AND EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$9 AND checkpoint)
				THEN $11::smallint
			WHEN $2=$8 AND NOT $5 AND ($7::uuid IS NOT NULL OR $13::boolean) AND $3::bigint=0
				AND COALESCE((SELECT used_transfer_byte_count FROM prior),0)=0
				AND COALESCE((SELECT byte_count FROM identified),0)=0
				AND NOT EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$9)
				THEN $12::smallint
			ELSE 0::smallint END AS mode,
			CASE WHEN $2=$8 AND NOT $5 THEN
				(SELECT used_transfer_byte_count FROM contract_close WHERE contract_id=$1 AND party=$9 AND checkpoint)
			END AS checkpoint_byte_count
	), changed AS (
		INSERT INTO contract_close
			(contract_id,party,used_transfer_byte_count,close_time,checkpoint,legacy_checkpoint_byte_count,identified_checkpoint_byte_count,
			 settlement_completion,settlement_completion_checkpoint_byte_count)
		VALUES($1,$2,$3::bigint,$4,$5,CASE WHEN $5 AND $6 THEN $3::bigint ELSE NULL END,
			CASE WHEN $5 AND NOT $6 THEN $3::bigint ELSE 0 END, (SELECT mode FROM completion),
			(SELECT CASE WHEN mode=$11 THEN checkpoint_byte_count END FROM completion))
		ON CONFLICT (contract_id,party) DO UPDATE SET
			used_transfer_byte_count = CASE
				WHEN NOT $5 THEN greatest(contract_close.used_transfer_byte_count, (SELECT byte_count FROM identified)) + $3::bigint
				WHEN $6 THEN greatest(contract_close.used_transfer_byte_count, (SELECT byte_count FROM identified), $3::bigint)
				ELSE greatest(contract_close.used_transfer_byte_count,
					(SELECT byte_count FROM identified) + $3::bigint)
			END,
			legacy_checkpoint_byte_count = CASE
				WHEN $5 AND $6 THEN greatest(COALESCE(contract_close.legacy_checkpoint_byte_count,0), $3::bigint,
					CASE WHEN contract_close.used_transfer_byte_count > (SELECT byte_count FROM identified)
					THEN contract_close.used_transfer_byte_count ELSE 0 END)
				WHEN contract_close.used_transfer_byte_count > (SELECT byte_count FROM identified)
					THEN greatest(contract_close.legacy_checkpoint_byte_count, contract_close.used_transfer_byte_count)
				ELSE contract_close.legacy_checkpoint_byte_count END,
			identified_checkpoint_byte_count = (SELECT byte_count FROM identified) + CASE WHEN $5 AND NOT $6 THEN $3::bigint ELSE 0 END,
			settlement_completion = CASE WHEN EXCLUDED.settlement_completion=0 THEN contract_close.settlement_completion
				ELSE EXCLUDED.settlement_completion END,
			settlement_completion_checkpoint_byte_count = CASE WHEN EXCLUDED.settlement_completion=0 THEN contract_close.settlement_completion_checkpoint_byte_count
				ELSE EXCLUDED.settlement_completion_checkpoint_byte_count END,
			close_time=$4, checkpoint=$5
		WHERE contract_close.checkpoint
		RETURNING used_transfer_byte_count
	), receipt AS (
		INSERT INTO contract_close_report (contract_id,party,report_id,used_transfer_byte_count,checkpoint)
		SELECT $1,$2,$7::uuid,$3::bigint,$5 FROM changed WHERE $7::uuid IS NOT NULL
	) SELECT changed.used_transfer_byte_count - COALESCE((SELECT used_transfer_byte_count FROM prior),0),
		EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$8 AND NOT checkpoint),
		EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$9 AND NOT checkpoint),
		EXISTS(SELECT 1 FROM contract_close WHERE contract_id=$1 AND party=$9 AND checkpoint),
		changed.used_transfer_byte_count
	FROM changed`, "contract_id=$1", 9)

// Accumulates one report under the contract lock the caller holds. One
// statement applies the increment, publishes an identified report's receipt and
// retains the settlement decision. Every close takes the contract lock before
// writing, so the statement's snapshot proves each party's report order without
// comparing the clocks of the servers that accepted them. capacity is the
// locked contract's size, which bounds what the report counts in a total, not
// what its party's close retains.
func applyLockedContractCloseReportInTx(ctx context.Context, tx server.PgTx,
	contractId, sourceId, destinationId server.Id, party ContractParty,
	capacity, usedTransferByteCount ByteCount, checkpoint bool, reportId *server.Id,
	clientReport bool,
) (applied bool, added contractCloseReportIncrement, completion contractCheckpointCompletion, settlementUnready bool) {
	// The existing contract row lock serializes the receipt with its party
	// increment. No shared payer/network row is acquired here.
	var senderFinal bool
	var receiverFinal bool
	var receiverCheckpointed bool
	var partyUsedTransferByteCount ByteCount
	result, err := tx.Query(ctx, renderContractIdDays(applyLockedContractCloseReportSql, contractId),
		contractId, party, usedTransferByteCount, server.NowUtc(), checkpoint, reportId == nil, reportId, ContractPartySource, ContractPartyDestination,
		contractCheckpointAfterSenderFinal, contractSenderFinalAfterCheckpoint, contractSenderZeroFinalUnreported, clientReport)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&added.byteCount, &senderFinal, &receiverFinal, &receiverCheckpointed, &partyUsedTransferByteCount))
			added.countedByteCount = contractCountedByteCount(capacity, partyUsedTransferByteCount) -
				contractCountedByteCount(capacity, partyUsedTransferByteCount-added.byteCount)
			applied = true
		}
	})
	// The read predates this statement's own write, which reaches the
	// sender's row only for the sender's own report, and that never follows.
	switch {
	case applied && party == ContractPartyDestination && senderFinal:
		completion = contractCheckpointAfterSenderFinal
	case applied && party == ContractPartySource && !checkpoint && receiverCheckpointed:
		completion = contractSenderFinalAfterCheckpoint
	case applied && party == ContractPartySource && !checkpoint && !receiverFinal && partyUsedTransferByteCount == 0 && (reportId != nil || clientReport):
		// Only a client-origin final authorizes the zero-ACK settlement policy.
		completion = contractSenderZeroFinalUnreported
	}
	// The statement returned the opposing party's state from under the
	// contract lock. A newly applied report without two finals or an ordered
	// completion needs no post-commit reread. Exact retries remain unknown and
	// keep the existing fresh-read recovery path.
	hasSenderFinal := senderFinal || party == ContractPartySource && !checkpoint
	hasReceiverFinal := receiverFinal || party == ContractPartyDestination && !checkpoint
	settlementUnready = applied && completion == contractCheckpointNoCompletion && (!hasSenderFinal || !hasReceiverFinal)
	// A receiver that has not reported is asked for its final now that the
	// sender is done (CLIENTCLOSE.md section 3). One that checkpointed, or a
	// sender final reporting zero acknowledged bytes, settles with this final. A
	// retried final is not applied and asks nothing.
	if applied && party == ContractPartySource && !checkpoint && !receiverFinal && !receiverCheckpointed && 0 < partyUsedTransferByteCount {
		addClientCloseRelayPostCommit(ctx, tx, destinationId, contractId)
	}
	// A checkpoint permits resuming the same contract. A final party close
	// revokes transport permission even when financial settlement is deferred.
	if !checkpoint {
		contractHoleEventInTx(ctx, tx, contractId, sourceId, destinationId, "remove")
	}
	return
}

func settleContract(ctx context.Context, contractId server.Id) (closed bool, returnErr error) {
	return settleContractWithExpiryScope(ctx, contractId, nil)
}

// The report owners' settlement, including retained completion decisions on an
// exact retry (see settleContractWithOptions). The caller keeps the contract in
// its stream: companions may anchor on the closed origin until its original
// deadline and join through that stream, so the membership ends with the
// stream's own expiry, as it does today for a checkpoint left to the expiry
// task. Expiry, repair and prober retirement keep the two-final rule: the
// expiry sweep finalizes checkpoints itself, one party at a time, before it
// settles.
func settleReportedContract(ctx context.Context, contractId server.Id, completion contractCheckpointCompletion) (closed bool, completedCheckpoint bool, returnErr error) {
	return settleContractWithOptions(ctx, contractId, nil, completion, true)
}

func settleContractWithExpiryScope(ctx context.Context, contractId server.Id, scope *contractExpiryRepairScope) (closed bool, returnErr error) {
	closed, _, returnErr = settleContractWithOptions(ctx, contractId, scope, contractCheckpointNoCompletion, false)
	return
}

// Rolls back a completed receiver checkpoint with its failed settlement.
type contractCoveredCheckpointAbort struct{ cause error }

// One party's retained close, checkpoint or final.
type contractCloseRecord struct {
	usedTransferByteCount         ByteCount
	checkpoint                    bool
	conservative                  bool
	completion                    contractCheckpointCompletion
	completionCheckpointByteCount *ByteCount
}

// Party -> retained close. Without the contract lock the read is a hint.
func readContractCloseRecords(ctx context.Context, conn server.PgCanQuery, contractId server.Id) map[ContractParty]contractCloseRecord {
	closes := map[ContractParty]contractCloseRecord{}
	result, err := conn.Query(
		ctx,
		`
            SELECT
                party,
                used_transfer_byte_count,
                checkpoint,
                legacy_checkpoint_byte_count IS NOT NULL,
                settlement_completion,
                settlement_completion_checkpoint_byte_count
            FROM contract_close
            WHERE
                contract_id = $1
            `,
		contractId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var closeParty ContractParty
			var close contractCloseRecord
			server.Raise(result.Scan(
				&closeParty,
				&close.usedTransferByteCount,
				&close.checkpoint,
				&close.conservative,
				&close.completion,
				&close.completionCheckpointByteCount,
			))
			closes[closeParty] = close
		}
	})
	return closes
}

// Whether a report's settlement can act on these closes: two finals settle; a
// receiver checkpoint may complete when the report that completes it is the
// receiver's after the sender's final (decision B) or the sender's final after
// the checkpoint (owner, 2026-10-28); and a client-origin zero-ACK sender final
// settles when the receiver has not reported (owner, 2026-10-28).
// Anything else leaves the contract to a later report or the expiry task.
func contractClosesMaySettle(closes map[ContractParty]contractCloseRecord, completion contractCheckpointCompletion) bool {
	source, sourceOk := closes[ContractPartySource]
	destination, destinationOk := closes[ContractPartyDestination]
	if sourceOk && destinationOk && !source.checkpoint && !destination.checkpoint {
		return true
	}
	if completion == contractSenderZeroFinalUnreported {
		return sourceOk && !source.checkpoint && !destinationOk
	}
	return sourceOk && destinationOk && !source.checkpoint && (!destination.checkpoint || completion != contractCheckpointNoCompletion)
}

// Admission records ordering under the contract lock. A later receiver report
// takes precedence; older writers that changed its count invalidate the sender
// witness. No report id or wall clock is used to infer cross-party order.
func retainedContractCheckpointCompletion(closes map[ContractParty]contractCloseRecord) contractCheckpointCompletion {
	source, sourceOk := closes[ContractPartySource]
	if !sourceOk || source.checkpoint {
		return contractCheckpointNoCompletion
	}
	destination, destinationOk := closes[ContractPartyDestination]
	if !destinationOk {
		if source.completion == contractSenderZeroFinalUnreported {
			return source.completion
		}
		return contractCheckpointNoCompletion
	}
	if destination.checkpoint {
		if destination.completion == contractCheckpointAfterSenderFinal {
			return destination.completion
		}
		if source.completion == contractSenderFinalAfterCheckpoint &&
			source.completionCheckpointByteCount != nil &&
			*source.completionCheckpointByteCount == destination.usedTransferByteCount {
			return source.completion
		}
	}
	return contractCheckpointNoCompletion
}

// Which report, applied under the contract lock, may complete the receiver's
// checkpoint and settle a sender final with it. Values are persisted in
// contract_close.settlement_completion; never renumber them.
type contractCheckpointCompletion int

const (
	contractCheckpointNoCompletion contractCheckpointCompletion = 0
	// a receiver report after the sender's final (owner decision B, 2026-10-10)
	contractCheckpointAfterSenderFinal contractCheckpointCompletion = 1
	// the sender's final after a receiver checkpoint (owner, 2026-10-28)
	contractSenderFinalAfterCheckpoint contractCheckpointCompletion = 2
	// a client-origin sender final reports zero acknowledged bytes while the
	// receiver has not reported (owner, 2026-10-28)
	contractSenderZeroFinalUnreported contractCheckpointCompletion = 3
)

// A private test seam observes each settlement transaction a report opens.
// Production contexts carry none.
type contractSettlementTxTestKey struct{}

func observeContractSettlementTxForTest(ctx context.Context, contractId server.Id) {
	if observe, ok := ctx.Value(contractSettlementTxTestKey{}).(func(server.Id)); ok {
		observe(contractId)
	}
}

// settleContractWithOptions' statements by the contract's id, each bound to
// the contract's day (contract_id_day_bound.go).
var (
	// the contract lock under which a checkpoint completion is decided
	settleContractCompletionLockSql = boundContractIdEqualities(`SELECT destination_id,outcome,dispute,usage_unverified FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, "contract_id=$1", 1)
	// whether the contract holds escrow
	settleContractHasEscrowSql = boundContractIdEqualities(`SELECT balance_id FROM transfer_escrow WHERE contract_id = $1 LIMIT 1`, "contract_id = $1", 1)
	// the outcome owner's lock before a free close
	settleContractOutcomeLockSql = boundContractIdEqualities(`SELECT outcome,transfer_byte_count FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, "contract_id=$1", 1)
)

// Settlement fires when both parties have done a non-checkpoint close. A
// checkpoint means the sender may send again on this contract
// (ReceiveSequence.Run checkpoints its current contract), so it otherwise
// leaves the contract open. Checkpoints that never complete are finalized off
// the request path by the expiry task, which converts them to finals first.
//
// The completion lets a report owner also settle a sender final plus a
// receiver checkpoint, in two orders:
//
//   - contractCheckpointAfterSenderFinal (owner decision B, 2026-10-10): a
//     receiver report applied under the contract lock after the sender's final
//     close had committed, and never applied before: a new report identity, or
//     an id-less report that raised the receiver's retained count. Any other
//     id-less report may retransmit one sent before the sender's final, so its
//     order is unknown. Nothing is sent on a contract after its sender's
//     final, so that receiver has had its chance to count everything the
//     sender sent. The receiver's retained count must cover the sender's exact
//     final count, within the dispute tolerance. It is exact for identified
//     checkpoints and a conservative lower bound for id-less ones; a lower
//     bound below the sender's count cannot be verified, so it waits.
//   - contractSenderFinalAfterCheckpoint (owner, 2026-10-28): the sender's
//     final after the receiver's checkpoint, when the two counts agree within
//     the dispute tolerance either way. The receiver's exit counted what it
//     got and sends nothing more. A sender may report less after the
//     receiver's last count and settle before the receiver answers, but only
//     within the tolerance, so the receiver loses at most half of it.
//
// Admission retains the ordering decision with the aggregate in one commit.
// Exact retries resume it under the contract lock, with the current counts and
// all settlement guards rechecked; report ids and wall clocks prove no
// cross-party order.
//
// contractSenderZeroFinalUnreported (owner, 2026-10-28) settles a client-origin
// sender final reporting zero acknowledged bytes when no receiver report
// exists, completing the receiver's side as a zero final. Zero acknowledged
// bytes do not prove no data was sent; this is the accepted settlement policy.
// Internal legacy closes retain the two-final rule.
// A source with id-less checkpoints is only a lower bound, so
// it never settles here. Neither does a checkpoint beyond the dispute
// tolerance, whose adjudication stays with two finals or the expiry task. Nor
// does a contract whose expiry the expiry task has started (usage_unverified):
// its retained proof predates this report, so the expiry task re-reads the
// report and settles it. The settlement uses the retained per-party counts as
// the expiry task would: the mean for payment, the receiver's for the clock, and
// the smaller for usage. The checkpoint is completed exactly as the expiry
// task completes one, as a zero-byte final, in the settlement's own
// transaction, so later reports see an ordinary two-final contract and a
// failed settlement rolls the completion back.
func settleContractWithOptions(ctx context.Context, contractId server.Id, scope *contractExpiryRepairScope, completion contractCheckpointCompletion, resumeReportedCompletion bool) (closed bool, completedCheckpoint bool, returnErr error) {
	var posts []func() any
	var clockTransferByteCount ByteCount

	// The transaction's first read is a read-committed hint, so taking it
	// before BEGIN changes nothing. A report that can neither settle nor
	// complete the receiver's checkpoint then opens no transaction; the later
	// of two finals settles after its own commit.
	var hint map[ContractParty]contractCloseRecord
	if scope == nil {
		server.Db(ctx, func(conn server.PgConn) {
			hint = readContractCloseRecords(ctx, conn, contractId)
		})
		if resumeReportedCompletion {
			completion = retainedContractCheckpointCompletion(hint)
		}
		if !contractClosesMaySettle(hint, completion) {
			return false, false, nil
		}
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			abort, ok := recovered.(contractCoveredCheckpointAbort)
			if !ok {
				panic(recovered)
			}
			closed, completedCheckpoint, returnErr = false, false, abort.cause
		}
	}()
	observeContractSettlementTxForTest(ctx, contractId)
	contractExpiryContinuationTx(ctx, contractId, scope, func(tx server.PgTx) {
		readCloses := func() map[ContractParty]contractCloseRecord {
			return readContractCloseRecords(ctx, tx, contractId)
		}
		// A final close never changes, and the checkpoint completion below
		// re-reads under the contract lock.
		closes := hint
		if closes == nil {
			closes = readCloses()
		}
		sourceClose, sourceOk := closes[ContractPartySource]
		destinationClose, destinationOk := closes[ContractPartyDestination]

		completedCheckpoint = false
		defer func() {
			// No panic is in flight here: unscoped settlement only returns errors.
			if completedCheckpoint && returnErr != nil {
				panic(contractCoveredCheckpointAbort{cause: returnErr})
			}
		}()
		if completion != contractCheckpointNoCompletion && scope == nil && sourceOk && !sourceClose.checkpoint && (!destinationOk || destinationClose.checkpoint) {
			// The unlocked read is a hint. Decide under the contract lock that
			// every report and settlement owner takes, from a fresh read.
			var destinationId server.Id
			var outcome *ContractOutcome
			var dispute, expiryStarted bool
			err := tx.QueryRow(ctx, renderContractIdDays(settleContractCompletionLockSql, contractId), contractId).Scan(&destinationId, &outcome, &dispute, &expiryStarted)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
			closes = readCloses()
			sourceClose, sourceOk = closes[ContractPartySource]
			destinationClose, destinationOk = closes[ContractPartyDestination]
			if resumeReportedCompletion {
				completion = retainedContractCheckpointCompletion(closes)
			}
			// The accepted zero-final policy uses acknowledged bytes, not proof
			// that no data was sent. A racing receiver report selects its own
			// retained completion decision from this locked snapshot instead.
			zeroFinal := completion == contractSenderZeroFinalUnreported && !destinationOk && sourceClose.usedTransferByteCount == 0
			countsAgree := false
			if sourceOk && destinationOk {
				diff := destinationClose.usedTransferByteCount - sourceClose.usedTransferByteCount
				switch completion {
				case contractCheckpointAfterSenderFinal:
					// the receiver's count covers the sender's exact final
					countsAgree = 0 <= diff && diff <= AcceptableTransfersByteDifference
				case contractSenderFinalAfterCheckpoint:
					// the receiver's exit counted what it got and sends nothing
					// more; the counts agree as two finals must
					countsAgree = -AcceptableTransfersByteDifference <= diff && diff <= AcceptableTransfersByteDifference
				}
			}
			if outcome == nil && !dispute && !expiryStarted &&
				sourceOk && !sourceClose.checkpoint && !sourceClose.conservative &&
				(zeroFinal || destinationOk && destinationClose.checkpoint && countsAgree) {
				// Name the receiver: a self-pair's client id alone resolves to the source.
				applied, _, err := applyContractPartyCloseReportInTx(ctx, tx, contractId, destinationId, ContractPartyDestination, 0, false, nil)
				server.Raise(err)
				if applied {
					completedCheckpoint = true
					if zeroFinal {
						destinationClose = contractCloseRecord{}
						server.AddTxCommitCount(tx, &contractZeroFinalSettledCounter, 1)
					} else {
						destinationClose.checkpoint = false
						server.AddTxCommitCount(tx, &contractCoveredCheckpointCounter, 1)
					}
					destinationOk = true
				}
			}
		}

		sourceUsedTransferByteCount := sourceClose.usedTransferByteCount
		destinationUsedTransferByteCount := destinationClose.usedTransferByteCount

		// Settle only when both parties have closed non-checkpoint. If either
		// side is still a checkpoint, leave the contract open to be resumed; the
		// background expiry task finalizes it if no final close ever arrives.
		if sourceOk && destinationOk && !sourceClose.checkpoint && !destinationClose.checkpoint {
			hasEscrow := false

			result, err := tx.Query(
				ctx,
				renderContractIdDays(settleContractHasEscrowSql, contractId),
				contractId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					hasEscrow = true
				}
			})

			if hasEscrow {
				diff := sourceUsedTransferByteCount - destinationUsedTransferByteCount
				// A legacy lower bound can legitimately fall below an exact peer
				// by more than the tolerance. It cannot explain exceeding that
				// peer. Preserve real disagreements and the ordinary mean payout.
				compatibleBound := sourceClose.conservative && diff < 0 || destinationClose.conservative && 0 < diff
				if math.Abs(float64(diff)) <= AcceptableTransfersByteDifference || compatibleBound {
					// fmt.Printf("CLOSE CONTRACT SETTLE (%s) %s\n", clientId.String(), contractId.String())
					posts, closed, returnErr = settleEscrowForegroundWithExpiryScopeInTx(ctx, tx, contractId, ContractOutcomeSettled, scope)
				} else {
					if scope == nil {
						glog.Infof("[sub]contract[%s]diff %d (%d <> %d)\n", contractId.String(), diff, sourceUsedTransferByteCount, destinationUsedTransferByteCount)
					}
					// fmt.Printf("CLOSE CONTRACT DISPUTE (%s) %s\n", clientId.String(), contractId.String())
					closed = setContractDisputeInTx(ctx, tx, contractId, true)
				}
			} else {
				// The report transaction has ended. Take the outcome owner's
				// lock before interpreting absent escrow as a free close.
				var currentOutcome *ContractOutcome
				var capacity ByteCount
				outcomeErr := tx.QueryRow(ctx, renderContractIdDays(settleContractOutcomeLockSql, contractId), contractId).Scan(&currentOutcome, &capacity)
				if errors.Is(outcomeErr, pgx.ErrNoRows) {
					// The reaper takes no contract lock before it removes the
					// closes and the contract. One removed after its closes were
					// read leaves nothing to settle.
					return
				}
				server.Raise(outcomeErr)
				if currentOutcome != nil {
					return
				}
				returnErr = validateContractFreeSettlementOwnerInTx(ctx, tx, contractId)
				if returnErr != nil {
					return
				}
				closed, returnErr = claimContractOutcomeInTx(ctx, tx, contractId, ContractOutcomeSettled)
				if closed {
					clockTransferByteCount = contractCountedByteCount(capacity, destinationUsedTransferByteCount)
					if returnErr == nil && sourceUsedTransferByteCount == 0 && destinationUsedTransferByteCount == 0 {
						// a zero-usage free contract goes with its rows
						// (contract_zero_usage_close.go)
						deleteZeroUsageContractInTx(ctx, tx, contractId)
					}
				}
			}
		}
		if scope != nil {
			server.Raise(returnErr)
		}
	})

	if returnErr != nil {
		return
	}
	if closed && 0 < clockTransferByteCount {
		posts = append(posts, clockTransferPost(ctx, clockTransferByteCount))
	}
	server.RunPosts(ctx, posts...)
	return
}

func SettleEscrow(ctx context.Context, contractId server.Id, outcome ContractOutcome) (returnErr error) {
	var posts []func() any

	server.Tx(ctx, func(tx server.PgTx) {
		posts, _, returnErr = settleEscrowForegroundInTx(ctx, tx, contractId, outcome)
	}, server.TxReadCommitted, server.OptNoRetry())

	if returnErr != nil {
		return
	}
	server.RunPosts(ctx, posts...)
	return
}

func claimContractOutcomeInTx(
	ctx context.Context,
	tx server.PgTx,
	contractId server.Id,
	outcome ContractOutcome,
) (bool, error) {
	usage, err := contractUsageSnapshotInTx(ctx, tx, contractId, outcome)
	if err != nil {
		return false, err
	}
	return claimContractOutcomeWithUsageInTx(ctx, tx, contractId, outcome, usage)
}

// The usage came from this transaction's locked contract and original reports.
// Keep the guarded outcome write, signed provenance and commit event together.
func claimContractOutcomeWithUsageInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, usage *contractUsageSnapshot) (bool, error) {
	return claimContractOutcomeWithUsageValueInTx(ctx, tx, contractId, outcome, usage, false, nil)
}

// claimContractOutcomeWithUsageValueInTx's outcome writes, bound to the
// contract's day (contract_id_day_bound.go). Each returns what says whether
// the contract is a relayed sidecar contract (relayed_contract_settle.go).
var (
	claimContractOutcomeSql = boundContractIdEqualities(`
            UPDATE transfer_contract
            SET
                outcome = $2,
                close_time = clock_timestamp() AT TIME ZONE 'UTC',
                provider_usage = $3
            WHERE
                contract_id = $1 AND
                outcome IS NULL
            RETURNING close_time, source_id, destination_id,
                payer_network_id, source_network_id, destination_network_id,
                transfer_byte_count, companion_contract_id, create_time
        `, "contract_id = $1", 1)
	// a retired contract's outcome, which also ends its dispute and deadline
	claimRetiredContractOutcomeSql = boundContractIdEqualities(`
            UPDATE transfer_contract
            SET
                outcome = $2,
                close_time = clock_timestamp() AT TIME ZONE 'UTC',
                provider_usage = $3,
                dispute = false,
                usage_unverified = true,
                expiration_time = LEAST(COALESCE(expiration_time, $4), $4)
            WHERE
                contract_id = $1 AND
                outcome IS NULL
            RETURNING close_time, source_id, destination_id,
                payer_network_id, source_network_id, destination_network_id,
                transfer_byte_count, companion_contract_id, create_time
        `, "contract_id = $1", 1)
)

// Forced reconciliation can retain an existing raw snapshot exactly, including
// damaged historical evidence. It never replaces immutable attribution.
//
// A deadline close passes its retirement time. The outcome write then also
// clears the dispute, marks the usage unverified and caps the stored expiration
// at that time, in the same row version. Retiring with a separate UPDATE first
// wrote one more full row version per close: by its deadline a contract's page
// is usually full, so that version moved page and added an entry to every
// transfer_contract index, only to be replaced by the outcome before commit.
func claimContractOutcomeWithUsageValueInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, usage any, reconcile bool, retirementTime *time.Time) (bool, error) {
	ctx = providerWorkSessionContext(ctx)
	claimed, err := claimContractOutcomeRowInTx(ctx, tx, contractId, outcome, usage, retirementTime)
	if err != nil || claimed == nil {
		return false, err
	}
	server.AddTxCommitCount(tx, &contractClosedCounter, 1)
	// The terminal commit also retires the contract's queued scheduled close.
	if _, err := removeScheduledContractClosesInTx(ctx, tx, []server.Id{contractId}); err != nil {
		return false, err
	}
	providerWorkRetainOutcomeWithEvidencePolicyInTx(ctx, tx, contractId, outcome, claimed.closedAt, reconcile)
	contractHoleEventInTx(ctx, tx, contractId, claimed.sourceId, claimed.destinationId, "remove")
	if err := settleClaimedRelayedContractInTx(ctx, tx, contractId, claimed, outcome); err != nil {
		return false, err
	}
	return true, nil
}

// A contract's row as its outcome write returns it (claimContractOutcomeSql).
type claimedContractOutcome struct {
	// the database clock of the outcome write, which the signed original uses
	closedAt      time.Time
	sourceId      server.Id
	destinationId server.Id
	// the shape that makes a relayed sidecar contract
	// (relayedContractCandidate)
	payerNetworkId       *server.Id
	sourceNetworkId      server.Id
	destinationNetworkId server.Id
	transferByteCount    ByteCount
	companionContractId  *server.Id
	createTime           time.Time
}

// The outcome write alone. Only an open contract is claimed: one whose
// outcome is already set returns nil and no error.
func claimContractOutcomeRowInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, usage any, retirementTime *time.Time) (*claimedContractOutcome, error) {
	// Return the database clock from the outcome write, avoiding another round
	// trip while grants are held. The signed original uses this exact stored time.
	// The same row says whether the contract is a relayed sidecar contract,
	// whose debit the claim journals (relayed_contract_settle.go).
	claimSql := claimContractOutcomeSql
	claimArgs := []any{contractId, outcome, usage}
	if retirementTime != nil {
		claimSql = claimRetiredContractOutcomeSql
		claimArgs = append(claimArgs, *retirementTime)
	}
	claimed := &claimedContractOutcome{}
	err := tx.QueryRow(ctx, renderContractIdDays(claimSql, contractId), claimArgs...).Scan(
		&claimed.closedAt, &claimed.sourceId, &claimed.destinationId,
		&claimed.payerNetworkId, &claimed.sourceNetworkId, &claimed.destinationNetworkId,
		&claimed.transferByteCount, &claimed.companionContractId, &claimed.createTime,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// DESIGN.md 20.6: a relayed sidecar contract debits its settled count once,
// in the transaction that claimed its outcome, whichever close site claimed
// it. Only a row with the shape pays the escrow check, so escrow and free
// contracts add no read.
func settleClaimedRelayedContractInTx(ctx context.Context, tx server.PgTx, contractId server.Id, claimed *claimedContractOutcome, outcome ContractOutcome) error {
	if !relayedContractCandidate(claimed.payerNetworkId, claimed.sourceNetworkId, claimed.destinationNetworkId, claimed.transferByteCount, claimed.companionContractId) {
		return nil
	}
	var hasEscrow bool
	server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transfer_escrow WHERE contract_id = $1)`, contractId).Scan(&hasEscrow))
	if hasEscrow {
		return nil
	}
	return settleRelayedContractInTx(ctx, tx, contractId, *claimed.payerNetworkId, claimed.createTime, outcome)
}

// contractParticipantsInTx returns the service side of a contract: the
// non-payer endpoint (the egress hop), the intermediary clients persisted for
// its stream, and the extenders the endpoints were connected through. The
// participant set deliberately still contains clients on the origin network;
// settlement uses the full set as the even-split denominator, then suppresses
// those ineligible shares.
func contractParticipantsInTx(
	ctx context.Context,
	tx server.PgTx,
	contractId server.Id,
) (
	participants []ContractParticipant,
	originNetworkId server.Id,
	returnErr error,
) {
	return contractParticipantsWithUsageOriginInTx(ctx, tx, contractId, nil)
}

// Uses an explicit retained service direction for subnet accounting while the
// billing caller keeps its existing payer/companion direction.
func contractParticipantsWithUsageOriginInTx(
	ctx context.Context,
	tx server.PgTx,
	contractId server.Id,
	usageOriginIsSource *bool,
) (participants []ContractParticipant, originNetworkId server.Id, returnErr error) {
	var sourceNetworkId server.Id
	var sourceId server.Id
	var destinationNetworkId server.Id
	var destinationId server.Id
	var payerNetworkId *server.Id
	var companionContractId *server.Id
	var streamId *server.Id
	found := false

	result, err := tx.Query(
		ctx,
		renderContractIdDays(contractParticipantOwnerSql, contractId),
		contractId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			found = true
			server.Raise(result.Scan(
				&sourceNetworkId,
				&sourceId,
				&destinationNetworkId,
				&destinationId,
				&payerNetworkId,
				&companionContractId,
				&streamId,
			))
		}
	})
	if !found {
		returnErr = fmt.Errorf("Contract not found while loading participants: %s", contractId.String())
		return
	}
	return contractParticipantsFromOwnerInTx(ctx, tx, contractId, contractParticipantOwner{
		sourceNetworkId: sourceNetworkId, sourceId: sourceId,
		destinationNetworkId: destinationNetworkId, destinationId: destinationId,
		payerNetworkId: payerNetworkId, companionContractId: companionContractId, streamId: streamId,
	}, usageOriginIsSource)
}

// A contract's parties, payer and stream, bound to its day
// (contract_id_day_bound.go).
var contractParticipantOwnerSql = boundContractIdEqualities(`
			SELECT
				source_network_id,
				source_id,
				destination_network_id,
				destination_id,
				payer_network_id,
				companion_contract_id,
				stream_id
			FROM transfer_contract
			WHERE contract_id = $1
		`, "contract_id = $1", 1)

// The retained participants of a contract: its stream's members, read only
// when the contract has a stream, then its extenders. Both are bound to the
// contract's day.
var (
	contractParticipantStreamSql = boundContractIdEqualities(`SELECT contract_participant.client_id,contract_participant.network_id
            FROM transfer_contract INNER JOIN contract_participant ON
                contract_participant.stream_id=transfer_contract.stream_id
            WHERE transfer_contract.contract_id=$1`, "transfer_contract.contract_id=$1", 1)
	contractParticipantExtenderSql = boundContractIdEqualities(`SELECT client_id,network_id FROM contract_extender WHERE contract_id=$1`, "contract_id=$1", 1)
)

// Reuse only the locked contract's header. Shared stream membership is not
// protected by this contract's lock, so each caller still reads fresh rows.
func contractParticipantsFromOwnerInTx(ctx context.Context, tx server.PgTx, contractId server.Id, owner contractParticipantOwner, usageOriginIsSource *bool) ([]ContractParticipant, server.Id, error) {
	retained := []ContractParticipant{}
	read := func(query string) {
		rows, err := tx.Query(ctx, renderContractIdDays(query, contractId), contractId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var participant ContractParticipant
				server.Raise(rows.Scan(&participant.ClientId, &participant.NetworkId))
				retained = append(retained, participant)
			}
		})
	}
	if owner.streamId != nil {
		read(contractParticipantStreamSql)
	}
	read(contractParticipantExtenderSql)
	return contractParticipantsFromRows(contractId, owner, usageOriginIsSource, retained)
}

// evenContractPayoutShare partitions a non-negative integer exactly. Stable
// participant ordering makes the at-most-one-unit remainder deterministic.
func evenContractPayoutShare(total int64, participantIndex int, participantCount int) int64 {
	if total <= 0 || participantCount <= 0 {
		return 0
	}
	share := total / int64(participantCount)
	if int64(participantIndex) < total%int64(participantCount) {
		share += 1
	}
	return share
}

// The billing split: each funding balance's payout bytes and revenue, divided
// evenly over the contract's participants into one sweep per balance and
// provider network. The sweeps are its only output. Settlement stopped
// projecting them into lifetime provider totals on 2026-11-11, since nothing
// read those totals (BILLING-SPLIT.md).
func allocateContractParticipantPayouts(
	contractParticipants []ContractParticipant,
	originNetworkId server.Id,
	sweepPayouts map[server.Id]sweepPayout,
) map[participantSweepKey]*participantSweepPayout {
	participantSweepPayouts := map[participantSweepKey]*participantSweepPayout{}
	balanceIds := make([]server.Id, 0, len(sweepPayouts))
	for balanceId := range sweepPayouts {
		balanceIds = append(balanceIds, balanceId)
	}
	slices.SortFunc(balanceIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})

	// Allocate the delta between cumulative even shares, rather than splitting
	// each funding balance from zero. Otherwise every small per-balance
	// remainder would go to the same first participant and the contract total
	// would not be even. UUID ordering makes the balance traversal stable while
	// the full (pre-eligibility) allocation for every balance still reconciles to
	// that balance's exact byte and revenue totals.
	var cumulativeByteCount ByteCount
	var cumulativePayout NanoCents
	for _, balanceId := range balanceIds {
		sweepPayout := sweepPayouts[balanceId]
		previousCumulativeByteCount := cumulativeByteCount
		previousCumulativePayout := cumulativePayout
		cumulativeByteCount += sweepPayout.payoutByteCount
		cumulativePayout += sweepPayout.payout
		for participantIndex, participant := range contractParticipants {
			participantByteCount := ByteCount(
				evenContractPayoutShare(
					int64(cumulativeByteCount),
					participantIndex,
					len(contractParticipants),
				) - evenContractPayoutShare(
					int64(previousCumulativeByteCount),
					participantIndex,
					len(contractParticipants),
				),
			)
			participantPayout := NanoCents(
				evenContractPayoutShare(
					int64(cumulativePayout),
					participantIndex,
					len(contractParticipants),
				) - evenContractPayoutShare(
					int64(previousCumulativePayout),
					participantIndex,
					len(contractParticipants),
				),
			)

			// A service hop on the payer/origin network represents
			// same-network traffic. Its precomputed even share is omitted, not
			// transferred to the remaining participants. Every network
			// contract has its network as payer, so its receiving client and
			// any same-network hop earn nothing (subscription_network_escrow.go).
			if contractShareIsIntraNetwork(participant.NetworkId, originNetworkId) ||
				(participantByteCount <= 0 && participantPayout <= 0) {
				continue
			}

			key := participantSweepKey{
				balanceId: balanceId,
				networkId: participant.NetworkId,
			}
			// Payout wallets are network-scoped and the sweep primary key is
			// per network. If two hops belong to one eligible network, their
			// shares combine in the network's sweep, and providerPayouts keeps
			// each client's own share. Every sweep written here carries
			// providerPayouts, so no reader needs the sweep's destination_id,
			// which only rows from before provider_payouts use.
			participantSweep := participantSweepPayouts[key]
			if participantSweep == nil {
				participantSweep = &participantSweepPayout{}
				participantSweepPayouts[key] = participantSweep
			}
			participantSweep.payoutByteCount += participantByteCount
			participantSweep.payout += participantPayout
			participantSweep.providerPayouts = append(participantSweep.providerPayouts, contractProviderPayout{
				ClientId: participant.ClientId, PayoutByteCount: participantByteCount, PayoutNanoCents: participantPayout,
			})
		}
	}
	return participantSweepPayouts
}

// Keep both lookups parameterized: historical contract cardinality estimates
// can otherwise launch parallel workers for a single contract's small escrow.
// The offset fences prevent flattening without limiting rows or ordering ties.
// The escrows are charged in the funding order (transfer_balance_funding_order.go):
// a contract that a paid Pro grant and a later grant funded together charges the
// paid Pro grant first, as admission reserved it first.
// The escrow read is bound to the contract's day (contract_id_day_bound.go), as
// settlementReservationRowsSQL's: its contract id is the outer row's, so
// without the bound even a custom plan keeps every escrow partition.
var settlementEscrowReadSql = `
    SELECT
        selected_escrow.balance_id,
        selected_escrow.balance_byte_count,
        selected_balance.start_balance_byte_count,
        selected_balance.net_revenue_nano_cents
    FROM unnest(ARRAY[$1::uuid]) AS requested_contract(contract_id)
    CROSS JOIN LATERAL (
        SELECT balance_id, balance_byte_count
        FROM transfer_escrow
        WHERE contract_id = requested_contract.contract_id AND ` + contractIdDaysBoundSql("contract_id") + `
        OFFSET 0
    ) AS selected_escrow
    CROSS JOIN LATERAL (
        SELECT start_balance_byte_count, net_revenue_nano_cents, end_time,
            ` + transferBalanceFundsFirstSql + ` AS funds_first
        FROM transfer_balance
        WHERE balance_id = selected_escrow.balance_id
        OFFSET 0
    ) AS selected_balance
    ORDER BY selected_balance.funds_first DESC, selected_balance.end_time ASC
`

// Computes the floor mean of two non-negative reports without summing them.
// Valid reports can each reach the full signed storage limit.
func meanContractByteCount(first, second ByteCount) (ByteCount, error) {
	if first < 0 || second < 0 {
		return 0, fmt.Errorf("negative contract close byte count")
	}
	lower, upper := min(first, second), max(first, second)
	return lower + (upper-lower)/2, nil
}

// The original synchronous settlement: a legacy reservation writes its
// earnings, escrow metadata and provider display totals in posts after the
// caller's commit. Production callers use the foreground owner below.
func settleEscrowInTx(
	ctx context.Context,
	tx server.PgTx,
	contractId server.Id,
	outcome ContractOutcome,
) (posts []func() any, closed bool, returnErr error) {
	return settleEscrowWithOptionsInTx(ctx, tx, contractId, outcome, false, true)
}

func settleEscrowForegroundInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome) ([]func() any, bool, error) {
	return settleEscrowForegroundWithExpiryScopeInTx(ctx, tx, contractId, outcome, nil)
}

// Ordinary and scoped closes use the same durable debit owner. The caller's
// expiry transaction already enforces its scope before this continuation. A
// scoped repair's debits wait for the flush chain's own pass: its debit workers
// finish independently of the deadline that the repair's contracts share
// (subscription_contract_redis_expiry_repair.go), and a wake would add a Redis
// call that a stalled Redis lets spend that deadline. The wake outlives its
// caller's cancellation, so only its own timeout would bound it.
func settleEscrowForegroundWithExpiryScopeInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, scope *contractExpiryRepairScope) ([]func() any, bool, error) {
	return settleEscrowWithOptionsInTx(ctx, tx, contractId, outcome, true, scope == nil)
}

// settleEscrowWithOptionsInTx's statements by the contract's id, each bound to
// the contract's day (contract_id_day_bound.go).
var (
	// the contract lock, taken before any balance lock
	settleEscrowContractLockSql = boundContractIdEqualities(`SELECT contract_id FROM transfer_contract WHERE contract_id = $1 FOR UPDATE`, "contract_id = $1", 1)
	// the escrow's reservation mode
	settleEscrowModeSql = boundContractIdEqualities(`SELECT COALESCE(bool_and(redis_reserved),false),count(*)>0 FROM transfer_escrow WHERE contract_id=$1`, "contract_id=$1", 1)
	// a native close's escrow balances
	settleEscrowBalanceIdsSql = boundContractIdEqualities(`SELECT balance_id FROM transfer_escrow WHERE contract_id=$1 ORDER BY balance_id`, "contract_id=$1", 1)
	// a legacy close's escrow balances, locked
	settleEscrowLegacyBalanceLockSql = boundContractIdEqualities(`
		SELECT transfer_balance.balance_id
		FROM transfer_balance INNER JOIN transfer_escrow USING (balance_id)
		WHERE transfer_escrow.contract_id=$1
		ORDER BY transfer_balance.balance_id FOR UPDATE OF transfer_balance
	`, "transfer_escrow.contract_id=$1", 1)
)

// A native close's debit of one balance, applied later by the debit worker.
const settlementDebitJournalInsertSql = `INSERT INTO transfer_debit_journal
                (contract_id,balance_id,debit_byte_count,shard) VALUES($1,$2,$3,$4)`

// Current Redis contracts append independent consumption records. A legacy
// (unmarked) reservation, admitted before Redis admission became the only
// path, settles in the caller's transaction through its original atomic
// debit/outcome path. With inlineFinancial that transaction also commits its
// exact earnings, escrow metadata and durable mirror owners, as the retired
// legacy settlement queue's worker did (PARTITION-MAINTENANCE-PLAN.md, Part B).
// Settlement writes no lifetime provider totals (BILLING-SPLIT.md).
//
// With wakeDebitFlush, a journaled debit's posts kick its partition's
// backed-off flush chain.
//
// The statements go out in fewer round trips than one each
// (subscription_settlement_round_trips.go): a native close's take four round
// trips here where they took one each, twelve or more.
func settleEscrowWithOptionsInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, inlineFinancial bool, wakeDebitFlush bool) (posts []func() any, closed bool, returnErr error) {
	if settle, ok := ctx.Value(contractSettlementTestKey{}).(contractSettlementFunc); ok {
		return settle(ctx, tx, contractId, outcome, inlineFinancial, wakeDebitFlush)
	}
	// CloseContract already owns the contract lock; direct and recovery
	// settlement must acquire it before balance locks to keep the same lock
	// order. The immutable reservation mode is read under the owning contract
	// lock. Both go in the first round trip, with a native close's balances
	// and settlement owner (readSettlementHeadInTx).
	head := readSettlementHeadInTx(ctx, tx, contractId)
	asyncDebit, hasEscrow := head.asyncDebit, head.hasEscrow
	lockedBalanceIds, settlementRows, settlementRowsErr := head.balanceIds, head.owner, head.ownerErr
	if !asyncDebit {
		// Current contracts must never queue behind another contract's grant
		// debit: a native close writes no shared grant and publishes no queued
		// task, so it needs no ownership beyond the contract lock it holds. A
		// legacy close owns its grants and locks their balances, then reads
		// its owner under those locks.
		admitted, ownershipErr := tryLegacyFinancialOwnershipInTx(ctx, tx, []server.Id{contractId})
		if ownershipErr != nil {
			return nil, false, ownershipErr
		}
		if !admitted {
			return nil, false, errTransferBalanceOwnershipBusy
		}
		result, err := tx.Query(ctx, renderContractIdDays(settleEscrowLegacyBalanceLockSql, contractId), contractId)
		lockedBalanceIds = []server.Id{}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var balanceId server.Id
				server.Raise(result.Scan(&balanceId))
				lockedBalanceIds = append(lockedBalanceIds, balanceId)
			}
		})
		settlementRows, settlementRowsErr = readContractSettlementRowsInTx(ctx, tx, contractId)
	}
	if settlementRowsErr != nil {
		return nil, false, settlementRowsErr
	}
	settlementOwner, err := resolveContractSettlementOwnerInTx(ctx, tx, contractId, settlementRows)
	if err != nil {
		return nil, false, err
	}

	var usedTransferByteCount ByteCount
	var clockTransferByteCount ByteCount
	usedTransferByteCount, clockTransferByteCount, returnErr = contractSettlementReportAmounts(settlementOwner.reports, outcome)
	if returnErr != nil {
		return
	}
	// The payer reserved the contract's size and pays at most that, as at the
	// deadline (reconcileContractAtDeadlineInTx).
	usedTransferByteCount = contractCountedByteCount(settlementOwner.capacity, usedTransferByteCount)
	clockTransferByteCount = contractCountedByteCount(settlementOwner.capacity, clockTransferByteCount)

	// The participants refuse a contract without an origin before they look
	// at a row. Such a settlement sends its participant reads alone and stops
	// with their refusal, as it always has: no reservation lock follows.
	if _, _, _, originErr := contractOrigin(contractId, settlementOwner.participants, nil); originErr != nil {
		_, _, returnErr = contractParticipantsFromOwnerInTx(ctx, tx, contractId, settlementOwner.participants, nil)
		return
	}
	// The usage snapshot's own facts come from the owner alone. Its error is
	// returned where the snapshot was always taken, below.
	usage, usageByteCount, usageReadsParticipants, usageErr := settlementOwner.usageSnapshotPlan(outcome)
	// The payout participants, the reservation lock and the escrow read share
	// the second round trip. A native close's usage participants follow them:
	// a native close has no exact reservation, so it sends nothing between
	// (readSettlementRowsInTx).
	rows := readSettlementRowsInTx(ctx, tx, contractId, settlementOwner.participants, lockedBalanceIds,
		asyncDebit && usageErr == nil && usageReadsParticipants)
	contractParticipants, originNetworkId, err := contractParticipantsFromRows(contractId, settlementOwner.participants, nil, rows.payoutRetained)
	if err != nil {
		returnErr = err
		return
	}

	// Keep each positive reservation's exact tuple stable through the outcome
	// transition, including when a legacy writer does not take balance locks.
	positiveReservations, redisReservations := rows.positive, rows.approximate

	// order balances in the funding order: paid Pro grants first, then by end
	// date, ascending; take from the earlier before the later; behind the
	// escrow_draw_order gate, in DESIGN.md 20.9's draw order, the credit line last
	// (readSettlementRowsInTx reads them)
	escrows := rows.escrows
	sweepPayouts, returnErr := contractSettlementSweepPayouts(usedTransferByteCount, escrows)
	if returnErr != nil {
		return
	}

	participantSweepPayouts := allocateContractParticipantPayouts(
		contractParticipants,
		originNetworkId,
		sweepPayouts,
	)

	reservationSnapshots := readSettlementNetEscrowSnapshots(ctx, tx, settlementReservationIds(positiveReservations))
	if usageErr != nil {
		return nil, false, usageErr
	}
	if usageReadsParticipants {
		if rows.usageRead && len(positiveReservations) == 0 {
			usage, err = settlementOwner.usageSnapshotFromRows(contractId, usageByteCount, rows.usageRetained)
		} else {
			// read after the reservation snapshots, one statement at a time
			usage, err = settlementOwner.usageSnapshotInTx(ctx, tx, contractId, outcome)
		}
		if err != nil {
			return nil, false, err
		}
	}
	if asyncDebit && len(positiveReservations) == 0 {
		// A native close writes no balance, reservation snapshot, escrow
		// metadata or mirror; its claim's writes share a round trip.
		return claimNativeSettlementOutcomeInTx(ctx, tx, nativeSettlementOutcome{
			contractId:              contractId,
			outcome:                 outcome,
			usage:                   usage,
			participants:            settlementOwner.participants,
			hasEscrow:               hasEscrow,
			usedTransferByteCount:   usedTransferByteCount,
			clockTransferByteCount:  clockTransferByteCount,
			balanceIds:              lockedBalanceIds,
			sweepPayouts:            sweepPayouts,
			participantSweepPayouts: participantSweepPayouts,
			wakeDebitFlush:          wakeDebitFlush,
		})
	}
	closed, returnErr = claimContractOutcomeWithUsageInTx(ctx, tx, contractId, outcome, usage)
	if returnErr != nil || !closed {
		return
	}
	// The outcome claim runs once per contract, so the paying client's billable
	// bytes are metered once (network_client_data_cap_model.go): a redis
	// increment after the commit, for the client billing pays from. A crash
	// before the post under-counts; nothing re-meters a contract.
	if hasEscrow && 0 < usedTransferByteCount {
		if payerClientId, _, _, err := contractOrigin(contractId, settlementOwner.participants, nil); err == nil {
			meteredByteCount := usedTransferByteCount
			posts = append(posts, func() any {
				RecordClientDataUsage(ctx, payerClientId, meteredByteCount, server.NowUtc())
				return nil
			})
		}
	}
	if asyncDebit {
		// Journal insertion and outcome claim share a commit. No provider payout
		// row is used as a proxy for payer consumption or as the replay fence.
		for _, balanceId := range lockedBalanceIds {
			server.RaisePgResult(tx.Exec(ctx, settlementDebitJournalInsertSql,
				contractId, balanceId, sweepPayouts[balanceId].payoutByteCount, transferDebitShard(balanceId)))
		}
		if wakeDebitFlush && 0 < len(lockedBalanceIds) {
			// After the commit, a backed-off flush chain of these partitions
			// is kicked; an active one is not touched.
			posts = append(posts, transferDebitWakePost(ctx, lockedBalanceIds))
		}
	} else {
		for _, balanceId := range lockedBalanceIds {
			if payout := sweepPayouts[balanceId].payoutByteCount; payout > 0 {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance
                    SET balance_byte_count=balance_byte_count-$2 WHERE balance_id=$1`, balanceId, payout))
			}
		}
	}
	publishSettlementNetEscrowSnapshots(ctx, tx, reservationSnapshots, positiveReservations, true)
	if 0 < clockTransferByteCount {
		posts = append(posts, legacySettlementClockPost(ctx, clockTransferByteCount))
	}

	// run all the posts in parallel in as small blocks as reasonable to minimize the work for serialization errors

	if 0 < len(sweepPayouts) {
		metadataPost := func() any {
			server.Tx(ctx, func(tx server.PgTx) {
				settleEscrowMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts)
			}, server.TxReadCommitted, server.OptNoRetry())
			return nil
		}
		if inlineFinancial && !asyncDebit {
			// Only the synchronous branch actually owns the grant rows. Reuse
			// its exact reservation locks and already-advanced snapshots when
			// they cover every metadata target; unusual sets retain fresh locks.
			if !settleEscrowOwnedMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts, positiveReservations, reservationSnapshots) {
				settleEscrowMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts)
			}
			metadataPost = func() any { return nil }
		}

		if 0 < len(participantSweepPayouts) {
			writePayouts := func(tx server.PgTx) {
				server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
					for key, payout := range participantSweepPayouts {
						batch.Queue(participantSweepInsertSQL, contractId, key.balanceId, key.networkId,
							payout.payoutByteCount, payout.payout, payout.providerPayouts)
					}
				})
			}
			if inlineFinancial || asyncDebit {
				// Required earnings commit with the outcome and debit authority.
				// The Redis debit worker cannot reconstruct a lost payout callback;
				// these per-contract rows do not lock a shared payer or provider.
				writePayouts(tx)
			} else {
				posts = append(posts, func() any {
					server.Tx(ctx, writePayouts, server.TxReadCommitted)
					return nil
				})
			}
		}

		mirrorBalanceIds := make([]server.Id, 0, len(sweepPayouts))
		for balanceId, sweepPayout := range sweepPayouts {
			if 0 < sweepPayout.escrowBalanceByteCount && positiveReservations[balanceId] > 0 {
				mirrorBalanceIds = append(mirrorBalanceIds, balanceId)
			}
		}
		if len(mirrorBalanceIds) > 0 {
			mirrorPost := func() any {
				refreshNetEscrow(ctx, mirrorBalanceIds)
				return nil
			}
			if inlineFinancial {
				// One durable owner per balance coalesces every close, including a
				// cache hit that can be invalidated before this post gets to run.
				queueLegacyNetEscrowMirrorsInTx(ctx, tx, mirrorBalanceIds)
				mirrorPost = legacySettlementMirrorPost(ctx, mirrorBalanceIds)
			}
			if len(reservationSnapshots) < len(positiveReservations) {
				// A cold mirror must follow this metadata attempt: otherwise it
				// can warm the preceding revision after metadata already read a
				// cache miss, only to be invalidated by its harmless settled flag.
				// Keep both in one independently replayable post, with no channel
				// dependency on another callback that could be lost. As with the
				// separate posts, report metadata errors and still try the mirror.
				posts = append(posts, func() any {
					server.HandleError(func() { metadataPost() })
					return mirrorPost()
				})
			} else {
				posts = append(posts, metadataPost, mirrorPost)
			}
		} else if !asyncDebit {
			posts = append(posts, metadataPost)
		}
	}

	// The durable debit worker alone updates marked escrow metadata and releases
	// its Redis reservation after the debit commit. A foreground metadata post
	// can race that same row; releasing earlier also duplicates its cleanup work.
	// Retain the original reservation until the worker confirms consumption.
	// Unusual mixed-mode reservations keep their existing reconciliation path.
	if len(redisReservations) > 0 && !asyncDebit {
		posts = append(posts, func() any {
			ReconcileRedisContractReservation(ctx, contractId)
			return nil
		})
	}

	// Exact earnings remain in the sweep ledger. Settlement no longer adds
	// them to lifetime provider totals (account_balance.provided_* and the
	// {account_balance_<id>} Redis counters): nothing read those totals, and
	// each settled contract queued one task row to write them.
	return
}

type sweepPayout struct {
	escrowBalanceByteCount ByteCount
	payoutByteCount        ByteCount
	returnByteCount        ByteCount
	payout                 NanoCents
}

type participantSweepKey struct {
	balanceId server.Id
	networkId server.Id
}

type participantSweepPayout struct {
	payoutByteCount ByteCount
	payout          NanoCents
	providerPayouts []contractProviderPayout
}

// The account sweep remains network-scoped; this immutable allocation keeps
// each provider's byte/revenue share for subnet eligibility and attribution.
type contractProviderPayout struct {
	ClientId        server.Id `json:"client_id"`
	PayoutByteCount ByteCount `json:"payout_byte_count"`
	PayoutNanoCents NanoCents `json:"payout_nano_cents"`
}

// `server.ComplexValue`
func (self *sweepPayout) Values() []any {
	return []any{
		self.payoutByteCount,
		self.returnByteCount,
		self.payout,
	}
}

func SetContractDispute(ctx context.Context, contractId server.Id, dispute bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		setContractDisputeInTx(ctx, tx, contractId, dispute)
	})
}

func setContractDisputeInTx(
	ctx context.Context,
	tx server.PgTx,
	contractId server.Id,
	dispute bool,
) bool {
	var sourceId, destinationId server.Id
	err := tx.QueryRow(
		ctx,
		`
            UPDATE transfer_contract
            SET
                dispute = $2,
                close_time = $3
            WHERE
                contract_id = $1 AND
                outcome IS NULL
            RETURNING source_id, destination_id
        `,
		contractId,
		dispute,
		server.NowUtc(),
	).Scan(&sourceId, &destinationId)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	server.Raise(err)
	operation := "remove"
	if !dispute {
		// Reopening requires the complete close predicate; let background source
		// reconciliation restore it rather than guessing from one updated flag.
		operation = "invalidate"
	}
	contractHoleEventInTx(ctx, tx, contractId, sourceId, destinationId, operation)
	return true
}

func GetOpenContractIdsWithNoPartialClose(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
) map[server.Id]bool {
	contractIds := map[server.Id]bool{}
	for contractId, parties := range GetOpenContractIds(ctx, sourceId, destinationId) {
		if len(parties) == 0 {
			contractIds[contractId] = true
		}
	}
	return contractIds
}

func GetOpenContractIdsWithPartialClose(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
) map[server.Id]ContractParty {
	contractIdPartialCloseParties := map[server.Id]ContractParty{}
	for contractId, parties := range GetOpenContractIds(ctx, sourceId, destinationId) {
		switch len(parties) {
		case 1:
			contractIdPartialCloseParties[contractId] = parties[0]
		case 2:
			// Both sides have a close row. If exactly one is
			// `ContractPartyCheckpoint` (one side done, the other only paused via
			// `CheckpointContract`), surface it under the non-checkpoint party so
			// callers (e.g. test cleanup) finalize it like a 1-party partial close.
			// Otherwise the cleanup loop misses it and its escrow stays deducted.
			var nonCheckpoint ContractParty
			checkpointCount := 0
			for _, p := range parties {
				if p == ContractPartyCheckpoint {
					checkpointCount += 1
				} else {
					nonCheckpoint = p
				}
			}
			if checkpointCount == 1 {
				contractIdPartialCloseParties[contractId] = nonCheckpoint
			}
		}
	}
	return contractIdPartialCloseParties
}

// contract id -> partially closed contract party, or "" if none
func GetOpenContractIds(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
) map[server.Id][]ContractParty {
	contractIdPartialCloseParties := map[server.Id][]ContractParty{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    transfer_contract.contract_id,
                    contract_close.party,
                    contract_close.checkpoint
                FROM transfer_contract

                LEFT JOIN contract_close ON contract_close.contract_id = transfer_contract.contract_id

                WHERE
					-- Use the opaque equivalent predicate so unrelated
					-- false-zero open/outcome indexes are ineligible.
					(CASE WHEN transfer_contract.outcome IS NULL THEN transfer_contract.dispute = false ELSE false END) AND
                    transfer_contract.source_id = $1 AND
                    transfer_contract.destination_id = $2
            `,
			sourceId,
			destinationId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var contractId server.Id
				var party_ *ContractParty
				var checkpoint_ *bool
				server.Raise(result.Scan(&contractId, &party_, &checkpoint_))
				var party ContractParty
				if party_ != nil {
					party = *party_
				}
				var checkpoint bool
				if checkpoint_ != nil {
					checkpoint = *checkpoint_
				}
				// there can be up to two rows per contractId (one checkpoint)
				// non-checkpoint takes precedence
				// if checkpoint {
				// 	if contractIdPartialCloseParties[contractId] == "" {
				// 		contractIdPartialCloseParties[contractId] = ContractPartyCheckpoint
				// 	}
				// } else {
				// 	contractIdPartialCloseParties[contractId] = party
				// }
				if checkpoint {
					contractIdPartialCloseParties[contractId] = append(contractIdPartialCloseParties[contractId], ContractPartyCheckpoint)
				} else if party != "" {
					contractIdPartialCloseParties[contractId] = append(contractIdPartialCloseParties[contractId], party)
				} else if _, ok := contractIdPartialCloseParties[contractId]; !ok {
					contractIdPartialCloseParties[contractId] = []ContractParty{}
				}
			}
		})
	})

	return contractIdPartialCloseParties
}

// expired contracts are open:
// - 2 closes - one non-checkpoint party and one checkpoint
// TODO - 0 closes can be used if the contract has a max lived time
// TODO   add this to the protocol
// TODO there may be some overlap with https://github.com/bringyour/bringyour/commit/4a8150083083161be04737f0cc4b087906d9b449
func GetExpiredOpenContractIds(
	ctx context.Context,
	contractCloseTimeout time.Duration,
) map[server.Id]bool {
	contractIdPartialCloseParties := map[server.Id]map[ContractParty]bool{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    transfer_contract.contract_id,
                    contract_close.party,
                    contract_close.checkpoint
                FROM transfer_contract

                INNER JOIN contract_close ON
                    contract_close.contract_id = transfer_contract.contract_id AND
                    contract_close.close_time < $1

                WHERE
                    transfer_contract.open = true
            `,
			// in UTC, as close_time holds it
			server.NowUtc().Add(-contractCloseTimeout),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var contractId server.Id
				var party_ *ContractParty
				var checkpoint_ *bool
				server.Raise(result.Scan(&contractId, &party_, &checkpoint_))
				var party ContractParty
				if party_ != nil {
					party = *party_
				}
				var checkpoint bool
				if checkpoint_ != nil {
					checkpoint = *checkpoint_
				}
				if checkpoint {
					party = ContractPartyCheckpoint
				}
				partialCloseParties, ok := contractIdPartialCloseParties[contractId]
				if !ok {
					partialCloseParties = map[ContractParty]bool{}
					contractIdPartialCloseParties[contractId] = partialCloseParties
				}
				partialCloseParties[party] = true
			}
		})
	})

	contractIdCloses := map[server.Id]bool{}
	for contractId, partialCloseParties := range contractIdPartialCloseParties {
		hasSource := partialCloseParties[ContractPartySource]
		hasDestination := partialCloseParties[ContractPartyDestination]
		hasCheckpoint := partialCloseParties[ContractPartyCheckpoint]
		if (hasSource || hasDestination) && hasCheckpoint {
			contractIdCloses[contractId] = true
		}
	}

	return contractIdCloses
}

/*
func GetOpenContractIdsForSourceOrDestinationWithNoPartialClose(
    ctx context.Context,
    clientId server.Id,
) map[TransferPair]map[server.Id]bool {
    pairContractIdPartialCloseParties := GetOpenContractIdsForSourceOrDestination(ctx, clientId)
    pairContractIds := map[TransferPair]map[server.Id]bool{}
    for transferPair, contractIdPartialCloseParties := range pairContractIdPartialCloseParties {
        for contractId, party := range contractIdPartialCloseParties {
            if party == "" {
                contractIds, ok := pairContractIds[transferPair]
                if !ok {
                    contractIds = map[server.Id]bool{}
                    pairContractIds[transferPair] = contractIds
                }
                contractIds[contractId] = true
            }
        }
    }
    return pairContractIds
}
*/

// return key is unordered transfer pair
func GetOpenContractIdsForSourceOrDestination(
	ctx context.Context,
	clientId server.Id,
) map[TransferPair]map[server.Id]ContractParty {
	pairContractIdPartialCloseParties := map[TransferPair]map[server.Id]ContractParty{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    transfer_contract.source_id,
                    transfer_contract.destination_id,
                    transfer_contract.contract_id,
                    contract_close.party,
                    contract_close.checkpoint
                FROM transfer_contract

                LEFT JOIN contract_close ON
                    contract_close.contract_id = transfer_contract.contract_id

                WHERE
					-- Both endpoint arms have isolated, symmetric partial
					-- indexes over this opaque equivalent predicate.
					(CASE WHEN transfer_contract.outcome IS NULL THEN transfer_contract.dispute = false ELSE false END) AND (
                        transfer_contract.source_id = $1 OR
                        transfer_contract.destination_id = $1
                    )
            `,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sourceId server.Id
				var destinationId server.Id
				var contractId server.Id
				var party_ *ContractParty
				var checkpoint_ *bool
				server.Raise(result.Scan(
					&sourceId,
					&destinationId,
					&contractId,
					&party_,
					&checkpoint_,
				))
				transferPair := NewUnorderedTransferPair(sourceId, destinationId)
				contractIdPartialCloseParties, ok := pairContractIdPartialCloseParties[transferPair]
				var party ContractParty
				if party_ != nil {
					party = *party_
				}
				if !ok {
					contractIdPartialCloseParties = map[server.Id]ContractParty{}
					pairContractIdPartialCloseParties[transferPair] = contractIdPartialCloseParties
				}
				var checkpoint bool
				if checkpoint_ != nil {
					checkpoint = *checkpoint_
				}
				// non-checkpoint takes precedence over checkpoint
				if checkpoint {
					if contractIdPartialCloseParties[contractId] == "" {
						contractIdPartialCloseParties[contractId] = ContractPartyCheckpoint
					}
				} else if party != "" {
					contractIdPartialCloseParties[contractId] = party
				} else if _, ok2 := contractIdPartialCloseParties[contractId]; !ok2 {
					contractIdPartialCloseParties[contractId] = ""
				}
			}
		})
	})

	return pairContractIdPartialCloseParties
}

func ForceCloseAllOpenContractIds(ctx context.Context, minTime time.Time) error {
	var cursor *ContractExpiryCursor
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("Done.")
		default:
		}
		_, next, err := ForceCloseOpenContractIdsPage(ctx, minTime, 1000, 1, 0, 0, cursor)
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		cursor = next
	}
}

// forceCloseContractCounter partitions force-closed expired contracts by the
// resolution taken. The volume is driven by clients that leave contracts open
// — a per-contract log line ran ~87k/day, dwarfing every other log source —
// so the disposition is counted and the per-contract detail (which carries
// the contract id) stays at V(1).
var forceCloseContractCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "contract",
		Name:      "force_closed_total",
		Help:      "Expired contracts force closed by the sweep, partitioned by resolution",
	},
	[]string{"resolution"},
)

func init() {
	prometheus.MustRegister(forceCloseContractCounter)
}

// recordForceCloseContract counts one force-close resolution and emits the
// per-contract detail at V(1). `tag` carries the contract id and batch index.
func recordForceCloseContract(resolution string, tag string) {
	forceCloseContractCounter.WithLabelValues(resolution).Inc()
	if glog.V(1) {
		glog.Infof("%sforce close contract: %s\n", tag, resolution)
	}
}

// Closes contracts whose creation and latest report are at or before minTime.
// A retained expiry proof resumes immediately even after synthetic reports.
// cases handled:
// - no closes
// - single close
// - one or more checkpoints
// - dispute (settled with both sides accepted)
// ContractExpiryPosition is an ordered continuation through a bounded raw
// selection page.
type ContractExpiryPosition struct {
	CreateTime time.Time `json:"create_time"`
	ContractId server.Id `json:"contract_id"`
}

type ContractExpiryCursor struct {
	ScanBefore  time.Time               `json:"scan_before"`
	Open        *ContractExpiryPosition `json:"open,omitempty"`
	Dispute     *ContractExpiryPosition `json:"dispute,omitempty"`
	OpenDone    bool                    `json:"open_done,omitempty"`
	DisputeDone bool                    `json:"dispute_done,omitempty"`
}

// Single-page compatibility boundary. Scheduled expiry persists the returned
// cursor from ForceCloseOpenContractIdsPage instead of restarting at the head.
func ForceCloseOpenContractIds(ctx context.Context, minTime time.Time, maxCount, parallel, blockSize, blockIndex int) (int64, error) {
	count, _, err := ForceCloseOpenContractIdsPage(ctx, minTime, maxCount, parallel, blockSize, blockIndex, nil)
	return count, err
}

func ForceCloseOpenContractIdsPage(ctx context.Context, minTime time.Time, maxCount, parallel, blockSize, blockIndex int,
	after *ContractExpiryCursor,
) (int64, *ContractExpiryCursor, error) {
	count, next, _, err := forceCloseOpenContractIdsPage(ctx, minTime, maxCount, parallel, blockSize, blockIndex, after)
	return count, next, err
}

// The same bounded raw rows also carry a scheduling observation. It changes no
// eligibility or financial rule; only a complete page may publish its hint.
func forceCloseOpenContractIdsPage(ctx context.Context, minTime time.Time, maxCount, parallel, blockSize, blockIndex int,
	after *ContractExpiryCursor,
) (closeCount int64, next *ContractExpiryCursor, nextExpiration *time.Time, err error) {
	return forceCloseOpenContractIdsPageDispatched(ctx, minTime, maxCount, parallel, blockSize, blockIndex, after, nil)
}

// One raw selection row and its selected index, or -1 when it was not selected.
type forceCloseRawRow struct {
	position ContractExpiryPosition
	index    int
}

// Advance one raw lane through rows that precede the first selected row that
// never started. Unselected rows need no visit, so the cursor can pass them.
func forceCloseRawLanePrefix(rows []forceCloseRawRow, started int, position **ContractExpiryPosition) bool {
	for _, row := range rows {
		if started <= row.index {
			return false
		}
		passed := row.position
		*position = &passed
	}
	return true
}

// A nil dispatch starts every selected row. Otherwise new rows start only while
// it allows, and always one full wave; the returned cursor then stops before the
// first row that never started, so a slow page still commits its finished prefix.
func forceCloseOpenContractIdsPageDispatched(ctx context.Context, minTime time.Time, maxCount, parallel, blockSize, blockIndex int,
	after *ContractExpiryCursor, dispatch func() bool,
) (closeCount int64, next *ContractExpiryCursor, nextExpiration *time.Time, err error) {
	if parallel <= 0 {
		return 0, nil, nil, fmt.Errorf("force close parallelism must be positive: %d", parallel)
	}

	if maxCount <= 0 {
		return 0, nil, nil, fmt.Errorf("force close page size must be positive: %d", maxCount)
	}
	next = &ContractExpiryCursor{}
	if after != nil {
		*next = *after
	}
	if next.ScanBefore.IsZero() {
		next.ScanBefore = server.NowUtc()
	}
	// A partial page resumes from this exact input position.
	start := *next

	type OpenContract = contractExpiryState

	openContracts := []*OpenContract{}
	openContractIndexes := map[server.Id]int{}
	// cooperatively partition contracts across the block tasks
	appendBlockOpenContract := func(openContract *OpenContract) int {
		if 0 < blockSize && int(openContract.contractId.Hash()%uint64(blockSize)) != blockIndex%blockSize {
			return -1
		}
		if index, ok := openContractIndexes[openContract.contractId]; ok {
			// The open and dispute scans are separate. A contract can enter
			// dispute between them; retain only the newer disputed snapshot so
			// two workers never race to finalize the same contract.
			openContracts[index] = openContract
			return index
		}
		openContractIndexes[openContract.contractId] = len(openContracts)
		openContracts = append(openContracts, openContract)
		return len(openContracts) - 1
	}
	openRawRows, disputeRawRows := []forceCloseRawRow{}, []forceCloseRawRow{}

	// LIMIT bounds raw candidates before quiet-period checks. The cursor
	// advances through skipped rows too; a retained old financial cohort
	// cannot occupy every future selection. The existing row-level proof
	// still owns every mutation.
	rawOpen, rawDisputed := 0, 0
	// the open set or the previous partial indexes, decided before either
	// page acquires its connection
	openPageSql, disputedPageSql := forceCloseContractPageStatements(ctx)
	if !next.OpenDone {
		position := ContractExpiryPosition{}
		if next.Open != nil {
			position = *next.Open
		}
		seen := 0
		server.Db(ctx, func(conn server.PgConn) {
			rows, queryErr := conn.Query(ctx, openPageSql, ContractPartySource, ContractPartyDestination, minTime.UTC(), maxCount, position.CreateTime, position.ContractId, next.ScanBefore)
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					c := &OpenContract{}
					var created time.Time
					var eligible bool
					var expiration *time.Time
					server.Raise(rows.Scan(&c.contractId, &c.sourceId, &c.destinationId, &c.dispute,
						&c.sourceCloseTime, &c.sourceUsedTransferByteCount, &c.sourceCheckpoint,
						&c.destinationCloseTime, &c.destinationUsedTransferByteCount, &c.destinationCheckpoint, &created, &eligible, &expiration))
					nextExpiration = earlierContractExpiration(nextExpiration, expiration)
					seen++
					next.Open = &ContractExpiryPosition{CreateTime: created, ContractId: c.contractId}
					row := forceCloseRawRow{position: *next.Open, index: -1}
					if eligible {
						row.index = appendBlockOpenContract(c)
					}
					openRawRows = append(openRawRows, row)
				}
			})
		})
		rawOpen = seen
		if seen < maxCount {
			next.OpenDone = true
		}
	}
	openContractCount := len(openContracts)
	if !next.DisputeDone {
		position := ContractExpiryPosition{}
		if next.Dispute != nil {
			position = *next.Dispute
		}
		seen := 0
		server.Db(ctx, func(conn server.PgConn) {
			rows, queryErr := conn.Query(ctx, disputedPageSql, minTime.UTC(), maxCount, position.CreateTime, position.ContractId, next.ScanBefore)
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					c := &OpenContract{dispute: true}
					var created time.Time
					var eligible bool
					var expiration *time.Time
					server.Raise(rows.Scan(&c.contractId, &c.sourceId, &c.destinationId, &created, &eligible, &expiration))
					nextExpiration = earlierContractExpiration(nextExpiration, expiration)
					seen++
					next.Dispute = &ContractExpiryPosition{CreateTime: created, ContractId: c.contractId}
					row := forceCloseRawRow{position: *next.Dispute, index: -1}
					if eligible {
						row.index = appendBlockOpenContract(c)
					}
					disputeRawRows = append(disputeRawRows, row)
				}
			})
		})
		rawDisputed = seen
		if seen < maxCount {
			next.DisputeDone = true
		}
	}
	// Both lanes finish only when every raw row read here was passed as well.
	openDone, disputeDone := next.OpenDone, next.DisputeDone
	if next.OpenDone && next.DisputeDone {
		next = nil
	}

	glog.Infof("[sm]found %d contracts to close (%d disputes)\n", len(openContracts), len(openContracts)-openContractCount)

	// End a contract whose ordinary close failed. One with a reservation
	// closes as it would at its deadline: the payer pays what the reports and
	// the reservation support. One without a reservation has nothing to pay
	// and is marked settled.
	// `outcome IS NULL` so that a concurrent close/settle is not overwritten.
	// `dispute = false` so that a contract that entered dispute mid-close is
	// left for the dispute scan to settle correctly on a later pass.
	closeMalformedContract := func(tag string, openContract *OpenContract, err error) bool {
		glog.Infof("%sforce close malformed contract: %s\n", tag, err)

		if disputed, balanceIds := readForceCloseReservation(ctx, openContract.contractId); disputed {
			return false
		} else if 0 < len(balanceIds) {
			reconciled, ownerBusy, reconcileErr := tryReconcileContractAtDeadline(ctx, openContract.contractId, server.NowUtc(), balanceIds)
			server.Raise(reconcileErr)
			if ownerBusy {
				server.Raise(errTransferBalanceOwnershipBusy)
			}
			return !reconciled.AlreadyClosed && !reconciled.Missing
		}

		claimed := false
		server.Tx(ctx, func(tx server.PgTx) {
			// Billing failure cannot revoke independently retained delivered
			// usage. Validate it under the outcome lock before quarantining;
			// a missing or corrupt original proof grants no new credit.
			usage, usageErr := contractUsageSnapshotInTx(ctx, tx, openContract.contractId, ContractOutcomeSettled)
			server.Raise(usageErr)
			// Quarantine changes no debit, but the terminal transition advances
			// every retained legacy reservation revision. Admit that complete
			// scope after private contract custody and before the outcome write.
			admitted, ownershipErr := tryContractTransferBalanceOwnershipInTx(ctx, tx, []server.Id{openContract.contractId})
			server.Raise(ownershipErr)
			if !admitted {
				server.Raise(errTransferBalanceOwnershipBusy)
			}
			commandTag := server.RaisePgResult(tx.Exec(
				ctx,
				`
                    UPDATE transfer_contract
                    SET
                        outcome = $2,
                        close_time = $3,
                        usage_unverified = true,
                        provider_usage = $4
                    WHERE
                        contract_id = $1 AND
                        outcome IS NULL AND
                        dispute = false
                `,
				openContract.contractId,
				ContractOutcomeSettled,
				server.NowUtc(),
				usage,
			))
			claimed = commandTag.RowsAffected() == 1
			if claimed {
				server.AddTxCommitCount(tx, &contractClosedCounter, 1)
				contractHoleEventInTx(ctx, tx, openContract.contractId, openContract.sourceId, openContract.destinationId, "remove")
				_, err := removeScheduledContractClosesInTx(ctx, tx, []server.Id{openContract.contractId})
				server.Raise(err)
				// The release below is best effort; a lost one would hold the
				// payer's Redis credit until its lease ends. A durable task in
				// this commit retries it, without settling the escrow.
				queueQuarantineReservationReleaseInTx(ctx, tx, openContract.contractId)
			}
		}, server.TxReadCommitted, server.OptNoRetry())

		// the quarantine settles the contract with no payout, so release its
		// reservation back to the payer's available balance instead of leaking
		// it into the net escrow counter. only when this call claimed the
		// contract -- otherwise a concurrent settle/dispute owns the release.
		if claimed {
			server.RunPosts(
				ctx,
				clockTransferPost(ctx, clockContractTransferByteCount(ctx, openContract.contractId)),
			)
			releaseNetEscrowForContract(ctx, openContract.contractId)
		}
		return claimed
	}

	runForceClose := func(do func() error) (runErr error) {
		var callErr error
		recovered := server.HandleError(func() {
			callErr = do()
		})
		if recovered == nil {
			return callErr
		}
		switch value := recovered.(type) {
		case runtime.Error:
			// A programming panic interrupts this row and worker. The outer
			// recovery records it without granting completed-visit authority.
			panic(value)
		case error:
			return value
		default:
			panic(value)
		}
	}

	removeFinalizedContractFromStream := func(tag string, openContract *OpenContract, allowDisputeSettlement bool) error {
		found := false
		finalized := false
		disputed := false
		readState := func() {
			found = false
			finalized = false
			disputed = false
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(
					ctx,
					`
                        SELECT outcome IS NOT NULL, dispute
                        FROM transfer_contract
                        WHERE contract_id = $1
                    `,
					openContract.contractId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						found = true
						server.Raise(result.Scan(&finalized, &disputed))
					}
				})
			})
		}
		readState()
		if allowDisputeSettlement && found && !finalized && disputed {
			// A successful close can create a dispute after both selection scans.
			// Resolve once, then re-read; failed closes never enter this path.
			settleErr := runForceClose(func() error {
				settleExpiredContractDispute(ctx, tag, openContract.contractId, nil)
				return nil
			})
			if settleErr != nil {
				return finishForceCloseDisputeSettlement(ctx, settleErr, func() error {
					return runForceClose(func() error {
						readState()
						if !found {
							return errors.New("contract disappeared before force-close verification")
						}
						if !finalized {
							return &forceCloseNonfinalError{disputed: disputed}
						}
						return nil
					})
				})
			}
			readState()
		}
		if !found {
			// A live report settled the contract after the sweep selected it
			// and deleted it as zero-usage (contract_zero_usage_close.go), or a
			// reaper removed it: nothing is left open.
			RemoveFromStream(ctx, openContract.contractId)
			return nil
		}
		if !finalized {
			return &forceCloseNonfinalError{disputed: disputed}
		}
		RemoveFromStream(ctx, openContract.contractId)
		return nil
	}

	// Rows start in index order. Once dispatch closes after the first full
	// wave it stays closed, so the started rows always form a prefix.
	nextIndex := 0
	dispatchClosed := false
	var nextIndexLock sync.Mutex
	getAndIncrNextIndex := func() int {
		nextIndexLock.Lock()
		defer nextIndexLock.Unlock()

		if !dispatchClosed && dispatch != nil && parallel <= nextIndex && !dispatch() {
			dispatchClosed = true
		}
		if dispatchClosed {
			return len(openContracts)
		}
		i := nextIndex
		nextIndex += 1
		return i
	}

	attempted := make([]bool, len(openContracts))
	contractErrors := make([]error, len(openContracts))
	contractCompleted := make([]bool, len(openContracts))
	contractVisited := make([]bool, len(openContracts))
	eligibilitySkipped := make([]bool, len(openContracts))
	// A row past its deadline whose payer grant another closer held.
	ownerBusy := make([]bool, len(openContracts))
	busyOwners := newForceCloseBusyOwners()
	accountingRejections := make([]bool, len(openContracts))
	quarantinedAccountingRejections := make([]bool, len(openContracts))
	// A failed row whose terminal state was not verified after its visit.
	leftOpen := make([]bool, len(openContracts))
	workerErrors := make(chan error, parallel)
	var wg sync.WaitGroup

	// Visits one selected row. Every exit records whether it was visited.
	visit := func(j int) {
		openContract := openContracts[j]
		tag := fmt.Sprintf("[sm][%s][%d/%d]", openContract.contractId, j+1, len(openContracts))
		var fresh *OpenContract
		var reconciled *ContractDeadlineReconciliation
		var reconciliationPosts []server.PostFunction
		// A row past its stored deadline tries its payer's grant before any
		// lock; a held grant leaves it to the holder (subscription_close_owner_busy.go).
		handled, dueBusy := false, false
		dueErr := runForceClose(func() error {
			var err error
			handled, reconciled, dueBusy, err = forceCloseDueRowByOwner(ctx, openContract.contractId, busyOwners)
			return err
		})
		if dueErr != nil && !errors.Is(dueErr, errContractAlreadySettled) {
			contractErrors[j] = dueErr
			leftOpen[j] = true
			contractVisited[j] = true
			return
		}
		if dueBusy {
			ownerBusy[j] = true
			contractVisited[j] = true
			return
		}
		if handled && dueErr == nil {
			attempted[j], contractCompleted[j], contractVisited[j] = true, true, true
			return
		}
		prepareErr := runForceClose(func() error {
			var err error
			server.Tx(ctx, func(tx server.PgTx) {
				fresh = nil
				var expirationTime *time.Time
				deadlineErr := tx.QueryRow(ctx, `SELECT expiration_time FROM transfer_contract WHERE contract_id=$1 AND outcome IS NULL FOR UPDATE`, openContract.contractId).Scan(&expirationTime)
				if deadlineErr == pgx.ErrNoRows {
					return
				}
				server.Raise(deadlineErr)
				if expirationTime != nil && !server.NowUtc().Before(*expirationTime) {
					reconciled, reconciliationPosts = reconcileContractAtDeadlineInTx(ctx, tx, openContract.contractId, *expirationTime)
					return
				}
				fresh, err = prepareContractExpiryInTx(ctx, tx, openContract.contractId, minTime)
				server.Raise(err)
			}, server.TxReadCommitted, server.OptNoRetry())
			server.RunPosts(ctx, reconciliationPosts...)
			return err
		})
		if prepareErr != nil && !errors.Is(prepareErr, errContractAlreadySettled) {
			// A failed proof read/write is not authority to quarantine.
			contractErrors[j] = prepareErr
			leftOpen[j] = true
			contractVisited[j] = true
			return
		}
		if reconciled != nil {
			attempted[j], contractCompleted[j], contractVisited[j] = true, true, true
			return
		}
		if fresh == nil && prepareErr == nil {
			// A fresh report withdrew this candidate.
			// Its eligibility check completed without a financial close;
			// the proper owner or a later quiet pass retains retirement.
			eligibilitySkipped[j] = true
			contractVisited[j] = true
			return
		}
		attempted[j] = true
		closeErr := prepareErr
		if fresh != nil {
			openContract = fresh
			closeErr = runForceClose(func() error {
				return continueContractExpiry(forceCloseContinuationContext(ctx, openContract.contractId), tag, openContract, nil)
			})
		}
		var quarantineErr, cleanupErr error
		var quarantineClaimed bool
		contractErrors[j] = finishForceCloseContract(
			closeErr,
			func() error {
				quarantineErr = runForceClose(func() error {
					quarantineClaimed = closeMalformedContract(tag, openContract, closeErr)
					return nil
				})
				return quarantineErr
			},
			func() error {
				cleanupErr = runForceClose(func() error {
					return removeFinalizedContractFromStream(tag, openContract, closeErr == nil)
				})
				return cleanupErr
			},
		)
		accountingRejections[j] = isForceCloseAccountingRejection(closeErr, quarantineErr, cleanupErr)
		quarantinedAccountingRejections[j] = isForceCloseQuarantinedAccountingRejection(closeErr, quarantineClaimed, quarantineErr, cleanupErr)
		leftOpen[j] = cleanupErr != nil
		contractCompleted[j] = true
		contractVisited[j] = true
	}
	// Deadline reconciliation admits the payer's shared grant keys with
	// try-locks. Same-payer rows of this page would refuse each other, so each
	// waits its turn before any transaction; other rows keep full parallelism.
	rowTurns := forceCloseRowTurnsByPayer(ctx, openContracts)
	// Due rows sharing one balance close in owner batches. A batch takes its
	// first row's turn; its other rows need no visit or turn of their own. A
	// batch led from the started prefix can close rows after it: they are not
	// in this page's receipt, and the next page, which starts before them,
	// finds them closed.
	// contract_close.yml can lower the batches a page runs at once, or turn
	// them off so every row is visited alone.
	batchParallel := forceCloseOwnerBatchParallel(ctx)
	var rowBatches []*forceCloseOwnerBatch
	if 0 < batchParallel {
		rowBatches = forceCloseDeadlineOwnerBatches(ctx, openContracts, rowTurns, server.NowUtc())
	} else {
		rowBatches = make([]*forceCloseOwnerBatch, len(openContracts))
	}
	batchSlots := make(chan struct{}, max(1, batchParallel))
	// How each batch ended, by its first row; only that row's worker writes it.
	batchOutcomes := make([]forceCloseOwnerBatchOutcome, len(openContracts))
	// Visits every row of one batch in a single owned turn. A held balance,
	// found by this batch or earlier by a row of the page, leaves every row
	// to its holder, as it leaves a row tried alone. A failed turn
	// acknowledged no close. When it failed inside its members each row takes
	// its own visit; when it failed before them, at the route or admission
	// that each row alone would also meet, every row stays open with that
	// failure for a later pass, as a row whose own admission failed does.
	visitBatch := func(batch *forceCloseOwnerBatch) {
		owner := forceCloseOwnerKey([]server.Id{batch.balanceId})
		leaveToHolder := func() {
			batchOutcomes[batch.indexes[0]] = forceCloseOwnerBatchHeld
			for _, j := range batch.indexes {
				ownerBusy[j], contractVisited[j] = true, true
			}
		}
		if busyOwners.held(owner) {
			leaveToHolder()
			return
		}
		select {
		case batchSlots <- struct{}{}:
		default:
			forceCloseOwnerBatchSlotWait(ctx)
			select {
			case batchSlots <- struct{}{}:
			case <-ctx.Done():
				// Unvisited rows withhold the page's receipt.
				return
			}
		}
		results, busy, entered, batchErr := func() (map[server.Id]*ContractDeadlineReconciliation, bool, bool, error) {
			defer func() { <-batchSlots }()
			return reconcileContractOwnerMembersAtDeadline(ctx, []server.Id{batch.balanceId}, batch.members)
		}()
		var interrupted runtime.Error
		if errors.As(batchErr, &interrupted) {
			// A programming panic interrupts this worker, as in a row visit.
			panic(batchErr)
		}
		if batchErr != nil && ctx.Err() != nil {
			return
		}
		if batchErr != nil {
			batchOutcomes[batch.indexes[0]] = forceCloseOwnerBatchFailed
		}
		if batchErr != nil && !entered {
			glog.Infof("[close-expired]owner batch of %d rows failed before its members, the rows stay open: %v\n", len(batch.indexes), batchErr)
			rowErr := fmt.Errorf("owner batch of %d rows: %w", len(batch.indexes), batchErr)
			for _, j := range batch.indexes {
				contractErrors[j], leftOpen[j], contractVisited[j] = rowErr, true, true
			}
			return
		}
		if batchErr != nil {
			glog.Infof("[close-expired]owner batch of %d rows failed, each row closes alone: %v\n", len(batch.indexes), batchErr)
		}
		if busy {
			busyOwners.add(owner)
			leaveToHolder()
			return
		}
		if batchErr == nil {
			batchOutcomes[batch.indexes[0]] = forceCloseOwnerBatchClosed
		}
		for _, j := range batch.indexes {
			result := results[openContracts[j].contractId]
			switch {
			case batchErr != nil || result == nil:
				visit(j)
			case result.AlreadyClosed || result.Missing:
				// Retired by another owner first, as a row that left the selection.
				eligibilitySkipped[j], contractVisited[j] = true, true
			default:
				attempted[j], contractCompleted[j], contractVisited[j] = true, true, true
			}
		}
	}

	for range parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recovered := server.HandleError(func() {
				for j := getAndIncrNextIndex(); j < len(openContracts); j = getAndIncrNextIndex() {
					select {
					case <-ctx.Done():
						return
					default:
					}
					visitRow := func() { visit(j) }
					if batch := rowBatches[j]; batch != nil {
						if batch.indexes[0] != j {
							// The batch's first row visits this one.
							continue
						}
						visitRow = func() { visitBatch(batch) }
					}
					turn := rowTurns[j]
					if turn == nil {
						visitRow()
						continue
					}
					select {
					case turn <- struct{}{}:
					default:
						forceCloseRowTurnWait(ctx, openContracts[j].contractId)
						select {
						case turn <- struct{}{}:
						case <-ctx.Done():
							return
						}
					}
					func() {
						defer func() { <-turn }()
						visitRow()
					}()
				}
			})
			if recovered != nil {
				switch value := recovered.(type) {
				case error:
					workerErrors <- value
				default:
					workerErrors <- fmt.Errorf("%v", value)
				}
			}
		}()
	}

	wg.Wait()
	close(workerErrors)

	started := min(nextIndex, len(openContracts))
	if started < len(openContracts) {
		// Rows that never started keep their raw position for the next page.
		// Both lanes stop just before the first of them; nothing is skipped.
		partial := start
		if forceCloseRawLanePrefix(openRawRows, started, &partial.Open) {
			partial.OpenDone = openDone
		}
		if forceCloseRawLanePrefix(disputeRawRows, started, &partial.Dispute) {
			partial.DisputeDone = disputeDone
		}
		next = &partial
	}

	for _, closed := range attempted[:started] {
		if closed {
			closeCount++
		}
	}
	accountingOnly := true
	allVisited := true
	failedIndexes := []int{}
	deferredContractIds := []server.Id{}
	deferredContractIdSet := map[server.Id]bool{}
	var verifiedCloseCount, accountingRejectionCount, quarantinedAccountingRejectionCount, ownerBusyCount int64
	for index, contractErr := range contractErrors[:started] {
		if !contractVisited[index] {
			allVisited = false
		}
		if ownerBusy[index] {
			// Another closer held this payer's grant and retires its due
			// contracts. A completed visit left open to it, not a failure.
			forceCloseContractCounter.WithLabelValues("owner_busy").Inc()
			ownerBusyCount++
			continue
		}
		if eligibilitySkipped[index] {
			// A current eligibility rejection is a completed scan visit, not
			// a close or a reason to discard other rows' classified errors.
			continue
		}
		if !contractCompleted[index] {
			accountingOnly = false
		} else if contractErr == nil {
			verifiedCloseCount++
		} else if quarantinedAccountingRejections[index] {
			verifiedCloseCount++
			quarantinedAccountingRejectionCount++
		} else if accountingRejections[index] {
			accountingRejectionCount++
		} else {
			accountingOnly = false
		}
		if contractErr != nil {
			failedIndexes = append(failedIndexes, index)
			if leftOpen[index] && !accountingRejections[index] && !quarantinedAccountingRejections[index] {
				// An operational failure leaves this row open in its original
				// set. Nothing here closes it; a later pass or owner retires it.
				contractId := openContracts[index].contractId
				deferredContractIds = append(deferredContractIds, contractId)
				deferredContractIdSet[contractId] = true
			}
		}
	}
	workerFailures := []error{}
	for workerErr := range workerErrors {
		accountingOnly = false
		allVisited = false
		workerFailures = append(workerFailures, workerErr)
	}
	ctxErr := ctx.Err()
	if ctxErr != nil {
		accountingOnly = false
		allVisited = false
	}
	// Only a fully visited page under a live parent issues row receipts. Any
	// context stop inside one therefore ended that row's own bounded operation.
	pageErrors := []error{}
	for _, index := range failedIndexes {
		contractId := openContracts[index].contractId
		if allVisited {
			pageErrors = append(pageErrors, &forceCloseRowError{contractId: contractId, index: index, cause: contractErrors[index]})
		} else {
			pageErrors = append(pageErrors, fmt.Errorf("force close contract %s at index %d: %w", contractId, index, contractErrors[index]))
		}
	}
	for _, workerErr := range workerFailures {
		pageErrors = append(pageErrors, fmt.Errorf("force close worker: %w", workerErr))
	}
	if ctxErr != nil {
		pageErrors = append(pageErrors, ctxErr)
	}
	// The cursor also crossed rows that did not stay open after a failure:
	// unselected rows, skips, delegations, closes and accounting outcomes.
	progressed := false
	for _, rows := range [][]forceCloseRawRow{openRawRows, disputeRawRows} {
		for _, row := range rows {
			if started <= row.index {
				break
			}
			if !deferredContractIdSet[row.position.ContractId] {
				progressed = true
			}
		}
	}
	// Every completed row keeps its own bounded cause inspection. Inspecting
	// their whole join would spend one row's budget on other rows' failures
	// and repeatedly pin a fully visited raw page once enough rows fail.
	err = errors.Join(pageErrors...)
	var completedCauses *server.ErrorCauseBatch
	if allVisited && err != nil {
		if batch := server.NewErrorCauseBatch(pageErrors); forceCloseVisitBatchComplete(batch) {
			completedCauses = batch
			err = batch
		}
	}
	if accountingOnly && 0 < accountingRejectionCount+quarantinedAccountingRejectionCount {
		err = &ForceCloseAccountingError{
			cause:                               err,
			verifiedCloseCount:                  verifiedCloseCount,
			accountingRejectionCount:            accountingRejectionCount,
			quarantinedAccountingRejectionCount: quarantinedAccountingRejectionCount,
		}
	} else if completedCauses != nil {
		// Advancing the scan never finalizes this failed row. It remains in
		// its original open/disputed set, or with its separate durable owner.
		err = &ForceCloseVisitError{cause: err, attemptedCloseCount: closeCount, complete: true,
			progressed: progressed, deferredContractIds: deferredContractIds}
		forceCloseContractCounter.WithLabelValues("operational_deferred").Add(float64(len(deferredContractIds)))
	}
	ownerBatchClosedCount, ownerBatchHeldCount, ownerBatchFailedCount := forceCloseOwnerBatchSummary(rowBatches, batchOutcomes, started)
	glog.Infof("[close-expired]page returned success=%t raw_open=%d raw_disputed=%d selected=%d terminal_verified=%d unresolved_accounting=%d quarantined_accounting=%d has_more=%t started=%d deferred=%d owner_busy=%d owner_batch_closed=%d owner_batch_held=%d owner_batch_failed=%d\n",
		err == nil, rawOpen, rawDisputed, len(openContracts), verifiedCloseCount, accountingRejectionCount, quarantinedAccountingRejectionCount, next != nil,
		started, len(deferredContractIds), ownerBusyCount, ownerBatchClosedCount, ownerBatchHeldCount, ownerBatchFailedCount)

	return
}

type ContractClose struct {
	CloseTime time.Time
	Dispute   bool
	Outcome   string
}

func GetContractClose(ctx context.Context, contractId server.Id) (contractClose *ContractClose, closed bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    close_time,
                    dispute,
                    outcome
                FROM transfer_contract
                WHERE
                    contract_id = $1
            `,
			contractId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var closeTime *time.Time
				var dispute bool
				var outcome *string
				server.Raise(result.Scan(&closeTime, &dispute, &outcome))
				if outcome != nil {
					closed = true
					contractClose = &ContractClose{
						CloseTime: *closeTime,
						Dispute:   dispute,
						Outcome:   *outcome,
					}
				}
			}
		})
	})

	return
}

// update 2026-01-30: the net payout byte count and net payout are now tracked in redis
// update 2026-11-11: settlement no longer writes these counters or
// account_balance.provided_*. The provided totals are frozen history that
// nothing adds to. GetAccountBalance has no production caller
// (BILLING-SPLIT.md).

func accountBalanceNetPayoutByteCountKey(networkId server.Id) string {
	return fmt.Sprintf("{account_balance_%s}npbc", networkId)
}

func accountBalanceNetPayout(networkId server.Id) string {
	return fmt.Sprintf("{account_balance_%s}np", networkId)
}

type AccountBalance struct {
	NetworkId          server.Id
	ProvidedByteCount  ByteCount
	ProvidedNetRevenue NanoCents
	PaidByteCount      ByteCount
	PaidNetRevenue     NanoCents
}

type GetAccountBalanceResult struct {
	Balance *AccountBalance
	Error   *GetAccountBalanceError
}

type GetAccountBalanceError struct {
	Message string
}

func GetAccountBalance(session *session.ClientSession) *GetAccountBalanceResult {
	balance := &AccountBalance{
		NetworkId: session.ByJwt.NetworkId,
	}
	server.Db(session.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			session.Ctx,
			`
            SELECT
	            provided_byte_count,
                provided_net_revenue_nano_cents,
                paid_byte_count,
                paid_net_revenue_nano_cents
            FROM account_balance
            WHERE
                network_id = $1
            `,
			session.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&balance.ProvidedByteCount,
					&balance.ProvidedNetRevenue,
					&balance.PaidByteCount,
					&balance.PaidNetRevenue,
				))
			}
			// else empty balance
		})
	})
	server.Redis(session.Ctx, func(r server.RedisClient) {
		var providedNetByteCountCmd *redis.StringCmd
		var providedNetPayoutCmd *redis.StringCmd
		r.Pipelined(session.Ctx, func(pipe redis.Pipeliner) error {
			providedNetByteCountCmd = pipe.Get(session.Ctx, accountBalanceNetPayoutByteCountKey(session.ByJwt.NetworkId))
			providedNetPayoutCmd = pipe.Get(session.Ctx, accountBalanceNetPayout(session.ByJwt.NetworkId))
			return nil
		})
		providedNetByteCount, _ := providedNetByteCountCmd.Int64()
		balance.ProvidedByteCount += providedNetByteCount
		providedNetRevenue, _ := providedNetPayoutCmd.Int64()
		balance.ProvidedNetRevenue += providedNetRevenue
	})
	return &GetAccountBalanceResult{
		Balance: balance,
	}
}

type SubscriptionCreatePaymentIdArgs struct {
}

type SubscriptionCreatePaymentIdResult struct {
	SubscriptionPaymentId server.Id                         `json:"subscription_payment_id,omitempty"`
	Error                 *SubscriptionCreatePaymentIdError `json:"error,omitempty"`
}

type SubscriptionCreatePaymentIdError struct {
	Message string `json:"message"`
}

func SubscriptionCreatePaymentId(createPaymentId *SubscriptionCreatePaymentIdArgs, clientSession *session.ClientSession) (createPaymentIdResult *SubscriptionCreatePaymentIdResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			clientSession.Ctx,
			`
            SELECT
                COUNT(subscription_payment_id) AS subscription_payment_id_count
            FROM subscription_payment
            WHERE
                network_id = $1 AND
                $2 <= create_time
            `,
			clientSession.ByJwt.NetworkId,
			server.NowUtc().Add(-1*time.Hour),
		)

		limitExceeded := false

		server.WithPgResult(result, err, func() {
			if result.Next() {
				var count int
				server.Raise(result.Scan(&count))
				if MaxSubscriptionPaymentIdsPerHour <= count {
					limitExceeded = true
				}
			}
		})

		if limitExceeded {
			createPaymentIdResult = &SubscriptionCreatePaymentIdResult{
				Error: &SubscriptionCreatePaymentIdError{
					Message: "Too many subscription payments in the last hour. Try again later.",
				},
			}
			return
		}

		subscriptionPaymentId := server.NewId()

		// a failed insert raises: the payment id must not be handed out
		// unless its row commits
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
            INSERT INTO subscription_payment (
                subscription_payment_id,
                network_id,
                user_id
            ) VALUES ($1, $2, $3)
            `,
			subscriptionPaymentId,
			clientSession.ByJwt.NetworkId,
			clientSession.ByJwt.UserId,
		))

		createPaymentIdResult = &SubscriptionCreatePaymentIdResult{
			SubscriptionPaymentId: subscriptionPaymentId,
		}
	})

	return
}

func SubscriptionGetNetworkIdForPaymentId(ctx context.Context, subscriptionPaymentId server.Id) (networkId server.Id, returnErr error) {
	return SubscriptionGetNetworkIdForPaymentIdInConn(nil, ctx, subscriptionPaymentId)
}

// Resolve historical payment identifiers on the caller's PostgreSQL session.
func SubscriptionGetNetworkIdForPaymentIdInConn(connOwner server.PgConn, ctx context.Context, subscriptionPaymentId server.Id) (networkId server.Id, returnErr error) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
            SELECT network_id FROM subscription_payment
            WHERE subscription_payment_id = $1
            `,
			subscriptionPaymentId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			} else {
				returnErr = errors.New("Invalid subscription payment.")
			}
		})
	})
	return
}

type SubscriptionType = string

const SubscriptionTypeSupporter = "supporter"

// A Team network's subscription (DESIGN.md 20.5, 20.9): its renewals confer the team tier
// through RefreshTeamTransferBalances and AddTeamGrantInTx, never through the supporter grants.
const SubscriptionTypeTeam = "team"

type SubscriptionMarket = string

const SubscriptionMarketApple = "apple"
const SubscriptionMarketGoogle = "google"
const SubscriptionMarketStripe = "stripe"
const SubscriptionMarketSolana = "solana"
const SubscriptionMarketManual = "manual"

// an agent paid inline over x402 (HTTP 402), settled through the Stripe facilitator.
// See controller/x402_controller.go.
const SubscriptionMarketX402 = "x402"

// one-time payments in Monero and in shielded Zcash: a year that never renews,
// like a Solana payment (controller/crypto_pay_credit.go)
const SubscriptionMarketMonero = "monero"
const SubscriptionMarketZcash = "zcash"

// one-time payments in TAO, Bitcoin and ETH, received into our Coinbase
// account (mmm/BTCPAY.md §17), named for the chain like solana, monero and
// zcash. Native SOL credits under SubscriptionMarketSolana.
const SubscriptionMarketBittensor = "bittensor"
const SubscriptionMarketBitcoin = "bitcoin"
const SubscriptionMarketEthereum = "ethereum"

// SubscriptionOneTimeCryptoMarkets are the markets whose Pro is a one-time
// crypto payment: a term that never renews.
var SubscriptionOneTimeCryptoMarkets = []string{
	SubscriptionMarketSolana,
	SubscriptionMarketMonero,
	SubscriptionMarketZcash,
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
}

// SubscriptionMarkets are the markets whose supporter window is a
// subscription: the App Store, Google Play, Stripe, every one-time crypto
// market and gamma. It is the one list the subscription dashboard counts
// (subscription_metrics_model.go, grafana/dashboards/subscriptions.json) and
// the payment monitor checks for a Pro entitlement
// (monitor/signal_payment_failures.go), so a market added here or to
// SubscriptionOneTimeCryptoMarkets is counted and watched. The manual and x402
// markets stay out of both, as before.
var SubscriptionMarkets = slices.Clip(slices.Concat(
	[]string{
		SubscriptionMarketApple,
		SubscriptionMarketGoogle,
		SubscriptionMarketStripe,
	},
	SubscriptionOneTimeCryptoMarkets,
	[]string{SubscriptionMarketGamma},
))

type SubscriptionRenewal struct {
	NetworkId          server.Id
	SubscriptionType   SubscriptionType
	StartTime          time.Time
	EndTime            time.Time
	NetRevenue         NanoCents
	PurchaseToken      string
	SubscriptionMarket SubscriptionMarket // google or apple
	TransactionId      string             // for tracking on Google Play or Apple App Store
	// The end of the period the row's payment or trial covers, without the
	// market's grace that EndTime carries. Set by every credit path; nil for a
	// billing grace hold, which keeps Pro but pays for no period. The Pro
	// grant cycles are cut from these periods (pro_grant_cycle_model.go).
	PaidEndTime *time.Time
}

var ErrPaymentNetworkNotFound = errors.New("payment network does not exist")

// LockPaymentNetworkInTx establishes the deletion/credit ordering boundary for
// every paid entitlement and data writer. A network delete takes FOR UPDATE on
// the same row. At ReadCommitted, whichever operation gets the row first wins:
// a credit that wins is visible to the delete's later active-renewal check,
// while a credit waiting behind a committed delete observes no row and stops
// before consuming an idempotency ledger or payment intent.
func LockPaymentNetworkInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
) error {
	var lockedNetworkId server.Id
	err := tx.QueryRow(
		ctx,
		`
			/* payment-network-credit-lock */
			SELECT network_id
			FROM network
			WHERE network_id = $1
			FOR KEY SHARE
		`,
		networkId,
	).Scan(&lockedNetworkId)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPaymentNetworkNotFound
	}
	// any other failure aborts the caller's transaction: it raises, so no
	// credit path goes on to commit a rollback
	server.Raise(err)
	return nil
}

// LockPlaySubscriptionPurchaseInTx serializes a Play purchase's credit and end
// paths. Both take the network lifecycle lock first and this token advisory
// lock second, so a terminal poll that follows an in-flight ACTIVE response
// sees and ends the committed credit rather than racing past it.
func LockPlaySubscriptionPurchaseInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
) error {
	if purchaseToken == "" {
		return errors.New("Play purchase token is empty")
	}
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		return err
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		purchaseToken,
	))
	return nil
}

func AddSubscriptionRenewalInTx(tx server.PgTx, ctx context.Context, renewal *SubscriptionRenewal) (returnErr error) {
	if err := LockPaymentNetworkInTx(tx, ctx, renewal.NetworkId); err != nil {
		return err
	}

	_, err := tx.Exec(
		ctx,
		`
			INSERT INTO subscription_renewal (
				network_id,
		        subscription_type,
		        start_time,
		        end_time,
		        net_revenue_nano_cents,
		        purchase_token,
						market,
						transaction_id,
						paid_end_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (network_id, subscription_type, end_time, start_time, market) DO UPDATE
			SET
				net_revenue_nano_cents = $5,
				purchase_token = $6,
				-- a hold written over a credit's row keeps the credit's period
				paid_end_time = COALESCE(EXCLUDED.paid_end_time, subscription_renewal.paid_end_time)
		`,
		renewal.NetworkId,
		renewal.SubscriptionType,
		renewal.StartTime,
		renewal.EndTime,
		renewal.NetRevenue,
		renewal.PurchaseToken,
		renewal.SubscriptionMarket,
		renewal.TransactionId,
		renewal.PaidEndTime,
	)
	// a failed insert aborts the caller's transaction, so it raises rather
	// than leave the credit path to commit a rollback
	server.Raise(err)
	if renewal.SubscriptionType != SubscriptionTypeTeamSeat && !isTeamProDays(renewal.TransactionId) {
		settleTeamProDaysInTx(tx, ctx, renewal.NetworkId, server.NowUtc())
	}
	return
}

func AddSubscriptionRenewal(ctx context.Context, renewal *SubscriptionRenewal) (returnErr error) {

	server.Tx(ctx, func(tx server.PgTx) {

		returnErr = AddSubscriptionRenewalInTx(tx, ctx, renewal)

	}, server.TxReadCommitted)

	return
}

func HasSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
) (bool, *string) {
	active := false
	var market *string
	server.Db(ctx, func(conn server.PgConn) {
		active, market = hasSubscriptionRenewal(ctx, conn, networkId, subscriptionType)
	})
	return active, market
}

// HasSubscriptionRenewal read in the caller's tx. It sees the renewals the tx itself
// wrote and nothing committed outside its snapshot, and it does not acquire a second
// pool connection while the tx holds one.
func HasSubscriptionRenewalInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
) (bool, *string) {
	return hasSubscriptionRenewal(ctx, tx, networkId, subscriptionType)
}

// HasSupporterRenewalStartedSinceInConn reports whether the network has a
// supporter renewal, of any market, paid or not, that started and was credited
// at or after since: a term the network got after a payment sent at since (it
// paid again, or was granted the term), which the reconcile does not credit a
// second time on its own (controller/solana_unfulfilled_amount_match.go). A term
// it got before since that waits for paid days and starts later is none. Reuse
// the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func HasSupporterRenewalStartedSinceInConn(
	connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	since time.Time,
) (started bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM subscription_renewal renewal
					WHERE
						renewal.network_id = $1 AND
						renewal.subscription_type = $2 AND
						$3 <= renewal.start_time AND
						$3 <= `+renewalCreditTimeSql("renewal")+`
				)
			`,
			networkId,
			SubscriptionTypeSupporter,
			since,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&started))
			}
		})
	})
	return
}

// The renewal read on query, a pooled connection or the caller's tx: whether a
// renewal of subscriptionType is active now, and the market of one of them.
func hasSubscriptionRenewal(
	ctx context.Context,
	query server.PgCanQuery,
	networkId server.Id,
	subscriptionType SubscriptionType,
) (active bool, market *string) {
	result, err := query.Query(
		ctx,
		`
		SELECT
			MIN(market) AS market,
			COUNT(*) AS subscription_renewal_count
		FROM subscription_renewal
		WHERE
			network_id = $1
			AND subscription_type = $2
			AND start_time <= $3
			AND $3 < end_time;
		`,
		networkId,
		subscriptionType,
		server.NowUtc(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var count int
			server.Raise(result.Scan(
				&market,
				&count,
			))
			active = (0 < count)
		}
	})
	return
}

// GetActiveSubscriptionRenewalMarkets returns every market that is currently
// billing the network for subscriptionType, one entry per market.
//
// A network can hold concurrent renewals in more than one market -- the same
// person subscribing on an iPhone and again on the web is billed twice, by two
// unrelated payment systems, each of which must be cancelled where it lives.
// HasSubscriptionRenewal collapses that set with MIN(market) and can only ever
// name one of them, which leaves the other silently charging; use this when the
// caller has to show or act on all of them.
//
// Several sequential renewal rows in one market are one subscription to cancel,
// so the set is deduped by market. Market is nullable (it predates the column)
// and older rows also wrote the empty string, so both are normalized to "" and
// share a single "unknown store" entry. Ordered for a stable result, with the
// unknown entry first.
func GetActiveSubscriptionRenewalMarkets(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
) []SubscriptionMarket {
	markets := []SubscriptionMarket{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT DISTINCT
				COALESCE(market, '') AS market
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type = $2
				AND start_time <= $3
				AND $3 < end_time
			ORDER BY market
			`,
			networkId,
			subscriptionType,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var market SubscriptionMarket
				server.Raise(result.Scan(&market))
				markets = append(markets, market)
			}
		})
	})
	return markets
}

// IsPro reports whether a network currently holds the Pro entitlement.
//
// This is a thin wrapper for the many existing callers that hold a *server.Id;
// pro_model.go is where Pro is actually tracked (an in-window transfer_balance
// with pro = true, cached per network in redis). Do not reimplement this check --
// in particular, "has any paid balance" is NOT Pro, because data codes create paid
// balances and are data-only.
func IsPro(
	ctx context.Context,
	networkId *server.Id,
) bool {
	if networkId == nil {
		return false
	}
	return IsProNetwork(ctx, *networkId)
}

// IsProFresh is IsPro read from the source of truth (see IsProNetworkFresh) — use it when
// the value is stamped into a durable ByJwt, so a stale cache entry can't freeze a wrong
// Pro into a 30-day token.
func IsProFresh(
	ctx context.Context,
	networkId *server.Id,
) bool {
	if networkId == nil {
		return false
	}
	return IsProNetworkFresh(ctx, *networkId)
}

// The monthly Pro grant to every subscriber (AddProTransferBalanceToAllNetworks, on
// the 1st of each month) is retired: each network's Pro grant now comes at the start
// of each of its own subscription cycles (GrantProCycleInTx, PRO-GRANT-CYCLE.md).

func RemoveCompletedContracts(ctx context.Context, minTime time.Time) {
	// The delete pass, last, starts no batch past this, so the run returns
	// and its Post schedules the next one well inside the task's MaxTime.
	runEnd := server.NowUtc().Add(removeCompletedContractsRunBudget)
	maxRowCount := 50000

	removeCompletedTransferBalanceBatches(ctx, minTime)

	// The reaper is driven by the indexed reap_time column. reap_time is the
	// instant a contract becomes due for hard deletion: the straggler pass
	// stamps now() on aged closed contracts that are not owned by an active or
	// otherwise ambiguous payment. Completed USDC payouts once stamped it too,
	// and USDC payouts ended (owner decisions 2026-11-12 and 2026-11-13); the
	// contract horizon reaper (contract_horizon_reaper.go) deletes contracts
	// past its horizon without it.
	// The delete pass then removes every contract whose reap_time has passed,
	// with its contract_close_report/contract_close/transfer_escrow/
	// transfer_escrow_sweep/contract_extender rows, by those same contract ids in
	// one transaction so dependents never linger as orphans. Every pass is
	// index-driven, row-bounded, and committed one batch at a time, so a backlog
	// is worked down without one long lock or transaction.
	//
	// This replaces three prior reaper blocks: the sweep-driven completed reaper,
	// the sweep-less reaper, and the straggler reaper. The last two ran a
	// non-selective, un-indexable anti-join over ~the whole old-closed contract
	// table (open = false is nearly every old contract; the sweep / completed-
	// payment anti-join could not be indexed on transfer_contract) with a LIMIT that
	// never early-terminates -- so every run walked the world and tanked the DB
	// (prod incident 2026-07-14). SweepOrphanContractData is the low-cadence safety
	// net for orphans left by any other path (e.g. crashes mid-statement in older
	// releases).

	// assign pass: give aged closed-but-never-completed contracts a reap_time so
	// the delete pass removes them. Bounded by the contract ids of the contracts
	// created before the straggler horizon, so this is a range of the primary
	// key, not the anti-join it replaces.
	assignStragglerReapTimeBatches(ctx, server.NowUtc().Add(-StragglerContractExpiration), maxRowCount)

	// delete pass: hard delete every contract whose reap_time is due, with its
	// dependent rows. Bounded by the transfer_contract_reap_time partial index.
	// This reaps the stragglers just assigned above, and any contract stamped
	// earlier.
	// Candidate contract_ids are distinct (from the transfer_contract primary
	// key). The pass drains in batches of dueContractReapBatchSize until no
	// contract is due, a bound stops it, or the run's budget ends; protected
	// candidates are repaired back to reap_time = NULL instead of deleted.
	reapTime := server.NowUtc()
	newDueContractReaper(
		reapTime,
		reapTime.Add(-StragglerContractExpiration),
		dueContractReapBatchSize,
		runEnd,
	).removeDue(ctx)
}

// removeContractBatches repeatedly runs a bounded contract-delete cascade (one
// batch per maintenance tx, so no long lock is held) until a batch deletes no
// contracts, meaning the eligible set is drained. This decouples retention
// throughput from the task cadence: a single run fully catches up regardless of
// how many contracts became eligible since the last, so the task can run on a
// low cadence instead of every minute.
//
// Termination is on an empty batch, not a short one: a candidate row is a
// contract_id that may repeat (a contract can have several sweeps), so the
// final DELETE FROM transfer_contract can affect fewer rows than the LIMIT even
// when more work remains. Each non-empty batch deletes its candidates (and
// their sweeps), so the eligible set strictly shrinks and the loop terminates.
func removeContractBatches(ctx context.Context, sql string, minTime time.Time, maxRowCount int) {
	// Cap per call to a time budget so a large backlog of reap-due contracts
	// (e.g. right after a mass straggler assign) drains over many bounded runs
	// instead of one unbounded run that pegs the DB (see reaperRunBudget).
	budgetEnd := server.NowUtc().Add(reaperRunBudget)
	for {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(ctx, sql, minTime.UTC(), maxRowCount))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		if batchCount == 0 || budgetEnd.Before(server.NowUtc()) {
			return
		}
	}
}

// Every contract created before the straggler horizon has an id below the
// floor of the horizon plus this margin (ContractIdCreateTimeRange). A var
// so a test whose fixture ages contracts by rewriting create_time, which
// leaves each id at its real creation, can widen the id bound by that age.
var stragglerContractIdMargin = ContractIdCreateTimeMargin

// The closed, never-reaped contracts created before $1 that no payment holds,
// at most $2, oldest id first. $3 bounds the ids of contracts created before
// $1, so the batch is a range of the primary key from its oldest id, and the
// create_time predicate still decides which contracts are stragglers, as a
// filter (IS TRUE, see ContractIdCreateTimeRange). Neither
// transfer_contract_reap_pending_create_time nor transfer_contract_create_time
// is needed. Keep this read bounded by contract_id: once those indexes are
// gone, a batch ordered or bounded by create_time alone seq-scans and sorts
// the whole contract heap. reap_time is a timestamp without zone on the UTC
// storage clock. Preserve the transaction-start clock while making its
// storage zone explicit.
var assignStragglerReapTimeSQL = `
WITH batch AS (
	SELECT transfer_contract.contract_id
	FROM transfer_contract
	WHERE
		transfer_contract.contract_id < $3 AND
		transfer_contract.reap_time IS NULL AND
		transfer_contract.close_time IS NOT NULL AND
		(transfer_contract.create_time < $1) IS TRUE AND
		NOT EXISTS (
			SELECT 1
			FROM transfer_escrow_sweep
			INNER JOIN account_payment ON
				account_payment.payment_id = transfer_escrow_sweep.payment_id
			WHERE
				transfer_escrow_sweep.contract_id = transfer_contract.contract_id AND
				` + server.ContractPaymentRetentionHoldSql + `
		)
	ORDER BY transfer_contract.contract_id
	LIMIT $2
)
UPDATE transfer_contract
SET reap_time = now() AT TIME ZONE 'UTC'
FROM batch
WHERE transfer_contract.contract_id = batch.contract_id
`

// assignStragglerReapTimeBatches stamps the UTC transaction time on closed contracts
// that were never reaped (reap_time IS NULL), are older than minCreateTime, and
// are not held by an active/ambiguous payment. This is the straggler + sweep-less
// cleanup: safely unplanned value otherwise lives forever. Bounded by the
// contract ids of the contracts created before minCreateTime, this is a range
// of the primary key from its oldest id, not the anti-join full scan it
// replaces.
//
// Runs one bounded batch per maintenance tx (no long lock) until a batch marks
// fewer than maxRowCount rows. Each candidate is a distinct transfer_contract row
// (from the primary key) that gets reap_time set and so leaves the eligible set,
// so the eligible set strictly shrinks and a short batch means drained.
func assignStragglerReapTimeBatches(ctx context.Context, minCreateTime time.Time, maxRowCount int) (assignedCount int64) {
	// Cap the work per call to a time budget so a large one-time backlog -- e.g.
	// a fresh deploy before `bringyourctl db backfill-contract-reap-time` has run,
	// where reap_time IS NULL matches almost the whole table -- drains over many
	// bounded runs instead of one unbounded run that pegs the DB. The task
	// reschedules every 30 min, so the backlog is still worked down steadily.
	budgetEnd := server.NowUtc().Add(reaperRunBudget)
	stragglerIdBound := server.ContractIdFloor(minCreateTime.Add(stragglerContractIdMargin))
	for {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// UPDATE ... LIMIT is not valid Postgres; bound the batch with a CTE
			// that picks the contract ids first, then update exactly those rows.
			// ORDER BY contract_id below the id bound makes the planner take the
			// primary key's ordered range from its oldest id (oldest stragglers
			// first) rather than risking a seq scan.
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				assignStragglerReapTimeSQL,
				minCreateTime.UTC(),
				maxRowCount,
				stragglerIdBound,
			))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		assignedCount += batchCount
		if batchCount < int64(maxRowCount) || budgetEnd.Before(server.NowUtc()) {
			return
		}
	}
}

// SweepOrphanContractData removes contract_close/transfer_escrow/
// transfer_escrow_sweep/contract_extender rows whose transfer_contract no
// longer exists, plus contract_participant rows whose stream is no longer
// referenced by any retained contract.
// RemoveCompletedContracts cascades the per-contract rows atomically with the
// contract delete. Stream participants are shared by all contracts on a stream,
// so this sweep removes them after the last reference disappears. Each table is
// paged by its primary key in bounded sliceSize slices (see sweepOrphanCursor),
// so a call never full-scans a child table even when there are no orphans.
//
// A call pages at most maxRowCount rows starting from start, and returns the
// position it stopped at. Pass the returned cursor as the next call's start to
// resume; done reports that every table has been fully paged, so the caller can
// begin a fresh pass. maxRowCount <= 0 pages every table to completion in one
// call (the on-demand `bringyourctl db sweep-orphans` path).
func SweepOrphanContractData(
	ctx context.Context,
	start SweepOrphanCursor,
	maxRowCount int,
	sliceSize int,
) (removedCount int64, end SweepOrphanCursor, done bool) {
	return sweepOrphanSteps(
		ctx,
		sweepOrphanContractSteps(),
		start,
		maxRowCount,
		sliceSize,
	)
}

// SweepOrphanCursor is a resumable position in a multi-table orphan sweep: which
// table step, and how far that step's key cursor has advanced. It is returned in
// the task result and handed back as the next run's start, which is what keeps a
// budgeted sweep making forward progress instead of restarting its pass.
//
// Key holds the step's key columns as strings so the cursor round trips through
// the task args as plain json; sweepOrphanSteps decodes it back into the step's
// own typed columns.
type SweepOrphanCursor struct {
	Step int      `json:"step"`
	Key  []string `json:"key,omitempty"`
}

// A step supplies the page SQL and fresh typed cursor targets. Contract-scale
// steps separate first/resumed SQL. Smaller legacy steps omit firstSql and use
// the boolean-plus-cursor parameter convention documented below.
type sweepOrphanStep struct {
	table            string
	firstSql         string
	sql              string
	deleteSql        string
	newCursorTargets func() []any
	// Replaces the SQL page loop for a step that clears mirrors after each
	// committed page. It keeps sweepOrphanCursor's start, budget and resume
	// contract, with a cursor shaped by newCursorTargets.
	sweep func(ctx context.Context, startKey []any, maxRowCount int, sliceSize int) (removedCount int64, rowCount int, endKey []any, done bool)
	// When set, each page asks it first, in the page's own transaction. False
	// ends the step for this pass without examining its rows, and the pass
	// moves on to the next step; the next pass asks again.
	admitPage func(ctx context.Context, tx server.PgTx) bool
}

// sweepOrphanSteps pages steps in order starting from start, stopping once every
// step is fully paged (done) or maxRowCount rows have been examined. When it
// stops early the returned cursor is the exact resume point; pass it as the next
// call's start. maxRowCount <= 0 pages every step to completion.
//
// The row budget is what makes this safe to run as a recurring task: the caller
// always returns normally, so the task's Post hook runs and re-arms the chain. A
// sweep that instead relied on the task deadline would be CANCELED rather than
// completed, Post would never run, and the chain would fall back to error-retry
// and restart its pass from zero every time (the 2026-08-11 finding: the sweep
// had never completed a pass in its life and was re-walking the same prefix of
// contract_close continuously, at ~7.6% of all db time).
func sweepOrphanSteps(
	ctx context.Context,
	steps []sweepOrphanStep,
	start SweepOrphanCursor,
	maxRowCount int,
	sliceSize int,
) (removedCount int64, end SweepOrphanCursor, done bool) {
	step := start.Step
	key := start.Key
	if step < 0 || len(steps) <= step {
		// the step list changed under an in-flight cursor; restart the pass
		// rather than skip tables
		step = 0
		key = nil
	}

	remaining := maxRowCount
	for ; step < len(steps); step++ {
		var startKey []any
		if 0 < len(key) {
			// a cursor that no longer decodes (a step's key columns changed)
			// restarts that step, for the same reason as above
			startKey, _ = decodeSweepCursorKey(key, steps[step].newCursorTargets())
		}
		key = nil

		var stepRemoved int64
		var rowCount int
		var endKey []any
		var stepDone bool
		if steps[step].sweep != nil {
			stepRemoved, rowCount, endKey, stepDone = steps[step].sweep(ctx, startKey, remaining, sliceSize)
		} else {
			stepRemoved, rowCount, endKey, stepDone = sweepOrphanCursor(
				ctx,
				steps[step],
				startKey,
				remaining,
				sliceSize,
			)
		}
		removedCount += stepRemoved
		if !stepDone {
			return removedCount, SweepOrphanCursor{
				Step: step,
				Key:  encodeSweepCursorKey(endKey),
			}, false
		}
		if 0 < maxRowCount {
			remaining -= rowCount
			if remaining <= 0 && step+1 < len(steps) {
				// budget spent exactly at a table boundary: resume at the head
				// of the next table
				return removedCount, SweepOrphanCursor{Step: step + 1}, false
			}
		}
	}
	return removedCount, SweepOrphanCursor{}, true
}

// encodeSweepCursorKey renders scanned key columns as strings for the cursor
// that round trips through the task args.
func encodeSweepCursorKey(values []any) []string {
	key := make([]string, len(values))
	for i, value := range values {
		switch v := value.(type) {
		case server.Id:
			key[i] = v.String()
		case string:
			key[i] = v
		case int:
			key[i] = strconv.Itoa(v)
		case int64:
			key[i] = strconv.FormatInt(v, 10)
		default:
			// a new key column type must extend both halves of the codec
			panic(fmt.Errorf("unsupported sweep cursor column type %T", value))
		}
	}
	return key
}

// decodeSweepCursorKey parses an encoded cursor back into the column types the
// step's statement expects. ok is false when the encoded cursor does not match
// the step's current key shape, which the caller treats as "restart this step".
func decodeSweepCursorKey(key []string, targets []any) (values []any, ok bool) {
	if len(key) != len(targets) {
		return nil, false
	}
	values = make([]any, len(targets))
	for i, target := range targets {
		switch target.(type) {
		case *server.Id:
			id, err := server.ParseId(key[i])
			if err != nil {
				return nil, false
			}
			values[i] = id
		case *string:
			values[i] = key[i]
		case *int:
			n, err := strconv.Atoi(key[i])
			if err != nil {
				return nil, false
			}
			values[i] = n
		case *int64:
			n, err := strconv.ParseInt(key[i], 10, 64)
			if err != nil {
				return nil, false
			}
			values[i] = n
		default:
			return nil, false
		}
	}
	return values, true
}

// Page a child table and advance past every examined key, including retained
// rows. Each page has its own read-committed maintenance transaction. Contract
// steps use firstSql(limit) or sql(cursor..., limit) to select and lock a page,
// then deleteSql(locked key arrays...) in the same transaction. The second
// statement sees row versions returned after a concurrent update's lock wait,
// and deletes by complete primary key, which stays exact across partitions.
//
// Legacy small-table steps omit firstSql and use sql(first, cursor..., limit).
// Contract pages return (examined int8, one locked-key array per key column,
// max key columns...). Legacy pages return (examined int8, deleted int8, max
// keys...). A nonempty page supplies its original cursor; no result row means
// EOF. Nil startKey starts at the head; maxRowCount <= 0 pages to EOF, otherwise
// the returned cursor resumes the next invocation without restarting the history.
func sweepOrphanCursor(
	ctx context.Context,
	step sweepOrphanStep,
	startKey []any,
	maxRowCount int,
	sliceSize int,
) (removedCount int64, rowCount int, endKey []any, done bool) {
	// on the first slice of a table the lower bound is disabled, so the cursor
	// columns are only placeholders; resuming passes the real key and keeps the
	// bound live from the start.
	cursor := startKey
	firstSlice := cursor == nil
	if firstSlice {
		cursor = derefCursor(step.newCursorTargets())
	}
	for {
		query := step.sql
		args := make([]any, 0, len(cursor)+2)
		if step.firstSql != "" {
			if firstSlice {
				query = step.firstSql
			} else {
				args = append(args, cursor...)
			}
		} else {
			// Small legacy sweeps still use the boolean-plus-cursor form.
			args = append(args, firstSlice)
			args = append(args, cursor...)
		}
		args = append(args, sliceSize)

		var sliceCount, deletedCount int64
		var targets []any
		gotRow := false
		ownershipRefused := false
		stepRefused := false
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			sliceCount = 0
			deletedCount = 0
			gotRow = false
			stepRefused = false
			if step.admitPage != nil && !step.admitPage(ctx, tx) {
				stepRefused = true
				return
			}
			targets = step.newCursorTargets()
			// One aligned array per key column, in key column order.
			var lockedKeys []any
			if step.table == "transfer_escrow" {
				var admitted bool
				sliceCount, lockedKeys, targets, gotRow, admitted = ownedTransferEscrowOrphanPageInTx(ctx, tx, firstSlice, cursor, sliceSize)
				if !admitted {
					ownershipRefused = true
					return
				}
			} else {
				var lockedKeyTargets []any
				scanTargets := make([]any, 0, 2*len(targets)+1)
				scanTargets = append(scanTargets, &sliceCount)
				if step.deleteSql != "" {
					lockedKeyTargets = newSweepLockedKeyTargets(targets)
					scanTargets = append(scanTargets, lockedKeyTargets...)
				} else {
					scanTargets = append(scanTargets, &deletedCount)
				}
				scanTargets = append(scanTargets, targets...)
				result, err := tx.Query(ctx, query, args...)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(scanTargets...))
						gotRow = true
					}
				})
				if gotRow && lockedKeyTargets != nil {
					lockedKeys = derefCursor(lockedKeyTargets)
				}
			}
			lockedCount := 0
			if 0 < len(lockedKeys) {
				lockedCount = reflect.ValueOf(lockedKeys[0]).Len()
			}
			// WithPgResult closes the page before the fresh snapshot is taken.
			// The acquired child locks stay held until this transaction commits.
			if 0 < lockedCount {
				if int64(lockedCount) > sliceCount {
					panic("orphan sweep locked beyond its selected page")
				}
				tag, err := tx.Exec(ctx, step.deleteSql, lockedKeys...)
				server.Raise(err)
				deletedCount = tag.RowsAffected()
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		if stepRefused {
			// nothing of this page was examined; the rest of the step waits
			// for a pass its admission allows
			return removedCount, rowCount, nil, true
		}
		if ownershipRefused {
			// Keep the refused page's input cursor. Durable orphan rows remain
			// discoverable after the admitted financial owner has completed.
			if firstSlice {
				return removedCount, rowCount, nil, false
			}
			return removedCount, rowCount, cursor, false
		}

		removedCount += deletedCount
		rowCount += int(sliceCount)
		if !gotRow || sliceCount < int64(sliceSize) {
			return removedCount, rowCount, nil, true
		}
		cursor = derefCursor(targets)
		firstSlice = false
		if 0 < maxRowCount && maxRowCount <= rowCount {
			return removedCount, rowCount, cursor, false
		}
	}
}

// derefCursor dereferences a slice of typed pointers into a slice of their
// values, so scanned key columns can be reused as the next slice's cursor args.
func derefCursor(ptrs []any) []any {
	values := make([]any, len(ptrs))
	for i, ptr := range ptrs {
		values[i] = reflect.ValueOf(ptr).Elem().Interface()
	}
	return values
}

// BackfillSweepDestinationIds denormalizes transfer_contract.destination_id onto
// transfer_escrow_sweep for rows created before the column existed, in bounded
// batches (one maintenance tx each) until a batch comes up short. Orphan sweeps
// whose contract no longer exists are left NULL (no destination to copy) and
// are reaped by SweepOrphanContractData.
//
// Only a sweep without provider_payouts is backfilled: the provider
// attribution reads destination_id for those rows alone
// (contract_provider_attribution.go). Every sweep settlement writes carries
// provider_payouts and, since 2026-11-11, no destination_id
// (BILLING-SPLIT.md), so the backfill leaves new sweeps alone.
//
// Migration 816 dropped transfer_escrow_sweep_destination_id_sweep_time once the
// provider stats stopped reading sweep destinations (b12af6b3), so each batch
// now finds its `destination_id IS NULL` rows with a table scan from the start.
// It is safe to re-run, but on a large sweep table every batch is a full scan.
func BackfillSweepDestinationIds(ctx context.Context, limit int) (backfilledCount int64) {
	for {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// a batch's full scan of a large sweep table can outlast the
			// application role's 15-minute transaction bound
			server.SetTransactionTimeoutInTx(ctx, tx, 0)
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
				WITH batch AS (
					SELECT s.contract_id, s.balance_id, s.network_id, tc.destination_id
					FROM transfer_escrow_sweep s
					INNER JOIN transfer_contract tc ON tc.contract_id = s.contract_id
					WHERE s.destination_id IS NULL AND s.provider_payouts IS NULL
					LIMIT $1
				)
				UPDATE transfer_escrow_sweep s
				SET destination_id = batch.destination_id
				FROM batch
				WHERE
					s.contract_id = batch.contract_id AND
					s.balance_id = batch.balance_id AND
					s.network_id = batch.network_id
				`,
				limit,
			))
			batchCount = tag.RowsAffected()
		}, server.TxReadCommitted)
		backfilledCount += batchCount
		if batchCount < int64(limit) {
			return
		}
	}
}

// completedReapBackfillPaymentLookback bounds the completed-contract backfill to
// recently completed payments. A contract is strictly older than its payment's
// completion (create -> settle/sweep -> plan -> complete), so every contract of
// a payment completed more than StragglerContractExpiration ago is itself older
// than StragglerContractExpiration and is stamped by the straggler assign pass
// instead (the reaper runs it every cycle; the ctl backfill runs it first). The
// extra 7 days is slack so boundary timing between the two passes cannot leave a
// payment uncovered.
const completedReapBackfillPaymentLookback = StragglerContractExpiration + 7*24*time.Hour

// One batch of a completed payment's unstamped contracts ($1 the payment, $2
// the batch's row bound), reached through the sweeps' payment index; interval
// '7 days' mirrors CompletedContractExpiration.
const completedReapBackfillBatchSql = `
	WITH batch AS (
		SELECT
			transfer_escrow_sweep.contract_id,
			account_payment.complete_time
		FROM account_payment
		INNER JOIN transfer_escrow_sweep ON
			transfer_escrow_sweep.payment_id = account_payment.payment_id
		INNER JOIN transfer_contract ON
			transfer_contract.contract_id = transfer_escrow_sweep.contract_id
		WHERE
			account_payment.payment_id = $1 AND
			account_payment.completed AND
			transfer_contract.reap_time IS NULL
		LIMIT $2
	)
	UPDATE transfer_contract
	SET reap_time = batch.complete_time + interval '7 days'
	FROM batch
	WHERE
		transfer_contract.contract_id = batch.contract_id AND
		transfer_contract.reap_time IS NULL
`

// BackfillCompletedContractReapTime seeds reap_time on existing contracts whose
// payment already completed, so the indexed reaper can retire them on the normal
// completed-payout window. New completions are handled by the recurring bounded
// retention queue; this is the one-time companion to the reap_time deploy.
// Idempotent: stamped
// contracts (reap_time set) are skipped, so a converged re-run writes nothing.
//
// It drives from the payment side: only payments completed within
// completedReapBackfillPaymentLookback can cover contracts that the straggler
// assign pass does not already stamp (see the constant's invariant), and each
// payment's contracts are reached through the transfer_escrow_sweep payment_id
// index. This replaces two slower shapes: the original
// `WHERE reap_time IS NULL ... LIMIT` batching (O(N^2): every batch re-read the
// already-stamped prefix of the sweep/payment join) and a keyset-cursor page
// over the whole sweep table (O(N), but N = every sweep ever written -- hours of
// heap fetches at prod scale). The payment window makes the work proportional to
// ~one straggler-expiration of payouts regardless of table history.
//
// A contract with several completed payments takes the first-encountered
// payment's complete_time (the reap_time IS NULL guard, same semantics as the
// original backfill); live queued retention keeps at least seven days after
// every completion.
// Each statement stamps at most rowLimit contracts of ONE payment in its own tx
// (a single payment can cover a huge number of contracts, so bounding by
// payments alone produced multi-minute WAL-heavy transactions — observed live as
// a WalWrite stall). progress, when non-nil, is called after each payment.
func BackfillCompletedContractReapTime(ctx context.Context, rowLimit int, progress func(stampedCount int64, processedPaymentCount int, totalPaymentCount int)) (backfilledCount int64) {
	minCompleteTime := server.NowUtc().Add(-completedReapBackfillPaymentLookback)

	// the payment ids in the window; small (a payment is one network's payout
	// for a cycle), so load once and iterate in memory
	paymentIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT payment_id
			FROM account_payment
			WHERE completed AND $1 <= complete_time
			ORDER BY complete_time
			`,
			minCompleteTime.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var paymentId server.Id
				server.Raise(result.Scan(&paymentId))
				paymentIds = append(paymentIds, paymentId)
			}
		})
	})

	for i, paymentId := range paymentIds {
		// drain this payment's unstamped contracts in row-bounded batches. A
		// batch of sweep rows can map to fewer contract updates (multi-sweep
		// contracts), so drain on an EMPTY batch, not a short one; stamped rows
		// leave the reap_time IS NULL set, so the loop terminates.
		for {
			var batchCount int64
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(
					ctx,
					completedReapBackfillBatchSql,
					paymentId,
					rowLimit,
				))
				batchCount = tag.RowsAffected()
			}, server.TxReadCommitted)
			backfilledCount += batchCount
			if batchCount == 0 {
				break
			}
		}
		if progress != nil {
			progress(backfilledCount, i+1, len(paymentIds))
		}
	}
	return
}

// BackfillStragglerContractReapTime seeds the UTC transaction time on existing aged
// closed contracts (reap_time IS NULL, closed, older than
// StragglerContractExpiration) so the indexed reaper can remove them. This is the
// same work the reaper's assign pass performs each run; it exists as an explicit
// backfill so an operator can drain the backlog in one sitting instead of over
// budget-sized reaper cycles. Safe to re-run. assignStragglerReapTimeBatches
// stops at reaperRunBudget per call (it is shared with the periodic reaper);
// this drives it to completion in budget rounds, reporting after each round when
// progress is non-nil.
func BackfillStragglerContractReapTime(ctx context.Context, limit int, progress func(assignedCount int64)) (backfilledCount int64) {
	for {
		assigned := assignStragglerReapTimeBatches(ctx, server.NowUtc().Add(-StragglerContractExpiration), limit)
		backfilledCount += assigned
		if assigned == 0 {
			return
		}
		if progress != nil {
			progress(backfilledCount)
		}
	}
}

// The read of GetOpenTransferByteCount, apart so its plan can be tested: $1 the
// payer. Its index is transfer_contract_unresolved_payer_transfer_byte_count.
// Once the open set drains, the planner keeps choosing it only with the
// statistics object on the unresolved predicate
// (server.TransferContractUnresolvedPredicateStatisticsSql).
const openTransferByteCountSql = `
			SELECT
			   COALESCE(SUM(transfer_byte_count), 0)
			FROM transfer_contract
			WHERE
			    payer_network_id = $1 AND
			    -- Isolate this payer aggregate from every false-zero global,
			    -- pair, or create-time partial index.
			    (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
			`

func GetOpenTransferByteCount(
	ctx context.Context,
	payerNetworkId server.Id,
) ByteCount {

	var openTransferByteCount ByteCount = 0

	// the open set or the previous payer partial, decided before the
	// transaction acquires its connection
	statement := openTransferByteCountSql
	if contractHotCloseReads.openSetReady(ctx) {
		statement = openTransferByteCountSideSql
	}
	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			statement,
			payerNetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {

				server.Raise(result.Scan(
					&openTransferByteCount,
				))

			}
		})

	})

	return openTransferByteCount
}

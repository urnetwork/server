package model

// How many of a network's provider clients have each reason code (GET
// /network/provider-status with `counts`).
//
// A count is the tally of the `reason_code` each provider's own status gives,
// nothing else: it decides every provider with evaluateProviderStatus and
// passes the outcome through the same table (providerStatusOutcomes), so the
// anti-abuse signals are one number, `withheld`, here as there, and the
// numbers always add up to the providers counted. Two counts taken one after
// another tell no more than the providers' own statuses do.
//
// A count has to decide every provider, which no other answer does, so its
// cost is bounded on every side:
//   - It decides at most ProviderStatusMaxCountedClients providers and says so
//     when the network has more.
//   - It reads the facts first and the evidence only of the providers the
//     facts do not decide (decidedCause): a provider that is offline costs one
//     row, not its evidence.
//   - It reads the clients' own records from Redis a batch at a time, between
//     two transactions, so no database connection waits for that read.
//   - It reads providers in batches, one after another, each in a short
//     read-only transaction of its own whose statements the server ends after
//     providerStatusCountStatementTimeout. No snapshot spans two batches, so a
//     count holds back no cleanup of the tables it reads.
//   - Its caller bounds the whole count (ProviderStatusCountTimeout) and keeps
//     one count of a network for all its callers (the controller's cache).
//   - All processes together run at most providerStatusCountSlotLimit counts
//     at once, by a lease in Redis. A count without a slot does not wait: it
//     does not run, and the last good count answers.
//
// A count is whole or it is an error; no partial count is ever returned.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The bound a caller gives a whole count, in the context.
const ProviderStatusCountTimeout = 30 * time.Second

const (
	// how many providers one transaction reads
	providerStatusCountBatchSize = 500
	// how long the server runs one statement of a count
	providerStatusCountStatementTimeout = 3 * time.Second
	// how many counts all processes together run at once
	providerStatusCountSlotLimit = 2
	// how long a slot is held when its process never gives it back: past the
	// end of the count's own bound and its last statement
	providerStatusCountSlotTtl = ProviderStatusCountTimeout + 15*time.Second
	// one call to Redis for a slot
	providerStatusCountSlotRedisTimeout = 2 * time.Second
)

// Every slot for a count is taken, or Redis cannot say: nothing was counted.
var ErrProviderStatusCountBusy = errors.New("every provider status count slot is taken")

// The server ended a statement of the count at its bound: nothing is counted,
// and the same count right away would likely end the same.
var ErrProviderStatusCountTimeout = errors.New("a provider status count statement timed out")

// How many of a network's provider clients have each reason code.
type ProviderStatusCounts struct {
	// how many provider clients were counted, the sum of ReasonCodes
	Providers int `json:"providers"`
	// the network has more provider clients than were counted: these are the
	// lowest client ids, ProviderStatusMaxCountedClients of them
	Truncated bool `json:"truncated"`
	// each of ProviderStatusCodes, zeros included, to its provider clients
	ReasonCodes map[string]int `json:"reason_codes"`
	// when the count started
	EvaluateTime time.Time `json:"evaluate_time"`
}

// The bounds of one count, smaller in tests.
type providerStatusCountSettings struct {
	maxClients       int
	batchSize        int
	statementTimeout time.Duration
}

func defaultProviderStatusCountSettings() *providerStatusCountSettings {
	return &providerStatusCountSettings{
		maxClients:       ProviderStatusMaxCountedClients,
		batchSize:        providerStatusCountBatchSize,
		statementTimeout: providerStatusCountStatementTimeout,
	}
}

// Counts the network's provider clients by reason code under one of the
// fleet's slots. ctx carries the bound of the whole count
// (ProviderStatusCountTimeout). ErrProviderStatusCountBusy when no slot is
// free, ErrProviderStatusCountTimeout when a statement ran out its bound.
func CountNetworkProviderStatuses(ctx context.Context, networkId server.Id) (*ProviderStatusCounts, error) {
	giveBack, ok := takeProviderStatusCountSlot(ctx)
	if !ok {
		return nil, ErrProviderStatusCountBusy
	}
	defer giveBack()
	return countNetworkProviderStatuses(ctx, networkId, defaultProviderStatusCountSettings())
}

// The count without a slot. Every raise is returned as its error, so a failed
// count never takes down the answer it is part of.
func countNetworkProviderStatuses(ctx context.Context, networkId server.Id, settings *providerStatusCountSettings) (counts *ProviderStatusCounts, returnErr error) {
	server.HandleError(func() {
		counts, returnErr = countNetworkProviderStatusBatches(ctx, networkId, settings)
	}, func(err error) {
		counts, returnErr = nil, err
	})
	return
}

func countNetworkProviderStatusBatches(ctx context.Context, networkId server.Id, settings *providerStatusCountSettings) (*ProviderStatusCounts, error) {
	counts := &ProviderStatusCounts{
		ReasonCodes:  map[string]int{},
		EvaluateTime: server.NowUtc(),
	}
	for _, code := range ProviderStatusCodes {
		counts.ReasonCodes[code] = 0
	}

	// what the score export published, read once for the whole count and
	// before any database connection is taken, as GetProviderStatuses does
	servingEpoch := readArindbServingEpoch(ctx)
	onlineSuccessBaseline := getProviderOnlineSuccessBaseline(ctx)
	egressSettings := egressIndexSettings()
	egressTestEnabled := providerEgressTestEnabled()
	minimums := providerReliabilityMinimums()

	afterClientId := server.Id{}
	listed := 0
	for {
		batch, err := readProviderStatusCountBatch(
			ctx,
			networkId,
			afterClientId,
			min(settings.batchSize, settings.maxClients-listed),
			servingEpoch,
			settings.statementTimeout,
		)
		if err != nil {
			return nil, err
		}
		batch.countFilter.onlineSuccessBaseline = onlineSuccessBaseline
		// A record can take a provider out of the connected ones and never put
		// one there, so the batch has the evidence of every provider that is
		// still undecided with it.
		addProviderIntentStates(ctx, networkId, batch.allFacts)
		if err := ctx.Err(); err != nil {
			// the read of the records names none when the context ends
			return nil, err
		}
		for _, facts := range batch.allFacts {
			var code string
			if cause, ok := facts.decidedCause(); ok {
				code = providerStatusOutcomeOf(cause).code
			} else {
				code = evaluateProviderStatus(facts, batch.countFilter, egressSettings, egressTestEnabled, minimums).code
			}
			counts.ReasonCodes[code] += 1
			counts.Providers += 1
		}
		if !batch.more {
			return counts, nil
		}
		listed += len(batch.clientIds)
		if settings.maxClients <= listed {
			counts.Truncated = true
			return counts, nil
		}
		afterClientId = batch.clientIds[len(batch.clientIds)-1]
	}
}

// What one transaction of a count reads.
type providerStatusCountBatch struct {
	clientIds []server.Id
	// the network has provider clients after these
	more bool
	// the listed clients still there when their facts were read
	allFacts []*providerStatusFacts
	// the evidence of the providers their facts do not decide
	countFilter providerCountFilter
}

// Reads the next limit provider clients after afterClientId in one short
// read-only transaction, each statement ended by the server at
// statementTimeout. Read committed: each statement has its own snapshot, as
// the reads of one status have.
func readProviderStatusCountBatch(
	ctx context.Context,
	networkId server.Id,
	afterClientId server.Id,
	limit int,
	servingEpoch int64,
	statementTimeout time.Duration,
) (batch *providerStatusCountBatch, returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			// the bound of the statement, not the end of the count's context
			if err, ok := r.(error); ok && ctx.Err() == nil && isProviderStatusCountTimeout(err) {
				glog.Infof("[psc]provider status count ended: a statement ran out its bound of %s\n", statementTimeout)
				batch, returnErr = nil, ErrProviderStatusCountTimeout
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, statementTimeout.Milliseconds())))
		db := func(ctx context.Context, read func(conn server.PgCanQuery)) {
			read(tx)
		}
		batch = &providerStatusCountBatch{}
		batch.clientIds, batch.more = listNetworkProviderClientIdsAfter(ctx, tx, networkId, afterClientId, limit)
		batch.allFacts = loadProviderStatusFactsIn(ctx, db, networkId, batch.clientIds)
		evidenceClientIds := []server.Id{}
		for _, facts := range batch.allFacts {
			if _, ok := facts.decidedCause(); !ok {
				evidenceClientIds = append(evidenceClientIds, facts.clientId)
			}
		}
		batch.countFilter = newProviderQualityFilterForClientsIn(ctx, db, evidenceClientIds, servingEpoch)
	}, server.TxReadCommitted, pgx.ReadOnly, server.OptNoRetry())
	return
}

// Whether a bound of the count's own transaction ended its statement: the
// statement timeout, or the lock wait bound every transaction has.
func isProviderStatusCountTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.QueryCanceled || server.IsLockTimeout(err)
}

// The slots of the counts all processes run: a sorted set of the slots taken,
// each scored by when it lapses.
const providerStatusCountSlotsKey = "{provider_status_count}slots"

// Takes one of ARGV[2] slots of KEYS[1] for the holder ARGV[1], for ARGV[3]
// milliseconds by the clock of Redis. Returns 1, or 0 when none is free.
var providerStatusCountTakeSlotScript = redis.NewScript(`
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if tonumber(ARGV[2]) <= redis.call('ZCARD', KEYS[1]) then
  return 0
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[3]), ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return 1
`)

// Takes a slot for one count, without waiting. giveBack returns it, and works
// after ctx has ended. A failed call counts as no slot, so Redis trouble never
// lets counts run unbounded; the slot it may have taken is given back, or
// lapses.
func takeProviderStatusCountSlot(ctx context.Context) (giveBack func(), ok bool) {
	holder := server.NewId().String()
	giveBack = func() {
		redisCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerStatusCountSlotRedisTimeout)
		defer cancel()
		err := server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
			return r.ZRem(redisCtx, providerStatusCountSlotsKey, holder).Err()
		})
		if err != nil {
			glog.Infof("[psc]provider status count slot not given back, it lapses: %s\n", err)
		}
	}

	redisCtx, cancel := context.WithTimeout(ctx, providerStatusCountSlotRedisTimeout)
	defer cancel()
	taken := false
	err := server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		answer, err := providerStatusCountTakeSlotScript.Run(
			redisCtx,
			r,
			[]string{providerStatusCountSlotsKey},
			holder,
			providerStatusCountSlotLimit,
			providerStatusCountSlotTtl.Milliseconds(),
		).Int64()
		taken = answer == 1
		return err
	})
	if err != nil {
		glog.Infof("[psc]provider status count slot not taken: %s\n", err)
		giveBack()
		return nil, false
	}
	if !taken {
		return nil, false
	}
	return giveBack, true
}

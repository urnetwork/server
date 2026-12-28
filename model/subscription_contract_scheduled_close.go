// Deadline closure owns reconciliation through the terminal commit. The caller
// supplies the retirement clock; task admission alone checks the wall clock.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server"
)

// An expiration close must finish with the existing contract closed and its
// best possible fair settlement committed. Accounting inconsistencies must
// be reconciled during the close; leaving the contract open or enqueueing
// settlement does not satisfy this requirement. See
// ReconcileContractAtDeadline for the reconciliation and retry guarantees.
// Keep the historical signature for stored task callers; no handoff is needed.
func CloseContractAtDeadline(ctx context.Context, contractId server.Id, deadline time.Time) (*ContractCloseOwner, error) {
	_, err := ReconcileContractAtDeadline(ctx, contractId, deadline)
	return nil, err
}

// Counts describe this invocation's committed consumption, including durable
// Redis debit journal entries. Original reports and exact escrow payouts remain
// the financial record.
type ContractDeadlineReconciliation struct {
	ContractId    server.Id       `json:"contract_id"`
	Outcome       ContractOutcome `json:"outcome"`
	Requested     ByteCount       `json:"requested_bytes"`
	Charged       ByteCount       `json:"charged_bytes"`
	AlreadyClosed bool            `json:"already_closed,omitempty"`
	Missing       bool            `json:"missing,omitempty"`
	Adjustments   []string        `json:"adjustments,omitempty"`
}

// A contract has one escrow row per funding grant. Production statistics can
// estimate tens of thousands of rows for one contract id, which made the planner
// add parallel workers and JIT to a few index probes while the grant owner was
// held. A bounded per-contract scan keeps the estimate small; a larger set fails
// closed instead of being truncated.
const deadlineEscrowRowLimit = 1024

// A contract's escrow rows, each with its grant's balance (0 for a missing
// grant). The escrows are charged in the funding order
// (transfer_balance_funding_order.go), as settlement charges them: a paid Pro
// grant first, then the earliest expiry. A missing grant sorts last, as before.
//
// The read leaves each grant's pending journal sum, which the grant's room
// subtracts from its balance, to a statement of its own
// (deadlinePendingDebitSql): a close alone reads it once per grant
// (readDeadlineEscrowRoomsInTx), an owner turn once per grant for all of its
// members (deadlineTurnPending). That sum reads every pending journal row of
// the grant. Read for each member, a paid grant with a large backlog spent
// seconds per member under its owner, its turns took minutes back to back and
// the debit flush never got the owner (2026-11-25).
var deadlineEscrowRowsSql = fmt.Sprintf(`SELECT e.balance_id,e.balance_byte_count,COALESCE(b.start_balance_byte_count,0),
	COALESCE(b.net_revenue_nano_cents,0),b.network_id,COALESCE(b.balance_byte_count,0),
	e.settled,e.payout_byte_count,e.redis_reserved,
	(SELECT debit_byte_count FROM transfer_debit_journal j WHERE j.balance_id=e.balance_id AND j.contract_id=e.contract_id)
	FROM unnest(ARRAY[$1::uuid]) AS requested(contract_id)
	CROSS JOIN LATERAL (SELECT contract_id,balance_id,balance_byte_count,settled,payout_byte_count,redis_reserved
		FROM transfer_escrow WHERE contract_id=requested.contract_id ORDER BY balance_id LIMIT %d) AS e
	LEFT JOIN transfer_balance b USING(balance_id)
	ORDER BY COALESCE(%s,false) DESC,b.end_time NULLS LAST,e.balance_id`, deadlineEscrowRowLimit+1, transferBalanceFundsFirstSqlOf("b"))

// A grant's pending (not applied) journal sum, saturated at the largest
// bigint, which its room subtracts from its balance.
//
// A statement of its own with the grant bound as $1, not a subquery of the
// escrow read correlated to each escrow row, as a close alone read it before.
// There the planner knew no grant and planned the sum with a journal leaf's
// average rows per grant. A day leaf that held one grant's backlog analyzed to
// n_distinct=1, so every escrow row of every close seq-scanned that whole leaf
// for whichever grant it named: on Main (2026-11-26, until a statistics
// override on that leaf) the read ran 900 to 1,600 times a minute at 280 to
// 360 ms and 31k to 38k buffer hits a call, 4 to 10 cores. With the grant bound
// PostgreSQL plans each call for its grant from the leaf's most common values:
// the backlog's own grant still reads the leaf it fills, and any other grant
// probes the primary key.
const deadlinePendingDebitSql = `SELECT LEAST(COALESCE(sum(debit_byte_count),0),9223372036854775807)::bigint
	FROM transfer_debit_journal WHERE balance_id=$1 AND NOT applied`

// deadlineEscrowRowsSql in DESIGN.md 20.9's draw order, behind the escrow_draw_order gate: the
// deadline close feeds the same keep-bytes-in-order settlement as settlementEscrowReadSql, so it
// keeps bytes on a data pack before the line (plan-QUOTA-draw-order-sites), after the funding
// order's paid Pro grants (escrow_draw_order.go). Its columns are deadlineEscrowRowsSql's. A
// missing balance reads both flags false and its times NULL, last among the rest, and pays
// nothing.
var deadlineEscrowRowsDrawOrderSql = fmt.Sprintf(`SELECT e.balance_id,e.balance_byte_count,COALESCE(b.start_balance_byte_count,0),
	COALESCE(b.net_revenue_nano_cents,0),b.network_id,COALESCE(b.balance_byte_count,0),
	e.settled,e.payout_byte_count,e.redis_reserved,
	(SELECT debit_byte_count FROM transfer_debit_journal j WHERE j.balance_id=e.balance_id AND j.contract_id=e.contract_id)
	FROM unnest(ARRAY[$1::uuid]) AS requested(contract_id)
	CROSS JOIN LATERAL (SELECT contract_id,balance_id,balance_byte_count,settled,payout_byte_count,redis_reserved
		FROM transfer_escrow WHERE contract_id=requested.contract_id ORDER BY balance_id LIMIT %d) AS e
	LEFT JOIN transfer_balance b USING(balance_id)
	ORDER BY (b.grant_kind IS NOT DISTINCT FROM 'team_credit'),COALESCE(%s,false) DESC,b.end_time NULLS LAST,b.start_time NULLS LAST,e.balance_id`, deadlineEscrowRowLimit+1, transferBalanceFundsFirstSqlOf("b"))

// The deadline read the gate gives now.
func deadlineEscrowRowsSqlFor(drawOrder bool) string {
	if drawOrder {
		return deadlineEscrowRowsDrawOrderSql
	}
	return deadlineEscrowRowsSql
}

// The planner still costs the read at the row limit, and each estimated row
// pays for two debit journal probes. Once dead journal tuples left that small
// table a few hundred pages, the cost passed the JIT inline and optimize
// thresholds and every close compiled the read before running it, about 200 ms
// of CPU while the grant owner was held. Index probes gain nothing from JIT,
// so the close turns it off for the rest of its transaction.
const deadlineEscrowRowsJitSql = `SELECT set_config('jit', 'off', true)`

// Grant values are read after sorted grant locks. Missing grants remain visible
// so every reservation can be retired, including orphaned legacy escrows.
type contractDeadlineEscrow struct {
	contractSettlementEscrow
	networkId *server.Id
	// The grant's room: its balance less its pending journal sum, at least 0.
	// A close alone reads it (readDeadlineEscrowRoomsInTx); an owner turn
	// counts it from balance instead (deadlineTurnPending).
	available ByteCount
	// The grant's balance, 0 for a missing grant.
	balance       ByteCount
	settled       bool
	priorPayout   *ByteCount
	redisReserved bool
	journal       *ByteCount
}

// A contract's escrow rows in the funding order (deadlineEscrowRowsSql), each
// with its grant's balance and no room. The caller checks the row bound.
func readDeadlineEscrowRowsInTx(ctx context.Context, tx server.PgTx, contractId server.Id) []contractDeadlineEscrow {
	escrows := []contractDeadlineEscrow{}
	rows, err := tx.Query(ctx, deadlineEscrowRowsSqlFor(EscrowDrawOrderEnabled()), contractId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var escrow contractDeadlineEscrow
			server.Raise(rows.Scan(&escrow.balanceId, &escrow.amount, &escrow.start, &escrow.revenue, &escrow.networkId,
				&escrow.balance, &escrow.settled, &escrow.priorPayout, &escrow.redisReserved, &escrow.journal))
			escrows = append(escrows, escrow)
		}
	})
	return escrows
}

// Sets each escrow's room to its grant's balance less the grant's pending
// journal sum, at least 0, reading each grant's sum once (a contract has at
// most one escrow row per grant). The read before 2026-11-26 computed the same
// value in SQL, for every escrow row:
//
//	GREATEST(0, COALESCE(b.balance_byte_count, 0)::numeric - COALESCE(sum, 0))::bigint
//
// Debits are never negative (the journal's CHECK), so the sum is at least 0;
// deadlinePendingDebitSql saturates it at the largest bigint, which no balance
// exceeds, so a saturated sum leaves no room, as the exact one does. A balance
// of at most 0, which a missing grant reads as, has no room whatever the sum,
// so its sum is not read.
//
// Each sum is its own statement after the rows, where it was a subquery of the
// rows' statement. The close holds the grant's row lock and owner, so the
// debit flush cannot apply a pending debit meanwhile, and only an ordinary
// Redis settlement, which takes neither, can change the sum, by appending a
// debit: a sum read a moment later is the one the single statement would have
// read had it run a moment later, never more room.
func readDeadlineEscrowRoomsInTx(ctx context.Context, tx server.PgTx, escrows []contractDeadlineEscrow) {
	pendings := map[server.Id]ByteCount{}
	for index := range escrows {
		escrow := &escrows[index]
		escrow.available = 0
		if escrow.balance <= 0 {
			continue
		}
		pending, ok := pendings[escrow.balanceId]
		if !ok {
			pending = readDeadlinePendingDebit(ctx, tx, escrow.balanceId)
			pendings[escrow.balanceId] = pending
		}
		escrow.available = deadlinePendingRoom(escrow.balance, pending)
	}
}

// Force an existing contract closed at expiration.
// Its required postcondition is a committed terminal outcome, including when
// accounting is incomplete or inconsistent. Make the fairest settlement that
// the retained reports, adjudication and available funds support: attempt normal
// settlement, deduct only the remaining available balance when funding is short,
// pay providers from the amount actually charged, and release unused escrow.
// Preserve the original evidence and make repeated closes financially idempotent.
// An accounting anomaly must not leave the contract open for another task to fix.
//
// The caller's deadline is authoritative, even ahead of the process clock; task
// admission owns the eligibility check. Contract, debit, earnings, escrow
// metadata and outcome commit atomically. A database, ownership or cancellation
// failure that prevents that commit must return an explicit error for retry,
// never acknowledge an open contract as closed. Optional caches run after commit.
// For Redis reservations the committed debit journal is consumption authority;
// its existing batch updates grant totals. That worker never chooses or
// repairs this contract's settlement after terminal acknowledgement.
func ReconcileContractAtDeadline(ctx context.Context, contractId server.Id, deadline time.Time) (result *ContractDeadlineReconciliation, returnErr error) {
	if contractId == (server.Id{}) || deadline.IsZero() {
		return nil, fmt.Errorf("invalid scheduled contract close")
	}
	var posts []server.PostFunction
	server.HandleError(func() {
		// Discover only prospective identities without holding a transaction.
		// Admission can then wait without retaining the contract.
		// The locked callback checks the full current scope before any write.
		balanceIds := readDeadlineBalanceIds(ctx, contractId)
		keys := deadlineFinancialOwnershipKeys(balanceIds)
		body := func(tx server.PgTx) {
			result, posts = reconcileContractAtDeadlineWithOwnershipInTx(ctx, tx, contractId, deadline, true, nil)
		}
		if len(keys) == 0 {
			server.Tx(ctx, body, server.TxReadCommitted, server.OptNoRetry())
		} else {
			server.OwnedTx(ctx, keys, body, contractDeadlineOwnerTurnTxOptions(ctx, []server.Id{contractId})...)
		}
		server.RunPosts(ctx, posts...)
	}, func(err error) { result, returnErr = nil, err })
	return
}

// Exact private reservation membership is only an admission hint. A closed or
// missing contract needs no financial owner; the callback still reads its state.
func readDeadlineBalanceIds(ctx context.Context, contractId server.Id) (ids []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT escrow.balance_id
			FROM (SELECT contract_id FROM transfer_contract WHERE contract_id=$1 AND outcome IS NULL OFFSET 0) AS contract
			CROSS JOIN LATERAL (SELECT balance_id FROM transfer_escrow WHERE contract_id=contract.contract_id OFFSET 0) AS escrow
			ORDER BY escrow.balance_id`, contractId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var id server.Id
				server.Raise(rows.Scan(&id))
				ids = append(ids, id)
			}
		})
	}, server.OptNoRetry())
	return
}

// Funding still shares the grant owner with journal application and legacy
// writers. The close publishes no provider totals, so it needs no other key,
// and no shared provider-account row is written here.
func deadlineFinancialOwnershipKeys(balanceIds []server.Id) []server.PgOwnershipKey {
	if len(balanceIds) == 0 {
		return nil
	}
	return transferBalanceOwnershipKeys(balanceIds)
}

// Reuse the caller's transaction when it already holds the contract row. Such
// callers may not wait for admission while holding that row. All errors abort
// that transaction; returned posts require a confirmed commit.
func reconcileContractAtDeadlineInTx(ctx context.Context, tx server.PgTx, contractId server.Id, deadline time.Time) (*ContractDeadlineReconciliation, []server.PostFunction) {
	return reconcileContractAtDeadlineWithOwnershipInTx(ctx, tx, contractId, deadline, false, nil)
}

// An owner turn passes its pending, which reads each grant's pending journal
// sum at most once for all its members; nil reads it with each member's
// escrows, as a close alone does.
func reconcileContractAtDeadlineWithOwnershipInTx(ctx context.Context, tx server.PgTx, contractId server.Id, deadline time.Time, preAdmitted bool, pending *deadlineTurnPending) (result *ContractDeadlineReconciliation, posts []server.PostFunction) {
	result = &ContractDeadlineReconciliation{ContractId: contractId}
	owner, err := readContractSettlementRowsInTx(ctx, tx, contractId)
	if errors.Is(err, pgx.ErrNoRows) {
		result.Missing = true
		return
	}
	server.Raise(err)
	if owner.priorOutcome != nil {
		result.Outcome, result.AlreadyClosed = *owner.priorOutcome, true
		return
	}
	if owner.participants.payerNetworkId == nil {
		resolved, _, resolveErr := readContractCloseOwnerInConn(ctx, tx, contractId)
		if resolveErr == nil && resolved.Kind == ContractCloseOwnerPayerNetwork {
			owner.participants.payerNetworkId = &resolved.Id
		} else if resolveErr != nil {
			if !errors.Is(resolveErr, errContractCloseOwnerUnresolved) {
				server.Raise(resolveErr)
			}
			result.Adjustments = append(result.Adjustments, "unresolved_payer")
		}
	}
	result.Outcome = ContractOutcomeSettled
	result.Requested, _ = deadlineReportAmounts(owner.reports, result.Outcome, &result.Adjustments)
	participants, originNetworkId, err := contractParticipantsFromOwnerInTx(ctx, tx, contractId, owner.participants, nil)
	if err != nil {
		// Conflicting identities cannot authorize payment. Keep original
		// rows and retire without guessing a recipient.
		result.Adjustments = append(result.Adjustments, "ambiguous_participants")
		participants = nil
	}
	balanceIds, err := contractTransferBalanceIdsInTx(ctx, tx, []server.Id{contractId})
	server.Raise(err)
	keys := deadlineFinancialOwnershipKeys(balanceIds)
	if len(keys) > 0 {
		if preAdmitted {
			if !server.TxOwnsKeys(tx, keys) {
				server.Raise(fmt.Errorf("deadline financial ownership changed before transaction"))
			}
		} else {
			admitted, err := server.TryTxOwnership(ctx, tx, keys)
			server.Raise(err)
			if !admitted {
				server.Raise(errTransferBalanceOwnershipBusy)
			}
		}
	}
	lockedBalanceIds := []server.Id{}
	rows, err := tx.Query(ctx, `SELECT balance_id FROM transfer_balance WHERE balance_id=ANY($1) ORDER BY balance_id FOR UPDATE`, balanceIds)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			if pending != nil {
				var balanceId server.Id
				server.Raise(rows.Scan(&balanceId))
				lockedBalanceIds = append(lockedBalanceIds, balanceId)
			}
		}
	})
	if pending != nil {
		pending.lock(lockedBalanceIds)
	}
	positive, redisReservations := lockSettlementReservations(ctx, tx, contractId, balanceIds)
	// Read under the grant and reservation locks, as settlement does, so the
	// cached snapshots can follow this close's two revision advances.
	reservationSnapshots := readDeadlineNetEscrowSnapshots(ctx, tx, positive)
	server.RaisePgResult(tx.Exec(ctx, deadlineEscrowRowsJitSql))
	escrows := readDeadlineEscrowRowsInTx(ctx, tx, contractId)
	if deadlineEscrowRowLimit < len(escrows) {
		server.Raise(fmt.Errorf("deadline escrow rows exceed their bound"))
	}
	if pending == nil {
		// A close alone reads each grant's room here; an owner turn counts it
		// from the balance when a decision needs it (deadlineTurnPending).
		readDeadlineEscrowRoomsInTx(ctx, tx, escrows)
	}
	fundedUsage := result.Requested
	if len(escrows) == 0 && owner.participants.payerNetworkId == nil {
		fundedUsage = 0
	}
	var payouts map[server.Id]sweepPayout
	if pending == nil {
		payouts = deadlineEscrowPayouts(fundedUsage, escrows, originNetworkId, len(participants) > 0, &result.Adjustments)
	} else {
		payouts = deadlineEscrowPayoutsOf(fundedUsage, escrows, originNetworkId, len(participants) > 0, &result.Adjustments,
			func(escrow *contractDeadlineEscrow, need ByteCount) ByteCount {
				return pending.count(ctx, tx, escrow, need)
			})
	}
	participantPayouts := allocateContractParticipantPayouts(participants, originNetworkId, payouts)
	usageParticipants, _, usageErr := contractParticipantsFromOwnerInTx(ctx, tx, contractId, owner.participants, owner.usageOriginIsSource)
	if usageErr != nil {
		usageParticipants = nil
	}
	usage := deadlineUsageSnapshot(owner, usageParticipants, &result.Adjustments)
	// Retirement clears the dispute only with its best funded settlement.
	// Retirement (dispute, usage_unverified, expiration_time) is written by
	// the outcome claim itself, so the close writes one contract row version.
	claimed, err := claimContractOutcomeWithUsageValueInTx(ctx, tx, contractId, result.Outcome, usage, true, &deadline)
	server.Raise(err)
	if !claimed {
		server.Raise(fmt.Errorf("deadline reconciliation did not close locked contract"))
	}
	// The outcome released each positive reservation and advanced its revision.
	publishSettlementNetEscrowSnapshots(ctx, tx, reservationSnapshots, positive, true)
	redisDebits := make(map[server.Id]bool, len(escrows))
	for _, escrow := range escrows {
		redisDebits[escrow.balanceId] = escrow.redisReserved
	}
	journaledBalanceIds := []server.Id{}
	for _, balanceId := range balanceIds {
		payout, exists := payouts[balanceId]
		if !exists {
			continue
		}
		if redisDebits[balanceId] {
			if payout.payoutByteCount > 0 || payout.escrowBalanceByteCount > 0 {
				// Preserve the existing native reservation until the batched
				// debit commits. The unique journal and terminal outcome share
				// this commit; losing any post cannot lose or repeat the charge.
				// A zero charge on a held reservation is journaled too: as for
				// a zero-use ordinary settlement, the debit worker's release of
				// its row frees the reservation if the post is lost.
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal
					(contract_id,balance_id,debit_byte_count,shard) VALUES($1,$2,$3,$4)`,
					contractId, balanceId, payout.payoutByteCount, transferDebitShard(balanceId)))
				if pending != nil {
					pending.journaled(balanceId, payout.payoutByteCount)
				}
				journaledBalanceIds = append(journaledBalanceIds, balanceId)
				result.Charged += payout.payoutByteCount
			}
		} else if payout.payoutByteCount > 0 {
			// Legacy admission subtracts live escrow, not pending journals.
			// Keep its existing atomic debit before releasing that escrow.
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET balance_byte_count=balance_byte_count-$2 WHERE balance_id=$1`, balanceId, payout.payoutByteCount))
			result.Charged += payout.payoutByteCount
		}
	}
	if 0 < len(journaledBalanceIds) {
		// After the commit, a backed-off flush chain of these partitions is
		// kicked; an active one is not touched.
		posts = append(posts, transferDebitWakePost(ctx, journaledBalanceIds))
	}
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		queueEscrowSettlementUpdates(batch, contractId, deadline, payouts)
		for key, payout := range participantPayouts {
			batch.Queue(participantSweepInsertSQL, contractId, key.balanceId, key.networkId,
				payout.payoutByteCount, payout.payout, payout.providerPayouts)
		}
	})
	// Exact earnings are the sweeps above; no lifetime provider totals are
	// queued (BILLING-SPLIT.md).
	// The settled flag advanced each positive reservation with a payout again.
	publishSettlementNetEscrowSnapshots(ctx, tx, reservationSnapshots, deadlineMetadataReservations(positive, payouts), false)
	// The refresh publishes the mirror from a carried snapshot. A missing or
	// dropped one leaves its balance to the refresh census; a bad optional
	// snapshot must not block financial reconciliation.
	if len(positive) > 0 {
		posts = append(posts, deadlineNetEscrowRefreshPost(ctx, settlementReservationIds(positive)))
	}
	if len(redisReservations) > 0 {
		posts = append(posts, func() any { ReconcileRedisContractReservation(ctx, contractId); return nil })
	}
	_, clockBytes := deadlineReportAmounts(owner.reports, result.Outcome, nil)
	if clockBytes = contractCountedByteCount(owner.capacity, clockBytes); clockBytes > 0 {
		posts = append(posts, legacySettlementClockPost(ctx, clockBytes))
	}
	if result.Charged > 0 {
		if payerId, _, _, err := contractOrigin(contractId, owner.participants, nil); err == nil {
			posts = append(posts, func() any { RecordClientDataUsage(ctx, payerId, result.Charged, deadline); return nil })
		}
	}
	posts = append(posts, legacySettlementStreamPost(ctx, contractId))
	return
}

// Match ordinary averaging and one-sided expiry billing. Invalid reports grant
// no authority; adjudication never invents its missing selected side. clock is
// the receiver's report, or the sender's when it is billed alone; its caller
// counts at most the contract's size (contract_counted_byte_count.go).
func deadlineReportAmounts(reports []contractSettlementReport, outcome ContractOutcome, adjustments *[]string) (used, clock ByteCount) {
	counts := map[ContractParty]ByteCount{}
	for _, report := range reports {
		if report.byteCount < 0 || (report.party != ContractPartySource && report.party != ContractPartyDestination) {
			if adjustments != nil {
				*adjustments = append(*adjustments, "invalid_report")
			}
			continue
		}
		counts[report.party] = report.byteCount
	}
	source, sourceOk := counts[ContractPartySource]
	destination, destinationOk := counts[ContractPartyDestination]
	clock = destination
	switch outcome {
	case ContractOutcomeDisputeResolvedToSource:
		used = source
	case ContractOutcomeDisputeResolvedToDestination:
		used = destination
	default:
		switch {
		case sourceOk && destinationOk:
			used, _ = meanContractByteCount(source, destination)
		case sourceOk:
			used, clock = source, source
		case destinationOk:
			used = destination
		}
	}
	return
}

// Spend only this reservation and the remaining grant, after accepted journals.
// Missing or invalid grants pay zero. Prior consumption is never repeated.
func deadlineEscrowPayouts(used ByteCount, escrows []contractDeadlineEscrow, payerId server.Id, validParticipants bool, adjustments *[]string) map[server.Id]sweepPayout {
	return deadlineEscrowPayoutsOf(used, escrows, payerId, validParticipants, adjustments, nil)
}

// bound, when set, bounds a valid escrow's positive need by its grant's room
// in place of the read available (deadlineTurnPending.count); it is not asked
// when the room cannot matter.
func deadlineEscrowPayoutsOf(used ByteCount, escrows []contractDeadlineEscrow, payerId server.Id, validParticipants bool, adjustments *[]string,
	bound func(escrow *contractDeadlineEscrow, need ByteCount) ByteCount) map[server.Id]sweepPayout {
	payouts := map[server.Id]sweepPayout{}
	remaining := used
	var totalRevenue NanoCents
	// Account for prior consumption across the complete set before allocating
	// any new debit; an older untouched grant can precede an already paid one.
	for _, escrow := range escrows {
		if escrow.settled || escrow.journal != nil {
			prior := escrow.priorPayout
			if escrow.journal != nil {
				prior = escrow.journal
			}
			if prior != nil {
				remaining -= min(remaining, max(0, *prior))
			}
			*adjustments = append(*adjustments, "retained_prior_consumption")
		}
	}
	for index := range escrows {
		escrow := escrows[index]
		if escrow.settled || escrow.journal != nil {
			continue
		}
		valid := escrow.networkId != nil && *escrow.networkId == payerId && escrow.start > 0 && escrow.revenue >= 0 && validParticipants
		var count ByteCount
		if !valid {
			*adjustments = append(*adjustments, "unfunded_or_invalid_escrow")
		} else if need := min(remaining, max(0, escrow.amount)); bound == nil {
			count = min(need, max(0, escrow.available))
		} else if 0 < need {
			count = bound(&escrows[index], need)
		}
		var revenue NanoCents
		if count > 0 {
			value := math.Round(ProviderRevenueShare * float64(escrow.revenue) * float64(count) / float64(escrow.start))
			if value < 0 || math.IsInf(value, 0) || value >= float64(math.MaxInt64-totalRevenue) {
				count = 0
				*adjustments = append(*adjustments, "invalid_escrow_valuation")
			} else {
				revenue = NanoCents(value)
			}
		}
		remaining -= count
		totalRevenue += revenue
		payouts[escrow.balanceId] = sweepPayout{escrowBalanceByteCount: escrow.amount, payoutByteCount: count,
			returnByteCount: max(0, escrow.amount) - count, payout: revenue}
	}
	if remaining > 0 {
		*adjustments = append(*adjustments, "funding_shortfall")
	}
	return payouts
}

// Preserve immutable proof exactly. New credit requires both original reports
// and sound identities; billing fallback never authenticates a missing peer.
func deadlineUsageSnapshot(owner *contractSettlementOwner, participants []ContractParticipant, adjustments *[]string) any {
	if len(owner.retained) > 0 {
		if _, err := decodeContractUsageSnapshot(owner.retained); err != nil {
			*adjustments = append(*adjustments, "invalid_retained_usage")
		}
		return json.RawMessage(owner.retained)
	}
	snapshot := &contractUsageSnapshot{Version: 1, Providers: []contractProviderUsage{}, ExcludedReason: "expired_unconfirmed"}
	if owner.unverified || owner.usageOriginIsSource == nil {
		return snapshot
	}
	proof := &contractUsageExpiry{Capacity: owner.capacity, Reports: map[ContractParty]contractUsageClose{}}
	for _, report := range owner.reports {
		proof.Reports[report.party] = contractUsageClose{ByteCount: report.byteCount, Checkpoint: report.checkpoint}
	}
	count, err := contractExpiryCompletedUsage(proof)
	if err != nil {
		*adjustments = append(*adjustments, "invalid_usage_reports")
		return snapshot
	}
	if len(proof.Reports) < 2 {
		snapshot.Expiry = proof
		return snapshot
	}
	verified, err := newContractUsageSnapshot(count, participants)
	if err != nil {
		*adjustments = append(*adjustments, "invalid_usage_participants")
		return snapshot
	}
	verified.Expiry = proof
	return verified
}

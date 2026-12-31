// A contract's settlement sends the statements it always sent, with the same
// arguments, in the same order and in the same transaction, but in fewer round
// trips: statements that do not need an earlier answer go out together in one
// batch. PostgreSQL runs a batch's statements one after another, each with its
// own read-committed snapshot, so a batch is one timing the sequential
// statements could always have had. A statement whose sending depends on an
// earlier answer still waits for that answer.
package model

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server"
)

// A private test seam: a test may settle with another implementation of
// settleEscrowWithOptionsInTx, such as the one statement at a time form it
// keeps to compare with. Production contexts carry none.
type contractSettlementTestKey struct{}

type contractSettlementFunc func(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, inlineFinancial bool, wakeDebitFlush bool) ([]func() any, bool, error)

// The settlement's first round trip (readSettlementHeadInTx).
type settlementHead struct {
	// the contract has its outcome already
	closed     bool
	asyncDebit bool
	hasEscrow  bool
	// a native close's escrow balances, in balance id order
	balanceIds []server.Id
	// the settlement owner's rows and error, as readContractSettlementRowsInTx
	// returns them; a legacy close reads them again
	owner    *contractSettlementOwner
	ownerErr error
}

// The contract lock, the reservation mode, a native close's escrow balances
// and the settlement owner's rows (the contract row, locked again, and the
// parties' closes) in one round trip. A native close reads these one after
// another with nothing in between.
//
// A legacy close, and a contract without escrow, which reads the same way,
// takes its grant ownership and balance locks after the mode read, and only
// then reads its owner. Its balance and owner reads here are plain reads, and
// the owner's lock is the contract lock the transaction already holds, so
// they change no lock; the settlement reads its owner again after the balance
// locks and uses that. A report's settlement never comes here without escrow,
// and no production contract is legacy: every public admission reserves in
// Redis (subscription_redis_admission.go).
//
// The lock, mode and balance statements raise their errors, as they did one
// at a time; the owner's error is returned as readContractSettlementRowsInTx
// returns it.
func readSettlementHeadInTx(ctx context.Context, tx server.PgTx, contractId server.Id) settlementHead {
	head := settlementHead{balanceIds: []server.Id{}, owner: &contractSettlementOwner{}}
	// the head statements read in full: an error before all three belongs
	// to them, a later one to the owner's statements
	done := 0
	batch := &pgx.Batch{}
	// a contract that is gone has no row here; the owner's read reports it
	batch.Queue(renderContractIdDays(settleEscrowContractLockSql, contractId), contractId).Query(func(rows pgx.Rows) error {
		if rows.Next() {
			if err := rows.Scan(&head.closed); err != nil {
				return err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		done++
		return nil
	})
	batch.Queue(renderContractIdDays(settleEscrowModeSql, contractId), contractId).QueryRow(func(row pgx.Row) error {
		if err := row.Scan(&head.asyncDebit, &head.hasEscrow); err != nil {
			return err
		}
		done++
		return nil
	})
	batch.Queue(renderContractIdDays(settleEscrowBalanceIdsSql, contractId), contractId).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var balanceId server.Id
			if err := rows.Scan(&balanceId); err != nil {
				return err
			}
			head.balanceIds = append(head.balanceIds, balanceId)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		done++
		return nil
	})
	queueContractSettlementRows(batch, contractId, head.owner)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		if done < 3 {
			server.Raise(err)
		}
		head.owner, head.ownerErr = nil, fmt.Errorf("read contract settlement owner: %w", err)
	}
	return head
}

// The settlement's second round trip (readSettlementRowsInTx).
type settlementRows struct {
	// the rows contractParticipantsFromOwnerInTx reads for the payout
	payoutRetained []ContractParticipant
	// lockSettlementReservations' answer
	positive    map[server.Id]ByteCount
	approximate []server.Id
	escrows     []contractSettlementEscrow
	// whether the usage participants were read, and their rows
	usageRead     bool
	usageRetained []ContractParticipant
}

// The payout participants, the reservation lock and the escrow read in one
// round trip, followed, when readUsage is set, by the usage participants: the
// statements of contractParticipantsFromOwnerInTx, lockSettlementReservations,
// the settlement's escrow read and contractParticipantsFromOwnerInTx again,
// in that order. Each raised its error, and so does the batch.
//
// Two refusals the sequential settlement made between these statements now
// come after all of them; each still refuses with the same error and writes
// nothing. When the participants refuse the contract, it stopped before the
// reservation lock. The origin check that can refuse it needs no row and the
// caller makes it first; what remains is a retained provider with two
// networks, a data error, whose settlement now also takes the lock and makes
// the reads below. When the payout split refuses it (the reported use is more
// than its escrow), it stopped before the usage participants, which a native
// close has now read, plainly, for nothing.
func readSettlementRowsInTx(ctx context.Context, tx server.PgTx, contractId server.Id, owner contractParticipantOwner, balanceIds []server.Id, readUsage bool) settlementRows {
	rows := settlementRows{
		payoutRetained: []ContractParticipant{},
		positive:       map[server.Id]ByteCount{},
		escrows:        []contractSettlementEscrow{},
		usageRead:      readUsage,
	}
	batch := &pgx.Batch{}
	queueContractParticipantRows(batch, contractId, owner, &rows.payoutRetained)
	allowed := make(map[server.Id]bool, len(balanceIds))
	for _, id := range balanceIds {
		allowed[id] = true
	}
	batch.Queue(renderContractIdDays(settlementReservationRowsSQL, contractId), contractId).Query(func(result pgx.Rows) error {
		for result.Next() {
			var id server.Id
			var amount ByteCount
			var settled, redisReserved bool
			if err := result.Scan(&id, &amount, &settled, &redisReserved); err != nil {
				return err
			}
			rows.approximate = addSettlementReservation(allowed, rows.positive, rows.approximate, id, amount, settled, redisReserved)
		}
		return result.Err()
	})
	batch.Queue(renderContractIdDays(settlementEscrowReadSql, contractId), contractId).Query(func(result pgx.Rows) error {
		for result.Next() {
			var escrow contractSettlementEscrow
			if err := result.Scan(&escrow.balanceId, &escrow.amount, &escrow.start, &escrow.revenue); err != nil {
				return err
			}
			rows.escrows = append(rows.escrows, escrow)
		}
		return result.Err()
	})
	if readUsage {
		rows.usageRetained = []ContractParticipant{}
		queueContractParticipantRows(batch, contractId, owner, &rows.usageRetained)
	}
	server.Raise(tx.SendBatch(ctx, batch).Close())
	return rows
}

// Queues contractParticipantsFromOwnerInTx's reads, in its order, appending
// their rows to retained.
func queueContractParticipantRows(batch *pgx.Batch, contractId server.Id, owner contractParticipantOwner, retained *[]ContractParticipant) {
	read := func(query string) {
		batch.Queue(renderContractIdDays(query, contractId), contractId).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var participant ContractParticipant
				if err := rows.Scan(&participant.ClientId, &participant.NetworkId); err != nil {
					return err
				}
				*retained = append(*retained, participant)
			}
			return rows.Err()
		})
	}
	if owner.streamId != nil {
		read(contractParticipantStreamSql)
	}
	read(contractParticipantExtenderSql)
}

// What a native close's writes after its outcome are made from.
type nativeSettlementOutcome struct {
	contractId              server.Id
	outcome                 ContractOutcome
	usage                   *contractUsageSnapshot
	participants            contractParticipantOwner
	hasEscrow               bool
	usedTransferByteCount   ByteCount
	clockTransferByteCount  ByteCount
	balanceIds              []server.Id
	sweepPayouts            map[server.Id]sweepPayout
	participantSweepPayouts map[participantSweepKey]*participantSweepPayout
	wakeDebitFlush          bool
}

// A native close's outcome and the writes that follow it: the outcome claim,
// then in one round trip the removal of its scheduled close, its debit journal
// and its participants' payouts. These are the statements and posts of
// settleEscrowWithOptionsInTx's native branch, in its order. The writes after
// the claim are sent only once the claim answered that it closed the contract.
//
// With a provider work source the claim's work after its write reads and
// signs the outcome's evidence, so the claim keeps its own statements and only
// the journal and payouts share a round trip.
//
// A zero-usage contract is then deleted with its rows, last
// (deleteZeroUsageContractInTx).
func claimNativeSettlementOutcomeInTx(ctx context.Context, tx server.PgTx, settlement nativeSettlementOutcome) (posts []func() any, closed bool, returnErr error) {
	contractId := settlement.contractId
	// claimContractOutcomeWithUsageValueInTx pins the source the same way
	claimCtx := providerWorkSessionContext(ctx)
	removeScheduledClose := providerWorkSessionSourceFromContext(claimCtx) == nil
	var sourceId, destinationId server.Id
	if removeScheduledClose {
		var claimed bool
		claimed, _, sourceId, destinationId, returnErr = claimContractOutcomeRowInTx(claimCtx, tx, contractId, settlement.outcome, settlement.usage, nil)
		if returnErr != nil || !claimed {
			return nil, false, returnErr
		}
		server.AddTxCommitCount(tx, &contractClosedCounter, 1)
	} else {
		closed, returnErr = claimContractOutcomeWithUsageInTx(claimCtx, tx, contractId, settlement.outcome, settlement.usage)
		if returnErr != nil || !closed {
			return nil, false, returnErr
		}
	}

	batch := &pgx.Batch{}
	// the writes read in full: the first is the scheduled close's removal when
	// this function sends it
	done := 0
	count := func(pgconn.CommandTag) error {
		done++
		return nil
	}
	if removeScheduledClose {
		// removeScheduledContractClosesInTx's statement and arguments
		batch.Queue(removeScheduledContractClosesSql, scheduledContractCloseKeys([]server.Id{contractId}), server.NowUtc()).Exec(count)
	}
	// Journal insertion and outcome claim share a commit. No provider payout
	// row is used as a proxy for payer consumption or as the replay fence.
	for _, balanceId := range settlement.balanceIds {
		batch.Queue(settlementDebitJournalInsertSql,
			contractId, balanceId, settlement.sweepPayouts[balanceId].payoutByteCount, transferDebitShard(balanceId)).Exec(count)
	}
	// Required earnings commit with the outcome and debit authority. The
	// Redis debit worker cannot reconstruct a lost payout callback; these
	// per-contract rows do not lock a shared payer or provider.
	if 0 < len(settlement.sweepPayouts) {
		nameless := contractUserCuts.get(ctx, tx).SideRecords
		for _, sweep := range contractSweeps(contractId, settlement.participantSweepPayouts, nameless) {
			batch.Queue(participantSweepInsertSQL, contractId, sweep.balanceId, sweep.networkId,
				sweep.payoutByteCount, sweep.payout, sweep.providerPayouts).Exec(count)
		}
	}
	if 0 < len(batch.QueuedQueries) {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			if removeScheduledClose && done == 0 {
				// the claim returned the removal's error
				return nil, false, err
			}
			server.Raise(err)
		}
	}
	if removeScheduledClose {
		contractHoleEventInTx(claimCtx, tx, contractId, sourceId, destinationId, "remove")
	}
	closed = true
	if settlement.usage != nil && settlement.usage.ByteCount == 0 && settlement.usedTransferByteCount == 0 {
		// A zero-usage contract goes with its rows in this transaction, after
		// every write of its close (contract_zero_usage_close.go). Its debit
		// journal rows, all zero, release its reservations.
		deleteZeroUsageContractInTx(ctx, tx, contractId)
	}

	// The outcome claim runs once per contract, so the paying client's billable
	// bytes are metered once (network_client_data_cap_model.go): a redis
	// increment after the commit, for the client billing pays from. A crash
	// before the post under-counts; nothing re-meters a contract.
	if settlement.hasEscrow && 0 < settlement.usedTransferByteCount {
		if payerClientId, _, _, err := contractOrigin(contractId, settlement.participants, nil); err == nil {
			meteredByteCount := settlement.usedTransferByteCount
			posts = append(posts, func() any {
				RecordClientDataUsage(ctx, payerClientId, meteredByteCount, server.NowUtc())
				return nil
			})
		}
	}
	if settlement.wakeDebitFlush && 0 < len(settlement.balanceIds) {
		// After the commit, a backed-off flush chain of these partitions
		// is kicked; an active one is not touched.
		posts = append(posts, transferDebitWakePost(ctx, settlement.balanceIds))
	}
	if 0 < settlement.clockTransferByteCount {
		posts = append(posts, legacySettlementClockPost(ctx, settlement.clockTransferByteCount))
	}
	return posts, closed, nil
}

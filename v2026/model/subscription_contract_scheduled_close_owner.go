// Scheduled closes that share one financial owner retire in two owned turns.
// The first admits the primary contract's owner without waiting, closes it and
// reads the owner's due siblings inside the same transaction; a held owner is
// refused before any read or write. The second admits the owner again and
// closes the siblings together. Each member runs the
// ordinary locked deadline reconciliation. A failed sibling batch rolls back and
// each sibling is retried alone, so one bad contract cannot hold the rest.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Bounds the contracts closed per owner turn pair and the balances of one owner.
const ContractDeadlineOwnerBatchLimit = 64

// Unsettled reservations visited per owner balance when looking for siblings.
const contractDeadlineOwnerCandidateScanLimit = 4 * ContractDeadlineOwnerBatchLimit

// A due scheduled retirement and its authoritative deadline.
type ContractDeadline struct {
	ContractId server.Id
	Deadline   time.Time
}

// An unlocked committed read taken before admission. Missing and terminal are
// final; an open contract is rechecked under its locks before any write.
type ContractDeadlineCustody struct {
	Found      bool
	Outcome    *ContractOutcome
	BalanceIds []server.Id
}

// Selects the due candidates and their authoritative deadlines. It runs inside
// the owned transaction and must only read through the supplied query.
type ContractDeadlineDueFunc func(ctx context.Context, query server.PgCanQuery, contractIds []server.Id) []ContractDeadline

// Busy means the owner was held and nothing was read or written.
type ContractOwnerDeadlineResult struct {
	Reconciliation *ContractDeadlineReconciliation
	Busy           bool
	SiblingsClosed int
}

// Lateral probes keep each contract's estimate exact under the escrow table's
// retained statistics; the bound matches the deadline escrow read.
var contractDeadlineCustodySql = fmt.Sprintf(`SELECT requested.contract_id,contract.contract_id IS NOT NULL,contract.outcome,escrow.balance_id
	FROM unnest($1::uuid[]) AS requested(contract_id)
	LEFT JOIN LATERAL (SELECT contract_id,outcome FROM transfer_contract
		WHERE contract_id=requested.contract_id OFFSET 0) AS contract ON true
	LEFT JOIN LATERAL (SELECT balance_id FROM transfer_escrow
		WHERE contract_id=requested.contract_id ORDER BY balance_id LIMIT %d) AS escrow
		ON contract.contract_id IS NOT NULL AND contract.outcome IS NULL`, deadlineEscrowRowLimit+1)

// Visits the oldest unsettled reservations of each owner balance through the
// partial balance index. Each open candidate also returns its complete balance
// set, so only contracts the owner's keys fully cover are kept.
var contractDeadlineOwnerCandidatesSql = fmt.Sprintf(`SELECT candidate.contract_id,escrow.balance_id
	FROM unnest($1::uuid[]) AS owner(balance_id)
	CROSS JOIN LATERAL (SELECT contract_id FROM transfer_escrow
		WHERE balance_id=owner.balance_id AND settled=false AND contract_id<>$2
		ORDER BY contract_id LIMIT %d) AS candidate
	CROSS JOIN LATERAL (SELECT contract_id FROM transfer_contract
		WHERE contract_id=candidate.contract_id AND outcome IS NULL OFFSET 0) AS open_contract
	CROSS JOIN LATERAL (SELECT balance_id FROM transfer_escrow
		WHERE contract_id=candidate.contract_id ORDER BY balance_id LIMIT %d) AS escrow`,
	contractDeadlineOwnerCandidateScanLimit, ContractDeadlineOwnerBatchLimit+1)

// Reads the committed state and escrow balances of each requested contract
// without a transaction or lock. Absent ids are returned as not found.
func ReadContractDeadlineCustody(ctx context.Context, contractIds []server.Id) (custody map[server.Id]*ContractDeadlineCustody, returnErr error) {
	custody = make(map[server.Id]*ContractDeadlineCustody, len(contractIds))
	if len(contractIds) == 0 {
		return
	}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, contractDeadlineCustodySql, contractIds)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var contractId server.Id
					var found bool
					var outcome *ContractOutcome
					var balanceId *server.Id
					server.Raise(rows.Scan(&contractId, &found, &outcome, &balanceId))
					state := custody[contractId]
					if state == nil {
						state = &ContractDeadlineCustody{Found: found, Outcome: outcome}
						custody[contractId] = state
					}
					if balanceId != nil {
						state.BalanceIds = append(state.BalanceIds, *balanceId)
					}
				}
			})
		}, server.OptNoRetry())
	}, func(err error) { custody, returnErr = nil, err })
	for _, state := range custody {
		slices.SortFunc(state.BalanceIds, server.Id.Cmp)
		state.BalanceIds = slices.Compact(state.BalanceIds)
	}
	return
}

// Closes the due primary contract under its owner balances without waiting
// for admission. While that owner is admitted, due reads the owner's queued
// siblings; a second owned turn then closes up to one batch of them. A held
// owner is busy for the primary; for the siblings it only ends the batch.
func ReconcileContractOwnerAtDeadline(ctx context.Context, balanceIds []server.Id, primary ContractDeadline, due ContractDeadlineDueFunc) (*ContractOwnerDeadlineResult, error) {
	if err := validateContractDeadlineOwner(balanceIds, []ContractDeadline{primary}); err != nil {
		return nil, err
	}
	discover := func(tx server.PgTx) []ContractDeadline {
		if due == nil || ContractDeadlineOwnerBatchLimit < len(balanceIds) {
			return nil
		}
		return readContractDeadlineOwnerSiblingsInTx(ctx, tx, balanceIds, primary.ContractId, due)
	}
	// Both turns share the coalesced projections, refreshed once at the end.
	postCtx, finishPosts := withContractDeadlineOwnerPosts(ctx)
	defer finishPosts()
	results, siblings, busy, _, err := reconcileContractOwnerBatchAtDeadline(ctx, postCtx, balanceIds, []ContractDeadline{primary}, discover)
	if err != nil {
		return nil, err
	}
	if busy {
		return &ContractOwnerDeadlineResult{Busy: true}, nil
	}
	result := &ContractOwnerDeadlineResult{Reconciliation: results[primary.ContractId]}
	if len(siblings) == 0 {
		return result, nil
	}
	newlyClosed := func(closed *ContractDeadlineReconciliation) bool {
		return closed != nil && !closed.AlreadyClosed && !closed.Missing
	}
	results, _, busy, entered, err := reconcileContractOwnerBatchAtDeadline(ctx, postCtx, balanceIds, siblings, nil)
	switch {
	case err == nil && !busy:
		for _, sibling := range siblings {
			if newlyClosed(results[sibling.ContractId]) {
				result.SiblingsClosed++
			}
		}
	case err != nil && entered:
		// A failed shared transaction retries each sibling in its own turn.
		for _, sibling := range siblings {
			results, _, busy, _, err := reconcileContractOwnerBatchAtDeadline(ctx, postCtx, balanceIds, []ContractDeadline{sibling}, nil)
			if busy {
				break
			}
			if err == nil && newlyClosed(results[sibling.ContractId]) {
				result.SiblingsClosed++
			}
		}
	}
	// A held owner or a failed admission leaves siblings to their own closes.
	return result, nil
}

// Closes known due members of one owner together in one owned turn, without
// waiting for admission or reading siblings. Busy means the owner was held and
// nothing was read or written. A failed turn acknowledged no member. Entered
// reports whether it began its members: then a member failed and the caller
// can close each one alone, which finds closed any member a commit with a
// lost reply did retire. A failure before that is the route's or the
// admission's, which each member alone would meet again, as the deadline pass
// does not retry siblings then. Otherwise every member has a result.
func reconcileContractOwnerMembersAtDeadline(ctx context.Context, balanceIds []server.Id, members []ContractDeadline) (results map[server.Id]*ContractDeadlineReconciliation, busy bool, entered bool, returnErr error) {
	if err := validateContractDeadlineOwner(balanceIds, members); err != nil {
		return nil, false, false, err
	}
	postCtx, finishPosts := withContractDeadlineOwnerPosts(ctx)
	defer finishPosts()
	results, _, busy, entered, returnErr = reconcileContractOwnerBatchAtDeadline(ctx, postCtx, balanceIds, members, nil)
	return
}

// The turns of one owner share the coalesced projections. The returned finish
// refreshes each recorded balance once and drains the legacy posts; it runs
// after the owner's last turn.
func withContractDeadlineOwnerPosts(ctx context.Context) (context.Context, func()) {
	postCtx, finishLegacyPosts := withLegacySettlementPostBatch(ctx)
	refresh := &deadlineNetEscrowRefreshBatch{balanceIdSet: map[server.Id]bool{}}
	postCtx = context.WithValue(postCtx, deadlineNetEscrowRefreshBatchKey{}, refresh)
	return postCtx, func() {
		refresh.finish(ctx)
		finishLegacyPosts()
	}
}

// Rejects empty, oversized, duplicate or zero identities before any admission.
func validateContractDeadlineOwner(balanceIds []server.Id, members []ContractDeadline) error {
	if len(balanceIds) == 0 || deadlineEscrowRowLimit < len(balanceIds) || len(members) == 0 || ContractDeadlineOwnerBatchLimit < len(members) {
		return errors.New("invalid scheduled contract owner batch")
	}
	seen := make(map[server.Id]bool, len(balanceIds)+len(members))
	for _, balanceId := range balanceIds {
		if balanceId == (server.Id{}) || seen[balanceId] {
			return errors.New("invalid scheduled contract owner balance")
		}
		seen[balanceId] = true
	}
	clear(seen)
	for _, member := range members {
		if member.ContractId == (server.Id{}) || member.Deadline.IsZero() || seen[member.ContractId] {
			return errors.New("invalid scheduled contract close")
		}
		seen[member.ContractId] = true
	}
	return nil
}

// Open candidates on the owner balances that the owner's keys fully cover,
// filtered by their own due authority and bounded to one sibling batch.
func readContractDeadlineOwnerSiblingsInTx(ctx context.Context, tx server.PgTx, balanceIds []server.Id, primaryId server.Id, due ContractDeadlineDueFunc) []ContractDeadline {
	owned := make(map[server.Id]bool, len(balanceIds))
	for _, balanceId := range balanceIds {
		owned[balanceId] = true
	}
	candidateBalanceIds := map[server.Id][]server.Id{}
	rows, err := tx.Query(ctx, contractDeadlineOwnerCandidatesSql, balanceIds, primaryId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var candidateId, balanceId server.Id
			server.Raise(rows.Scan(&candidateId, &balanceId))
			if !slices.Contains(candidateBalanceIds[candidateId], balanceId) {
				candidateBalanceIds[candidateId] = append(candidateBalanceIds[candidateId], balanceId)
			}
		}
	})
	candidateIds := []server.Id{}
	for candidateId, candidateBalances := range candidateBalanceIds {
		covered := len(candidateBalances) <= ContractDeadlineOwnerBatchLimit
		for _, balanceId := range candidateBalances {
			covered = covered && owned[balanceId]
		}
		if covered {
			candidateIds = append(candidateIds, candidateId)
		}
	}
	if len(candidateIds) == 0 {
		return nil
	}
	slices.SortFunc(candidateIds, server.Id.Cmp)
	candidates := make(map[server.Id]bool, len(candidateIds))
	for _, candidateId := range candidateIds {
		candidates[candidateId] = true
	}
	siblings := []ContractDeadline{}
	for _, sibling := range due(ctx, tx, candidateIds) {
		if candidates[sibling.ContractId] && !sibling.Deadline.IsZero() {
			siblings = append(siblings, sibling)
			delete(candidates, sibling.ContractId)
		}
	}
	slices.SortFunc(siblings, func(a, b ContractDeadline) int { return a.ContractId.Cmp(b.ContractId) })
	return siblings[:min(len(siblings), ContractDeadlineOwnerBatchLimit-1)]
}

// One owned transaction for the complete member set. Entered reports whether
// the business callback began, which separates an admission or route failure
// from a failed member. Discovery reads precede every row lock. Member posts
// run only after an acknowledged commit; postCtx carries their coalescers.
// The members share one read of each grant's pending journal sum
// (deadlineTurnPending); a check before commit fails the turn when a
// settlement outside the owner changed that sum enough to matter.
//
// Once the transaction commits, the turn, still the owner of its grants and
// holding no row, flushes a bounded part of the debit journal of each grant
// it journaled on (flushTransferDebitsInOwnerTurn), its own debits and the
// grant's older pending ones, before it releases the owner. The flush's own
// visit of a grant waits for its owner for at most OwnerWait; behind a paid
// grant's turns, each longer than that and back to back, it got the owner
// twice in seven minutes (2026-12-16), and the pending debits it could not
// apply slowed the turns' journal reads further. The flush's batches after
// commit cannot fail the turn: its members are closed and their posts run.
func reconcileContractOwnerBatchAtDeadline(ctx context.Context, postCtx context.Context, balanceIds []server.Id, members []ContractDeadline, discover func(server.PgTx) []ContractDeadline) (results map[server.Id]*ContractDeadlineReconciliation, discovered []ContractDeadline, busy bool, entered bool, returnErr error) {
	// The owner's grants are the whole key set: a member close publishes no
	// provider totals (BILLING-SPLIT.md).
	keys := transferBalanceOwnershipKeys(balanceIds)
	contractIds := make([]server.Id, 0, len(members))
	for _, member := range members {
		contractIds = append(contractIds, member.ContractId)
	}
	options := contractDeadlineOwnerTurnTxOptions(ctx, contractIds)
	var posts []server.PostFunction
	server.HandleError(func() {
		admitted := server.TryOwnedRun(ctx, keys, func(run *server.PgOwnedRun) {
			var journaledBalanceIds []server.Id
			run.Tx(ctx, func(tx server.PgTx) {
				entered = true
				results, discovered, posts = map[server.Id]*ContractDeadlineReconciliation{}, nil, nil
				pending := newDeadlineTurnPending()
				if discover != nil {
					discovered = discover(tx)
				}
				found := map[server.Id]bool{}
				outcomes := map[server.Id]*ContractOutcome{}
				// Committed terminal state is final, so these members need no lock.
				rows, err := tx.Query(ctx, `SELECT contract_id,outcome FROM transfer_contract WHERE contract_id=ANY($1)`, contractIds)
				server.WithPgResult(rows, err, func() {
					for rows.Next() {
						var contractId server.Id
						var outcome *ContractOutcome
						server.Raise(rows.Scan(&contractId, &outcome))
						found[contractId], outcomes[contractId] = true, outcome
					}
				})
				for _, member := range members {
					contractId := member.ContractId
					switch {
					case !found[contractId]:
						results[contractId] = &ContractDeadlineReconciliation{ContractId: contractId, Missing: true}
					case outcomes[contractId] != nil:
						results[contractId] = &ContractDeadlineReconciliation{ContractId: contractId, Outcome: *outcomes[contractId], AlreadyClosed: true}
					default:
						result, memberPosts := reconcileContractAtDeadlineWithOwnershipInTx(postCtx, tx, contractId, member.Deadline, true, pending)
						results[contractId] = result
						posts = append(posts, memberPosts...)
					}
				}
				pending.check(ctx, tx)
				journaledBalanceIds = pending.journaledBalanceIds()
			}, options...)
			// The members committed: a failed batch of the flush leaves its
			// journal rows to the next batch, and does not fail the turn.
			server.HandleError(func() {
				_, _, _ = flushTransferDebitsInOwnerTurn(ctx, run, journaledBalanceIds)
			})
		}, options...)
		if !admitted {
			results, busy = nil, true
			return
		}
		for offset := 0; offset < len(posts); offset += 8 {
			server.RunPosts(ctx, posts[offset:min(offset+8, len(posts))]...)
		}
	}, func(err error) { results, discovered, returnErr = nil, nil, err })
	return
}

// A private test seam: each owned turn of a deadline close reports its
// ownership events with the contracts it closes. The turn's keys are its
// grants alone, so they no longer name its members, as the per-contract
// provider totals keys did before 2026-11-11 (BILLING-SPLIT.md). Production
// contexts carry none.
type contractDeadlineOwnerTurnObservationKey struct{}

// Testing_WithContractDeadlineOwnerTurnObservation observes every owned turn
// of a deadline close: each ownership event with the turn's member contracts.
// It replaces the context's server.Testing_WithPgOwnershipObservation for
// those turns.
func Testing_WithContractDeadlineOwnerTurnObservation(ctx context.Context, observe func(members []server.Id, event server.PgOwnershipEvent)) context.Context {
	return context.WithValue(ctx, contractDeadlineOwnerTurnObservationKey{}, observe)
}

// The options of a deadline close's owned turn: read committed, no retry,
// and the test seam's observation when the context carries one.
func contractDeadlineOwnerTurnTxOptions(ctx context.Context, members []server.Id) []any {
	options := []any{server.TxReadCommitted, server.OptNoRetry()}
	if observe, ok := ctx.Value(contractDeadlineOwnerTurnObservationKey{}).(func([]server.Id, server.PgOwnershipEvent)); ok {
		members = slices.Clone(members)
		options = append(options, &server.PgOwnershipObservation{Observe: func(event server.PgOwnershipEvent) { observe(members, event) }})
	}
	return options
}

// Every member of one owner batch refreshes the same balance mirrors. Collect
// them during the posts and refresh each balance once from committed state.
type deadlineNetEscrowRefreshBatch struct {
	stateLock    sync.Mutex
	balanceIdSet map[server.Id]bool
}

type deadlineNetEscrowRefreshBatchKey struct{}

// Records one member's mirrors; concurrent posts share the batch.
func (self *deadlineNetEscrowRefreshBatch) add(balanceIds []server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, balanceId := range balanceIds {
		self.balanceIdSet[balanceId] = true
	}
}

// Refreshes every recorded balance once from committed state.
func (self *deadlineNetEscrowRefreshBatch) finish(ctx context.Context) {
	var balanceIds []server.Id
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for balanceId := range self.balanceIdSet {
			balanceIds = append(balanceIds, balanceId)
		}
		clear(self.balanceIdSet)
	}()
	if len(balanceIds) == 0 {
		return
	}
	slices.SortFunc(balanceIds, server.Id.Cmp)
	server.RunPosts(ctx, func() any { refreshNetEscrow(ctx, balanceIds); return nil })
}

// A single deadline close keeps its direct refresh; a batch member defers it
// to the batch's one refresh after the shared commit.
func deadlineNetEscrowRefreshPost(ctx context.Context, balanceIds []server.Id) server.PostFunction {
	if batch, _ := ctx.Value(deadlineNetEscrowRefreshBatchKey{}).(*deadlineNetEscrowRefreshBatch); batch != nil {
		return func() any { batch.add(balanceIds); return nil }
	}
	return func() any { refreshNetEscrow(ctx, balanceIds); return nil }
}

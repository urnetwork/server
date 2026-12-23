// Cleanup rechecks session ownership while holding each client row lock.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One cleanup transaction deactivates at most sessionCleanupBatchSize clients
// it chose, and the descendants their cascade adds, which the choice keeps to
// at most sessionCleanupCascadeLimit. A large tree is cleaned from its leaves
// across transactions, each committing its progress, so no transaction
// outgrows the maintenance stage's budget. On 12-15 one root with about 1,650
// children was a single transaction that never fit in a second.
const sessionCleanupBatchSize = 16
const sessionCleanupCascadeLimit = 16

// The bound of the write that moves an unfinished operation behind every other
// pending one. It runs after the stage's own budget may be spent.
const sessionOperationDeferTimeout = 500 * time.Millisecond

func CleanupSessionOperation(ctx context.Context, operation session.SessionCleanupOperation) (complete bool, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				// the transaction rolled back: its completion check read true
				// only inside it
				complete = false
				returnErr = err
			} else {
				panic(recovered)
			}
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		complete = cleanupSessionOperationInTx(ctx, tx, operation)
	}, server.TxReadCommitted)
	return
}

// One bounded cleanup transaction's work: the batch it chooses, deactivated,
// and the operation completed when none of its sessions' clients is left
// active. Raises on a failure.
func cleanupSessionOperationInTx(ctx context.Context, tx server.PgTx, operation session.SessionCleanupOperation) (complete bool) {
	// The newest first: a child sorts after its parent
	// (descendantMintClockSkew), so a batch is near the leaves.
	rows, err := tx.Query(ctx, `SELECT client_id FROM network_client WHERE network_id=$1 AND session_id=ANY($2) AND active ORDER BY client_id DESC LIMIT $3`, operation.NetworkId, operation.TargetSessionIds, sessionCleanupBatchSize)
	candidateIds := []server.Id{}
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var id server.Id
			server.Raise(rows.Scan(&id))
			candidateIds = append(candidateIds, id)
		}
	})
	cleanupCtx := withSessionCleanupTargets(withoutSessionFree(ctx), operation.TargetSessionIds)
	batchIds, candidates, err := sessionCleanupFrontierInTx(cleanupCtx, tx, operation.NetworkId, candidateIds)
	server.Raise(err)
	// The predicate is rechecked after waiting for locks. A newer rebind
	// wins. A descendant the frontier chose is the cascade's: bound to a
	// target session or to none.
	predicate := `session_id=ANY($3)`
	if !candidates {
		predicate = `(session_id IS NULL OR session_id=ANY($3))`
	}
	rows, err = tx.Query(ctx, `SELECT client_id FROM network_client WHERE network_id=$1 AND client_id=ANY($2) AND active AND `+predicate+` ORDER BY client_id FOR UPDATE`, operation.NetworkId, batchIds, operation.TargetSessionIds)
	ids := []server.Id{}
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var id server.Id
			server.Raise(rows.Scan(&id))
			ids = append(ids, id)
		}
	})
	// The sessions are revoked: their markers refuse them, and nothing is
	// freed. The cascade spares a descendant an explicit re-auth bound to
	// another session (S2 R3): its credentials carry that session.
	_, err = deactivateLockedNetworkClientsInTx(cleanupCtx, tx, ids, operation.NetworkId)
	server.Raise(err)
	server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code SET remaining_uses=0 WHERE network_id=$1 AND origin_session_id=ANY($2) AND active`, operation.NetworkId, operation.TargetSessionIds))
	server.Raise(tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM network_client WHERE network_id=$1 AND session_id=ANY($2) AND active)`, operation.NetworkId, operation.TargetSessionIds).Scan(&complete))
	if complete {
		server.Raise(session.CompleteSessionOperationInTx(ctx, tx, operation.NetworkId, operation.OperationId))
	}
	return
}

// The clients one cleanup transaction deactivates: the candidates, when the
// cascade from them adds at most sessionCleanupCascadeLimit descendants.
// Otherwise the newest sessionCleanupBatchSize descendants of the generation
// where the cascade passed the limit, and the same choice again from them, so
// the transaction is a bounded piece of the tree, near its leaves. The
// candidates wait for a later transaction, when their cascade fits. Reads
// without a lock, as the cascade under the session cleanup context would walk
// (sessionCleanupDescendantsInTx); the deactivation walks the chosen clients'
// descendants again under their locks. Reports whether the choice is the
// candidates.
func sessionCleanupFrontierInTx(ctx context.Context, tx server.PgTx, networkId server.Id, candidateIds []server.Id) (batchIds []server.Id, candidates bool, returnErr error) {
	batchIds = candidateIds
	candidates = true
	// each choice is a generation below the one before, so the tree's depth
	// bounds the choices
	for range session.ClientAncestryDepthLimit {
		if len(batchIds) == 0 {
			return
		}
		seenClientIds := map[server.Id]bool{}
		for _, clientId := range batchIds {
			seenClientIds[clientId] = true
		}
		var overflowClientIds []server.Id
		cascadeCount := 0
		parentClientIds := batchIds
		for depth := 0; depth < session.ClientAncestryDepthLimit && 0 < len(parentClientIds); depth += 1 {
			childClientIds, err := readActiveChildClientIdsInTx(ctx, tx, parentClientIds, networkId, nil)
			if err != nil {
				return nil, false, err
			}
			unseenClientIds := []server.Id{}
			for _, clientId := range childClientIds {
				if !seenClientIds[clientId] {
					seenClientIds[clientId] = true
					unseenClientIds = append(unseenClientIds, clientId)
				}
			}
			generationClientIds, err := sessionCleanupDescendantsInTx(ctx, tx, unseenClientIds)
			if err != nil {
				return nil, false, err
			}
			cascadeCount += len(generationClientIds)
			if sessionCleanupCascadeLimit < cascadeCount {
				overflowClientIds = generationClientIds
				break
			}
			parentClientIds = generationClientIds
		}
		if overflowClientIds == nil {
			return
		}
		slices.SortFunc(overflowClientIds, func(a server.Id, b server.Id) int {
			return b.Cmp(a)
		})
		batchIds = overflowClientIds[:min(len(overflowClientIds), sessionCleanupBatchSize)]
		candidates = false
	}
	return
}

// Moves an operation recovery could not finish behind every other pending
// one, with its own bound: the stage's budget may be spent, and an operation
// left first would be first again on the next pass.
func deferSessionOperationPastBudget(ctx context.Context, networkId server.Id, operationId server.Id) error {
	deferCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionOperationDeferTimeout)
	defer cancel()
	return session.DeferSessionOperation(deferCtx, networkId, operationId)
}

// One operation's unfinished cleanup keeps only that operation pending, moved
// behind every other pending one. Later operations still recover; every
// failure is returned.
func RecoverSessionOperations(ctx context.Context, limit int) error {
	operations, err := session.PendingSessionOperations(ctx, limit)
	if err != nil {
		return err
	}
	failures := []error{}
	for _, op := range operations {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		result, err := session.EnforceSessionOperation(ctx, op.NetworkId, op.OperationId)
		if err != nil {
			// An operation that cannot proceed now moves behind every other
			// pending one, so a few stuck at the head never starve the rest of
			// recovery (S2 N1); it is retried in its turn and counted.
			session.ObserveSessionOperationRecoveryFailure()
			if deferErr := deferSessionOperationPastBudget(ctx, op.NetworkId, op.OperationId); deferErr != nil {
				failures = append(failures, fmt.Errorf("session operation %s defer: %w", op.OperationId, deferErr))
			}
			continue
		}
		if result.State != "enforced" {
			continue
		}
		op.TargetSessionIds = result.TargetSessionIds
		// One bounded transaction after another, each committing its progress,
		// for as long as the budget lasts.
		complete := false
		progressed := false
		var cleanupErr error
		for !complete && ctx.Err() == nil {
			complete, cleanupErr = CleanupSessionOperation(ctx, op)
			if cleanupErr != nil {
				break
			}
			progressed = true
		}
		if complete {
			continue
		}
		// Unfinished, by the budget or a failure, the operation moves behind
		// every other pending one, as an enforce failure does. Left first, it
		// would take every later pass's budget again, and no operation behind
		// it would ever run (12-15: one large reset held every sign-out,
		// revoke and reset behind it).
		if !(progressed && ctx.Err() != nil) {
			// the budget ending a cleanup that committed progress is not a failure
			session.ObserveSessionOperationRecoveryFailure()
			if cleanupErr == nil {
				cleanupErr = ctx.Err()
			}
			failures = append(failures, fmt.Errorf("session operation %s cleanup: %w", op.OperationId, cleanupErr))
		}
		if deferErr := deferSessionOperationPastBudget(ctx, op.NetworkId, op.OperationId); deferErr != nil {
			failures = append(failures, fmt.Errorf("session operation %s defer: %w", op.OperationId, deferErr))
		}
	}
	return errors.Join(failures...)
}

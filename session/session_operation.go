// Durable operation identities recover Redis-applied/SQL-uncommitted revocation.
package session

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server"
)

// Every association/code writer takes shared first; revocation/reset takes
// exclusive first. READ COMMITTED after the wait sees the preceding commit.
func LockSessionLifecycle(ctx context.Context, tx server.PgTx, networkId server.Id, exclusive bool) error {
	hash := sha256.Sum256(append([]byte("urnetwork:session-lifecycle:v1:"), networkId[:]...))
	lock := int64(binary.BigEndian.Uint64(hash[:8]))
	query := "SELECT pg_advisory_xact_lock_shared($1)"
	if exclusive {
		query = "SELECT pg_advisory_xact_lock($1)"
	}
	_, err := tx.Exec(ctx, query, lock)
	return err
}

func sessionTx(ctx context.Context, run func(server.PgTx) error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if failure, ok := recovered.(error); ok {
				err = failure
			} else {
				panic(recovered)
			}
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) { server.Raise(run(tx)) }, server.TxReadCommitted)
	return nil
}

type RevokeSessionArgs struct {
	SessionId   server.Id `json:"session_id"`
	OperationId server.Id `json:"operation_id"`
}
type RevokeOtherSessionsArgs struct {
	OperationId server.Id `json:"operation_id"`
	// The session of the caller's own device, where that is another one than the
	// caller's: a desktop app keeps no sign-in on disk, so its device works by the
	// client of an earlier sign-in, and the app asks for a new one for the
	// account's pages (sidecar D-SDK-11, owner decision 1304). It is kept beside
	// the caller's.
	DeviceSessionId *server.Id `json:"device_session_id,omitempty"`
}

type storedSessionOperation struct {
	NetworkId   server.Id
	OperationId server.Id
	Action      string
	Fingerprint string
	Actor       ByJwt
	Epoch       time.Time
	Target      *server.Id
	Keep        *server.Id
	Status      string
	Result      *SessionOperationResult
	Targets     []server.Id
	RetainUntil time.Time
}

func loadSessionOperation(ctx context.Context, query server.PgCanQuery, networkId, operationId server.Id, lock bool) (*storedSessionOperation, error) {
	sql := `SELECT action,fingerprint,actor,credential_epoch,target_session_id,kept_session_id,status,result,target_session_ids,retain_until FROM network_session_operation WHERE network_id=$1 AND operation_id=$2`
	if lock {
		sql += " FOR UPDATE"
	}
	rows, err := query.Query(ctx, sql, networkId, operationId)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	op := &storedSessionOperation{NetworkId: networkId, OperationId: operationId}
	var actor, result, targets []byte
	if err = rows.Scan(&op.Action, &op.Fingerprint, &actor, &op.Epoch, &op.Target, &op.Keep, &op.Status, &result, &targets, &op.RetainUntil); err != nil {
		return nil, err
	}
	if err = json.Unmarshal(actor, &op.Actor); err != nil {
		return nil, err
	}
	if len(result) > 0 {
		if err = json.Unmarshal(result, &op.Result); err != nil {
			return nil, err
		}
	}
	if err = json.Unmarshal(targets, &op.Targets); err != nil {
		return nil, err
	}
	return op, nil
}

// Whether the operation is actor's own sign-out: it ends the one session that actor's credential is of.
func endsOwnSession(actor *ByJwt, action string, target *server.Id) bool {
	return action == "single" && target != nil && actor.SessionId != nil && *target == *actor.SessionId
}

// Preparing is committed before Redis is touched, and retries reserve no quota.
func prepareSessionOperation(clientSession *ClientSession, operationId server.Id, action string, target, keep *server.Id) error {
	if operationId == (server.Id{}) || clientSession == nil || clientSession.ByJwt == nil {
		return sessionError("invalid_request")
	}
	if clientSession.ByJwt.ClientId != nil {
		return sessionError("network_credential_required")
	}
	fingerprintInput, _ := json.Marshal(struct {
		Action       string
		Target, Keep *server.Id
	}{action, target, keep})
	hash := sha256.Sum256(fingerprintInput)
	fingerprint := hex.EncodeToString(hash[:])
	now := server.NowUtc()
	actor, _ := json.Marshal(clientSession.ByJwt)
	return sessionTx(clientSession.Ctx, func(tx server.PgTx) error {
		if err := LockSessionLifecycle(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, true); err != nil {
			return err
		}
		existing, err := loadSessionOperation(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, operationId, true)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.Fingerprint != fingerprint {
				return sessionError("operation_conflict")
			}
			return nil
		}
		if err = ValidateByJwtStateInTx(clientSession.Ctx, tx, clientSession.ByJwt, false); err != nil {
			return err
		}
		var epoch time.Time
		if err = tx.QueryRow(clientSession.Ctx, `SELECT credential_change_time FROM network_user WHERE user_id=$1`, clientSession.ByJwt.UserId).Scan(&epoch); err != nil {
			return err
		}
		limit := 100
		if action == "others" {
			limit = 20
		}
		// a team's people all sign out within its one quota, so a member's own
		// sign-out, which each session has once, counts for nothing there
		reserves := clientSession.ByJwt.MemberId == nil || !endsOwnSession(clientSession.ByJwt, action, target)
		if reserves {
			var count int
			if err = tx.QueryRow(clientSession.Ctx, `SELECT count(*) FROM network_session_operation WHERE network_id=$1 AND action=$2 AND quota_reserved AND create_time>$3`, clientSession.ByJwt.NetworkId, action, now.Add(-24*time.Hour)).Scan(&count); err != nil {
				return err
			}
			if count >= limit {
				return sessionError("session_quota_exceeded")
			}
		}
		_, err = tx.Exec(clientSession.Ctx, `INSERT INTO network_session_operation(network_id,operation_id,action,fingerprint,actor,credential_epoch,target_session_id,kept_session_id,status,create_time,update_time,retain_until,quota_reserved) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'prepared',$9,$9,$10,$11)`, clientSession.ByJwt.NetworkId, operationId, action, fingerprint, actor, epoch, target, keep, now, now.Add(24*time.Hour), reserves)
		return err
	})
}

// Receipt lookup precedes actor validity: self-revocation must recover after
// Redis succeeds and the first SQL result commit is interrupted.
func EnforceSessionOperation(ctx context.Context, networkId, operationId server.Id) (result *SessionOperationResult, returnErr error) {
	var outcomeErr error
	returnErr = sessionTx(ctx, func(tx server.PgTx) error {
		if err := LockSessionLifecycle(ctx, tx, networkId, true); err != nil {
			return err
		}
		op, err := loadSessionOperation(ctx, tx, networkId, operationId, true)
		if err != nil {
			return err
		}
		if op == nil {
			return sessionError("operation_not_found")
		}
		if op.Status != "prepared" {
			if err := verifySessionOperationAuthority(ctx, op); err != nil {
				return err
			}
			result = op.Result
			if result != nil {
				result.TargetSessionIds = op.Targets
			}
			if result == nil {
				result = &SessionOperationResult{OperationId: operationId, State: op.Status, Status: op.Status}
			}
			return nil
		}
		receipt, err := readSessionReceipt(ctx, networkId, operationId)
		if err != nil {
			return err
		}
		if receipt == nil {
			if op.Action != "reset" && op.Action != "delete" && op.Action != sessionActionRemoval {
				var epoch time.Time
				if endsOwnSession(&op.Actor, op.Action, op.Target) {
					// a sign-out is everybody's own: a team's network has an account of
					// its own as its admin, which nobody signs in to. The actor's
					// membership is checked below.
					err = tx.QueryRow(ctx, `SELECT credential_change_time FROM network_user WHERE user_id=$1`, op.Actor.UserId).Scan(&epoch)
				} else {
					err = tx.QueryRow(ctx, `SELECT u.credential_change_time FROM network_user u JOIN network n ON n.admin_user_id=u.user_id WHERE n.network_id=$1 AND u.user_id=$2`, networkId, op.Actor.UserId).Scan(&epoch)
				}
				if errors.Is(err, pgx.ErrNoRows) || err == nil && !epoch.Equal(op.Epoch) {
					_, err = tx.Exec(ctx, `UPDATE network_session_operation SET status='cancelled',quota_reserved=false,update_time=$3 WHERE network_id=$1 AND operation_id=$2`, networkId, operationId, server.NowUtc())
					result = &SessionOperationResult{OperationId: operationId, State: "cancelled", Status: "cancelled"}
					return err
				}
				if err != nil {
					return err
				}
				if err = ValidateByJwtStateInTx(ctx, tx, &op.Actor, false); err != nil {
					if errors.Is(err, ErrAuthUnavailable) || errors.Is(err, ErrSessionStoreUnavailable) {
						return err
					}
					// An unapplied request no longer has a live actor. Retrying
					// forever cannot help, and must not keep a quota reservation.
					_, err = tx.Exec(ctx, `UPDATE network_session_operation SET status='cancelled',quota_reserved=false,update_time=$3 WHERE network_id=$1 AND operation_id=$2`, networkId, operationId, server.NowUtc())
					result = &SessionOperationResult{OperationId: operationId, State: "cancelled", Status: "cancelled"}
					return err
				}
			}
			receipt, err = enforceSessionRevoke(ctx, networkId, operationId, op.Action, op.Target, op.Keep, op.Epoch)
			if err != nil {
				// A definitive refusal of the script never changes on retry: the
				// target is gone, or the session sign out other sessions keeps is
				// no longer live (revoked from another device, or expired). Left
				// prepared, the journal would hold every other session of the
				// network unavailable until recovery, which could never apply it
				// (S2 N1).
				var refusal *SessionError
				if errors.As(err, &refusal) && (refusal.Code == "session_not_found" || refusal.Code == "current_session_required") {
					_, sqlErr := tx.Exec(ctx, `UPDATE network_session_operation SET status='failed',quota_reserved=false,update_time=$3 WHERE network_id=$1 AND operation_id=$2`, networkId, operationId, server.NowUtc())
					if sqlErr != nil {
						return sqlErr
					}
					outcomeErr = err
					return nil
				}
				return err
			}
		}
		// Every revocation record of the network refuses the targets before the
		// operation is enforced; a failure leaves it prepared for the same
		// replay, which reads the saved receipt.
		if err = revokeOperationSessionRecords(ctx, networkId, op.Action, receipt.TargetSessionIds); err != nil {
			return err
		}
		// only now can a recheck read the refusal (session_revocation_event.go)
		announceSessionRevocation(ctx, networkId)
		receipt.SessionId = sessionOperationTarget(op.Action, op.Target)
		receipt.KeptSessionId = op.Keep
		receipt.State = "enforced"
		result = receipt
		if err = QueueSessionIndexInTx(ctx, tx, networkId, receipt.RetainUntil); err != nil {
			return err
		}
		encoded, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		targets, err := json.Marshal(receipt.TargetSessionIds)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE network_session_operation SET status='enforced',result=$3,target_session_ids=$4,retain_until=GREATEST(retain_until,$5),update_time=$6,quota_reserved=CASE WHEN $7=0 THEN false ELSE quota_reserved END WHERE network_id=$1 AND operation_id=$2`, networkId, operationId, encoded, targets, receipt.RetainUntil, server.NowUtc(), receipt.RevokedCount)
		return err
	})
	if returnErr == nil {
		returnErr = outcomeErr
	}
	return
}

func RevokeNetworkSession(args *RevokeSessionArgs, clientSession *ClientSession) (*SessionOperationResult, error) {
	if args == nil || args.SessionId == (server.Id{}) {
		return nil, sessionError("invalid_request")
	}
	if err := prepareSessionOperation(clientSession, args.OperationId, "single", &args.SessionId, nil); err != nil {
		return nil, sessionOperationApiError(args.OperationId, err)
	}
	result, err := EnforceSessionOperation(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.OperationId)
	return result, sessionOperationApiError(args.OperationId, err)
}
func RevokeOtherNetworkSessions(args *RevokeOtherSessionsArgs, clientSession *ClientSession) (*SessionOperationResult, error) {
	if args == nil {
		return nil, sessionError("invalid_request")
	}
	if clientSession.ByJwt.SessionId == nil {
		if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity {
			return nil, sessionError("current_session_required")
		}
		return nil, sessionError("session_upgrade_required")
	}
	// kept as the operation's target, which "others" has no other use for
	deviceSessionId := args.DeviceSessionId
	if deviceSessionId != nil && (*deviceSessionId == (server.Id{}) || *deviceSessionId == *clientSession.ByJwt.SessionId) {
		deviceSessionId = nil
	}
	if err := prepareSessionOperation(clientSession, args.OperationId, "others", deviceSessionId, clientSession.ByJwt.SessionId); err != nil {
		return nil, sessionOperationApiError(args.OperationId, err)
	}
	result, err := EnforceSessionOperation(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.OperationId)
	return result, sessionOperationApiError(args.OperationId, err)
}

// The session an operation of action ends, as its answer names it: the target
// of "others" is one it keeps (RevokeOtherSessionsArgs.DeviceSessionId).
func sessionOperationTarget(action string, target *server.Id) *server.Id {
	if action == "others" {
		return nil
	}
	return target
}

func GetSessionOperation(clientSession *ClientSession, operationId server.Id) (result *SessionOperationResult, err error) {
	if clientSession.ByJwt.ClientId != nil {
		return nil, sessionError("network_credential_required")
	}
	err = sessionTx(clientSession.Ctx, func(tx server.PgTx) error {
		op, err := loadSessionOperation(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, operationId, false)
		if err != nil {
			return err
		}
		if op == nil {
			return sessionError("operation_not_found")
		}
		if op.Status == "prepared" {
			// A lost SQL commit can leave an already-applied cutoff labelled
			// prepared. Only report pending after checking the authority receipt.
			receipt, receiptErr := readSessionReceipt(clientSession.Ctx, clientSession.ByJwt.NetworkId, operationId)
			if receiptErr != nil {
				return receiptErr
			}
			if receipt != nil {
				// Enforced means every revocation record refuses the targets,
				// which an interrupted enforcement may not have finished.
				if err := revokeOperationSessionRecords(clientSession.Ctx, clientSession.ByJwt.NetworkId, op.Action, receipt.TargetSessionIds); err != nil {
					return err
				}
				announceSessionRevocation(clientSession.Ctx, clientSession.ByJwt.NetworkId)
				receipt.SessionId = sessionOperationTarget(op.Action, op.Target)
				receipt.KeptSessionId = op.Keep
				receipt.State = "enforced"
				result = receipt
				return nil
			}
		}
		if err := verifySessionOperationAuthority(clientSession.Ctx, op); err != nil {
			return err
		}
		result = op.Result
		if result == nil {
			status := "pending"
			if op.Status == "cancelled" || op.Status == "failed" {
				status = op.Status
			}
			result = &SessionOperationResult{OperationId: operationId, State: op.Status, Status: status, CleanupPending: op.Status == "prepared"}
		} else {
			result.State = op.Status
		}
		return nil
	})
	return result, sessionOperationApiError(operationId, err)
}

type SessionCleanupOperation struct {
	NetworkId        server.Id
	OperationId      server.Id
	TargetSessionIds []server.Id
}

func PendingSessionOperations(ctx context.Context, limit int) (operations []SessionCleanupOperation, err error) {
	err = sessionTx(ctx, func(tx server.PgTx) error {
		rows, err := tx.Query(ctx, `SELECT network_id,operation_id,target_session_ids FROM network_session_operation WHERE status IN ('prepared','enforced') ORDER BY update_time,network_id,operation_id LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var op SessionCleanupOperation
			var encoded []byte
			if err = rows.Scan(&op.NetworkId, &op.OperationId, &encoded); err != nil {
				return err
			}
			if err = json.Unmarshal(encoded, &op.TargetSessionIds); err != nil {
				return err
			}
			operations = append(operations, op)
		}
		return rows.Err()
	})
	return
}

// The business-model cleaner performs its guarded client/code batch, then marks
// complete in the same transaction only after no matching active rows remain.
func CompleteSessionOperationInTx(ctx context.Context, tx server.PgTx, networkId, operationId server.Id) error {
	_, err := tx.Exec(ctx, `UPDATE network_session_operation SET status='complete',result=jsonb_set(jsonb_set(result,'{cleanup_pending}','false'),'{state}','"complete"'),update_time=$3 WHERE network_id=$1 AND operation_id=$2 AND status='enforced'`, networkId, operationId, server.NowUtc())
	return err
}

// The SQL authority change and retirement intent commit together. No Redis
// outage can roll back a password change or restore a deleted account.
func JournalSessionRetirementInTx(ctx context.Context, tx server.PgTx, networkId, operationId server.Id, action string, cutoff time.Time) error {
	if action != "reset" && action != "delete" {
		return sessionError("invalid_request")
	}
	_, err := tx.Exec(ctx, `INSERT INTO network_session_operation(network_id,operation_id,action,fingerprint,actor,credential_epoch,status,quota_reserved,create_time,update_time,retain_until) VALUES($1,$2,$3,$3,'{}',$4,'prepared',false,$4,$4,$5) ON CONFLICT(network_id,operation_id) DO NOTHING`, networkId, operationId, action, cutoff, cutoff.Add(24*time.Hour))
	return err
}

// The action of a session that ends with its device (JournalSessionRemovalInTx).
const sessionActionRemoval = "removal"

// Journals, in the transaction that removes a device, the end of the session
// that its sign-in began: sessionId alone, as a "single" one ends its target,
// but on the authority of that transaction and so with no actor to ask again
// and none of a person's daily sign-outs spent. From its commit every check
// that reads the journal holds the session unanswered, and
// EnforceSessionOperation after the commit, or recovery where the process is
// gone, ends it for as long as any credential of it could be accepted.
func JournalSessionRemovalInTx(ctx context.Context, tx server.PgTx, networkId, operationId, sessionId server.Id) error {
	if operationId == (server.Id{}) || sessionId == (server.Id{}) {
		return sessionError("invalid_request")
	}
	now := server.NowUtc()
	_, err := tx.Exec(ctx, `INSERT INTO network_session_operation(network_id,operation_id,action,fingerprint,actor,credential_epoch,target_session_id,status,quota_reserved,create_time,update_time,retain_until) VALUES($1,$2,$3,$3,'{}',$4,$5,'prepared',false,$4,$4,$6) ON CONFLICT(network_id,operation_id) DO NOTHING`, networkId, operationId, sessionActionRemoval, now, sessionId, now.Add(24*time.Hour))
	return err
}

// DeferSessionOperation moves a pending operation that recovery could not
// advance behind every other pending one (PendingSessionOperations reads them
// oldest update first).
func DeferSessionOperation(ctx context.Context, networkId, operationId server.Id) error {
	return sessionTx(ctx, func(tx server.PgTx) error {
		_, err := tx.Exec(ctx, `UPDATE network_session_operation SET update_time=$3 WHERE network_id=$1 AND operation_id=$2 AND status IN ('prepared','enforced')`, networkId, operationId, server.NowUtc())
		return err
	})
}

// Bounded deletion only for terminal operations/receipts. Unfinished work is
// retained regardless of age and remains visible to recovery/backlog alerts.
func ExpireSessionReceipts(ctx context.Context, now time.Time, limit int) error {
	return sessionTx(ctx, func(tx server.PgTx) error {
		_, err := tx.Exec(ctx, `DELETE FROM network_session_operation WHERE (network_id,operation_id) IN (SELECT network_id,operation_id FROM network_session_operation WHERE status IN ('complete','cancelled','failed') AND retain_until<=$1 ORDER BY retain_until LIMIT $2 FOR UPDATE SKIP LOCKED)`, now, limit)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM auth_code_redemption WHERE (code_sha256,request_id) IN (SELECT code_sha256,request_id FROM auth_code_redemption WHERE retain_until<=$1 ORDER BY retain_until LIMIT $2 FOR UPDATE SKIP LOCKED)`, now, limit)
		return err
	})
}

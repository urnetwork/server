// Operator actions are reviewed against current state. A stale digest writes
// nothing. A manual admission consumes capacity but has no scheduled run date.
package model

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// The fields included in the digest. Reason is a closed operator choice and
// is never copied to the member row or used as a metric label.
type EarlyAccessOperation struct {
	Program   string     `json:"program"`
	Action    string     `json:"action"`
	Reason    string     `json:"reason,omitempty"`
	NetworkId *server.Id `json:"network_id,omitempty"`
}

// A review has no side effects. The matching digest authorizes that plan only.
type EarlyAccessDecision struct {
	Operation EarlyAccessOperation `json:"operation"`
	Digest    string               `json:"digest"`
	Committed bool                 `json:"committed"`
}

// Execute an immediate pause or resume, or review and commit a change.
// Admission always needs the previous preview's digest.
func DecideEarlyAccess(ctx context.Context, operation EarlyAccessOperation, now time.Time, preview bool, expect string) (*EarlyAccessDecision, error) {
	program := operation.Program
	config := EarlyAccess().Program(program)
	if config == nil || !config.Open() {
		return nil, ErrEarlyAccessProgramClosed
	}
	switch operation.Action {
	case "pause":
		switch operation.Reason {
		case EarlyAccessPauseReasonFixing, EarlyAccessPauseReasonReview, EarlyAccessPauseReasonCapacity:
		default:
			return nil, ErrEarlyAccessPauseReason
		}
	case "resume":
		if operation.Reason != "" {
			return nil, ErrEarlyAccessPauseReason
		}
	case "admit":
		// Review accounts are allowed during dry runs as well as live draws (QD-1942).
		if operation.NetworkId == nil || (!preview && expect == "") {
			return nil, ErrEarlyAccessStaleDigest
		}
		switch operation.Reason {
		case "review", "staff", "tester":
		default:
			return nil, errors.New("early access: invalid admission reason")
		}
	default:
		return nil, errors.New("early access: invalid action")
	}
	var options []any
	if preview {
		options = append(options, server.OptReadOnly())
	} else {
		// Read the latest pause, queue and capacity after the program lock.
		options = append(options, server.TxReadCommitted)
	}
	var decision *EarlyAccessDecision
	var decisionErr error
	var admitted *NetworkEarlyAccess
	server.Tx(ctx, func(tx server.PgTx) {
		decisionErr = nil
		admitted = nil
		decision = &EarlyAccessDecision{Operation: operation}
		if !preview {
			lockEarlyAccessProgramInTx(ctx, tx, program)
		}
		pause := GetEarlyAccessPauseInTx(ctx, tx, program)
		var access *NetworkEarlyAccess
		if operation.Action == "admit" {
			if pause.Paused || config.MaxMembers <= earlyAccessMembersInTx(ctx, tx, program) {
				decisionErr = errors.New("early access: admission paused or at capacity")
				return
			}
			eligibility, args := earlyAccessEligibleNetworkSql(now, []any{*operation.NetworkId})
			query := "SELECT EXISTS (SELECT 1 FROM network n WHERE n.network_id=$1 AND " + eligibility
			if !preview {
				query += " FOR UPDATE OF n"
			}
			var eligible bool
			server.Raise(tx.QueryRow(ctx, query+")", args...).Scan(&eligible))
			if !eligible {
				decisionErr = errors.New("early access: no eligible network")
				return
			}
			if !preview {
				server.RaisePgResult(tx.Exec(ctx, "SELECT 1 FROM network_early_access WHERE program=$1 AND network_id=$2 FOR UPDATE", program, *operation.NetworkId))
			}
			access = GetNetworkEarlyAccessInTx(ctx, tx, *operation.NetworkId, program)
			if access.Admitted() {
				decisionErr = errors.New("early access: already admitted")
				return
			}
			// A manual admission must leave every place intact (QD-1994).
			// Commit rechecks under the same program lock as a joining account.
			if access != nil {
				decisionErr = errEarlyAccessWaitlisted
				return
			}
		}
		decision.Digest = earlyAccessDigest(config.Digest(), operation, now.UTC().Format(time.DateOnly), pause, access)
		if preview {
			return
		}
		if expect != "" && decision.Digest != expect {
			decisionErr = ErrEarlyAccessStaleDigest
			return
		}
		if operation.Action == "admit" {
			var added bool
			var err error
			admitted, added, err = admitNetworkEarlyAccessInTx(ctx, tx, *operation.NetworkId, program, EarlyAccessAdmitPathManual, time.Time{}, now)
			if err != nil {
				decisionErr = err
				return
			}
			if !added {
				panic("early access manual admission lost its locked row")
			}
			// The command exits before the next scrape. Keep its count with
			// the day's aggregates even if this account subsequently leaves.
			// No manual action finishes, reopens or consumes a daily draw.
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO early_access_run(program,run_date,mode,config_digest,start_time,admitted_manual_count)
				VALUES ($1,$2::text::date,$3,$4,$5,1)
				ON CONFLICT (program,run_date) DO UPDATE
				SET admitted_manual_count=early_access_run.admitted_manual_count+1
			`, program, now.UTC().Format(time.DateOnly), config.Mode, config.Digest(), now.UTC()))
		} else {
			var reason *string
			if operation.Action == "pause" {
				reason = &operation.Reason
			}
			setEarlyAccessPauseInTx(ctx, tx, program, reason, now)
		}
		decision.Committed = true
	}, options...)
	if decisionErr != nil {
		return nil, decisionErr
	}
	if decision.Committed {
		earlyAccessPauseCache.invalidate(program)
		if admitted != nil {
			recordEarlyAccessAdmission(admitted)
			updateEarlyAccessWaiting(ctx, program)
		}
	}
	return decision, nil
}

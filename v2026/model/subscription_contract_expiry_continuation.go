// The ordinary expiry sweep and explicit-ID repair share the same report continuation.
package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// A missing peer accepts the existing count for billing only. A checkpoint
// receives a zero increment, leaving its original byte contribution unchanged.
// Each edit names its party: a self-pair's one client id would resolve both
// edits to the source, so its destination could never close.
type contractExpiryReportContinuation struct {
	clientId              server.Id
	party                 ContractParty
	usedTransferByteCount ByteCount
	label                 string
}

// Ordinary expiry chooses its report edits here. An accepted adjudication
// finalizes only its selected, already present report.
func contractExpiryReportContinuations(state *contractExpiryState, outcome ContractOutcome) ([]contractExpiryReportContinuation, error) {
	sourceFinal := contractExpiryReportContinuation{clientId: state.sourceId, party: ContractPartySource, label: "finalize source checkpoint"}
	destinationFinal := contractExpiryReportContinuation{clientId: state.destinationId, party: ContractPartyDestination, label: "finalize destination checkpoint"}
	switch outcome {
	case ContractOutcomeDisputeResolvedToSource:
		if state.sourceCloseTime == nil {
			return nil, fmt.Errorf("adjudicated expiry lacks its source report")
		}
		if *state.sourceCheckpoint {
			return []contractExpiryReportContinuation{sourceFinal}, nil
		}
		return nil, nil
	case ContractOutcomeDisputeResolvedToDestination:
		if state.destinationCloseTime == nil {
			return nil, fmt.Errorf("adjudicated expiry lacks its destination report")
		}
		if *state.destinationCheckpoint {
			return []contractExpiryReportContinuation{destinationFinal}, nil
		}
		return nil, nil
	case ContractOutcomeSettled:
	default:
		return nil, fmt.Errorf("unknown expiry continuation outcome")
	}
	if state.sourceCloseTime == nil && state.destinationCloseTime == nil {
		sourceFinal.label = "both sides"
		destinationFinal.label = ""
		return []contractExpiryReportContinuation{sourceFinal, destinationFinal}, nil
	}
	if state.sourceCloseTime == nil {
		sourceFinal.usedTransferByteCount = *state.destinationUsedTransferByteCount
		sourceFinal.label = "source accepts destination"
		reports := []contractExpiryReportContinuation{sourceFinal}
		if *state.destinationCheckpoint {
			destinationFinal.label = ""
			reports = append(reports, destinationFinal)
		}
		return reports, nil
	}
	if state.destinationCloseTime == nil {
		destinationFinal.usedTransferByteCount = *state.sourceUsedTransferByteCount
		destinationFinal.label = "destination accepts source"
		reports := []contractExpiryReportContinuation{destinationFinal}
		if *state.sourceCheckpoint {
			sourceFinal.label = ""
			reports = append(reports, sourceFinal)
		}
		return reports, nil
	}
	reports := []contractExpiryReportContinuation{}
	if *state.sourceCheckpoint {
		reports = append(reports, sourceFinal)
	}
	if *state.destinationCheckpoint {
		reports = append(reports, destinationFinal)
	}
	return reports, nil
}

// The caller owns this contract and retained its original proof before any
// synthetic billing peer. All reports and financial work use the caller's tx.
func continueContractExpiryReportsInTx(ctx context.Context, tx server.PgTx, state *contractExpiryState, outcome ContractOutcome) error {
	if !state.usageUnverifiedRetained {
		return fmt.Errorf("expiry report continuation lacks retained ownership")
	}
	reports, err := contractExpiryReportContinuations(state, outcome)
	if err != nil {
		return err
	}
	for _, report := range reports {
		_, _, err := applyContractPartyCloseReportInTx(ctx, tx, state.contractId, report.clientId, report.party,
			report.usedTransferByteCount, false, state)
		if err != nil {
			return err
		}
	}
	return nil
}

// Ordinary and scoped expiry use the public report owner without a report ID.
// Admit any no-escrow report edit under that same contract lock; the separate
// outcome transaction keeps normal settlement and projection ownership.
func closeContractWithExpiryScope(ctx context.Context, scope *contractExpiryRepairScope,
	contractId, clientId server.Id, party ContractParty, usedTransferByteCount ByteCount, checkpoint bool,
) (returnErr error) {
	if usedTransferByteCount < 0 {
		return errors.New("invalid used transfer byte count")
	}
	var terminalReplay bool
	contractExpiryContinuationTx(ctx, contractId, scope, func(tx server.PgTx) {
		var currentOutcome *ContractOutcome
		err := tx.QueryRow(ctx, `SELECT outcome FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, contractId).Scan(&currentOutcome)
		if errors.Is(err, pgx.ErrNoRows) {
			// A live report settled the contract after the sweep selected it,
			// and deleted it as zero-usage (contract_zero_usage_close.go).
			returnErr = fmt.Errorf("%w: contract %s was deleted at its close", errContractAlreadySettled, contractId)
			return
		}
		server.Raise(err)
		if currentOutcome == nil {
			var hasEscrow bool
			server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM transfer_escrow WHERE contract_id=$1)`, contractId).Scan(&hasEscrow))
			if !hasEscrow {
				server.Raise(validateContractFreeSettlementOwnerInTx(ctx, tx, contractId))
			}
		}
		_, terminalReplay, returnErr = applyContractPartyCloseReportInTx(ctx, tx, contractId, clientId, party, usedTransferByteCount, checkpoint, nil)
		server.Raise(returnErr)
	})
	if returnErr != nil {
		// deleted at its close: already settled, and nothing is left to settle
		return returnErr
	}
	if terminalReplay {
		return nil
	}
	closed, err := settleContractWithExpiryScope(ctx, contractId, scope)
	if err != nil {
		return err
	}
	if closed && (scope == nil || scope.redis == nil) {
		RemoveFromStream(ctx, contractId)
	}
	return nil
}

// Claim only a current dispute. Failed settlement must roll back its clear,
// leaving the reservation disputed rather than eligible for quarantine.
func settleExpiredContractDispute(ctx context.Context, tag string, contractId server.Id, scope *contractExpiryRepairScope) {
	var posts []func() any
	resolved := false
	contractExpiryContinuationTx(ctx, contractId, scope, func(tx server.PgTx) {
		posts = nil
		resolved = false
		// The dispute clear and the settlement share this transaction, so an
		// accounting rejection rolls the clear back with everything else.
		var owned bool
		var expiryOwned bool
		var retained []byte
		rows, queryErr := tx.Query(ctx, `SELECT usage_unverified,provider_usage FROM transfer_contract WHERE contract_id=$1 AND dispute AND outcome IS NULL FOR UPDATE`, contractId)
		server.WithPgResult(rows, queryErr, func() {
			owned = rows.Next()
			if owned {
				server.Raise(rows.Scan(&expiryOwned, &retained))
			}
		})
		if !owned {
			return
		}
		if !expiryOwned {
			panic(errors.New("disputed expiry lacks retained ownership"))
		}
		_, proofErr := retainedContractExpiryUsage(retained)
		server.Raise(proofErr)
		var hasEscrow bool
		server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM transfer_escrow WHERE contract_id=$1)`, contractId).Scan(&hasEscrow))
		if !hasEscrow {
			server.Raise(validateContractFreeSettlementOwnerInTx(ctx, tx, contractId))
		}
		// Reload reports under this owner. Partial disputes need the same
		// missing-peer billing continuation as ordinary expiry; their retained
		// proof still records only the original reports.
		fresh, err := prepareContractExpiryInTx(ctx, tx, contractId, server.NowUtc())
		server.Raise(err)
		if fresh == nil {
			panic(errors.New("disputed expiry lost retained ownership"))
		}
		server.Raise(continueContractExpiryReportsInTx(ctx, tx, fresh, ContractOutcomeSettled))
		if !hasEscrow {
			// The same source owner handles free contracts in ordinary expiry.
			// Positive reports retain their clock but require no funded payout.
			posts, resolved, err = settleLegacyContractWithoutEscrowInTx(ctx, tx, contractId, ContractOutcomeSettled, true)
			server.Raise(err)
			if !resolved {
				panic(errors.New("contract remained non-final after force-close attempt"))
			}
			return
		}
		changed := server.RaisePgResult(tx.Exec(
			ctx,
			`
                    UPDATE transfer_contract
                    SET dispute = false, close_time = $2
                    WHERE contract_id = $1 AND dispute AND outcome IS NULL
                `,
			contractId,
			server.NowUtc(),
		))
		if changed.RowsAffected() == 0 {
			return
		}
		posts, resolved, err = settleEscrowForegroundWithExpiryScopeInTx(ctx, tx, contractId, ContractOutcomeSettled, scope)
		server.Raise(err)
		if !resolved {
			panic(errors.New("contract remained non-final after force-close attempt"))
		}
	})
	if resolved {
		forceCloseContractCounter.WithLabelValues("dispute_both_sides").Inc()
		if glog.V(1) {
			glog.Infof("%ssettle contract dispute: both sides\n", tag)
		}
	}
	server.RunPosts(ctx, posts...)
}

func continueContractExpiry(ctx context.Context, tag string, openContract *contractExpiryState, scope *contractExpiryRepairScope) error {
	// Force close may synthesize a missing endpoint close. Its billing
	// outcome must not be mistaken for verified bilateral subnet usage.
	// Both preparation callers commit before continuing. Reuse that sticky
	// flag; states without the write-preparation witness keep the fallback.
	if !openContract.usageUnverifiedRetained {
		contractExpiryContinuationTx(ctx, openContract.contractId, scope, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_unverified=true WHERE contract_id=$1 AND outcome IS NULL`, openContract.contractId))
		})
	}
	if openContract.dispute {
		settleExpiredContractDispute(ctx, tag, openContract.contractId, scope)
		return nil
	}

	reports, err := contractExpiryReportContinuations(openContract, ContractOutcomeSettled)
	if err != nil {
		return err
	}
	if len(reports) > 0 {
		for _, report := range reports {
			if report.label != "" {
				recordForceCloseContract(report.label, tag)
			}
			if err := closeContractWithExpiryScope(ctx, scope, openContract.contractId, report.clientId, report.party,
				report.usedTransferByteCount, false); err != nil {
				return err
			}
		}
	} else {
		// A report can commit before its public close resumes settlement.
		// Recover that exact no-escrow owner even when no report edit remains.
		var posts []func() any
		var err error
		contractExpiryContinuationTx(ctx, openContract.contractId, scope, func(tx server.PgTx) {
			var currentOutcome *ContractOutcome
			outcomeErr := tx.QueryRow(ctx, `SELECT outcome FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, openContract.contractId).Scan(&currentOutcome)
			if errors.Is(outcomeErr, pgx.ErrNoRows) {
				// settled and deleted as zero-usage after the sweep selected it
				// (contract_zero_usage_close.go): nothing is left to settle
				return
			}
			server.Raise(outcomeErr)
			if currentOutcome != nil {
				return
			}
			var hasEscrow bool
			server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM transfer_escrow WHERE contract_id=$1)`, openContract.contractId).Scan(&hasEscrow))
			if !hasEscrow {
				server.Raise(validateContractFreeSettlementOwnerInTx(ctx, tx, openContract.contractId))
				// The proof is sticky, but reports and dispute state can change
				// after preparation. Revalidate them under this outcome owner.
				fresh, prepareErr := prepareContractExpiryInTx(ctx, tx, openContract.contractId, server.NowUtc())
				if errors.Is(prepareErr, errContractAlreadySettled) {
					return
				}
				server.Raise(prepareErr)
				if fresh == nil || !fresh.usageUnverifiedRetained {
					panic(errors.New("free expiry lost retained ownership"))
				}
				server.Raise(continueContractExpiryReportsInTx(ctx, tx, fresh, ContractOutcomeSettled))
				posts, _, err = settleLegacyContractWithoutEscrowInTx(ctx, tx, openContract.contractId, ContractOutcomeSettled, fresh.dispute)
				server.Raise(err)
				return
			}
			posts, _, err = settleEscrowForegroundWithExpiryScopeInTx(ctx, tx, openContract.contractId, ContractOutcomeSettled, scope)
			if scope != nil {
				server.Raise(err)
			}
		})
		if err != nil {
			return err
		}
		server.RunPosts(ctx, posts...)
	}

	return nil
}

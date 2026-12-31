// Settlement reuses only facts protected by its owning contract row lock.
package model

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server"
)

// The contract row owns these retained endpoint and stream references. Stream
// participants themselves can change through a sibling contract and stay fresh
// reads at each billing/usage call; this is not a cross-transaction cache.
type contractParticipantOwner struct {
	sourceNetworkId      server.Id
	sourceId             server.Id
	destinationNetworkId server.Id
	destinationId        server.Id
	payerNetworkId       *server.Id
	companionContractId  *server.Id
	streamId             *server.Id
}

// Both financial and usage rules consume the same reports under the contract
// lock. Keep the raw rows so their separate validation and count rules survive.
type contractSettlementReport struct {
	party      ContractParty
	byteCount  ByteCount
	checkpoint bool
}

// The caller keeps this owner local to one transaction and never returns it in
// a post. A rollback, retry or another contract always performs a new read.
type contractSettlementOwner struct {
	participants contractParticipantOwner
	// the payer as the row stores it, before resolveContractSettlementOwnerInTx
	// resolves one the row lacks
	storedPayerNetworkId *server.Id
	usageOriginIsSource  *bool
	priorOutcome         *ContractOutcome
	capacity             ByteCount
	unverified           bool
	retained             []byte
	reports              []contractSettlementReport
}

// Keep the row lock and report read as successive statements: Read Committed
// must take the report snapshot after any competing contract owner commits.
// One batch removes client waits without combining their statement snapshots.
func readContractSettlementOwnerInTx(ctx context.Context, tx server.PgTx, contractId server.Id) (*contractSettlementOwner, error) {
	owner, err := readContractSettlementRowsInTx(ctx, tx, contractId)
	if err != nil {
		return nil, err
	}
	return resolveContractSettlementOwnerInTx(ctx, tx, contractId, owner)
}

// readContractSettlementRowsInTx's statements, bound to the contract's day
// (contract_id_day_bound.go).
var (
	// the contract row, locked
	contractSettlementRowsLockSql = boundContractIdEqualities(`SELECT source_network_id,source_id,destination_network_id,destination_id,
        payer_network_id,companion_contract_id,stream_id,
        usage_origin_is_source,outcome,transfer_byte_count,usage_unverified,provider_usage
        FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, "contract_id=$1", 1)
	// the parties' closes
	contractSettlementClosesSql = boundContractIdEqualities(`SELECT party,used_transfer_byte_count,checkpoint FROM contract_close WHERE contract_id=$1`, "contract_id=$1", 1)
)

// The forced deadline owner also needs the original rows when payer metadata
// is damaged. It reconciles that evidence without changing ordinary admission.
func readContractSettlementRowsInTx(ctx context.Context, tx server.PgTx, contractId server.Id) (*contractSettlementOwner, error) {
	owner := &contractSettlementOwner{}
	batch := &pgx.Batch{}
	queueContractSettlementRows(batch, contractId, owner)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return nil, fmt.Errorf("read contract settlement owner: %w", err)
	}
	return owner, nil
}

// Queues readContractSettlementRowsInTx's two statements, in its order, into a
// batch that may carry other statements before them.
func queueContractSettlementRows(batch *pgx.Batch, contractId server.Id, owner *contractSettlementOwner) {
	batch.Queue(renderContractIdDays(contractSettlementRowsLockSql, contractId), contractId).QueryRow(func(row pgx.Row) error {
		if err := row.Scan(&owner.participants.sourceNetworkId, &owner.participants.sourceId,
			&owner.participants.destinationNetworkId, &owner.participants.destinationId,
			&owner.participants.payerNetworkId, &owner.participants.companionContractId, &owner.participants.streamId,
			&owner.usageOriginIsSource, &owner.priorOutcome, &owner.capacity, &owner.unverified, &owner.retained); err != nil {
			return err
		}
		owner.storedPayerNetworkId = owner.participants.payerNetworkId
		return nil
	})
	batch.Queue(renderContractIdDays(contractSettlementClosesSql, contractId), contractId).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var report contractSettlementReport
			if err := rows.Scan(&report.party, &report.byteCount, &report.checkpoint); err != nil {
				return err
			}
			owner.reports = append(owner.reports, report)
		}
		return rows.Err()
	})
}

func resolveContractSettlementOwnerInTx(ctx context.Context, tx server.PgTx, contractId server.Id, owner *contractSettlementOwner) (*contractSettlementOwner, error) {
	if owner.participants.payerNetworkId == nil {
		// Settlement resolves the owner on the caller's tx, under this same
		// contract lock. Never let the old companion endpoint fallback
		// replace real escrow evidence for billing or the paying client's
		// usage meter.
		resolved, _, err := readContractCloseOwnerInConn(ctx, tx, contractId)
		if err != nil {
			return nil, err
		}
		if resolved.Kind == ContractCloseOwnerPayerNetwork {
			owner.participants.payerNetworkId = &resolved.Id
		}
	}
	return owner, nil
}

// Monetary eligibility and usage direction intentionally differ. Reuse the
// owned header/reports, then read current retained participants for usage just
// as the independent usage reader does. All original usage guards remain here.
func (self *contractSettlementOwner) usageSnapshotInTx(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome) (*contractUsageSnapshot, error) {
	snapshot, byteCount, readParticipants, err := self.usageSnapshotPlan(outcome)
	if err != nil || !readParticipants {
		return snapshot, err
	}
	participants, _, err := contractParticipantsFromOwnerInTx(ctx, tx, contractId, self.participants, self.usageOriginIsSource)
	if err != nil {
		return nil, err
	}
	return self.newUsageSnapshot(byteCount, participants)
}

// The even split of byteCount among participants, with what the close answers
// the settlement's questions from.
func (self *contractSettlementOwner) newUsageSnapshot(byteCount ByteCount, participants []ContractParticipant) (*contractUsageSnapshot, error) {
	snapshot, err := newContractUsageSnapshot(byteCount, participants)
	if err != nil {
		return nil, err
	}
	snapshot.origin = self.usageOrigin()
	return snapshot, nil
}

// The names the epoch reader would read from the contract's row; nil for a
// legacy direction, which has no usage origin.
func (self *contractSettlementOwner) usageOrigin() *contractUsageOrigin {
	if self.usageOriginIsSource == nil {
		return nil
	}
	origin := &contractUsageOrigin{networkId: self.participants.destinationNetworkId, payerNetworkId: self.storedPayerNetworkId}
	if *self.usageOriginIsSource {
		origin.networkId = self.participants.sourceNetworkId
		if self.participants.companionContractId == nil && self.participants.sourceNetworkId != self.participants.destinationNetworkId {
			origin.judgedClientId = &self.participants.destinationId
		}
	}
	return origin
}

// What the usage snapshot takes from its owner alone. Either the snapshot and
// its error are final, or readParticipants is set and the snapshot is the
// even split of byteCount among the contract's usage participants.
func (self *contractSettlementOwner) usageSnapshotPlan(outcome ContractOutcome) (snapshot *contractUsageSnapshot, byteCount ByteCount, readParticipants bool, err error) {
	if self.priorOutcome != nil {
		return nil, 0, false, nil
	}
	if self.unverified {
		snapshot, err = retainedContractExpiryUsage(self.retained)
		if snapshot != nil {
			snapshot.origin = self.usageOrigin()
		}
		return snapshot, 0, false, err
	}
	if self.usageOriginIsSource == nil {
		return nil, 0, false, nil
	}
	closes := map[ContractParty]contractUsageClose{}
	for _, report := range self.reports {
		closes[report.party] = contractUsageClose{ByteCount: report.byteCount, Checkpoint: report.checkpoint}
	}
	byteCount, err = contractCompletedUsage(outcome, self.capacity, closes)
	if err != nil {
		return nil, 0, false, err
	}
	return nil, byteCount, true, nil
}

// The usage snapshot of a plan that reads participants, from the rows the
// caller read as contractParticipantsFromOwnerInTx reads them.
func (self *contractSettlementOwner) usageSnapshotFromRows(contractId server.Id, byteCount ByteCount, retained []ContractParticipant) (*contractUsageSnapshot, error) {
	participants, _, err := contractParticipantsFromRows(contractId, self.participants, self.usageOriginIsSource, retained)
	if err != nil {
		return nil, err
	}
	return self.newUsageSnapshot(byteCount, participants)
}

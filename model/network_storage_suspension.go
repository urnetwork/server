// The suspension variant of the hosted store deletion job (QD-1898).
// Every pass starts from the account, never from a carried task date. A
// completed suspension no longer scans or charges for removed content.
//
// While no person's app can bring a hosted store home (NetworkLogLocalSettings.MoveHome;
// network_log_hosted.go) no suspension is due, however old: the hosted copy is the only
// one, so it stays, read-only (network_storage_charge_model.go; owner decision 1203).
// Once it can, sidecar's ledger settings count the days (StorageMoveHomeTime). None is due either for a network that
// stores no more than its plan includes (network_storage_included.go).
package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// Separate this id from a downgrade at the same instant. Preserve all the
// precision of Postgres's state_time when the account suspends twice.
func StorageSuspensionDeletionId(networkId server.Id, stateTime time.Time) sidecar.Id {
	hash := sha256.New()
	hash.Write([]byte("UR storage suspension"))
	hash.Write(networkId.Bytes())
	var micros [8]byte
	binary.BigEndian.PutUint64(micros[:], uint64(stateTime.UnixMicro()))
	hash.Write(micros[:])
	var id sidecar.Id
	copy(id[:], hash.Sum(nil))
	return id
}

// Load only an outstanding credit-funded suspension with a verified deadline,
// nil for every network while no hosted store can be brought home.
// Lock the account, quota and head in the completion transaction. A top-up
// before the day or a new suspension makes a previous run ineligible.
func storageSuspensionDueInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time, settings *sidecarmodel.ComputeLedgerSettings, finish bool) (*DowngradeGraceDue, error) {
	if !GetNetworkLogLocalSettings().MoveHome {
		return nil, nil
	}
	lock := ""
	headOf := getNetworkAclHeadInTx
	if finish {
		lock = " FOR UPDATE OF account, state"
		headOf = lockNetworkAclHeadInTx
	}
	suspended := &sidecarmodel.ComputeStorageSuspended{NetworkId: operator.Id(networkId)}
	result, err := tx.Query(ctx, `
		SELECT account.state_time, account.storage_warned_lead_days, account.storage_warned_time
		FROM compute_account account
		JOIN network_quota_state state USING(network_id)
		WHERE account.network_id = $1 AND account.state = $2
			AND account.state_time IS NOT NULL AND account.storage_warned_time IS NOT NULL
			AND account.storage_warned_lead_days IS NOT NULL AND account.storage_deleted_time IS NULL
			AND `+networkStorageOnCreditsSql(3)+`
			AND `+networkStorageIncludedSql(`state.network_id`, `$3`, 0)+` < state.stored_byte_count`+lock, networkId, int16(sidecarmodel.ComputeAccountStateSuspended), now.UTC())
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var days int32
			var warned time.Time
			server.Raise(result.Scan(&suspended.StateTime, &days, &warned))
			lead := int(days)
			suspended.WarnedLeadDays = &lead
			suspended.WarnedTime = &warned
		}
	})
	if !sidecarcontroller.ComputeStorageDeleteDue(settings, suspended, now) {
		return nil, nil
	}
	head, err := headOf(ctx, tx, networkId)
	if err != nil || head == nil || head.Version == 0 || len(head.Chain) == 0 {
		return nil, err
	}
	return &DowngradeGraceDue{
		NetworkId:  networkId,
		Head:       head,
		Suspension: suspended,
		EndTime:    sidecarcontroller.ComputeStorageDeleteTime(settings, suspended, now),
		DeletionId: StorageSuspensionDeletionId(networkId, suspended.StateTime),
	}, nil
}

// Read the current suspension and head on their own connection.
func StorageSuspensionDue(ctx context.Context, networkId server.Id, now time.Time, settings *sidecarmodel.ComputeLedgerSettings) (due *DowngradeGraceDue, returnErr error) {
	if !networkStorageChargeLinked() {
		return nil, ErrNetworkStorageChargeUnavailable
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			due, err = storageSuspensionDueInTx(ctx, tx, networkId, now, settings, false)
			server.Raise(err)
		})
	}); r != nil {
		return nil, errors.New("storage suspension: cannot read current account and head")
	}
	return due, nil
}

// Read one page by the account primary key. A completed suspension stays
// out of this scan even when its retained config repo still holds bytes.
func ListStorageSuspensions(ctx context.Context, now time.Time, after *server.Id, limit int, settings *sidecarmodel.ComputeLedgerSettings) ([]*DowngradeGraceDue, *server.Id, error) {
	if !networkStorageChargeLinked() {
		return nil, nil, ErrNetworkStorageChargeUnavailable
	}
	if limit <= 0 || settings == nil || settings.StorageSuspendDeleteAfter <= 0 {
		return nil, nil, errors.New("storage suspension: invalid due scan settings")
	}
	if !GetNetworkLogLocalSettings().MoveHome {
		return nil, nil, nil
	}
	networkIds := []server.Id{}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT network_id FROM compute_account
				WHERE state = $1 AND state_time <= $2
				  AND storage_deleted_time IS NULL
				  AND storage_warned_time IS NOT NULL AND storage_warned_lead_days IS NOT NULL
				  AND ($3::uuid IS NULL OR network_id > $3)
				ORDER BY network_id LIMIT $4
			`, int16(sidecarmodel.ComputeAccountStateSuspended), now.UTC().Add(-settings.StorageSuspendDeleteAfter), after, limit)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var id server.Id
					server.Raise(result.Scan(&id))
					networkIds = append(networkIds, id)
				}
			})
		})
	}); r != nil {
		return nil, nil, errors.New("storage suspension: cannot list accounts")
	}
	dues := []*DowngradeGraceDue{}
	for _, id := range networkIds {
		due, err := StorageSuspensionDue(ctx, id, now, settings)
		if err != nil {
			return nil, nil, err
		}
		if due != nil {
			dues = append(dues, due)
		}
	}
	if len(networkIds) == limit {
		return dues, &networkIds[len(networkIds)-1], nil
	}
	return dues, nil, nil
}

// Both reads must prove the same still-due suspension at the identical hosted head.
func (self *DowngradeGraceDue) SameStorageSuspension(current *DowngradeGraceDue) bool {
	return self != nil && current != nil && self.Suspension != nil && current.Suspension != nil &&
		self.NetworkId == current.NetworkId && self.Suspension.StateTime.Equal(current.Suspension.StateTime) &&
		self.Head != nil && current.Head != nil && self.Head.Version == current.Head.Version &&
		bytes.Equal(self.Head.Chain, current.Head.Chain)
}

// Resolve both the excluded repo and the set of content repos from a single
// verified state at the exact database head. An absent or stale pin fails closed.
func StorageSuspensionRepos(ctx context.Context, sequencer *ConfigLogSequencer, due *DowngradeGraceDue) (content []sidecar.Id, config sidecar.Id, err error) {
	if due == nil || due.Head == nil || due.Suspension == nil {
		return nil, sidecar.Id{}, ErrDowngradeGraceLogOffHead
	}
	err = sequencer.withFreshLog(ctx, due.NetworkId, func(log *sidecar.ConfigLog) error {
		if log == nil {
			return ErrDowngradeGraceLogOffHead
		}
		state := log.State()
		if state.Pin().GetVersion() != due.Head.Version || !state.OnChain(&bridge.AuthPin{Version: due.Head.Version, Chain: due.Head.Chain}) {
			return ErrDowngradeGraceLogOffHead
		}
		acl, err := state.Acl()
		if err != nil {
			return err
		}
		var ok bool
		config, ok = acl.ConfigRepoId()
		if !ok || config == (sidecar.Id{}) || !bytes.Equal(state.Genesis().GetConfigRepoId(), config.Bytes()) ||
			!bytes.Equal(state.Genesis().GetNetworkId(), due.NetworkId.Bytes()) {
			return ErrDowngradeGraceLogOffHead
		}
		for _, id := range acl.RepoIds() {
			if id != config {
				content = append(content, id)
			}
		}
		return nil
	})
	return
}

// Debit only the content that left. Keep the tier, log, head, config object,
// soft state and gkm keys untouched. A retry observes the completion marker.
func FinishStorageSuspension(ctx context.Context, due *DowngradeGraceDue, remaining int64, now time.Time, settings *sidecarmodel.ComputeLedgerSettings) error {
	if due == nil || due.Suspension == nil || remaining < 0 || !networkStorageChargeLinked() {
		return ErrNetworkStorageChargeUnavailable
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			current, err := storageSuspensionDueInTx(ctx, tx, due.NetworkId, now, settings, true)
			server.Raise(err)
			if !due.SameStorageSuspension(current) {
				return
			}
			limit := NetworkStorageLimitByteCountInTx(ctx, tx, due.NetworkId)
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_quota_state
				SET stored_byte_count = $2, storage_over = $3
				WHERE network_id = $1
			`, due.NetworkId, remaining, networkStorageOver(remaining, limit)))
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE compute_account SET storage_deleted_time = $2
				WHERE network_id = $1
			`, due.NetworkId, now.UTC()))
		})
	}); r != nil {
		return errors.New("storage suspension: retained count and completion did not commit")
	}
	return nil
}

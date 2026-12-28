package model

// Which device goes on with a network's own storage once the one that had it is lost (sidecar's storage_take_over.go;
// owner decision 1654). Each of a network's devices may keep a full copy, and two of them that reach neither each other
// nor a third could both go on, with two storages for one network. Both ask our servers to end the lost device's sign-in,
// so that is where one is first:
//
//	storage_to  the signed removal of the device with the storage names, beside its bytes, the device that goes on. Both
//	            are written in the removal's transaction, or neither is
//	once        sidecar_identity.storage_successor_id of the lost device is written while it is null and never again. A
//	            later removal of the same device that names another one is refused with the first one's id, and removes
//	            nothing. The same one named again is taken, also by a retry of the same bytes
//	on          where the first one was itself removed, the next goes on in its place: the row at the end of the line of
//	            removed holders is written, and each line has one end. One network's lines are read and written under one
//	            advisory lock
//
// Our servers learn from it which device replaced which, and nothing of what either stores.

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// How many holders in a row are followed. Each takes a person to remove a lost device.
const storageHolderMaxCount = 256

// The network's holders from sidecarId on, each the one that went on in the place of the one before it, as far as any
// did. Until the transaction ends no other writes one. The caller then locks their identities with the others it needs.
func lockStorageHoldersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id) (holderIds []server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"storage-holder:"+networkId.String(),
	))
	holderIds = []server.Id{sidecarId}
	for len(holderIds) < storageHolderMaxCount {
		var successorId *server.Id
		err := tx.QueryRow(
			ctx,
			`SELECT storage_successor_id FROM sidecar_identity WHERE network_id = $1 AND sidecar_id = $2`,
			networkId,
			holderIds[len(holderIds)-1],
		).Scan(&successorId)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (successorId == nil || slices.Contains(holderIds, *successorId)) {
			return holderIds
		}
		server.Raise(err)
		holderIds = append(holderIds, *successorId)
	}
	return holderIds
}

// Has successorId go on with the storage in the place of the first of holderIds, the line that lockStorageHoldersInTx
// read, whose identities are locked. active are the locked identities that stand. A refusal's result, with nothing
// written, where another device did before.
func takeStorageHolderInTx(ctx context.Context, tx server.PgTx, networkId server.Id, holderIds []server.Id, active []server.Id, successorId server.Id) *RemoveNetworkClientResult {
	if len(holderIds) == 0 || successorId == holderIds[0] || !slices.Contains(active, successorId) {
		return removeClientSignedRefusal(RemoveClientSignedCodeStorageTo, "The storage can only go on at another active device of the network.")
	}
	for _, holderId := range holderIds[1:] {
		if holderId == successorId {
			return &RemoveNetworkClientResult{}
		}
		if slices.Contains(active, holderId) {
			result := removeClientSignedRefusal(RemoveClientSignedCodeStorageTaken, "Another device went on with the network's storage before.")
			result.Error.SuccessorId = &holderId
			return result
		}
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE sidecar_identity
			SET storage_successor_id = $3
			WHERE network_id = $1 AND sidecar_id = $2 AND storage_successor_id IS NULL
		`,
		networkId,
		holderIds[len(holderIds)-1],
		successorId,
	))
	if tag.RowsAffected() != 1 {
		return removeClientSignedRefusal(RemoveClientSignedCodeStorageTo, "The network has had too many devices with its storage.")
	}
	return &RemoveNetworkClientResult{}
}

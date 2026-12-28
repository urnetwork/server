package model

// Which device has a network's own storage (owner decisions 1654 and 1661). Each of a network's devices may keep a full copy,
// and one of them may go on once the device with the storage is lost. A device that was off while the storage changed hands
// names the wrong one as lost, and two that reach neither each other nor a third could both go on: two storages for one
// network, which nothing brings together again. Every such step asks our servers, so that is where one is first:
//
//	holder    the network's identity with the highest sidecar_identity.storage_holder_n. Each change writes the next number on
//	          the new holder's row, so the storage may come back to a device that had it before. A network of which nothing was
//	          said has none
//	move      as a move ends, before the device that had the storage stops for the new one, an Owner's device says who has it
//	          (POST /sidecar/storage-holder, sidecar_storage_holder_model.go), and nobody is signed out. A move home from our
//	          servers says it as they let go of it (config_log_handback.go)
//	lost      storage_to in the signed removal of the lost holder names the device that goes on (network_client_remove_signed.go).
//	          Both are written in the removal's transaction, or neither is. While another device that stands has the storage
//	          than the one removed, nothing is removed, and the refusal names that one. A device that came by an auth key
//	          removes no other, and hears the same of a holder that is still signed in: it restores an old export, and
//	          whoever does that has to be asked (readStorageHolderForAuthKey)
//	again     the holder named once more changes nothing, so a lost answer is asked for again
//	enclave   storage_enclave_id beside it: the enclave whose start the holder is. Each start has an identity of its own, and
//	          the next one goes on from any of them
//	in turn   one network's holder is read and written under one advisory lock, taken before any identity's row lock
//
// Our servers learn from it which device has the storage, and nothing of what it stores.

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// The device that has a network's own storage.
type storageHolder struct {
	sidecarId server.Id
	// the enclave whose start it is, nil for any other device
	enclaveId *server.Id
}

// Whether the storage may go on from one of from, each a device or an enclave.
func (self *storageHolder) isOneOf(from []server.Id) bool {
	return slices.Contains(from, self.sidecarId) || self.enclaveId != nil && slices.Contains(from, *self.enclaveId)
}

// The network's holder, standing or not, nil where nothing was said of one. Until the transaction ends no other writes it. The
// caller then locks its identity with the others it needs.
func lockStorageHolderInTx(ctx context.Context, tx server.PgTx, networkId server.Id) *storageHolder {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"storage-holder:"+networkId.String(),
	))
	holder := &storageHolder{}
	err := tx.QueryRow(
		ctx,
		`
			SELECT sidecar_id, storage_enclave_id
			FROM sidecar_identity
			WHERE network_id = $1 AND storage_holder_n IS NOT NULL
			ORDER BY storage_holder_n DESC
			LIMIT 1
		`,
		networkId,
	).Scan(&holder.sidecarId, &holder.enclaveId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	return holder
}

// Writes sidecarId as the network's holder, under lockStorageHolderInTx's lock. enclaveId is the enclave whose start it is, nil
// for any other device.
func writeStorageHolderInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id, enclaveId *server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE sidecar_identity
			SET
				storage_holder_n = 1 + COALESCE((SELECT MAX(storage_holder_n) FROM sidecar_identity WHERE network_id = $1), 0),
				storage_enclave_id = $3
			WHERE network_id = $1 AND sidecar_id = $2
		`,
		networkId,
		sidecarId,
		enclaveId,
	))
}

// Has the storage go on at sidecarId, from any of from. holder is lockStorageHolderInTx's, and active are the locked identities
// that stand. Answers the device that has the storage by now where it is another one that stands, with nothing written.
func moveStorageHolderInTx(ctx context.Context, tx server.PgTx, networkId server.Id, holder *storageHolder, active []server.Id, from []server.Id, sidecarId server.Id, enclaveId *server.Id) (other *server.Id) {
	if holder != nil {
		if holder.sidecarId == sidecarId {
			return nil
		}
		if slices.Contains(active, holder.sidecarId) && !holder.isOneOf(from) {
			return &holder.sidecarId
		}
	}
	writeStorageHolderInTx(ctx, tx, networkId, sidecarId, enclaveId)
	return nil
}

// Has successorId go on with the storage in the place of lostId, whose removal is in the same transaction. A refusal's result,
// with nothing written, where another device has it.
func takeStorageHolderInTx(ctx context.Context, tx server.PgTx, networkId server.Id, holder *storageHolder, active []server.Id, lostId server.Id, successorId server.Id) *RemoveNetworkClientResult {
	if successorId == lostId || !slices.Contains(active, successorId) {
		return removeClientSignedRefusal(RemoveClientSignedCodeStorageTo, "The storage can only go on at another active device of the network.")
	}
	if other := moveStorageHolderInTx(ctx, tx, networkId, holder, active, []server.Id{lostId}, successorId, nil); other != nil {
		return storageTakenRefusal(other)
	}
	return &RemoveNetworkClientResult{}
}

func storageTakenRefusal(other *server.Id) *RemoveNetworkClientResult {
	result := removeClientSignedRefusal(RemoveClientSignedCodeStorageTaken, "Another device has the network's storage.")
	result.Error.SuccessorId = other
	return result
}

// The device that has the storage by now where caller, which came by an auth key, asks to go on at successorId in the place of
// lostId. Whoever has the key has such a client before anybody let its device in, so only an Owner's hears it, and nothing but
// this id. It is nil unless the device stands and has an active client: one that its person took out at ur.io would otherwise be
// named for ever, and no restore could go on. Writes nothing.
func readStorageHolderForAuthKey(ctx context.Context, networkId server.Id, caller *removeClientSignedCaller, lostId server.Id, successorId server.Id) (other *server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		other = nil
		ownerId, found := lockRemoveClientSignedNetworkInTx(ctx, tx, networkId)
		if !found || lockRemoveClientSignedCallerRoleInTx(ctx, tx, networkId, ownerId, caller, server.NowUtc()) != NetworkMemberRoleOwner {
			return
		}
		holder := lockStorageHolderInTx(ctx, tx, networkId)
		if holder == nil || holder.sidecarId == caller.sidecarId || holder.isOneOf([]server.Id{lostId, successorId}) {
			return
		}
		holderIds := []server.Id{holder.sidecarId}
		if _, active := lockRemoveClientSignedIdentitiesInTx(ctx, tx, networkId, holderIds); len(active) == 0 {
			return
		}
		if 0 < len(readRemoveClientSignedActiveClientIdsInTx(ctx, tx, networkId, holderIds)) {
			other = &holder.sidecarId
		}
	}, server.TxReadCommitted) // as in the removal: a holder written while this waited for the lock is read
	return
}

// Whether the network's own devices have its storage: its log is local, and no copy of it waits here that our servers didn't
// let go of yet, as after a plan that ended. Read fresh.
func networkStorageAtHome(ctx context.Context, networkId server.Id) (atHome bool, returnErr error) {
	local, inGrace, err := removeClientSignedLogLocal(ctx, networkId)
	if err != nil || !local || !inGrace {
		return local, err
	}
	return NetworkLogReleased(ctx, networkId)
}

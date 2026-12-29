package model

// POST /sidecar/storage-holder: an Owner's device says which device has the network's own storage from now on (owner decision
// 1661). Nobody is signed out by it. It comes before the storage changes hands: the device that had it stops for the new one,
// or an enclave's disk opens, only once our servers have this, so whoever asks later for the place of the old one is refused
// with the new one's name (network_client_remove_signed_storage.go).
//
//	signed   the caller's own Signed IndexerSet that names the holder, store set and the scope the network's, under a purpose
//	         of its own, so it is no statement of the network's log (sidecar's storage_holder_api.go). With enclave_id where
//	         the holder is a start of that enclave
//	from     the devices and enclaves that the storage may come from, as the caller knows it. Another standing device that has
//	         it refuses the call: the caller hasn't heard of a later change. With none it is written only where nothing was
//	         said yet, as when a first move begins
//	caller   an untagged, lasting device of the network with an active identity whose person is the network's Owner, by our
//	         rows. In a Team, and for one that came by an auth key, one that the network let in (sidecar_let_in_model.go). No
//	         presence key is asked: a move ends by itself, long after its person confirmed it, and nothing is opened by this
//	holder   an active identity of the network's
//
// A refusal answers in the 200's error object with its code, as remove-client's does. The same call again changes nothing.

import (
	"slices"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// How many devices and enclaves one call may name as those the storage comes from.
const sidecarStorageHolderFromMaxCount = 8

type SidecarStorageHolderArgs struct {
	Signed []byte      `json:"signed"`
	From   []server.Id `json:"from,omitempty"`
}

type SidecarStorageHolderResult struct {
	Error *SidecarStorageHolderError `json:"error,omitempty"`
}

type SidecarStorageHolderError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
	// for storage_taken, the device that has the storage
	SuccessorId *server.Id `json:"successor_id,omitempty"`
}

func sidecarStorageHolderRefusal(code string, message string) *SidecarStorageHolderResult {
	return &SidecarStorageHolderResult{Error: &SidecarStorageHolderError{Message: message, Code: code}}
}

// Writes who has the storage (the file header). An error is api's own, and the device asks again.
func PostSidecarStorageHolder(storageHolder *SidecarStorageHolderArgs, clientSession *session.ClientSession) (result *SidecarStorageHolderResult, returnErr error) {
	ctx, byJwt := clientSession.Ctx, clientSession.ByJwt
	networkId := byJwt.NetworkId
	if len(storageHolder.Signed) == 0 || sidecarStorageHolderFromMaxCount < len(storageHolder.From) {
		return sidecarStorageHolderRefusal(RemoveClientSignedCodeBadRequest, "The call names no holder, or too many devices before it."), nil
	}
	refusedCaller := sidecarStorageHolderRefusal(RemoveClientSignedCodeCallerRefused, "Only an Owner's own device says which device has the storage.")
	if byJwt.ClientId == nil || ClientCredentialRefusesAdmin(ctx, byJwt) {
		return refusedCaller, nil
	}
	atHome, err := networkStorageAtHome(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if !atHome {
		return sidecarStorageHolderRefusal(RemoveClientSignedCodeNotLocal, "The network's storage is with our servers."), nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		result = &SidecarStorageHolderResult{}
		ownerId, found := lockRemoveClientSignedNetworkInTx(ctx, tx, networkId)
		if !found {
			result = refusedCaller
			return
		}
		present := lockStorageHolderInTx(ctx, tx, networkId)
		caller := readRemoveClientSignedCaller(ctx, tx, networkId, *byJwt.ClientId, true)
		if caller == nil || caller.identityAlg != SidecarIdentityAlgDouble {
			result = refusedCaller
			return
		}
		named, err := sidecar.VerifyStorageHolder(storageHolder.Signed, sidecar.Id(networkId), sidecar.Id(caller.sidecarId), caller.identityPublicKey)
		if err != nil {
			result = sidecarStorageHolderRefusal(RemoveClientSignedCodeSignedInvalid, "The statement isn't one of the caller's that names a holder of the network's storage.")
			return
		}
		holderId := server.Id(named.HolderId)
		lockedSidecarIds := []server.Id{caller.sidecarId, holderId}
		if present != nil {
			lockedSidecarIds = append(lockedSidecarIds, present.sidecarId)
		}
		_, active := lockRemoveClientSignedIdentitiesInTx(ctx, tx, networkId, lockedSidecarIds)
		if !slices.Contains(active, caller.sidecarId) {
			result = refusedCaller
			return
		}
		if lockRemoveClientSignedCallerRoleInTx(ctx, tx, networkId, ownerId, caller, server.NowUtc()) != NetworkMemberRoleOwner {
			result = sidecarStorageHolderRefusal(RemoveClientSignedCodeForbidden, "Only an Owner says which device has the storage.")
			return
		}
		if ownerId == nil || caller.authKey {
			device, deviceUserId := getSidecarLetInDeviceInTx(ctx, tx, networkId, caller.sidecarId)
			if device == nil || deviceUserId != caller.ownerUserId {
				result = sidecarStorageHolderRefusal(RemoveClientSignedCodeNotLetIn, "The network hasn't let this device in yet.")
				return
			}
		}
		if !slices.Contains(active, holderId) {
			result = sidecarStorageHolderRefusal(RemoveClientSignedCodeStorageTo, "The storage can only be at an active device of the network.")
			return
		}
		var enclaveId *server.Id
		if named.EnclaveId != nil {
			enclaveId = (*server.Id)(named.EnclaveId)
		}
		if other := moveStorageHolderInTx(ctx, tx, networkId, present, active, storageHolder.From, holderId, enclaveId); other != nil {
			result = sidecarStorageHolderRefusal(RemoveClientSignedCodeStorageTaken, "Another device has the network's storage.")
			result.Error.SuccessorId = other
		}
	}, server.TxReadCommitted)
	return result, nil
}

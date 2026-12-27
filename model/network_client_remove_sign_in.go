package model

// What the removal of a device ends beside its sidecar: the sign-in it lived on, for good (owner decisions 1584 and
// 1592). One rule for a network that keeps its log itself, whose signed removal api takes
// (network_client_remove_signed.go), and for one whose log our servers hold (config_log_effects.go).
//
//	what     the app's own client, whose child an app's sidecar is, is deactivated with its descendants, and the session
//	         of the sign-in is ended (session.JournalSessionRemovalInTx). So nothing of that sign-in mints the next
//	         sidecar, which on Community no approval would hold back. An inactive client never comes back, also once its
//	         row is reaped, and an ended session is refused for as long as a credential of it could be accepted
//	whose    as the sidecar's bindings name it (session/session_sidecar_binding.go), so also for a device whose Sidecar
//	         has rested for more than 30 days, whose client is reaped. A binding names none for a tagged or ephemeral
//	         device, one that came by an auth key and a sidecar's child
//	when     the removal is a person's, who names the device: lost or compromise, or its member's removal. `removed` is
//	         what a device says of itself as it leaves, whose app stays signed in, and what tidies away a browser's old
//	         Workers (sidecar's identity_act_stale.go and identity_cleanup.go), which nobody is asked about
//	signer   whatever the signer itself lives on stays, its app's client and its session
//	admits   a client or session that another device lives on stays too, where the signer's log admits that device with
//	         the removal in it: the one that took this one's place as the person started over on the same app, also
//	         where its Sidecar has rested so long that its client is reaped, which its newest binding stands for. By the
//	         log alone, never by api's rows: whoever holds the removed device can bind a second one, which nobody let
//	         in. After compromise nothing stays: somebody may hold the sign-in itself
//	told     what the removal of a device would end, before a person confirms it, is found by this same rule
//	         (network_client_remove_sign_in_preview.go)
//
// The order in a transaction: lockRemovedSignInsInTx before the sidecars go, since every walk down the tree locks an
// app's client before its sidecar's, endInTx after, and enforce once it committed, which recovery does where the process
// is gone.

import (
	"context"
	"slices"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// One removal, as it bears on sign-ins.
type signInRemoval struct {
	networkId server.Id
	// the devices whose sign-ins end; the signer's own is never one
	sidecarIds []server.Id
	// the sidecar that signed it, nil for none, and the client and session its request came with, where one did
	signerSidecarId *server.Id
	signerClientId  *server.Id
	signerSessionId *server.Id
	// the devices that the log admits with the removal in it, none after compromise
	admittedSidecarIds []server.Id
}

// The sign-ins that end with a removal.
type removedSignIns struct {
	networkId server.Id
	// the apps' own clients, locked and active, and the sessions
	deviceClientIds []server.Id
	sessionIds      []server.Id
	// the sessions' ends, journaled
	operationIds []server.Id
}

// Whether the removal of a device for reason ends its sign-in (the file header). A reason nobody knows does.
func revokeReasonEndsSignIn(reason bridge.SidecarRevokeReason) bool {
	switch reason {
	case bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REAPED,
		bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_UNPAIRED:
		return false
	}
	return true
}

// Finds what removal ends of its devices' sign-ins and locks their apps' clients until the transaction ends, so that no
// sign-in moves one to another session meanwhile.
func lockRemovedSignInsInTx(ctx context.Context, tx server.PgTx, removal *signInRemoval) *removedSignIns {
	signIns := &removedSignIns{networkId: removal.networkId}
	sidecarIds := slices.DeleteFunc(slices.Clone(removal.sidecarIds), func(sidecarId server.Id) bool {
		return removal.signerSidecarId != nil && sidecarId == *removal.signerSidecarId
	})
	if len(sidecarIds) == 0 || !server.SidecarMg1Linked() {
		return signIns
	}
	add := func(ids []server.Id, id *server.Id) []server.Id {
		if id == nil || slices.Contains(ids, *id) {
			return ids
		}
		return append(ids, *id)
	}

	deviceClientIds, sessionIds := []server.Id{}, []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity_binding.device_client_id, sidecar_identity_binding.session_id
			FROM sidecar_identity_binding
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
			WHERE sidecar_identity_binding.sidecar_id = ANY($1) AND sidecar_identity.network_id = $2
			ORDER BY sidecar_identity_binding.sidecar_id, sidecar_identity_binding.generation
		`,
		sidecarIds,
		removal.networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var deviceClientId, sessionId *server.Id
			server.Raise(result.Scan(&deviceClientId, &sessionId))
			deviceClientIds = add(deviceClientIds, deviceClientId)
			sessionIds = add(sessionIds, sessionId)
		}
	})
	if len(deviceClientIds) == 0 && len(sessionIds) == 0 {
		return signIns
	}

	// what stays: the signer's, by every binding of its and by its request, and what an admitted device lives on now, by
	// its active clients or, once they are reaped, by its newest binding
	admittedSidecarIds := slices.DeleteFunc(slices.Clone(removal.admittedSidecarIds), func(sidecarId server.Id) bool {
		return slices.Contains(sidecarIds, sidecarId)
	})
	keptClientIds, keptSessionIds := add(nil, removal.signerClientId), add(nil, removal.signerSessionId)
	result, err = tx.Query(
		ctx,
		`
			SELECT
				sidecar_identity_binding.device_client_id,
				sidecar_identity_binding.session_id,
				network_client.client_id,
				network_client.source_client_id
			FROM sidecar_identity_binding
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
			LEFT JOIN network_client ON
				network_client.client_id = sidecar_identity_binding.client_id AND
				network_client.network_id = sidecar_identity.network_id
			WHERE
				sidecar_identity.network_id = $1 AND
				(
					sidecar_identity_binding.sidecar_id = $2 OR
					sidecar_identity_binding.sidecar_id = ANY($3) AND
						sidecar_identity.status = $4 AND
						(sidecar_identity_binding.device_client_id IS NOT NULL OR sidecar_identity_binding.session_id IS NOT NULL) AND
						(
							network_client.active OR
							network_client.client_id IS NULL AND
								sidecar_identity_binding.generation = (
									SELECT MAX(newest.generation)
									FROM sidecar_identity_binding newest
									WHERE newest.sidecar_id = sidecar_identity_binding.sidecar_id
								)
						)
				)
		`,
		removal.networkId,
		removal.signerSidecarId,
		admittedSidecarIds,
		SidecarIdentityStatusActive,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var deviceClientId, sessionId, clientId, sourceClientId *server.Id
			server.Raise(result.Scan(&deviceClientId, &sessionId, &clientId, &sourceClientId))
			for _, keptClientId := range []*server.Id{deviceClientId, clientId, sourceClientId} {
				keptClientIds = add(keptClientIds, keptClientId)
			}
			keptSessionIds = add(keptSessionIds, sessionId)
		}
	})

	deviceClientIds = slices.DeleteFunc(deviceClientIds, func(clientId server.Id) bool {
		return slices.Contains(keptClientIds, clientId)
	})
	signIns.deviceClientIds, err = lockActiveNetworkClientsInTx(ctx, tx, deviceClientIds, removal.networkId)
	server.Raise(err)
	// an app may have signed in again since its sidecar last ran, so its client's own session counts too
	clientSessionIds := func(clientIds []server.Id) (ids []server.Id) {
		result, err := tx.Query(
			ctx,
			`
				SELECT DISTINCT session_id
				FROM network_client
				WHERE client_id = ANY($1) AND network_id = $2 AND session_id IS NOT NULL
				ORDER BY session_id
			`,
			clientIds,
			removal.networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sessionId server.Id
				server.Raise(result.Scan(&sessionId))
				ids = append(ids, sessionId)
			}
		})
		return
	}
	for _, sessionId := range clientSessionIds(keptClientIds) {
		keptSessionIds = add(keptSessionIds, &sessionId)
	}
	for _, sessionId := range clientSessionIds(deviceClientIds) {
		sessionIds = add(sessionIds, &sessionId)
	}
	signIns.sessionIds = slices.DeleteFunc(sessionIds, func(sessionId server.Id) bool {
		return slices.Contains(keptSessionIds, sessionId)
	})
	return signIns
}

// Ends them, in the transaction that locked them.
func (self *removedSignIns) endInTx(ctx context.Context, tx server.PgTx) {
	if 0 < len(self.deviceClientIds) {
		_, err := deactivateNetworkClientsInTx(withRemovalReason(ctx, sidecar.RevocationReasonRemoved), tx, self.deviceClientIds, self.networkId)
		server.Raise(err)
	}
	for _, sessionId := range self.sessionIds {
		operationId := server.NewId()
		server.Raise(session.JournalSessionRemovalInTx(ctx, tx, self.networkId, operationId, sessionId))
		self.operationIds = append(self.operationIds, operationId)
	}
}

// Once the transaction committed: refuses the sessions' credentials from now on. What fails here is left to recovery,
// which finds the journal (RecoverSessionOperations).
func (self *removedSignIns) enforce(ctx context.Context) {
	for _, operationId := range self.operationIds {
		if _, err := session.EnforceSessionOperation(ctx, self.networkId, operationId); err != nil {
			glog.Infof("[nc]network %s: the end of a removed device's sign-in waits for recovery: %s\n", self.networkId, err)
		}
	}
}

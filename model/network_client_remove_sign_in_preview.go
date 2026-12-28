package model

// What a device's removal would do to the sign-in that its app lives on, asked before a person confirms it, so that the
// question says "it's also signed out" only where that comes true (owner decision 1592). The answer is the removal's own
// rule, run and not carried out (network_client_remove_sign_in.go), for the devices that the asker's verified log admits,
// so the two can't part. It names no other device, no client and no session.

import (
	"context"
	"errors"
	"slices"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Whether the removal of a device signs its app out, by why it is removed.
type RemovalSignOut struct {
	// as lost, or for any other reason but the next one
	Lost bool
	// as used by somebody else, which spares no other device of the same app
	Compromise bool
}

// What the removal of sidecarId, signed by the caller's own sidecar, would do, with the devices that the caller's log
// admits without it. Nothing where that removal is refused at api, or the app is signed out already. False for a caller
// who could sign none. An error is no answer: the session store or the network's state can't be read.
func PreviewRemovalSignOut(clientSession *session.ClientSession, sidecarId server.Id, admittedSidecarIds []server.Id) (*RemovalSignOut, bool, error) {
	ctx := clientSession.Ctx
	networkId, callerClientId := clientSession.ByJwt.NetworkId, clientSession.ByJwt.ClientId
	if !server.SidecarMg1Linked() || callerClientId == nil || ClientCredentialRefusesAdmin(ctx, clientSession.ByJwt) {
		return nil, false, nil
	}
	local, _, err := removeClientSignedLogLocal(ctx, networkId)
	if err != nil {
		return nil, false, err
	}
	signOut, found := &RemovalSignOut{}, false
	var deviceClientId, sessionId *server.Id
	var lost, compromise *removedSignIns
	server.Tx(ctx, func(tx server.PgTx) {
		signOut, found = &RemovalSignOut{}, false
		deviceClientId, sessionId, lost, compromise = nil, nil, nil, nil
		ownerId, networkFound := lockRemoveClientSignedNetworkInTx(ctx, tx, networkId)
		caller := readRemoveClientSignedCaller(ctx, tx, networkId, *callerClientId, false)
		if !networkFound || caller == nil {
			return
		}
		found = true
		if local && caller.authKey && caller.sidecarId != sidecarId {
			// api takes no such removal, and the app stays signed in
			return
		}
		memberId, bound := readRemoveClientSignedSidecarMemberInTx(ctx, tx, networkId, sidecarId)
		if !bound {
			return
		}
		role := lockRemoveClientSignedCallerRoleInTx(ctx, tx, networkId, ownerId, caller, server.NowUtc())
		ownMember := role != "" && memberId != nil && *memberId == caller.memberId
		if !ownMember && !slices.Contains(removeClientSignedAdminRoles, role) {
			return
		}
		deviceClientId, sessionId = newestSidecarBindingSignInInTx(ctx, tx, networkId, sidecarId)
		removal := &signInRemoval{
			networkId:       networkId,
			sidecarIds:      []server.Id{sidecarId},
			signerSidecarId: &caller.sidecarId,
			signerClientId:  callerClientId,
			signerSessionId: clientSession.ByJwt.SessionId,
		}
		compromise = lockRemovedSignInsInTx(ctx, tx, removal)
		removal.admittedSidecarIds = admittedSidecarIds
		lost = lockRemovedSignInsInTx(ctx, tx, removal)
	}, server.TxReadCommitted)
	if lost == nil || compromise == nil {
		return signOut, found, nil
	}
	// a session that ended before has nobody left to sign out
	sessionLive := false
	if sessionId != nil {
		switch err := session.CheckSession(ctx, networkId, *sessionId); {
		case err == nil:
			sessionLive = true
		case !errors.Is(err, session.ErrSessionRevoked):
			return nil, false, err
		}
	}
	signOut.Lost = lost.signsOut(deviceClientId, sessionId, sessionLive)
	signOut.Compromise = compromise.signsOut(deviceClientId, sessionId, sessionLive)
	return signOut, true, nil
}

// Whether the app that lives on the client and the session is signed out with these: its own client goes, or its
// session, where that is still live.
func (self *removedSignIns) signsOut(deviceClientId *server.Id, sessionId *server.Id, sessionLive bool) bool {
	return deviceClientId != nil && slices.Contains(self.deviceClientIds, *deviceClientId) ||
		sessionLive && slices.Contains(self.sessionIds, *sessionId)
}

// The sign-in that the device's newest binding names, nil each for none.
func newestSidecarBindingSignInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id) (deviceClientId *server.Id, sessionId *server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity_binding.device_client_id, sidecar_identity_binding.session_id
			FROM sidecar_identity_binding
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
			WHERE sidecar_identity_binding.sidecar_id = $1 AND sidecar_identity.network_id = $2
			ORDER BY sidecar_identity_binding.generation DESC
			LIMIT 1
		`,
		sidecarId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&deviceClientId, &sessionId))
		}
	})
	return
}

package model

// The rows of POST /sidecar/waiting-refuse (D-UI-69, TM3; owner decision 1452): a device that waits to be let in leaves
// its network's list, where a person said on a device of theirs that they don't know it.
//
//	who      whoever the device is asked about: its own member, on another device of theirs; an Owner, Admin or IT admin
//	         of the team, who may let it in; and, where the server asked the network's log, the member who invited its
//	         person, whose device alone may let it in (D-UI-83). The caller is an active, untagged, top-level client
//	         bound to an active sidecar of the network, as a signed removal's is (network_client_remove_signed.go),
//	         and none that came by an auth key; its member's role is the server's row
//	effect   the active clients the waiting sidecar is bound to are deactivated with their descendants, as
//	         POST /network/remove-client does, and with them goes the join its person's invite had it send. An admin
//	         event names the two devices
//	kept     the sidecar's identity stays active and no statement is signed: the device can sign in again, bind the
//	         client it gets then and wait once more
//
// Whether the network let the device in is the log's to say, which the controller asks before this runs, and logAsked
// says that it answered. A device that is let in between that answer and this transaction loses its client and has to
// sign in again, and is in then. Where the network keeps its log itself nobody answers: the server can't tell a device
// that waits from one that is in, and an invite's join outlives the device's admission there. So an inviter has no right
// by it, and a device is refused by whoever may take it out with a signed removal alone.

import (
	"context"
	"slices"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event of a refused device, its actor the device it was refused on and its target the refused one.
const AdminEventActionSidecarWaitingRefuse = "sidecar.waiting_refuse"

// What came of a refusal.
type SidecarWaitingRefusal int

const (
	SidecarWaitingRefused SidecarWaitingRefusal = iota
	// The caller is no device of a member that stands.
	SidecarWaitingRefusalCaller
	// The device is not the caller's to refuse.
	SidecarWaitingRefusalForbidden
	// The network has no such device, or it has no client any more.
	SidecarWaitingRefusalNotWaiting
)

// The sidecars that refusing sidecarId would cut off: itself, and every one bound to an active descendant of its active
// clients. The descendants are read whole, also of a client minted just now, as a waiting device's is, which a removal's
// read before its locks leaves to the one under them (descendantPrewalk).
func GetSidecarsRefusedWith(ctx context.Context, networkId server.Id, sidecarId server.Id) []server.Id {
	sidecarIds := []server.Id{sidecarId}
	server.Tx(ctx, func(tx server.PgTx) {
		sidecarIds = []server.Id{sidecarId}
		parentClientIds := readRemoveClientSignedActiveClientIdsInTx(ctx, tx, networkId, sidecarIds)
		childClientIds := []server.Id{}
		seenClientIds := map[server.Id]bool{}
		for depth := 0; depth < session.ClientAncestryDepthLimit && 0 < len(parentClientIds); depth += 1 {
			generationClientIds, err := readActiveChildClientIdsInTx(ctx, tx, parentClientIds, networkId, nil)
			server.Raise(err)
			parentClientIds = nil
			for _, clientId := range generationClientIds {
				if !seenClientIds[clientId] {
					seenClientIds[clientId] = true
					childClientIds = append(childClientIds, clientId)
					parentClientIds = append(parentClientIds, clientId)
				}
			}
		}
		if len(childClientIds) == 0 {
			return
		}
		result, err := tx.Query(
			ctx,
			`SELECT DISTINCT sidecar_id FROM sidecar_identity_binding WHERE client_id = ANY($1) AND sidecar_id <> $2`,
			childClientIds,
			sidecarId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var childSidecarId server.Id
				server.Raise(result.Scan(&childSidecarId))
				sidecarIds = append(sidecarIds, childSidecarId)
			}
		})
	}, server.TxReadCommitted)
	return sidecarIds
}

// Whether the member made the invite that the waiting device's person joined by, whose proof the device sent.
func sidecarInvitedByInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id, memberId server.Id) bool {
	if !server.SidecarMg6Linked() || memberId == (server.Id{}) {
		return false
	}
	invited := false
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_invite_join
				INNER JOIN network_invite ON
					network_invite.invite_id = network_invite_join.invite_id AND
					network_invite.network_id = network_invite_join.network_id AND
					network_invite.accept_member_id = network_invite_join.member_id
				WHERE
					network_invite_join.network_id = $1 AND
					network_invite_join.sidecar_id = $2 AND
					network_invite.inviter_member_id = $3
			)
		`,
		networkId,
		sidecarId,
		memberId,
	).Scan(&invited))
	return invited
}

// Takes sidecarId off networkId's list for the device callerClientId is bound to (the file header). logAsked is whether
// the network's log answered that it names neither sidecarId nor one that goes with it.
func RefuseWaitingSidecar(ctx context.Context, networkId server.Id, callerClientId server.Id, sidecarId server.Id, logAsked bool) SidecarWaitingRefusal {
	var caller *removeClientSignedCaller
	server.Db(ctx, func(conn server.PgConn) {
		caller = readRemoveClientSignedCaller(ctx, conn, networkId, callerClientId, false)
	})
	if caller == nil || caller.authKey {
		return SidecarWaitingRefusalCaller
	}
	removeCtx := withSessionFreePath(ctx, session.SessionFreePathRemoveClient)
	refusal := SidecarWaitingRefused
	var clientIds []server.Id
	// read committed and in the signed removal's order of locks, so that each read after an identity's lock sees a
	// rebind that committed while this waited
	server.Tx(ctx, func(tx server.PgTx) {
		refusal, clientIds = SidecarWaitingRefused, nil
		ownerId, found := lockRemoveClientSignedNetworkInTx(ctx, tx, networkId)
		if !found {
			refusal = SidecarWaitingRefusalCaller
			return
		}
		role := lockRemoveClientSignedCallerRoleInTx(ctx, tx, networkId, ownerId, caller, server.NowUtc())
		_, active := lockRemoveClientSignedIdentitiesInTx(ctx, tx, networkId, []server.Id{sidecarId, caller.sidecarId})
		current := readRemoveClientSignedCaller(ctx, tx, networkId, callerClientId, true)
		if role == "" || !slices.Contains(active, caller.sidecarId) || current == nil || current.sidecarId != caller.sidecarId ||
			current.ownerUserId != caller.ownerUserId || current.memberId != caller.memberId {
			refusal = SidecarWaitingRefusalCaller
			return
		}
		memberId, found := readRemoveClientSignedSidecarMemberInTx(ctx, tx, networkId, sidecarId)
		if !found || !slices.Contains(active, sidecarId) || sidecarId == caller.sidecarId {
			refusal = SidecarWaitingRefusalNotWaiting
			return
		}
		ownMember := memberId != nil && *memberId == caller.memberId
		if !ownMember && !slices.Contains(removeClientSignedAdminRoles, role) &&
			(!logAsked || !sidecarInvitedByInTx(ctx, tx, networkId, sidecarId, caller.memberId)) {
			refusal = SidecarWaitingRefusalForbidden
			return
		}
		clientIds = readRemoveClientSignedActiveClientIdsInTx(ctx, tx, networkId, []server.Id{sidecarId})
		if len(clientIds) == 0 {
			refusal = SidecarWaitingRefusalNotWaiting
			return
		}
		_, err := deactivateNetworkClientsInTx(removeCtx, tx, clientIds, networkId)
		server.Raise(err)
		AddAdminEventInTx(ctx, tx, &AdminEvent{
			NetworkId:  networkId,
			ActorKind:  AdminEventActorSidecar,
			ActorId:    &caller.sidecarId,
			Action:     AdminEventActionSidecarWaitingRefuse,
			TargetKind: AdminEventTargetSidecar,
			TargetId:   &sidecarId,
			Result:     AdminEventResultOk,
		})
	}, server.TxReadCommitted)
	if refusal != SidecarWaitingRefused {
		return refusal
	}
	glog.Infof("[nc]network %s: sidecar %s refused the waiting sidecar %s, %d clients\n", networkId, caller.sidecarId, sidecarId, len(clientIds))
	// the removal committed whatever this does: a failure leaves a slot to free when its registration expires
	for _, clientId := range clientIds {
		server.HandleError(func() {
			releaseRemovedClientSlot(ctx, networkId, clientId)
		})
	}
	return refusal
}

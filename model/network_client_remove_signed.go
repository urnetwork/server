package model

// POST /network/remove-client {signed} (§7.10's Community paragraph, D-TEAM-38; owner decision 816's answer 15;
// question storage-plan-remove-client-signed, QD-1568; storage-community-api). On Community api holds no log of the
// network, so a revocation lands only in the network's local store, which applies it at its next config apply and may
// be away. The device that signs one therefore also posts it here, in the same act (sidecar's identity_remove_api.go),
// and api ends the subject's reach at once, by its own rows alone:
//
//	statement  a Signed SidecarRevoke, a MemberRevoke, or an AuthorityProposal carrying either (a revocation that
//	           needs more than one signer, §7.5's k), as its bytes were signed, purpose authority: what sidecar's
//	           sidecarRemovesAtApi posts; every header it holds names the caller's network
//	signer     the caller's own sidecar: signer_id names the sidecar the caller's client is bound to, with no key_id,
//	           and the signature verifies under that sidecar's identity key as api's sidecar_identity holds it
//	caller     a client token of an untagged, non-ephemeral, top-level client of the network, active and bound to a
//	           sidecar of the network whose identity is active
//	network    one whose log is in a local store (NetworkLogLocal), a downgrade's grace included, since api's frozen
//	           copy takes no revocation either; a network whose log is api's applies its revocations from that log
//	           (config_log_effects.go) and refuses one here
//	subject    a SidecarRevoke's sidecar of the network, never for reason unpaired, which leaves its device a client
//	           of the network (D-ACL-29), or each sidecar of the network that a MemberRevoke's member's devices are
//	           bound to; each of the caller's own member, or any where the caller's member holds Owner, Admin or IT
//	           admin in api's rows (ResolveNetworkSignIn)
//	effect     a sidecar-kind removal of each subject sidecar in one transaction (removeConfigSidecarInTx): its bound
//	           active clients deactivated with their descendants, then §7.10's chain, which turns its identity
//	           revoked and owes its rev/ objects; then the removed clients' slots are freed, as remove-client's are
//	kept       the admin event alone, its request id derived from the statement's id (sidecar.StatementId), never
//	           the statement: a retry of the same bytes, which the device sends until api answers, finds the event
//	           and applies nothing twice
//
// A refusal answers in the 200's error object with its code, and the device drops the statement's record; a read that
// fails answers 5xx, which the device asks again past (sidecar's sidecarRemoveAnswered). Pro and Team are unchanged: a
// request without signed is remove-client as before.
//
// Also here, an ephemeral reap on such a network (§7.10's ephemeral reap; T33): the reap deactivates the client as
// anywhere, and the tick that would carry the reap into api's log, whose effects revoke the sidecar on Pro and Team,
// has no log to land in, so the reap itself revokes the reaped client's sidecar in its own transaction.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The codes of remove-client {signed}'s refusals, beside the message in the 200's error object.
const (
	// The request is malformed: it names a client_id beside signed.
	RemoveClientSignedCodeBadRequest = "bad_request"
	// The network's log is api's, whose own effects remove a revoked client.
	RemoveClientSignedCodeNotLocal = "not_local"
	// The caller is no active, untagged, non-ephemeral sidecar client of the network with an active identity.
	RemoveClientSignedCodeCallerRefused = "caller_refused"
	// The bytes are no Signed SidecarRevoke, MemberRevoke or AuthorityProposal carrying one, are not signed by the
	// caller's sidecar, do not verify under its identity key, or name another network.
	RemoveClientSignedCodeSignedInvalid = "signed_invalid"
	// An unpairing leaves its device a client of the network (D-ACL-29).
	RemoveClientSignedCodeUnpaired = "unpaired"
	// The subject is no sidecar or member of the network.
	RemoveClientSignedCodeNoSubject = "no_subject"
	// The subject is not of the caller's member, and the caller's member holds no Owner, Admin or IT admin role.
	RemoveClientSignedCodeForbidden = "forbidden"
)

// The admin event of a signed removal, its actor the signer's sidecar and its target the subject sidecar or member.
const AdminEventActionClientRemoveSigned = "client.remove_signed"

// The roles whose member may remove any sidecar or member of the network by a signed removal (D-TEAM-38).
var removeClientSignedAdminRoles = []NetworkMemberRole{
	NetworkMemberRoleOwner,
	NetworkMemberRoleAdmin,
	NetworkMemberRoleItAdmin,
}

// Whether the network's log is in a local store, which a test replaces.
var removeClientSignedLogLocal = NetworkLogLocal

// A refusal of remove-client {signed}, answered in the 200.
func removeClientSignedRefusal(code string, message string) *RemoveNetworkClientResult {
	return &RemoveNetworkClientResult{
		Error: &RemoveNetworkClientError{
			Message: message,
			Code:    code,
		},
	}
}

// The caller of a signed removal, as api's rows hold it.
type removeClientSignedCaller struct {
	clientId          server.Id
	sidecarId         server.Id
	identityPublicKey []byte
	identityAlg       string
	// the device's user and member, nil where its owner row has none
	ownerUserId *server.Id
	memberId    *server.Id
}

// The caller's client as a signed removal takes it: an active, top-level, untagged and non-ephemeral client of the
// network, bound to a sidecar of the network whose identity is active. nil for any other.
func readRemoveClientSignedCaller(ctx context.Context, networkId server.Id, clientId server.Id) (caller *removeClientSignedCaller) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					sidecar_identity.sidecar_id,
					sidecar_identity.identity_public_key,
					sidecar_identity.identity_alg,
					network_client_owner.owner_user_id,
					network_client_owner.member_id
				FROM network_client
				INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.client_id = network_client.client_id
				INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
				WHERE
					network_client.client_id = $1 AND
					network_client.network_id = $2 AND
					network_client.active AND
					network_client.source_client_id IS NULL AND
					NOT network_client_owner.tagged AND
					NOT network_client_owner.ephemeral AND
					sidecar_identity.network_id = $2 AND
					sidecar_identity.status = $3
			`,
			clientId,
			networkId,
			SidecarIdentityStatusActive,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				caller = &removeClientSignedCaller{clientId: clientId}
				server.Raise(result.Scan(
					&caller.sidecarId,
					&caller.identityPublicKey,
					&caller.identityAlg,
					&caller.ownerUserId,
					&caller.memberId,
				))
			}
		})
	})
	return
}

// What a signed removal names once it verified: its id, its signer and its subject, a sidecar or a member.
type removeClientSignedStatement struct {
	// sidecar.StatementId of the Signed as received
	statementId [sha256.Size]byte
	signerId    server.Id
	// the outer statement's type: a revocation's own, or SIGNED_AUTHORITY_PROPOSAL
	signedType bridge.SignedType
	// a SidecarRevoke's subject
	sidecarId *server.Id
	// a MemberRevoke's subject
	memberId *server.Id
}

// The key algorithm a sidecar_identity row's identity_alg names for VerifySigned, false for one this server does not
// verify.
func removeClientSignedKeyAlg(identityAlg string) (bridge.SignedKeyAlg, bool) {
	switch identityAlg {
	case SidecarIdentityAlgEd25519:
		return bridge.SignedKeyAlgEd25519, true
	}
	return 0, false
}

// Whether header names networkId.
func removeClientSignedHeaderNames(header *bridge.StatementHeader, networkId server.Id) bool {
	headerNetworkId, err := server.IdFromBytes(header.GetNetworkId())
	return err == nil && headerNetworkId == networkId
}

// The revocation a body of signedType holds, judged against the caller's network: its subject sidecar or member, or a
// refusal's code and message. A SidecarRevoke for reason unpaired is refused.
func parseRemoveClientSignedRevocation(signedType bridge.SignedType, body []byte, networkId server.Id) (sidecarId *server.Id, memberId *server.Id, code string, message string) {
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok || purpose != bridge.SignedPurposeAuthority {
		return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement is no SidecarRevoke or MemberRevoke."
	}
	parsed, err := sidecar.ParseConfigStatement(purpose, signedType, body)
	if err != nil {
		return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement's body does not parse."
	}
	switch revocation := parsed.(type) {
	case *bridge.SidecarRevoke:
		if !removeClientSignedHeaderNames(revocation.GetHeader(), networkId) {
			return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement names another network."
		}
		if revocation.GetReason() == bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_UNPAIRED {
			return nil, nil, RemoveClientSignedCodeUnpaired, "An unpairing leaves its device a client of the network."
		}
		subjectId, err := server.IdFromBytes(revocation.GetSidecarId())
		if err != nil {
			return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement names no sidecar."
		}
		return &subjectId, nil, "", ""
	case *bridge.MemberRevoke:
		if !removeClientSignedHeaderNames(revocation.GetHeader(), networkId) {
			return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement names another network."
		}
		subjectId, err := server.IdFromBytes(revocation.GetMemberId())
		if err != nil {
			return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement names no member."
		}
		return nil, &subjectId, "", ""
	}
	return nil, nil, RemoveClientSignedCodeSignedInvalid, "The statement is no SidecarRevoke or MemberRevoke."
}

// Parses and verifies signedBytes for caller in networkId: a Signed SidecarRevoke, MemberRevoke, or an
// AuthorityProposal carrying either, signed by the caller's sidecar and verifying under its identity key. A refusal's
// code and message otherwise.
func verifyRemoveClientSigned(signedBytes []byte, networkId server.Id, caller *removeClientSignedCaller) (statement *removeClientSignedStatement, code string, message string) {
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(signedBytes, signed); err != nil {
		return nil, RemoveClientSignedCodeSignedInvalid, "The removal is not a signed statement."
	}
	signedType := bridge.SignedType(signed.GetType())
	switch signedType {
	case bridge.SignedType_SIGNED_SIDECAR_REVOKE, bridge.SignedType_SIGNED_MEMBER_REVOKE, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL:
	default:
		return nil, RemoveClientSignedCodeSignedInvalid, "The statement is no SidecarRevoke, MemberRevoke or AuthorityProposal."
	}
	// an identity key's signature: the signer's sidecar_id and no key_id (§6.9's Signers)
	signerId, err := server.IdFromBytes(signed.GetSignerId())
	if err != nil || len(signed.GetKeyId()) != 0 || signerId != caller.sidecarId {
		return nil, RemoveClientSignedCodeSignedInvalid, "A signed removal is signed by the caller's own sidecar."
	}
	keyAlg, ok := removeClientSignedKeyAlg(caller.identityAlg)
	if !ok {
		return nil, RemoveClientSignedCodeSignedInvalid, "The caller's identity key is of an algorithm this server does not verify."
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		return nil, RemoveClientSignedCodeSignedInvalid, "The statement's type has no purpose."
	}
	if err := bridge.VerifySigned(signed, purpose, signedType, keyAlg, caller.identityPublicKey); err != nil {
		return nil, RemoveClientSignedCodeSignedInvalid, "The removal does not verify under the caller's identity key."
	}
	statementId, err := sidecar.StatementId(signedBytes)
	if err != nil {
		return nil, RemoveClientSignedCodeSignedInvalid, "The removal is not a signed statement."
	}
	statement = &removeClientSignedStatement{
		statementId: statementId,
		signerId:    signerId,
		signedType:  signedType,
	}

	revocationType := signedType
	revocationBody := signed.GetBody()
	if signedType == bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL {
		parsed, err := sidecar.ParseConfigStatement(purpose, signedType, signed.GetBody())
		if err != nil {
			return nil, RemoveClientSignedCodeSignedInvalid, "The proposal's body does not parse."
		}
		proposal, ok := parsed.(*protocol.AuthorityProposal)
		if !ok || !removeClientSignedHeaderNames(proposal.GetHeader(), networkId) {
			return nil, RemoveClientSignedCodeSignedInvalid, "The proposal names another network."
		}
		revocationType = bridge.SignedType(proposal.GetStatementType())
		switch revocationType {
		case bridge.SignedType_SIGNED_SIDECAR_REVOKE, bridge.SignedType_SIGNED_MEMBER_REVOKE:
		default:
			return nil, RemoveClientSignedCodeSignedInvalid, "The proposal carries no SidecarRevoke or MemberRevoke."
		}
		revocationBody = proposal.GetStatement()
	}
	sidecarId, memberId, code, message := parseRemoveClientSignedRevocation(revocationType, revocationBody, networkId)
	if code != "" {
		return nil, code, message
	}
	statement.sidecarId = sidecarId
	statement.memberId = memberId
	return statement, "", ""
}

// The sidecar's members, by its bound clients' owner rows, and whether it is a sidecar of the network at all.
func readRemoveClientSignedSidecarMembers(ctx context.Context, networkId server.Id, sidecarId server.Id) (found bool, memberIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_client_owner.member_id
				FROM sidecar_identity
				LEFT JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
				LEFT JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
				WHERE
					sidecar_identity.sidecar_id = $1 AND
					sidecar_identity.network_id = $2
			`,
			sidecarId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				found = true
				var memberId *server.Id
				server.Raise(result.Scan(&memberId))
				if memberId != nil && !slices.Contains(memberIds, *memberId) {
					memberIds = append(memberIds, *memberId)
				}
			}
		})
	})
	return
}

// The sidecars of the network that the member's devices are bound to, in id order. A tagged device has no member, so
// a member's removal leaves the tagged clients it sponsors, as a removal of the sponsor does (owner decision 83).
func readRemoveClientSignedMemberSidecars(ctx context.Context, networkId server.Id, memberId server.Id) (sidecarIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT sidecar_identity.sidecar_id
				FROM sidecar_identity
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
				INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
				WHERE
					sidecar_identity.network_id = $1 AND
					network_client_owner.member_id = $2
				ORDER BY sidecar_identity.sidecar_id
			`,
			networkId,
			memberId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				sidecarIds = append(sidecarIds, sidecarId)
			}
		})
	})
	return
}

// Whether api's rows know the member in the network: a team's network_member row, or a personal network's owner,
// whose member_id is its user's id (§7.5).
func readRemoveClientSignedMemberKnown(ctx context.Context, networkId server.Id, memberId server.Id) (known bool) {
	server.Db(ctx, func(conn server.PgConn) {
		var adminUserId *server.Id
		result, err := conn.Query(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&adminUserId))
			}
		})
		if adminUserId != nil && *adminUserId == memberId {
			known = true
			return
		}
		if !server.SidecarMg6Linked() {
			return
		}
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_member WHERE network_id = $1 AND member_id = $2)`,
			networkId,
			memberId,
		).Scan(&known))
	})
	return
}

// Whether the caller's member holds Owner, Admin or IT admin in api's rows: a personal network's owner, or a live
// team member of one of those roles (ResolveNetworkSignIn).
func removeClientSignedCallerAdmin(ctx context.Context, networkId server.Id, caller *removeClientSignedCaller, now time.Time) bool {
	if caller.ownerUserId == nil {
		return false
	}
	signIn := ResolveNetworkSignIn(ctx, *caller.ownerUserId, networkId, now)
	if signIn == nil {
		return false
	}
	if signIn.MemberId != nil && (caller.memberId == nil || *signIn.MemberId != *caller.memberId) {
		// the user's membership is no longer the device's: a re-joined user's old device
		return false
	}
	return slices.Contains(removeClientSignedAdminRoles, signIn.Role)
}

// The admin event's request id for a signed removal: the first 16 bytes of SHA-256 over a domain, the network and the
// statement's id, so a retry of the same statement finds its event, and no config log effect's id is ever one.
func removeClientSignedRequestId(networkId server.Id, statementId [sha256.Size]byte) server.Id {
	h := sha256.New()
	h.Write([]byte("urnetwork remove-client signed v1"))
	h.Write(networkId.Bytes())
	h.Write(statementId[:])
	var requestId server.Id
	copy(requestId[:], h.Sum(nil))
	return requestId
}

// The active clients bound to each sidecar, in tx: the clients a sidecar-kind removal deactivates, whose slots go
// after the commit.
// Of sidecarIds, those whose identity in the network is still active, each row locked as a bind locks it, in tx: a
// device a removal already revoked owes nothing again.
func readRemoveClientSignedActiveSidecarIdsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarIds []server.Id) (activeSidecarIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_id
			FROM sidecar_identity
			WHERE
				sidecar_id = ANY($1) AND
				network_id = $2 AND
				status = $3
			ORDER BY sidecar_id
			FOR UPDATE
		`,
		sidecarIds,
		networkId,
		SidecarIdentityStatusActive,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sidecarId server.Id
			server.Raise(result.Scan(&sidecarId))
			activeSidecarIds = append(activeSidecarIds, sidecarId)
		}
	})
	return
}

func readRemoveClientSignedActiveClientIdsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarIds []server.Id) (clientIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity_binding.client_id
			FROM sidecar_identity_binding
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			WHERE
				sidecar_identity_binding.sidecar_id = ANY($1) AND
				network_client.network_id = $2 AND
				network_client.active
			ORDER BY sidecar_identity_binding.client_id
		`,
		sidecarIds,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			server.Raise(result.Scan(&clientId))
			clientIds = append(clientIds, clientId)
		}
	})
	return
}

// POST /network/remove-client {signed}: see the file header. Called by RemoveNetworkClient for a request that carries
// signed.
func removeNetworkClientSigned(
	removeClient *RemoveNetworkClientArgs,
	clientSession *session.ClientSession,
) (*RemoveNetworkClientResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if removeClient.ClientId != (server.Id{}) {
		return removeClientSignedRefusal(RemoveClientSignedCodeBadRequest, "A signed removal names its subject in its statement alone."), nil
	}
	callerClientId := clientSession.ByJwt.ClientId
	if !server.SidecarMg1Linked() || callerClientId == nil {
		return removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "A signed removal is taken from a sidecar's own client."), nil
	}
	local, _, err := removeClientSignedLogLocal(ctx, networkId)
	if err != nil {
		glog.Infof("[nc]network %s: a signed removal could not read whether the log is local: %s\n", networkId, err)
		return nil, fmt.Errorf("%d The network's log is unavailable.", http.StatusServiceUnavailable)
	}
	if !local {
		return removeClientSignedRefusal(RemoveClientSignedCodeNotLocal, "A signed removal is taken only for a network whose log is in a local store."), nil
	}
	caller := readRemoveClientSignedCaller(ctx, networkId, *callerClientId)
	if caller == nil {
		return removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "The caller is no untagged, non-ephemeral sidecar client of the network."), nil
	}
	statement, code, message := verifyRemoveClientSigned(removeClient.Signed, networkId, caller)
	if code != "" {
		return removeClientSignedRefusal(code, message), nil
	}

	now := server.NowUtc()
	// the subject's sidecars and whether the subject is the caller's member's
	var subjectSidecarIds []server.Id
	ownMember := false
	event := &AdminEvent{
		NetworkId: networkId,
		ActorKind: AdminEventActorSidecar,
		ActorId:   &statement.signerId,
		Action:    AdminEventActionClientRemoveSigned,
		Result:    AdminEventResultOk,
	}
	switch {
	case statement.sidecarId != nil:
		found, memberIds := readRemoveClientSignedSidecarMembers(ctx, networkId, *statement.sidecarId)
		if !found {
			return removeClientSignedRefusal(RemoveClientSignedCodeNoSubject, "The removal names no sidecar of the network."), nil
		}
		subjectSidecarIds = []server.Id{*statement.sidecarId}
		ownMember = caller.memberId != nil && slices.Contains(memberIds, *caller.memberId)
		event.TargetKind, event.TargetId = AdminEventTargetSidecar, statement.sidecarId
	case statement.memberId != nil:
		subjectSidecarIds = readRemoveClientSignedMemberSidecars(ctx, networkId, *statement.memberId)
		if len(subjectSidecarIds) == 0 && !readRemoveClientSignedMemberKnown(ctx, networkId, *statement.memberId) {
			return removeClientSignedRefusal(RemoveClientSignedCodeNoSubject, "The removal names no member of the network."), nil
		}
		ownMember = caller.memberId != nil && *caller.memberId == *statement.memberId
		event.TargetKind, event.TargetId = AdminEventTargetMember, statement.memberId
	default:
		return nil, errors.New("a verified removal with no subject")
	}
	if !ownMember && !removeClientSignedCallerAdmin(ctx, networkId, caller, now) {
		return removeClientSignedRefusal(RemoveClientSignedCodeForbidden, "The subject is not the caller's member's, and the caller's member is no Owner, Admin or IT admin."), nil
	}

	requestId := removeClientSignedRequestId(networkId, statement.statementId)
	event.RequestId = &requestId
	// the removed clients' own sessions are freed (session_cap.go), as remove-client's are
	removeCtx := withSessionFreePath(ctx, session.SessionFreePathRemoveClient)
	removedSidecarIds := []server.Id{}
	removedClientIds := []server.Id{}
	applied := false
	// read committed, as remove-client: a retry racing the first waits on the statement's lock, then reads its event
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"remove-client-signed:"+networkId.String()+":"+requestId.String(),
		))
		if configLogEffectAppliedInTx(ctx, tx, networkId, requestId) {
			return
		}
		if 0 < len(subjectSidecarIds) {
			removedSidecarIds = readRemoveClientSignedActiveSidecarIdsInTx(ctx, tx, networkId, subjectSidecarIds)
		}
		if 0 < len(removedSidecarIds) {
			removedClientIds = readRemoveClientSignedActiveClientIdsInTx(ctx, tx, networkId, removedSidecarIds)
		}
		for _, sidecarId := range removedSidecarIds {
			server.Raise(removeConfigSidecarInTx(removeCtx, tx, networkId, sidecarId, sidecar.RevocationReasonRemoved, now))
		}
		AddAdminEventInTx(ctx, tx, event)
		applied = true
	}, server.TxReadCommitted)

	if applied {
		glog.Infof(
			"[nc]network %s: sidecar %s's signed %s removed %d sidecars and %d clients\n",
			networkId,
			statement.signerId,
			statement.signedType,
			len(removedSidecarIds),
			len(removedClientIds),
		)
		// the removal committed whatever this does: a failure leaves a slot to free when its registration expires
		for _, clientId := range removedClientIds {
			server.HandleError(func() {
				releaseRemovedClientSlot(ctx, networkId, clientId)
			})
		}
	}
	return &RemoveNetworkClientResult{}, nil
}

func init() {
	reapedEphemeralClientCallbacks = append(reapedEphemeralClientCallbacks, revokeReapedLocalSidecarInTx)
}

// Whether the reaped client's network keeps its log in a local store, read in the reap's transaction with no second
// connection and no store read: the tier from the source of truth (loadNetworkTierWithConn), free being Community's,
// and for a paid network whether api holds no head for it. An ephemeral client's enrollment waits for base 1 at api
// unless the network's log is local (enrollNetworkClientWithSettings), and an adoption writes the head, so a paid
// network with an ephemeral client and no head is one whose log its upgrade has not yet adopted (NetworkLogLocal's
// paid case). Without MG2 the free tier alone answers.
func reapedNetworkLogLocalInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if !GetNetworkLogLocalSettings().CommunityLocal {
		return false
	}
	_, tierEntitlement := loadNetworkTierWithConn(ctx, tx, networkId)
	if tierEntitlement.tier == NetworkTierFree {
		return true
	}
	if !server.SidecarMg2Linked() {
		return false
	}
	head, err := getNetworkAclHeadInTx(ctx, tx, networkId)
	server.Raise(err)
	return head == nil
}

// A reap's callback (reapEphemeralClientInTx), in its transaction after the client's deactivation: on a network whose
// log is in a local store, the reaped client's sidecar is removed as a sidecar-kind removal with the reason
// deactivated, so its identity turns revoked at once, as a reap's tick and its effects revoke it on Pro and Team
// (config_log_effects.go). A client bound to no sidecar, or any network whose log is api's, is left as before.
func revokeReapedLocalSidecarInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id) {
	if !server.SidecarMg1Linked() || !reapedNetworkLogLocalInTx(ctx, tx, networkId) {
		return
	}
	var sidecarId server.Id
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity_binding.sidecar_id
			FROM sidecar_identity_binding
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
			WHERE
				sidecar_identity_binding.client_id = $1 AND
				sidecar_identity.network_id = $2
		`,
		clientId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&sidecarId))
			found = true
		}
	})
	if !found {
		return
	}
	server.Raise(removeConfigSidecarInTx(ctx, tx, networkId, sidecarId, sidecar.RevocationReasonDeactivated, server.NowUtc()))
}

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
//	caller     a client token of an untagged, non-ephemeral client of the network, active and bound to a sidecar of
//	           the network whose identity is active: top-level, as a browser's and ur's are, or the child of its
//	           device's client, as every other app's is, but never the child of another sidecar's client. Never the
//	           token of a client that a network hands out, or one that descends from it: any of an Embed network's, an
//	           agent key's, an adopted device's (ClientCredentialRefusesAdmin), which could otherwise mint a sidecar,
//	           bind it and remove the owner's devices. So on a network that ever had Embed no app removes one here,
//	           and the person does it with their own sign-in (/network/remove-clients)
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
//	sign-in    a removal by another device ends the subject's sign-in for good (owner decision 1588): the app's own
//	           client, whose child an app's sidecar is, is deactivated with it, and the session of its sign-in is
//	           ended (session.JournalSessionRemovalInTx), so nothing of that sign-in mints the next sidecar, which on
//	           Community no approval would hold back. An inactive client never comes back, also once its row is reaped,
//	           and an ended session is refused for as long as a credential of it could be accepted. Kept: the sign-in
//	           of a sidecar that removes itself, whose app stays signed in; whatever the signer itself lives on, its
//	           own app's client and its own session; and all but its own client for an ephemeral or tagged subject or
//	           a sidecar's child, whose session is another device's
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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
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
	sidecarId         server.Id
	identityPublicKey []byte
	identityAlg       string
	// The device's user and member, zero where its owner row has none.
	ownerUserId server.Id
	memberId    server.Id
}

// The caller's client as a signed removal takes it: an active, untagged and non-ephemeral client of the network that no
// sidecar's client minted, with the current binding of an active sidecar. An app's sidecar is the child of its device's
// client (sidecar_client_count_model.go), so a child signs too, and the binding tells it from a sidecar's window
// clients, which have none. The effect transaction holds the identity lock and share-locks both client records until it
// commits.
func readRemoveClientSignedCaller(ctx context.Context, query server.PgCanQuery, networkId server.Id, clientId server.Id, lockClient bool) (caller *removeClientSignedCaller) {
	lock := ""
	if lockClient {
		lock = " FOR SHARE OF network_client, network_client_owner"
	}
	result, err := query.Query(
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
				LEFT JOIN network_client_owner parent_owner ON parent_owner.client_id = network_client.source_client_id
				WHERE
					network_client.client_id = $1 AND
					network_client.network_id = $2 AND
					network_client.active AND
					NOT COALESCE(parent_owner.strict_exp, false) AND
					NOT network_client_owner.tagged AND
					NOT network_client_owner.ephemeral AND
					sidecar_identity.network_id = $2 AND
					sidecar_identity.status = $3 AND
					sidecar_identity_binding.generation = (
						SELECT MAX(current_binding.generation)
						FROM sidecar_identity_binding current_binding
						WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
					)
			`+lock,
		clientId,
		networkId,
		SidecarIdentityStatusActive,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			caller = &removeClientSignedCaller{}
			var ownerUserId, memberId *server.Id
			server.Raise(result.Scan(&caller.sidecarId, &caller.identityPublicKey, &caller.identityAlg, &ownerUserId, &memberId))
			if ownerUserId != nil {
				caller.ownerUserId = *ownerUserId
			}
			if memberId != nil {
				caller.memberId = *memberId
			}
		}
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
	if caller.identityAlg != SidecarIdentityAlgDouble {
		return nil, RemoveClientSignedCodeSignedInvalid, "The caller's identity key is of an algorithm this server does not verify."
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		return nil, RemoveClientSignedCodeSignedInvalid, "The statement's type has no purpose."
	}
	if err := bridge.VerifySigned(signed, purpose, signedType, bridge.SignedKeyAlgDouble, caller.identityPublicKey); err != nil {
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

// The member, if any, who owns the sidecar's current binding. The caller locks the identity against rebinds.
func readRemoveClientSignedSidecarMemberInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id) (memberId *server.Id, found bool) {
	err := tx.QueryRow(
		ctx,
		`
			SELECT network_client_owner.member_id
			FROM sidecar_identity
			LEFT JOIN LATERAL (
				SELECT client_id
				FROM sidecar_identity_binding
				WHERE sidecar_id = sidecar_identity.sidecar_id
				ORDER BY generation DESC
				LIMIT 1
			) current_binding ON true
			LEFT JOIN network_client_owner ON network_client_owner.client_id = current_binding.client_id
			WHERE sidecar_identity.sidecar_id = $1 AND sidecar_identity.network_id = $2
		`,
		sidecarId,
		networkId,
	).Scan(&memberId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false
	}
	server.Raise(err)
	return memberId, true
}

// The member's sidecars by current binding, in id order. A tagged device has no member (owner decision 83).
// Candidates is nil for the first read and contains the locked identities when verifying ownership again.
func readRemoveClientSignedMemberSidecarsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, candidates []server.Id) (sidecarIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity.sidecar_id
			FROM sidecar_identity
			INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
			WHERE
				sidecar_identity.network_id = $1 AND
				network_client_owner.member_id = $2 AND
				($3::uuid[] IS NULL OR sidecar_identity.sidecar_id = ANY($3)) AND
				sidecar_identity_binding.generation = (
					SELECT MAX(current_binding.generation)
					FROM sidecar_identity_binding current_binding
					WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
				)
			ORDER BY sidecar_identity.sidecar_id
		`,
		networkId,
		memberId,
		candidates,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sidecarId server.Id
			server.Raise(result.Scan(&sidecarId))
			sidecarIds = append(sidecarIds, sidecarId)
		}
	})
	return
}

// The personal network owner, or nil for a network without one. The network row's share lock orders the
// removal with conversion to a Team and changes to the owner.
func lockRemoveClientSignedNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (ownerId *server.Id, found bool) {
	err := tx.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1 FOR SHARE`, networkId).Scan(&ownerId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false
	}
	server.Raise(err)
	if GetNetworkTeamInTx(ctx, tx, networkId) != nil {
		return nil, true
	}
	return ownerId, true
}

// The role of the client's live member. The membership's share lock orders authorization with a role update or
// member removal, as when enrollment consumes a key for a Team member.
func lockRemoveClientSignedCallerRoleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, ownerId *server.Id, caller *removeClientSignedCaller, now time.Time) NetworkMemberRole {
	if ownerId != nil {
		if *ownerId == caller.ownerUserId {
			return NetworkMemberRoleOwner
		}
		return ""
	}
	if !server.SidecarMg6Linked() || caller.memberId == (server.Id{}) || caller.ownerUserId == (server.Id{}) {
		return ""
	}
	var role string
	err := tx.QueryRow(
		ctx,
		`
			SELECT role FROM network_member
			WHERE network_id = $1 AND user_id = $2 AND member_id = $3 AND NOT pending
				AND (reauth_deadline IS NULL OR reauth_deadline > $4)
			FOR SHARE
		`,
		networkId, caller.ownerUserId, caller.memberId, now,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	server.Raise(err)
	return NetworkMemberRole(role)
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

// Locks existing identities in sidecar id order, as a bind locks an identity. Returns the identities that exist and
// the subset still active.
func lockRemoveClientSignedIdentitiesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarIds []server.Id) (known, active []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_id, status
			FROM sidecar_identity
			WHERE sidecar_id = ANY($1) AND network_id = $2
			ORDER BY sidecar_id
			FOR UPDATE
		`,
		sidecarIds,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sidecarId server.Id
			var status string
			server.Raise(result.Scan(&sidecarId, &status))
			known = append(known, sidecarId)
			if status == SidecarIdentityStatusActive {
				active = append(active, sidecarId)
			}
		}
	})
	return
}

// What the removal of sidecarIds by the caller's sidecar ends of their sign-ins: the apps' own clients, whose children
// their sidecars' clients are, and the sessions. The clients are locked until the transaction ends, an app's before its
// sidecar's as every walk down the tree locks them, so no sign-in moves a client to another session meanwhile.
func lockRemoveClientSignedSignInsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, callerSidecarId server.Id, callerClientId server.Id, callerSessionId *server.Id, sidecarIds []server.Id) (deviceClientIds, sessionIds []server.Id) {
	var callerDeviceClientId, callerRowSessionId *server.Id
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT source_client_id, session_id FROM network_client WHERE client_id = $1 AND network_id = $2`,
		callerClientId,
		networkId,
	).Scan(&callerDeviceClientId, &callerRowSessionId))

	subjectClientIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT network_client.client_id, network_client.source_client_id
			FROM sidecar_identity_binding
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			LEFT JOIN network_client_owner parent_owner ON parent_owner.client_id = network_client.source_client_id
			WHERE
				sidecar_identity_binding.sidecar_id = ANY($1) AND
				sidecar_identity_binding.sidecar_id <> $2 AND
				network_client.network_id = $3 AND
				network_client.active AND
				NOT network_client_owner.tagged AND
				NOT network_client_owner.ephemeral AND
				NOT COALESCE(parent_owner.strict_exp, false)
			ORDER BY network_client.client_id
		`,
		sidecarIds,
		callerSidecarId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			var deviceClientId *server.Id
			server.Raise(result.Scan(&clientId, &deviceClientId))
			subjectClientIds = append(subjectClientIds, clientId)
			if deviceClientId != nil && *deviceClientId != callerClientId &&
				(callerDeviceClientId == nil || *deviceClientId != *callerDeviceClientId) &&
				!slices.Contains(deviceClientIds, *deviceClientId) {
				deviceClientIds = append(deviceClientIds, *deviceClientId)
			}
		}
	})
	if len(subjectClientIds) == 0 {
		return nil, nil
	}
	deviceClientIds, err = lockActiveNetworkClientsInTx(ctx, tx, deviceClientIds, networkId)
	server.Raise(err)
	subjectClientIds, err = lockActiveNetworkClientsInTx(ctx, tx, subjectClientIds, networkId)
	server.Raise(err)

	result, err = tx.Query(
		ctx,
		`
			SELECT DISTINCT session_id
			FROM network_client
			WHERE client_id = ANY($1) AND session_id IS NOT NULL
			ORDER BY session_id
		`,
		append(slices.Clone(deviceClientIds), subjectClientIds...),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sessionId server.Id
			server.Raise(result.Scan(&sessionId))
			if (callerSessionId == nil || sessionId != *callerSessionId) && (callerRowSessionId == nil || sessionId != *callerRowSessionId) {
				sessionIds = append(sessionIds, sessionId)
			}
		}
	})
	return
}

// The active clients a sidecar-kind removal deactivates. Their session slots are released after commit.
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
	if ClientCredentialRefusesAdmin(ctx, clientSession.ByJwt) {
		return removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "A client that the network handed out removes no device of it."), nil
	}
	local, _, err := removeClientSignedLogLocal(ctx, networkId)
	if err != nil {
		glog.Infof("[nc]network %s: a signed removal could not read whether the log is local: %s\n", networkId, err)
		return nil, fmt.Errorf("%d The network's log is unavailable.", http.StatusServiceUnavailable)
	}
	if !local {
		return removeClientSignedRefusal(RemoveClientSignedCodeNotLocal, "A signed removal is taken only for a network whose log is in a local store."), nil
	}
	var caller *removeClientSignedCaller
	server.Db(ctx, func(conn server.PgConn) {
		caller = readRemoveClientSignedCaller(ctx, conn, networkId, *callerClientId, false)
	})
	if caller == nil {
		return removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "The caller is no untagged, non-ephemeral sidecar client of the network."), nil
	}
	statement, code, message := verifyRemoveClientSigned(removeClient.Signed, networkId, caller)
	if code != "" {
		return removeClientSignedRefusal(code, message), nil
	}

	requestId := removeClientSignedRequestId(networkId, statement.statementId)
	event := &AdminEvent{
		NetworkId: networkId,
		ActorKind: AdminEventActorSidecar,
		ActorId:   &statement.signerId,
		Action:    AdminEventActionClientRemoveSigned,
		Result:    AdminEventResultOk,
		RequestId: &requestId,
	}

	// the removed clients' own sessions are freed (session_cap.go), as remove-client's are
	removeCtx := withSessionFreePath(ctx, session.SessionFreePathRemoveClient)
	var result *RemoveNetworkClientResult
	var removedSidecarIds, removedClientIds, endedSessionOperationIds []server.Id
	applied := false
	// Read committed, as remove-client. A retry sees the first commit after the statement lock, and each read
	// after an identity lock sees any rebind that committed while the removal waited.
	server.Tx(ctx, func(tx server.PgTx) {
		result = &RemoveNetworkClientResult{}
		removedSidecarIds, removedClientIds, endedSessionOperationIds = nil, nil, nil
		applied = false
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"remove-client-signed:"+networkId.String()+":"+requestId.String(),
		))
		if configLogEffectAppliedInTx(ctx, tx, networkId, requestId) {
			return
		}
		ownerId, found := lockRemoveClientSignedNetworkInTx(ctx, tx, networkId)
		if !found {
			result = removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "The caller's network no longer exists.")
			return
		}
		role := lockRemoveClientSignedCallerRoleInTx(ctx, tx, networkId, ownerId, caller, server.NowUtc())

		var subjectSidecarIds []server.Id
		if statement.sidecarId != nil {
			subjectSidecarIds = []server.Id{*statement.sidecarId}
		} else {
			subjectSidecarIds = readRemoveClientSignedMemberSidecarsInTx(ctx, tx, networkId, *statement.memberId, nil)
		}
		known, active := lockRemoveClientSignedIdentitiesInTx(ctx, tx, networkId, append(subjectSidecarIds, caller.sidecarId))
		current := readRemoveClientSignedCaller(ctx, tx, networkId, *callerClientId, true)
		if !slices.Contains(active, caller.sidecarId) || current == nil || current.sidecarId != caller.sidecarId || current.ownerUserId != caller.ownerUserId ||
			current.memberId != caller.memberId || current.identityAlg != caller.identityAlg ||
			!bytes.Equal(current.identityPublicKey, caller.identityPublicKey) {
			result = removeClientSignedRefusal(RemoveClientSignedCodeCallerRefused, "The caller's client is no longer current.")
			return
		}

		var subjectMemberId *server.Id
		if statement.sidecarId != nil {
			var found bool
			subjectMemberId, found = readRemoveClientSignedSidecarMemberInTx(ctx, tx, networkId, *statement.sidecarId)
			if !slices.Contains(known, *statement.sidecarId) || !found {
				result = removeClientSignedRefusal(RemoveClientSignedCodeNoSubject, "The removal names no sidecar of the network.")
				return
			}
			event.TargetKind, event.TargetId = AdminEventTargetSidecar, statement.sidecarId
			if slices.Contains(active, *statement.sidecarId) {
				removedSidecarIds = subjectSidecarIds
			}
		} else {
			subjectMemberId = statement.memberId
			if len(subjectSidecarIds) == 0 && (ownerId == nil || *ownerId != *subjectMemberId) {
				member := GetNetworkMemberInTx(ctx, tx, *subjectMemberId)
				if member == nil || member.NetworkId != networkId {
					result = removeClientSignedRefusal(RemoveClientSignedCodeNoSubject, "The removal names no member of the network.")
					return
				}
			}
			event.TargetKind, event.TargetId = AdminEventTargetMember, subjectMemberId
			removedSidecarIds = readRemoveClientSignedMemberSidecarsInTx(ctx, tx, networkId, *subjectMemberId, active)
		}
		ownMember := role != "" && subjectMemberId != nil && *subjectMemberId == caller.memberId
		if !ownMember && !slices.Contains(removeClientSignedAdminRoles, role) {
			result = removeClientSignedRefusal(RemoveClientSignedCodeForbidden, "The subject is not the caller's member's, and the caller's member is no Owner, Admin or IT admin.")
			return
		}
		if 0 < len(removedSidecarIds) {
			removedClientIds = readRemoveClientSignedActiveClientIdsInTx(ctx, tx, networkId, removedSidecarIds)
		}
		now := server.NowUtc()
		deviceClientIds, sessionIds := lockRemoveClientSignedSignInsInTx(ctx, tx, networkId, caller.sidecarId, *callerClientId, clientSession.ByJwt.SessionId, removedSidecarIds)
		for _, sidecarId := range removedSidecarIds {
			server.Raise(removeConfigSidecarInTx(removeCtx, tx, networkId, sidecarId, sidecar.RevocationReasonRemoved, now))
		}
		if 0 < len(deviceClientIds) {
			_, err := deactivateNetworkClientsInTx(withRemovalReason(removeCtx, sidecar.RevocationReasonRemoved), tx, deviceClientIds, networkId)
			server.Raise(err)
			removedClientIds = append(removedClientIds, deviceClientIds...)
		}
		for _, sessionId := range sessionIds {
			operationId := server.NewId()
			server.Raise(session.JournalSessionRemovalInTx(ctx, tx, networkId, operationId, sessionId))
			endedSessionOperationIds = append(endedSessionOperationIds, operationId)
		}
		AddAdminEventInTx(ctx, tx, event)
		applied = true
	}, server.TxReadCommitted)

	if applied {
		glog.Infof(
			"[nc]network %s: sidecar %s's signed %s removed %d sidecars and %d clients and ended %d sign-ins\n",
			networkId,
			statement.signerId,
			statement.signedType,
			len(removedSidecarIds),
			len(removedClientIds),
			len(endedSessionOperationIds),
		)
		for _, operationId := range endedSessionOperationIds {
			_, err := session.EnforceSessionOperation(ctx, networkId, operationId)
			// a session that only the removed client had was freed with it
			if refusal := (*session.SessionError)(nil); err != nil && !(errors.As(err, &refusal) && refusal.Code == "session_not_found") {
				glog.Infof("[nc]network %s: the end of a removed device's sign-in waits for recovery: %s\n", networkId, err)
			}
		}
		// the removal committed whatever this does: a failure leaves a slot to free when its registration expires
		for _, clientId := range removedClientIds {
			server.HandleError(func() {
				releaseRemovedClientSlot(ctx, networkId, clientId)
			})
		}
	}
	return result, nil
}

func init() {
	reapedEphemeralClientCallbacks = append(reapedEphemeralClientCallbacks, revokeReapedLocalSidecarInTx)
}

// Whether the reaped client's network keeps its log in a local store, read in the reap's transaction with no second
// connection and no store read: whether the network keeps its own storage (networkKeepsOwnStorageWithQuery), and for a
// hosted network whether api holds no head for it. An ephemeral client's enrollment waits for base 1 at api
// unless the network's log is local (enrollNetworkClientWithSettings), and an adoption writes the head, so a hosted
// network with an ephemeral client and no head is one whose log its upgrade has not yet adopted (NetworkLogLocal's
// hosted case). Without MG2 the first alone answers.
func reapedNetworkLogLocalInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if networkKeepsOwnStorageWithQuery(ctx, tx, networkId) {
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
// log is in a local store, a sidecar whose last live client was reaped is revoked with reason deactivated, as a
// reap's tick and its effects revoke it on Pro and Team. Reaping uses read committed. The next query sees binds or
// other reaps that committed while it waited for the identity lock.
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
				sidecar_identity.network_id = $2 AND
				sidecar_identity.status = $3
			FOR UPDATE OF sidecar_identity
		`,
		clientId,
		networkId,
		SidecarIdentityStatusActive,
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
	var liveClient bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM sidecar_identity_binding
				INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
				WHERE sidecar_identity_binding.sidecar_id = $1 AND network_client.active
			)
		`,
		sidecarId,
	).Scan(&liveClient))
	if liveClient {
		return
	}
	server.Raise(removeConfigSidecarInTx(ctx, tx, networkId, sidecarId, sidecar.RevocationReasonDeactivated, server.NowUtc()))
}

package model

// The statement that a team's api asks for before it ends a person's access, gives it back, or removes other people's
// clients (§7.10; owner decision 1590): sidecar's MemberAct, signed by a device of the person who sends the call, about
// exactly that and good once for some minutes (sidecar/identity_member_act.go). A sign-in alone does none of these.
//
//	log at api   sidecar's VerifyMemberAct over the newest state: the device stands in the log as the caller's, its passkey
//	             or presence key confirmed where it has one, and the log lets the caller do it
//	log at home  a network whose log a local store holds (NetworkLogLocal), which api can't ask who stands in it: the
//	             device's identity is active here, bound to an active client of the caller's, and enrolled at least
//	             NetworkMemberActSettings.LocalDeviceAge ago. Who signs in with a stolen password can enroll a device, and
//	             the person has that long to see it. The caller's rights are the ones that the route reads anyway
//	no log       a team that no device started yet: refused, and the caller's own device starts it
//	once         a row of admin_token_use under the statement's own id, in the act's transaction. The same bytes again
//	             answer what the first use did, and do nothing
//
// The read happens before the act's transaction, since the log is read over connections of its own. The transaction locks
// the signer's identity and reads the caller again, so neither changes between.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of the statement's check.
type NetworkMemberActSettings struct {
	// How long ago a device enrolled whose word counts where api holds no log to ask.
	LocalDeviceAge time.Duration
}

func DefaultNetworkMemberActSettings() *NetworkMemberActSettings {
	return &NetworkMemberActSettings{
		LocalDeviceAge: 7 * 24 * time.Hour,
	}
}

// The codes of a call whose statement isn't taken.
const (
	// none was sent
	NetworkMemberActCodeNeeded = "statement_needed"
	// the bytes are no statement of the device's they name
	NetworkMemberActCodeInvalid = "statement_invalid"
	// it is about another person, act, network or other clients
	NetworkMemberActCodeOther = "statement_other"
	// its minutes are over
	NetworkMemberActCodeLate = "statement_late"
	// its device isn't one of the caller's that the team let in
	NetworkMemberActCodeDevice = "statement_device"
	// its device didn't ask the person
	NetworkMemberActCodePresence = "statement_presence"
	// the log lets the caller do no such thing
	NetworkMemberActCodeRight = "statement_right"
	// it was taken before, and what came of it isn't known
	NetworkMemberActCodeUsed = "statement_used"
	// the team's log didn't read
	NetworkMemberActCodeLogUnread = "log_unread"
)

var networkMemberActMessages = map[string]string{
	NetworkMemberActCodeNeeded:    "Your sign-in alone can't do this. Confirm it on a device of yours that this team let in.",
	NetworkMemberActCodeInvalid:   "The confirmation from your device isn't valid. Nothing changed. Please try again.",
	NetworkMemberActCodeOther:     "Your device confirmed something else. Nothing changed. Please try again.",
	NetworkMemberActCodeLate:      "Your device's confirmation came too late. Nothing changed. Please try again, and check the clock of your device.",
	NetworkMemberActCodeDevice:    "This team hasn't let this device in yet. Confirm it on a device of yours that it did.",
	NetworkMemberActCodePresence:  "Your device didn't ask you to confirm this. Nothing changed. Please try again.",
	NetworkMemberActCodeRight:     "This team doesn't let you do this.",
	NetworkMemberActCodeUsed:      "This confirmation was used already. Look at what changed before you try again.",
	NetworkMemberActCodeLogUnread: "Could not read the team's log. Nothing changed. Please try again.",
}

// Why a statement isn't taken.
type NetworkMemberActRefusal struct {
	Code    string
	Message string
}

func newNetworkMemberActRefusal(code string) *NetworkMemberActRefusal {
	return &NetworkMemberActRefusal{Code: code, Message: networkMemberActMessages[code]}
}

// One call's statement, read and checked before the act's transaction (CheckNetworkMemberAct).
type NetworkMemberAct struct {
	networkId server.Id
	// whose device signed it, as the call's caller stood at the check
	memberId server.Id
	kind     protocol.MemberActKind
	signerId server.Id
	id       [sha256.Size]byte
	refusal  *NetworkMemberActRefusal
}

// The network's newest state, nil before its log starts; local for a log that api doesn't hold. A test replaces it.
var networkMemberActLog = readNetworkMemberActLog

func readNetworkMemberActLog(ctx context.Context, networkId server.Id) (state *sidecar.ConfigState, local bool, returnErr error) {
	local, _, returnErr = NetworkLogLocal(ctx, networkId)
	if returnErr != nil || local {
		return nil, local, returnErr
	}
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, false, err
	}
	state, returnErr = sequencer.CaughtUpState(ctx, networkId)
	return state, false, returnErr
}

// Checks statement for caller's call about subject at now. The answer is never nil, and says itself whether the call may
// go on (ClaimInTx).
func CheckNetworkMemberAct(ctx context.Context, caller *NetworkMember, subject *sidecar.MemberActSubject, statement []byte, now time.Time) *NetworkMemberAct {
	act := &NetworkMemberAct{networkId: caller.NetworkId, memberId: caller.MemberId, kind: subject.Kind}
	refuse := func(code string) *NetworkMemberAct {
		act.refusal = newNetworkMemberActRefusal(code)
		return act
	}
	if len(statement) == 0 {
		return refuse(NetworkMemberActCodeNeeded)
	}
	signerId, err := sidecar.MemberActSigner(statement)
	if err != nil {
		return refuse(NetworkMemberActCodeInvalid)
	}
	act.signerId = server.Id(signerId)
	state, local, err := networkMemberActLog(ctx, caller.NetworkId)
	if err != nil {
		glog.Infof("[nma]the log of %s did not read: %v\n", caller.NetworkId, err)
		return refuse(NetworkMemberActCodeLogUnread)
	}
	if state == nil && !local {
		return refuse(NetworkMemberActCodeDevice)
	}
	var identityPublicKey []byte
	server.Db(ctx, func(conn server.PgConn) {
		if local {
			identityPublicKey = getOwnDeviceIdentityKeyInTx(ctx, conn, caller, act.signerId, now.Add(-DefaultNetworkMemberActSettings().LocalDeviceAge))
		} else {
			identityPublicKey = getActiveSidecarIdentityKeyInTx(ctx, conn, caller.NetworkId, act.signerId)
		}
	})
	if identityPublicKey == nil {
		return refuse(NetworkMemberActCodeDevice)
	}
	expected := &sidecar.MemberActExpectation{
		NetworkId:      sidecar.Id(caller.NetworkId),
		SignerMemberId: sidecar.Id(caller.MemberId),
		Subject:        subject,
		Now:            now,
	}
	if local {
		_, act.id, err = sidecar.CheckMemberActStatement(statement, identityPublicKey, expected)
	} else {
		act.id, err = state.VerifyMemberAct(statement, identityPublicKey, expected)
	}
	switch {
	case err == nil:
		return act
	case errors.Is(err, sidecar.ErrMemberActMismatch):
		return refuse(NetworkMemberActCodeOther)
	case errors.Is(err, sidecar.ErrMemberActTime):
		return refuse(NetworkMemberActCodeLate)
	case errors.Is(err, sidecar.ErrMemberActDevice):
		return refuse(NetworkMemberActCodeDevice)
	case errors.Is(err, sidecar.ErrMemberActPresence):
		return refuse(NetworkMemberActCodePresence)
	case errors.Is(err, sidecar.ErrMemberActRight):
		return refuse(NetworkMemberActCodeRight)
	default:
		return refuse(NetworkMemberActCodeInvalid)
	}
}

// The identity key of the sidecar while it is active and bound to an active device of caller's, enrolled by enrolledBy;
// nil otherwise.
func getOwnDeviceIdentityKeyInTx(ctx context.Context, query server.PgCanQuery, caller *NetworkMember, sidecarId server.Id, enrolledBy time.Time) (identityPublicKey []byte) {
	if !server.SidecarMg1Linked() {
		return nil
	}
	result, err := query.Query(
		ctx,
		`
			SELECT sidecar_identity.identity_public_key
			FROM sidecar_identity
			INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				sidecar_identity.sidecar_id = $1 AND
				sidecar_identity.network_id = $2 AND
				sidecar_identity.status = $3 AND
				sidecar_identity.create_time <= $4 AND
				sidecar_identity_binding.generation = (
					SELECT MAX(current_binding.generation)
					FROM sidecar_identity_binding current_binding
					WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
				) AND
				network_client.network_id = $2 AND
				network_client.active AND
				NOT network_client_owner.tagged AND
				NOT network_client_owner.ephemeral AND
				(network_client_owner.member_id = $5 OR network_client_owner.owner_user_id = $6)
		`,
		sidecarId,
		caller.NetworkId,
		SidecarIdentityStatusActive,
		enrolledBy.UTC(),
		caller.MemberId,
		caller.UserId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&identityPublicKey))
		}
	})
	return
}

// The statement's single use, as an admin token's row (admin_token_use_model.go): its own id under a prefix that no token's
// jti has.
func (self *NetworkMemberAct) use() *session.AdminCommandUse {
	return &session.AdminCommandUse{
		NetworkId: self.networkId,
		MemberId:  self.memberId,
		Jti:       "member-act/" + base64.RawURLEncoding.EncodeToString(self.id[:]),
		Cmd:       "member-act/" + self.kind.String(),
	}
}

// Takes the statement for caller's act in tx, the act's own transaction, with caller read in it: first when the act may go
// on, which then stores its answer (StoreAnswerInTx). A statement taken before answers what the first use did, decoded
// into replayed, and a refusal takes nothing.
func (self *NetworkMemberAct) ClaimInTx(ctx context.Context, tx server.PgTx, caller *NetworkMember, now time.Time, replayed any) (first bool, refusal *NetworkMemberActRefusal, returnErr error) {
	if self.refusal != nil {
		return false, self.refusal, nil
	}
	if caller.NetworkId != self.networkId || caller.MemberId != self.memberId {
		return false, newNetworkMemberActRefusal(NetworkMemberActCodeDevice), nil
	}
	// locked, so the device's own end and this act come one after the other
	var active bool
	err := tx.QueryRow(
		ctx,
		`SELECT status = $3 FROM sidecar_identity WHERE sidecar_id = $1 AND network_id = $2 FOR SHARE`,
		self.signerId,
		self.networkId,
		SidecarIdentityStatusActive,
	).Scan(&active)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, nil, err
	}
	if !active {
		return false, newNetworkMemberActRefusal(NetworkMemberActCodeDevice), nil
	}
	storedAnswer, first, err := ClaimAdminTokenUseInTx(ctx, tx, self.use(), now)
	switch {
	case errors.Is(err, ErrAdminTokenUseNoResult):
		return false, newNetworkMemberActRefusal(NetworkMemberActCodeUsed), nil
	case err != nil:
		return false, nil, err
	case first:
		return true, nil, nil
	}
	return false, nil, json.Unmarshal(storedAnswer, replayed)
}

// Keeps the act's answer for the same statement sent again.
func (self *NetworkMemberAct) StoreAnswerInTx(ctx context.Context, tx server.PgTx, answer any) error {
	answerJson, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return StoreAdminTokenUseResultInTx(ctx, tx, self.use().Jti, answerJson)
}

// Replaces the log that statements are checked against, returning a restore function. For tests of the routes, whose
// network has no log at an object store.
func Testing_SetNetworkMemberActLog(state func(ctx context.Context, networkId server.Id) (state *sidecar.ConfigState, local bool, returnErr error)) func() {
	previous := networkMemberActLog
	networkMemberActLog = state
	return func() {
		networkMemberActLog = previous
	}
}

// Whether the call may remove clientIds with no statement: they are its caller's own, or the network is one person's. For
// the ways to a removal that carry none.
func OwnNetworkClients(clientSession *session.ClientSession, clientIds []server.Id) bool {
	ctx, byJwt := clientSession.Ctx, clientSession.ByJwt
	if !NetworkIsTeam(ctx, byJwt.NetworkId) {
		return true
	}
	caller := GetNetworkMemberOfUser(ctx, byJwt.NetworkId, byJwt.UserId)
	return caller != nil && !caller.Pending && !HasOtherNetworkClients(ctx, caller, clientSession, clientIds)
}

// Whether one of clientIds is an active client of the network's that isn't caller's own: neither a device of theirs nor its
// child, nor one that they registered, that the call's session opened or that its API key did. A tagged client is the
// team's, never a person's. What is no client of the network is nobody's, and its removal answers that itself.
func HasOtherNetworkClients(ctx context.Context, caller *NetworkMember, clientSession *session.ClientSession, clientIds []server.Id) (others bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM network_client
					LEFT JOIN network_client_owner own ON own.client_id = network_client.client_id
					LEFT JOIN network_client_owner parent ON parent.client_id = network_client.source_client_id
					WHERE
						network_client.client_id = ANY($1) AND
						network_client.network_id = $2 AND
						network_client.active AND
						(
							COALESCE(own.tagged, false) OR
							COALESCE(parent.tagged, false) OR
							NOT (
								COALESCE(own.member_id, parent.member_id) IS NOT DISTINCT FROM $3::uuid OR
								(
									COALESCE(own.member_id, parent.member_id) IS NULL AND
									(
										COALESCE(own.owner_user_id, parent.owner_user_id) IS NOT DISTINCT FROM $4::uuid OR
										COALESCE(network_client.session_id = $5::uuid, false) OR
										EXISTS (
											SELECT 1
											FROM network_client_registration
											WHERE
												network_client_registration.network_id = $2 AND
												network_client_registration.client_id = network_client.client_id AND
												network_client_registration.user_id = $4
										) OR
										EXISTS (
											SELECT 1
											FROM account_api_key_client
											WHERE
												account_api_key_client.client_id = network_client.client_id AND
												account_api_key_client.api_key_id = $6::uuid
										)
									)
								)
							)
						)
				)
			`,
			clientIds,
			caller.NetworkId,
			caller.MemberId,
			caller.UserId,
			clientSession.ByJwt.SessionId,
			clientSession.ApiKeyId,
		).Scan(&others))
	})
	return
}

package model

// Which devices a network let in, for a network whose log a store of its own holds (NetworkLogLocal), where api can't ask
// the log (§7.10). api's rows say which devices signed up, and whoever has a person's sign-in can sign one up, so the
// removal of somebody else's device or access is taken only from a device that stands here: a member act
// (network_member_act_model.go) and a signed removal (network_client_remove_signed.go). What is here is what the network's
// own devices signed (sidecar's identity_let_in_api.go and let_in_verify.go), through POST /sidecar/let-in:
//
//	first    the first Owner's device to say that it began the network, before any other stood here. Nobody after it
//	device   one that a device which stands here let in by a signed statement: a device of the same person, or of an Owner,
//	         Admin or IT admin, and for an Owner's or Admin's device only one of theirs, as in the log
//	waited   one that no device here let in, for a person who lost all of theirs or came back by recovery words: it signed up
//	         SidecarLetInSettings.WaitAge ago, and the person has had no other that stands here for as long. Whoever has a
//	         stolen sign-in could wait for it too, but only after ending the person's own devices, which the person sees
//	log      api held the log, and it moved home: each device that stood in it at its end (seedSidecarLetInsInTx)
//	keys     the public halves of those devices' presence keys. A device that has a live one confirms with it, and a browser
//	         always does (sidecar.LetInDevice)
//
// A device's end is its identity's: a revoked one stands here no more, and an identity is never revived. The rows go with
// the network.

import (
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

type SidecarLetInSettings struct {
	// How long a person's last device is gone, and a new one is signed up, before the new one counts by itself.
	WaitAge time.Duration
}

func DefaultSidecarLetInSettings() *SidecarLetInSettings {
	return &SidecarLetInSettings{
		WaitAge: 7 * 24 * time.Hour,
	}
}

// How a device came to stand here, sidecar_let_in.way.
const (
	sidecarLetInFirst  = "first"
	sidecarLetInDevice = "device"
	sidecarLetInWaited = "waited"
	sidecarLetInLog    = "log"
)

// What came of one post, "" for taken.
type SidecarLetInRefusal string

const (
	// The network's log is api's, which needs none of it.
	SidecarLetInNotLocal SidecarLetInRefusal = "not_local"
	// The caller is no active device of a person's with a bound identity.
	SidecarLetInCallerRefused SidecarLetInRefusal = "caller_refused"
	// The caller doesn't stand here yet.
	SidecarLetInNotLetIn SidecarLetInRefusal = sidecar.SidecarLetInCodeNotLetIn
	// No device that stands here let the caller in, and it isn't time.
	SidecarLetInWait SidecarLetInRefusal = sidecar.SidecarLetInCodeWait
	// The statement is malformed, isn't the caller's, or is about nothing that is kept here.
	SidecarLetInInvalid SidecarLetInRefusal = "let_in_invalid"
	// No presence key of the caller confirmed it.
	SidecarLetInPresence SidecarLetInRefusal = "presence"
	// The device that it lets in isn't one of the network's, or not the person's it names.
	SidecarLetInNoSubject SidecarLetInRefusal = "no_subject"
	// The caller's person may not let that device in.
	SidecarLetInForbidden SidecarLetInRefusal = "forbidden"
)

// POST /sidecar/let-in's body: one statement of the caller's, or its word that it stands in the log, and whether it began it.
type SidecarLetInArgs struct {
	Signed   []byte `json:"signed,omitempty"`
	Proposal []byte `json:"proposal,omitempty"`
	Stands   bool   `json:"stands,omitempty"`
	Began    bool   `json:"began,omitempty"`
	Browser  bool   `json:"browser,omitempty"`
}

// Keeps what the caller says of who is let in (the file header). An error is api's own, and the device asks again.
func PostSidecarLetIn(letIn *SidecarLetInArgs, clientSession *session.ClientSession, now time.Time) (refusal SidecarLetInRefusal, returnErr error) {
	ctx, byJwt := clientSession.Ctx, clientSession.ByJwt
	if (len(letIn.Signed) == 0) != letIn.Stands || letIn.Began && !letIn.Stands || len(letIn.Signed) == 0 && len(letIn.Proposal) != 0 {
		return SidecarLetInInvalid, nil
	}
	if byJwt.ClientId == nil || ClientCredentialRefusesAdmin(ctx, byJwt) {
		return SidecarLetInCallerRefused, nil
	}
	local, _, err := removeClientSignedLogLocal(ctx, byJwt.NetworkId)
	if err != nil {
		return "", err
	}
	if !local {
		return SidecarLetInNotLocal, nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		refusal = ""
		ownerId, found := lockRemoveClientSignedNetworkInTx(ctx, tx, byJwt.NetworkId)
		caller := readRemoveClientSignedCaller(ctx, tx, byJwt.NetworkId, *byJwt.ClientId, true)
		if !found || caller == nil || caller.ownerUserId == (server.Id{}) || caller.identityAlg != SidecarIdentityAlgDouble {
			refusal = SidecarLetInCallerRefused
			return
		}
		// one after the other, and none beside the end of a device that it reads
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "sidecar-let-in:"+byJwt.NetworkId.String()))
		role := lockRemoveClientSignedCallerRoleInTx(ctx, tx, byJwt.NetworkId, ownerId, caller, now)
		if role == "" {
			refusal = SidecarLetInCallerRefused
			return
		}
		if letIn.Stands {
			refusal = standSidecarByItselfInTx(ctx, tx, byJwt.NetworkId, caller, role, letIn, now)
			return
		}
		device, userId := getSidecarLetInDeviceInTx(ctx, tx, byJwt.NetworkId, caller.sidecarId)
		if device == nil || userId != caller.ownerUserId {
			refusal = SidecarLetInNotLetIn
			return
		}
		signed := &bridge.Signed{}
		if proto.Unmarshal(letIn.Signed, signed) != nil {
			refusal = SidecarLetInInvalid
			return
		}
		switch bridge.SignedType(signed.GetType()) {
		case bridge.SignedType_SIGNED_KEY_REGISTER, bridge.SignedType_SIGNED_KEY_REVOKE:
			registered, revokedKeyId, err := device.VerifyKey(letIn.Signed, now)
			if err != nil {
				refusal = sidecarLetInErrorRefusal(err)
				return
			}
			if registered != nil {
				putSidecarPresenceKeyInTx(ctx, tx, caller.sidecarId, registered, now)
			} else {
				revokeSidecarPresenceKeyInTx(ctx, tx, byJwt.NetworkId, userId, revokedKeyId, now)
			}
		default:
			admission, err := device.VerifyAdmission(letIn.Signed, letIn.Proposal, now)
			if err != nil {
				refusal = sidecarLetInErrorRefusal(err)
				return
			}
			refusal = letSidecarInInTx(ctx, tx, byJwt.NetworkId, caller, role, admission, now)
		}
	}, server.TxReadCommitted)
	return refusal, nil
}

func sidecarLetInErrorRefusal(err error) SidecarLetInRefusal {
	if errors.Is(err, sidecar.ErrLetInPresence) {
		return SidecarLetInPresence
	}
	return SidecarLetInInvalid
}

// Takes the caller as first or waited.
func standSidecarByItselfInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, letIn *SidecarLetInArgs, now time.Time) SidecarLetInRefusal {
	var stands, begun bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				EXISTS (SELECT 1 FROM sidecar_let_in WHERE sidecar_id = $1),
				EXISTS (SELECT 1 FROM sidecar_let_in WHERE network_id = $2)
		`,
		caller.sidecarId,
		networkId,
	).Scan(&stands, &begun))
	if stands {
		return ""
	}
	if caller.authKey {
		// whoever has the key has such a client before anybody let its device in
		return SidecarLetInNotLetIn
	}
	way := sidecarLetInWaited
	if !begun && letIn.Began && role == NetworkMemberRoleOwner {
		way = sidecarLetInFirst
	} else if !sidecarWaitedInTx(ctx, tx, networkId, caller, now.Add(-DefaultSidecarLetInSettings().WaitAge)) {
		return SidecarLetInWait
	}
	putSidecarLetInInTx(ctx, tx, networkId, caller.sidecarId, caller.ownerUserId, way, nil, letIn.Browser, now)
	return ""
}

// Whether the caller's sidecar signed up by since, and its person has had no other device that stands here from then on.
func sidecarWaitedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, since time.Time) (waited bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				EXISTS (
					SELECT 1 FROM sidecar_identity
					WHERE sidecar_id = $1 AND network_id = $2 AND create_time <= $4
				) AND
				NOT EXISTS (
					SELECT 1
					FROM sidecar_let_in
					INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_let_in.sidecar_id
					LEFT JOIN LATERAL (
						SELECT client_id
						FROM sidecar_identity_binding
						WHERE sidecar_identity_binding.sidecar_id = sidecar_let_in.sidecar_id
						ORDER BY generation DESC
						LIMIT 1
					) current_binding ON true
					LEFT JOIN network_client ON network_client.client_id = current_binding.client_id
					WHERE
						sidecar_let_in.network_id = $2 AND
						sidecar_let_in.user_id = $3 AND
						(
							sidecar_identity.status = $5 AND network_client.active OR
							sidecar_identity.revoke_time > $4 OR
							network_client.deactivate_time > $4
						)
				)
		`,
		caller.sidecarId,
		networkId,
		caller.ownerUserId,
		since.UTC(),
		SidecarIdentityStatusActive,
	).Scan(&waited))
	return
}

// Lets the admission's device in by the caller's word, whose signature verified.
func letSidecarInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, admission *sidecar.LetInAdmission, now time.Time) SidecarLetInRefusal {
	var userId, memberId *server.Id
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT network_client_owner.owner_user_id, network_client_owner.member_id
			FROM sidecar_identity
			INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				sidecar_identity.sidecar_id = $1 AND
				sidecar_identity.network_id = $2 AND
				sidecar_identity.status = $3 AND
				sidecar_identity.identity_public_key = $4 AND
				sidecar_identity_binding.generation = (
					SELECT MAX(current_binding.generation)
					FROM sidecar_identity_binding current_binding
					WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
				) AND
				network_client.network_id = $2 AND
				network_client.active AND
				NOT network_client_owner.tagged AND
				NOT network_client_owner.ephemeral
		`,
		server.Id(admission.SidecarId),
		networkId,
		SidecarIdentityStatusActive,
		admission.IdentityPublicKey,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&userId, &memberId))
			found = true
		}
	})
	if !found || userId == nil {
		return SidecarLetInNoSubject
	}
	// a personal network's one member is its person, by their user id
	member := *userId
	if memberId != nil {
		member = *memberId
	}
	if member != server.Id(admission.MemberId) {
		return SidecarLetInNoSubject
	}
	if *userId != caller.ownerUserId {
		subject := GetNetworkMemberInTx(ctx, tx, member)
		if subject == nil || subject.NetworkId != networkId {
			return SidecarLetInNoSubject
		}
		switch role {
		case NetworkMemberRoleOwner, NetworkMemberRoleAdmin:
		case NetworkMemberRoleItAdmin:
			if subject.Role == NetworkMemberRoleOwner || subject.Role == NetworkMemberRoleAdmin {
				return SidecarLetInForbidden
			}
		default:
			return SidecarLetInForbidden
		}
	}
	putSidecarLetInInTx(ctx, tx, networkId, server.Id(admission.SidecarId), *userId, sidecarLetInDevice, &caller.sidecarId, admission.Browser, now)
	return ""
}

// The first word on a device stands, but whether it is a browser is better known from the statement that let it in than from
// itself.
func putSidecarLetInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id, userId server.Id, way string, signerSidecarId *server.Id, browser bool, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO sidecar_let_in (sidecar_id, network_id, user_id, way, signer_sidecar_id, browser, let_in_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (sidecar_id) DO UPDATE
			SET way = EXCLUDED.way, signer_sidecar_id = EXCLUDED.signer_sidecar_id, browser = EXCLUDED.browser
			WHERE sidecar_let_in.way = '`+sidecarLetInWaited+`'
		`,
		sidecarId,
		networkId,
		userId,
		way,
		signerSidecarId,
		browser,
		now.UTC(),
	))
}

// A key id is a device's once: a revoked one never comes back.
func putSidecarPresenceKeyInTx(ctx context.Context, tx server.PgTx, sidecarId server.Id, key *bridge.KeyRow, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO sidecar_presence_key (sidecar_id, key_id, key_alg, public_key, not_after, create_time)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (sidecar_id, key_id) DO NOTHING
		`,
		sidecarId,
		key.GetKeyId(),
		int32(key.GetAlg()),
		key.GetPublicKey(),
		time.UnixMilli(key.GetNotAfter()).UTC(),
		now.UTC(),
	))
}

// Revokes the key of any of the person's devices in the network.
func revokeSidecarPresenceKeyInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, keyId []byte, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE sidecar_presence_key
			SET revoke_time = $4
			FROM sidecar_let_in
			WHERE
				sidecar_let_in.sidecar_id = sidecar_presence_key.sidecar_id AND
				sidecar_let_in.network_id = $1 AND
				sidecar_let_in.user_id = $2 AND
				sidecar_presence_key.key_id = $3 AND
				sidecar_presence_key.revoke_time IS NULL
		`,
		networkId,
		userId,
		keyId,
		now.UTC(),
	))
}

// The device of the network that stands here with an active identity, and whose it is; nil for none.
func getSidecarLetInDeviceInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, sidecarId server.Id) (device *sidecar.LetInDevice, userId server.Id) {
	if !server.SidecarMg1Linked() {
		return nil, server.Id{}
	}
	result, err := query.Query(
		ctx,
		`
			SELECT sidecar_let_in.user_id, sidecar_let_in.browser, sidecar_identity.identity_public_key
			FROM sidecar_let_in
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_let_in.sidecar_id
			WHERE
				sidecar_let_in.sidecar_id = $1 AND
				sidecar_let_in.network_id = $2 AND
				sidecar_identity.network_id = $2 AND
				sidecar_identity.status = $3
		`,
		sidecarId,
		networkId,
		SidecarIdentityStatusActive,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			device = &sidecar.LetInDevice{NetworkId: sidecar.Id(networkId), SidecarId: sidecar.Id(sidecarId)}
			server.Raise(result.Scan(&userId, &device.Browser, &device.IdentityPublicKey))
		}
	})
	if device == nil {
		return nil, server.Id{}
	}
	result, err = query.Query(
		ctx,
		`
			SELECT key_id, key_alg, public_key, not_after
			FROM sidecar_presence_key
			WHERE sidecar_id = $1 AND revoke_time IS NULL
			ORDER BY key_id
		`,
		sidecarId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			key := &bridge.KeyRow{Purpose: bridge.KeyPurpose_KEY_PURPOSE_PRESENCE, Signer: sidecarId.Bytes()}
			var keyAlg int32
			var notAfter time.Time
			server.Raise(result.Scan(&key.KeyId, &keyAlg, &key.PublicKey, &notAfter))
			key.Alg, key.NotAfter = bridge.KeyAlg(keyAlg), notAfter.UnixMilli()
			device.Keys = append(device.Keys, key)
		}
	})
	return
}

// A device that stood in a log which api held, for seedSidecarLetInsInTx.
type sidecarLetInSeed struct {
	sidecarId server.Id
	browser   bool
	keys      []*bridge.KeyRow
}

// The devices of persons that stand at state, the last of a log that goes home.
func sidecarLetInSeeds(state *sidecar.ConfigState) []*sidecarLetInSeed {
	seeds := []*sidecarLetInSeed{}
	for _, sidecarId := range state.SidecarIds() {
		row := state.SidecarRow(sidecarId)
		if row == nil || row.GetRevokedAt() != 0 || row.GetParkedAt() != 0 || row.GetEphemeral() || len(row.GetTagIds()) != 0 || len(row.GetMemberId()) == 0 {
			continue
		}
		seeds = append(seeds, &sidecarLetInSeed{
			sidecarId: server.Id(sidecarId),
			browser:   row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_BROWSER) != 0,
			keys:      state.LiveKeys(sidecarId),
		})
	}
	return seeds
}

// Takes over who stood in the log that api held as it moves home, in the transaction that stops it: from then on api can't
// ask it any more. A device whose row api holds no person for stands no longer.
func seedSidecarLetInsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, seeds []*sidecarLetInSeed, now time.Time) {
	if !server.SidecarMg1Linked() {
		return
	}
	for _, seed := range seeds {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_let_in (sidecar_id, network_id, user_id, way, browser, let_in_time)
				SELECT sidecar_identity.sidecar_id, sidecar_identity.network_id, network_client_owner.owner_user_id, $4, $5, $6
				FROM sidecar_identity
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
				INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
				WHERE
					sidecar_identity.sidecar_id = $1 AND
					sidecar_identity.network_id = $2 AND
					sidecar_identity.status = $3 AND
					sidecar_identity_binding.generation = (
						SELECT MAX(current_binding.generation)
						FROM sidecar_identity_binding current_binding
						WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
					) AND
					network_client_owner.owner_user_id IS NOT NULL
				ON CONFLICT (sidecar_id) DO UPDATE SET browser = EXCLUDED.browser
			`,
			seed.sidecarId,
			networkId,
			SidecarIdentityStatusActive,
			sidecarLetInLog,
			seed.browser,
			now.UTC(),
		))
		if tag.RowsAffected() == 0 {
			continue
		}
		// the log's keys, and no others: one it revoked meanwhile is gone here too
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE sidecar_presence_key SET revoke_time = $2 WHERE sidecar_id = $1 AND revoke_time IS NULL AND NOT (key_id = ANY($3))`,
			seed.sidecarId,
			now.UTC(),
			sidecarLetInKeyIds(seed.keys),
		))
		for _, key := range seed.keys {
			putSidecarPresenceKeyInTx(ctx, tx, seed.sidecarId, key, now)
		}
	}
}

func sidecarLetInKeyIds(keys []*bridge.KeyRow) [][]byte {
	keyIds := [][]byte{}
	for _, key := range keys {
		keyIds = append(keyIds, key.GetKeyId())
	}
	return keyIds
}

// With the network, before its identities go.
func removeSidecarLetInsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM sidecar_presence_key
			USING sidecar_let_in
			WHERE sidecar_let_in.sidecar_id = sidecar_presence_key.sidecar_id AND sidecar_let_in.network_id = $1
		`,
		networkId,
	))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM sidecar_let_in WHERE network_id = $1`, networkId))
}

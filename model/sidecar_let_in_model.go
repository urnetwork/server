package model

// Which devices a network let in, for a network whose log a store of its own holds (NetworkLogLocal), where api can't ask
// the log (§7.10). api's rows say which devices signed up, and whoever has a person's sign-in can sign one up, so the
// removal of somebody else's device or access is taken only from a device that stands here: a member act
// (network_member_act_model.go) and a signed removal (network_client_remove_signed.go). What is here is what the network's
// own devices signed (sidecar's identity_let_in_api.go and let_in_verify.go), through POST /sidecar/let-in:
//
//	first    the first Owner's device to say that it began the network, before any other stood here. Nobody after it. Whoever has
//	         an auth key can say so too, so api's own rows must show it of a device that came by one: no other device signed up
//	         before it, not even one that is gone, and its key was for one use within minutes, as `ur login` makes it
//	         (sidecarBeganByLoginKeyInTx). Any other that came by an auth key only comes to stand here as device or log
//	device   one that a device which stands here let in by a signed statement: a device of the same person, or of an Owner,
//	         Admin or IT admin, and for an Owner's or Admin's device only one of theirs, as in the log
//	waited   one that no device here let in, for a person who lost all of theirs or came back by recovery words: it signed up
//	         SidecarLetInSettings.WaitAge ago, and the person has had no other that stands here for as long. One that came by
//	         an auth key, a server, never stops that wait (owner decision 1634). Whoever has a stolen sign-in could wait for it
//	         too, but only after ending the devices of the person's own sign-ins, which the person sees
//	log      api held the log, and it moved home: each device that stood in it at its end (seedSidecarLetInsInTx)
//	parked   what a compromise parks in the log counts no more, though its identity goes on: the signer's removal names it,
//	         here or in remove-client {signed}, and so does what the removed device or a parked one let in that the
//	         signer's log doesn't hold as standing on (parkSidecarsInTx). The removed device is parked with them: the log
//	         doesn't hold it any more, and its identity ends only with a remove-client that is taken, which may come later or
//	         be refused, as every one of a computer's that came by an auth key. A device that nobody handed in stands here as
//	         parked, so that it never counts by waiting. A later AdmissionConfirm or OwnerConfirm lifts it. A removal and a
//	         confirmation say at which position of the log they were signed, and the later one stands whichever comes first.
//	         The removed device itself counts no more by that word either, also while its removal at api is refused or still
//	         on its way: it would take the others out of the park again
//	consented whether the device's own person let it in, for that person's program pages (DESIGN-COMPUTE §29.11; sidecar's
//	         program_share_claim.go), by the clauses of the log's own consent (sidecar's acl_consent.go) that can be told
//	         here: it is first, or one of the same person's that was consented so let it in or confirmed it, or it came as
//	         the first device of an invited member, or the log that api held says so. A park ends it, and one of the
//	         person's own confirms it again. waited is no consent. api knows no recovery key, so what one let in has none.
//	         Only a word of the person's own (consent_n) that was signed after what last ended it (consent_end_n: a park, or a
//	         read-only or paired admission) gives it: a device hands its old statements in again at every start, and none of
//	         them brings back what somebody else's admission or confirmation since then didn't give
//	limited  whether its admission, or the log that api held, has it read-only or paired: it has no consent meanwhile. While
//	         neither was handed in, as for one that a removal parked first, this isn't known, and a confirmation alone gives
//	         none. A paired device may be let in whole under the same id, and one that the store left on an island of its own
//	         may be paired after it was whole, so the admission signed later says it (limited_n), whichever comes here first
//	enclave  a person's agents' enclave that a consented device of theirs let in, until its end, for those pages alone and in
//	         a table of its own (sidecar_enclave_let_in): it stands here for nothing else. What its signer's compromise
//	         ends goes with the row
//	keys     the public halves of those devices' presence keys. A device that has a live one confirms with it, and a browser
//	         always does (sidecar.LetInDevice)
//
// A device's end is its identity's: a revoked one stands here no more, and an identity is never revived. While api holds the
// log nothing here is asked, and what stands here when it moves home is what stood in the log, nothing from before. The rows
// go with the network.

import (
	"bytes"
	"context"
	"errors"
	"slices"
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
	// The most uses and the longest life of the auth key of a device that is taken as the one that began the network: what
	// `ur login` asks for (sidecar's cli/urcli_login.go), so that no key handed out for servers is one.
	LoginKeyMaxUses     int
	LoginKeyMaxLifetime time.Duration
}

func DefaultSidecarLetInSettings() *SidecarLetInSettings {
	return &SidecarLetInSettings{
		WaitAge:             7 * 24 * time.Hour,
		LoginKeyMaxUses:     1,
		LoginKeyMaxLifetime: 5 * time.Minute,
	}
}

// How a device came to stand here, sidecar_let_in.way.
const (
	sidecarLetInFirst  = "first"
	sidecarLetInDevice = "device"
	sidecarLetInWaited = "waited"
	sidecarLetInLog    = "log"
	// nobody handed it in before a removal parked it
	sidecarLetInParked = "parked"
)

// Whether a row is limited once a statement about its device is in: the later of the two says it. At one position, or where
// one of them has none, nothing orders them, and it is limited if either says so.
const sidecarLetInLimitedSql = `(CASE
	WHEN EXCLUDED.limited IS NULL THEN sidecar_let_in.limited
	WHEN sidecar_let_in.limited IS NULL THEN EXCLUDED.limited
	WHEN EXCLUDED.limited_n = 0 OR sidecar_let_in.limited_n = 0 OR EXCLUDED.limited_n = sidecar_let_in.limited_n THEN sidecar_let_in.limited OR EXCLUDED.limited
	WHEN EXCLUDED.limited_n < sidecar_let_in.limited_n THEN sidecar_let_in.limited
	ELSE EXCLUDED.limited
END)`

// Where the newest word of the person's own on a device was signed, once EXCLUDED's statement is in, 0 for none that counts:
// what was signed while the device was limited is no yes to more, and a confirmation that came here before any admission did
// is none of a later admission's.
const sidecarLetInConsentSql = `(CASE
	WHEN ` + sidecarLetInLimitedSql + ` THEN 0
	WHEN sidecar_let_in.limited IS NULL AND sidecar_let_in.consent_n < EXCLUDED.limited_n THEN EXCLUDED.consent_n
	ELSE GREATEST(sidecar_let_in.consent_n, EXCLUDED.consent_n)
END)`

// Whether the device of a row counts, its identity aside: no removal parked it, or a later confirmation lifted that.
const sidecarLetInStandsSql = `(sidecar_let_in.park_n = 0 OR sidecar_let_in.park_n < sidecar_let_in.confirm_n)`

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
// Beside a removal as compromised, what the caller's log parked by it.
type SidecarLetInArgs struct {
	Signed   []byte                `json:"signed,omitempty"`
	Proposal []byte                `json:"proposal,omitempty"`
	Cascade  *sidecar.LetInCascade `json:"cascade,omitempty"`
	Stands   bool                  `json:"stands,omitempty"`
	Began    bool                  `json:"began,omitempty"`
	Browser  bool                  `json:"browser,omitempty"`
}

// Keeps what the caller says of who is let in (the file header). An error is api's own, and the device asks again.
func PostSidecarLetIn(letIn *SidecarLetInArgs, clientSession *session.ClientSession, now time.Time) (refusal SidecarLetInRefusal, returnErr error) {
	ctx, byJwt := clientSession.Ctx, clientSession.ByJwt
	if (len(letIn.Signed) == 0) != letIn.Stands || letIn.Began && !letIn.Stands || len(letIn.Signed) == 0 && (len(letIn.Proposal) != 0 || letIn.Cascade != nil) {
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
		if letIn.Cascade != nil {
			compromisedId, at, err := device.VerifyCompromise(letIn.Signed, letIn.Proposal, now)
			if err != nil {
				refusal = sidecarLetInErrorRefusal(err)
				return
			}
			parkSidecarsInTx(ctx, tx, byJwt.NetworkId, caller, role, server.Id(compromisedId), letIn.Cascade, at, now)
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
			if admission.Enclave {
				refusal = letEnclaveInInTx(ctx, tx, byJwt.NetworkId, caller, admission, now)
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
	var stands, known, begun bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				EXISTS (SELECT 1 FROM sidecar_let_in WHERE sidecar_id = $1 AND `+sidecarLetInStandsSql+`),
				EXISTS (SELECT 1 FROM sidecar_let_in WHERE sidecar_id = $1),
				EXISTS (SELECT 1 FROM sidecar_let_in WHERE network_id = $2)
		`,
		caller.sidecarId,
		networkId,
	).Scan(&stands, &known, &begun))
	if stands {
		return ""
	}
	if known {
		// a parked one waits for another's word however long
		return SidecarLetInNotLetIn
	}
	settings := DefaultSidecarLetInSettings()
	way := sidecarLetInWaited
	if !begun && letIn.Began && role == NetworkMemberRoleOwner && (!caller.authKey || sidecarBeganByLoginKeyInTx(ctx, tx, networkId, caller, settings)) {
		way = sidecarLetInFirst
	} else if caller.authKey {
		// whoever has an auth key has such a client before anybody let its device in, so waiting gives it nothing
		return SidecarLetInNotLetIn
	} else if !sidecarWaitedInTx(ctx, tx, networkId, caller, now.Add(-settings.WaitAge)) {
		return SidecarLetInWait
	}
	var limited *bool
	if way == sidecarLetInFirst {
		// nobody admitted the device that began the network, so nothing limits it
		limited = new(false)
	}
	putSidecarLetInInTx(ctx, tx, networkId, caller.sidecarId, caller.ownerUserId, way, nil, letIn.Browser, way == sidecarLetInFirst, limited, 0, now)
	return ""
}

// Whether api's rows show that the caller, which came by an auth key, began the network: no other sidecar signed up by the time
// that it did, a removed one's row included, and its key was one that `ur login` makes. The key's row goes within the hour after
// its end (RemoveExpiredNetworkAuthKeys), and without it nothing shows what the key was, so the caller is refused.
func sidecarBeganByLoginKeyInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, settings *SidecarLetInSettings) (began bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				NOT EXISTS (
					SELECT 1
					FROM sidecar_identity
					INNER JOIN sidecar_identity earlier ON earlier.network_id = sidecar_identity.network_id
					WHERE
						sidecar_identity.sidecar_id = $1 AND
						earlier.sidecar_id <> sidecar_identity.sidecar_id AND
						earlier.create_time <= sidecar_identity.create_time
				) AND
				EXISTS (
					SELECT 1
					FROM sidecar_identity_binding
					INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
					INNER JOIN network_auth_key ON network_auth_key.auth_key_id = network_client_owner.auth_key_id
					WHERE
						sidecar_identity_binding.sidecar_id = $1 AND
						sidecar_identity_binding.generation = (
							SELECT MAX(current_binding.generation)
							FROM sidecar_identity_binding current_binding
							WHERE current_binding.sidecar_id = $1
						) AND
						network_auth_key.network_id = $2 AND
						network_auth_key.max_uses <= $3 AND
						network_auth_key.expire_time <= network_auth_key.create_time + make_interval(secs => $4)
				)
		`,
		caller.sidecarId,
		networkId,
		settings.LoginKeyMaxUses,
		settings.LoginKeyMaxLifetime.Seconds(),
	).Scan(&began))
	return
}

// Whether the caller's sidecar signed up by since, and its person has had no other device that stands here from then on, one
// that came by an auth key aside (owner decision 1634).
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
					LEFT JOIN network_client_owner ON network_client_owner.client_id = current_binding.client_id
					WHERE
						sidecar_let_in.network_id = $2 AND
						sidecar_let_in.user_id = $3 AND
						network_client_owner.auth_key_id IS NULL AND
						(
							sidecar_identity.status = $5 AND network_client.active AND `+sidecarLetInStandsSql+` OR
							sidecar_let_in.park_time > $4 OR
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

// A person's active device of the network, as who lets it in, parks it or takes it out of a park needs it.
type sidecarLetInSubject struct {
	sidecarId         server.Id
	userId            server.Id
	memberId          server.Id
	identityPublicKey []byte
	// its client came by an auth key
	authKey bool
}

// The persons' active devices among sidecarIds, by id.
func readSidecarLetInSubjectsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarIds []server.Id) []*sidecarLetInSubject {
	subjects := []*sidecarLetInSubject{}
	result, err := tx.Query(
		ctx,
		`
			SELECT
				sidecar_identity.sidecar_id,
				network_client_owner.owner_user_id,
				network_client_owner.member_id,
				sidecar_identity.identity_public_key,
				network_client_owner.auth_key_id IS NOT NULL
			FROM sidecar_identity
			INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				sidecar_identity.sidecar_id = ANY($1) AND
				sidecar_identity.network_id = $2 AND
				sidecar_identity.status = $3 AND
				sidecar_identity_binding.generation = (
					SELECT MAX(current_binding.generation)
					FROM sidecar_identity_binding current_binding
					WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
				) AND
				network_client.network_id = $2 AND
				network_client.active AND
				network_client_owner.owner_user_id IS NOT NULL AND
				NOT network_client_owner.tagged AND
				NOT network_client_owner.ephemeral
			ORDER BY sidecar_identity.sidecar_id
		`,
		sidecarIds,
		networkId,
		SidecarIdentityStatusActive,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			subject := &sidecarLetInSubject{}
			var memberId *server.Id
			server.Raise(result.Scan(&subject.sidecarId, &subject.userId, &memberId, &subject.identityPublicKey, &subject.authKey))
			// a personal network's one member is its person, by their user id
			subject.memberId = subject.userId
			if memberId != nil {
				subject.memberId = *memberId
			}
			subjects = append(subjects, subject)
		}
	})
	return subjects
}

// Whether the caller's person has no say over the subject: their own devices are theirs, an Owner and an Admin have it over
// everybody's, and an IT admin over everybody's but an Owner's or Admin's.
func sidecarLetInRefusesSubjectInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, subject *sidecarLetInSubject) SidecarLetInRefusal {
	if subject.userId == caller.ownerUserId {
		return ""
	}
	member := GetNetworkMemberInTx(ctx, tx, subject.memberId)
	if member == nil || member.NetworkId != networkId {
		return SidecarLetInNoSubject
	}
	switch role {
	case NetworkMemberRoleOwner, NetworkMemberRoleAdmin:
		return ""
	case NetworkMemberRoleItAdmin:
		if member.Role != NetworkMemberRoleOwner && member.Role != NetworkMemberRoleAdmin {
			return ""
		}
	}
	return SidecarLetInForbidden
}

// Lets the admission's device in by the caller's word, whose signature verified, or takes it out of a park.
func letSidecarInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, admission *sidecar.LetInAdmission, now time.Time) SidecarLetInRefusal {
	subjects := readSidecarLetInSubjectsInTx(ctx, tx, networkId, []server.Id{server.Id(admission.SidecarId)})
	if len(subjects) == 0 {
		return SidecarLetInNoSubject
	}
	subject := subjects[0]
	if !admission.Confirms && (!bytes.Equal(subject.identityPublicKey, admission.IdentityPublicKey) || subject.memberId != server.Id(admission.MemberId)) {
		return SidecarLetInNoSubject
	}
	if admission.OwnPerson && subject.userId != caller.ownerUserId {
		return SidecarLetInForbidden
	}
	if refusal := sidecarLetInRefusesSubjectInTx(ctx, tx, networkId, caller, role, subject); refusal != "" {
		return refusal
	}
	ownWord := subject.userId == caller.ownerUserId && sidecarConsentedInTx(ctx, tx, networkId, caller.sidecarId)
	if admission.Confirms {
		// it speaks of the admission that stood as it was signed, and of a limited one it is no yes to more
		consentSql := `(CASE WHEN $5 AND limited IS NOT TRUE AND limited_n <= $3 THEN GREATEST(consent_n, $3) ELSE consent_n END)`
		if tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE sidecar_let_in
				SET
					confirm_signer_sidecar_id = CASE WHEN confirm_n < $3 THEN $4 ELSE confirm_signer_sidecar_id END,
					confirm_n = GREATEST(confirm_n, $3),
					consent_n = `+consentSql+`,
					consented = consent_end_n < `+consentSql+` AND limited IS FALSE
				WHERE sidecar_id = $1 AND network_id = $2
			`,
			subject.sidecarId,
			networkId,
			int64(admission.At),
			caller.sidecarId,
			ownWord,
		)); tag.RowsAffected() == 0 {
			// nobody handed the device in yet, nor what parked it
			return SidecarLetInNoSubject
		}
		return ""
	}
	consented := !admission.Limited && (ownWord || admission.Invited && sidecarFirstOfPersonInTx(ctx, tx, networkId, subject))
	putSidecarLetInInTx(ctx, tx, networkId, subject.sidecarId, subject.userId, sidecarLetInDevice, &caller.sidecarId, admission.Browser, consented, &admission.Limited, admission.At, now)
	return ""
}

// Whether the device stands here by its own person's word (the file header).
func sidecarConsentedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id) (consented bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM sidecar_let_in WHERE sidecar_id = $1 AND network_id = $2 AND consented AND `+sidecarLetInStandsSql+`)`,
		sidecarId,
		networkId,
	).Scan(&consented))
	return
}

// Whether no other device of the person's was ever let in here, one that ended included, as the log asks of an invited
// member's first.
func sidecarFirstOfPersonInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subject *sidecarLetInSubject) (first bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM sidecar_let_in WHERE network_id = $1 AND user_id = $2 AND sidecar_id <> $3)`,
		networkId,
		subject.userId,
		subject.sidecarId,
	).Scan(&first))
	return
}

// Keeps the admission of the caller's own person's agents' enclave until its end. The enclave's identity is the one that the
// admission names, bound to an active client of the network's.
func letEnclaveInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, admission *sidecar.LetInAdmission, now time.Time) SidecarLetInRefusal {
	signers := readSidecarLetInSubjectsInTx(ctx, tx, networkId, []server.Id{caller.sidecarId})
	if len(signers) == 0 || signers[0].memberId != server.Id(admission.MemberId) || !sidecarConsentedInTx(ctx, tx, networkId, caller.sidecarId) {
		return SidecarLetInForbidden
	}
	enrolled := false
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM sidecar_identity
				WHERE sidecar_id = $1 AND network_id = $2 AND status = $3 AND identity_public_key = $4
			)
		`,
		server.Id(admission.SidecarId),
		networkId,
		SidecarIdentityStatusActive,
		admission.IdentityPublicKey,
	).Scan(&enrolled))
	if !enrolled {
		return SidecarLetInNoSubject
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM sidecar_enclave_let_in WHERE network_id = $1 AND not_after <= $2`, networkId, now.UTC()))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO sidecar_enclave_let_in (sidecar_id, network_id, member_id, signer_sidecar_id, let_in_time, not_after)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (sidecar_id) DO NOTHING
		`,
		server.Id(admission.SidecarId),
		networkId,
		server.Id(admission.MemberId),
		caller.sidecarId,
		now.UTC(),
		admission.NotAfter.UTC(),
	))
	return ""
}

// A device or an agents' enclave that may serve its person's program pages while a store of the network's own holds its log.
type sidecarShareDevice struct {
	sidecarId         server.Id
	memberId          server.Id
	identityPublicKey []byte
	// an enclave's end; zero for a device
	notAfter time.Time
}

// Those of the network at now, the ones that came last first, at most maxCount: each with an active identity on an active
// client, of a person who is in the network. It isn't asked where api holds the log.
func readSidecarShareDevices(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time, maxCount int) []*sidecarShareDevice {
	devices := []*sidecarShareDevice{}
	if !server.SidecarMg1Linked() {
		return devices
	}
	// a personal network's one member is its person, by their user id, and has no row of a team's members
	memberSql := `true`
	if server.SidecarMg6Linked() {
		memberSql = `(
			let_in.member_id = let_in.user_id OR
			EXISTS (SELECT 1 FROM network_member WHERE network_member.member_id = let_in.member_id AND network_member.network_id = $1 AND NOT network_member.pending)
		)`
	}
	result, err := query.Query(
		ctx,
		`
			SELECT let_in.sidecar_id, let_in.member_id, sidecar_identity.identity_public_key, let_in.not_after
			FROM (
				SELECT
					sidecar_let_in.sidecar_id,
					COALESCE(network_client_owner.member_id, network_client_owner.owner_user_id) AS member_id,
					network_client_owner.owner_user_id AS user_id,
					sidecar_let_in.let_in_time,
					NULL::timestamp AS not_after
				FROM sidecar_let_in
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_let_in.sidecar_id
				INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
				WHERE
					sidecar_let_in.network_id = $1 AND
					sidecar_let_in.consented AND
					`+sidecarLetInStandsSql+` AND
					sidecar_identity_binding.generation = (
						SELECT MAX(current_binding.generation)
						FROM sidecar_identity_binding current_binding
						WHERE current_binding.sidecar_id = sidecar_let_in.sidecar_id
					) AND
					network_client_owner.owner_user_id = sidecar_let_in.user_id AND
					NOT network_client_owner.tagged AND
					NOT network_client_owner.ephemeral
				UNION ALL
				SELECT
					sidecar_enclave_let_in.sidecar_id,
					sidecar_enclave_let_in.member_id,
					sidecar_let_in.user_id,
					sidecar_enclave_let_in.let_in_time,
					sidecar_enclave_let_in.not_after
				FROM sidecar_enclave_let_in
				INNER JOIN sidecar_let_in ON sidecar_let_in.sidecar_id = sidecar_enclave_let_in.signer_sidecar_id
				WHERE sidecar_enclave_let_in.network_id = $1 AND $3 < sidecar_enclave_let_in.not_after
			) let_in
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = let_in.sidecar_id
			WHERE
				sidecar_identity.network_id = $1 AND
				sidecar_identity.status = $2 AND
				EXISTS (
					SELECT 1
					FROM sidecar_identity_binding
					INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
					WHERE sidecar_identity_binding.sidecar_id = let_in.sidecar_id AND network_client.network_id = $1 AND network_client.active
				) AND
				`+memberSql+`
			ORDER BY let_in.let_in_time DESC, let_in.sidecar_id
			LIMIT $4
		`,
		networkId,
		SidecarIdentityStatusActive,
		now.UTC(),
		maxCount,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			device := &sidecarShareDevice{}
			var notAfter *time.Time
			server.Raise(result.Scan(&device.sidecarId, &device.memberId, &device.identityPublicKey, &notAfter))
			if notAfter != nil {
				device.notAfter = *notAfter
			}
			devices = append(devices, device)
		}
	})
	return devices
}

// Ends the count of compromisedId, whose removal the caller signed at position at, and whose device counts and confirmed it,
// where the removal hasn't ended its identity already, and of what the log parks with it: each that cascade names, and each
// that one of these or the removed one let in or took out of a park here while cascade doesn't name it as standing on. The
// last are what the signer's log doesn't hold: a device can hand one in that never came into the log. Whom the caller's
// person has no say over goes on.
func parkSidecarsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, compromisedId server.Id, cascade *sidecar.LetInCascade, at uint64, now time.Time) {
	stands := map[server.Id]bool{caller.sidecarId: true}
	for _, sidecarId := range cascade.Stands {
		stands[server.Id(sidecarId)] = true
	}
	ended, browsers := []server.Id{compromisedId}, map[server.Id]bool{}
	for _, parked := range cascade.Parks {
		if sidecarId := server.Id(parked.SidecarId); !stands[sidecarId] && !slices.Contains(ended, sidecarId) {
			ended = append(ended, sidecarId)
			browsers[sidecarId] = parked.Browser
		}
	}
	type word struct {
		sidecarId server.Id
		signerId  server.Id
	}
	words := []word{}
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_id, signer_sidecar_id FROM sidecar_let_in WHERE network_id = $1 AND signer_sidecar_id IS NOT NULL
			UNION ALL
			SELECT sidecar_id, confirm_signer_sidecar_id FROM sidecar_let_in WHERE network_id = $1 AND confirm_signer_sidecar_id IS NOT NULL
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var said word
			server.Raise(result.Scan(&said.sidecarId, &said.signerId))
			words = append(words, said)
		}
	})
	// each that joins may have let in others
	for i := 0; i < len(ended); i += 1 {
		for _, said := range words {
			if said.signerId == ended[i] && !stands[said.sidecarId] && !slices.Contains(ended, said.sidecarId) {
				ended = append(ended, said.sidecarId)
			}
		}
	}
	endEnclavesInTx(ctx, tx, networkId, caller, role, compromisedId, ended)
	// the removed one among them, while its identity is active still
	for _, subject := range readSidecarLetInSubjectsInTx(ctx, tx, networkId, ended) {
		if sidecarLetInRefusesSubjectInTx(ctx, tx, networkId, caller, role, subject) != "" {
			continue
		}
		parkSidecarInTx(ctx, tx, networkId, subject, browsers[subject.sidecarId], at, ended, now)
	}
}

// Ends for the program pages each agents' enclave that one of signerIds let in, and enclaveId where that is one, but for those
// of a person that the caller's has no say over. One that comes back is a new incarnation, let in anew.
func endEnclavesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, caller *removeClientSignedCaller, role NetworkMemberRole, enclaveId server.Id, signerIds []server.Id) {
	enclaves := []*sidecarLetInSubject{}
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_enclave_let_in.sidecar_id, sidecar_enclave_let_in.member_id, sidecar_let_in.user_id
			FROM sidecar_enclave_let_in
			INNER JOIN sidecar_let_in ON sidecar_let_in.sidecar_id = sidecar_enclave_let_in.signer_sidecar_id
			WHERE
				sidecar_enclave_let_in.network_id = $1 AND
				(sidecar_enclave_let_in.signer_sidecar_id = ANY($2) OR sidecar_enclave_let_in.sidecar_id = $3)
			ORDER BY sidecar_enclave_let_in.sidecar_id
		`,
		networkId,
		signerIds,
		enclaveId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			enclave := &sidecarLetInSubject{}
			server.Raise(result.Scan(&enclave.sidecarId, &enclave.memberId, &enclave.userId))
			enclaves = append(enclaves, enclave)
		}
	})
	endedIds := []server.Id{}
	for _, enclave := range enclaves {
		if sidecarLetInRefusesSubjectInTx(ctx, tx, networkId, caller, role, enclave) == "" {
			endedIds = append(endedIds, enclave.sidecarId)
		}
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM sidecar_enclave_let_in WHERE network_id = $1 AND sidecar_id = ANY($2)`, networkId, endedIds))
}

// Parks one device at position at. A confirmation by one of voidSignerIds counts for nothing. One that came by an auth key
// and that nobody let in counts for nothing as it is. Its keys go: it hands them in again once the park is lifted.
func parkSidecarInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subject *sidecarLetInSubject, browser bool, at uint64, voidSignerIds []server.Id, now time.Time) {
	if !subject.authKey {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_let_in (sidecar_id, network_id, user_id, way, browser, let_in_time)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (sidecar_id) DO NOTHING
			`,
			subject.sidecarId,
			networkId,
			subject.userId,
			sidecarLetInParked,
			browser,
			now.UTC(),
		))
	}
	// its person's own word goes too, but for one that confirmed the device later than this, or a log that api held then
	consentSql := `(CASE
		WHEN GREATEST(park_n, $3) < confirm_n AND (
			confirm_signer_sidecar_id IS NULL OR
			NOT (confirm_signer_sidecar_id = ANY($5)) AND EXISTS (
				SELECT 1 FROM sidecar_let_in signer
				WHERE signer.sidecar_id = sidecar_let_in.confirm_signer_sidecar_id AND signer.user_id = sidecar_let_in.user_id AND signer.consented
			)
		) THEN consent_n
		ELSE 0
	END)`
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE sidecar_let_in
			SET
				park_time = CASE WHEN park_n < $3 THEN $4 ELSE park_time END,
				park_n = GREATEST(park_n, $3),
				confirm_n = CASE WHEN confirm_signer_sidecar_id = ANY($5) THEN 0 ELSE confirm_n END,
				confirm_signer_sidecar_id = CASE WHEN confirm_signer_sidecar_id = ANY($5) THEN NULL ELSE confirm_signer_sidecar_id END,
				consent_n = `+consentSql+`,
				consent_end_n = GREATEST(consent_end_n, $3),
				consented = GREATEST(consent_end_n, $3) < `+consentSql+` AND limited IS FALSE
			WHERE sidecar_id = $1 AND network_id = $2
		`,
		subject.sidecarId,
		networkId,
		int64(at),
		now.UTC(),
		voidSignerIds,
	))
	dropParkedPresenceKeysInTx(ctx, tx, networkId)
}

// The live keys of the network's parked devices go. One that was given back stays given back.
func dropParkedPresenceKeysInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM sidecar_presence_key
			USING sidecar_let_in
			WHERE
				sidecar_let_in.sidecar_id = sidecar_presence_key.sidecar_id AND
				sidecar_let_in.network_id = $1 AND
				NOT `+sidecarLetInStandsSql+` AND
				sidecar_presence_key.revoke_time IS NULL
		`,
		networkId,
	))
}

// The first word on a device stands, but whether it is a browser is better known from the statement that let it in than from
// itself. A word of its own person's that comes later adds their consent alone: a device hands its statements in again at every
// start, and it may have been taken before its own consent was known here. limited is what the statement signed at position
// limitedAt says, nil for one that doesn't: a device that is limited by the later one has no consent, and a word of its person's
// from before the last that limited it gives none (the file header). A statement that names no position is older than any other.
func putSidecarLetInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id, userId server.Id, way string, signerSidecarId *server.Id, browser bool, consented bool, limited *bool, limitedAt uint64, now time.Time) {
	consentAt, consentEndAt := uint64(0), uint64(0)
	if consented {
		consentAt = max(limitedAt, 1)
	}
	if limited != nil && *limited {
		consentEndAt = limitedAt
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO sidecar_let_in (
				sidecar_id, network_id, user_id, way, signer_sidecar_id, browser, let_in_time, consented, limited, limited_n, consent_n, consent_end_n
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (sidecar_id) DO UPDATE
			SET
				way = CASE WHEN sidecar_let_in.way = '`+sidecarLetInWaited+`' THEN EXCLUDED.way ELSE sidecar_let_in.way END,
				signer_sidecar_id = CASE WHEN sidecar_let_in.way = '`+sidecarLetInWaited+`' THEN EXCLUDED.signer_sidecar_id ELSE sidecar_let_in.signer_sidecar_id END,
				browser = CASE WHEN sidecar_let_in.way = '`+sidecarLetInWaited+`' THEN EXCLUDED.browser ELSE sidecar_let_in.browser END,
				consented = GREATEST(sidecar_let_in.consent_end_n, EXCLUDED.consent_end_n) < `+sidecarLetInConsentSql+` AND `+sidecarLetInLimitedSql+` IS FALSE,
				consent_n = `+sidecarLetInConsentSql+`,
				consent_end_n = GREATEST(sidecar_let_in.consent_end_n, EXCLUDED.consent_end_n),
				limited = `+sidecarLetInLimitedSql+`,
				limited_n = GREATEST(sidecar_let_in.limited_n, EXCLUDED.limited_n)
			WHERE
				sidecar_let_in.way = '`+sidecarLetInWaited+`' OR
				sidecar_let_in.consent_n < EXCLUDED.consent_n OR
				sidecar_let_in.consent_end_n < EXCLUDED.consent_end_n OR
				EXCLUDED.limited IS NOT NULL AND (EXCLUDED.limited IS DISTINCT FROM sidecar_let_in.limited OR sidecar_let_in.limited_n < EXCLUDED.limited_n)
		`,
		sidecarId,
		networkId,
		userId,
		way,
		signerSidecarId,
		browser,
		now.UTC(),
		consented,
		limited,
		int64(limitedAt),
		int64(consentAt),
		int64(consentEndAt),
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
				`+sidecarLetInStandsSql+` AND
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

// A device that stood in a log which api held, or was parked there, for seedSidecarLetInsInTx.
type sidecarLetInSeed struct {
	sidecarId server.Id
	browser   bool
	parked    bool
	// its own person let it in, by that log
	consented bool
	// read-only or paired there
	limited bool
	keys    []*bridge.KeyRow
}

// The devices of persons at state, the last of a log that goes home: those that stand, and those that are parked.
func sidecarLetInSeeds(state *sidecar.ConfigState) []*sidecarLetInSeed {
	seeds := []*sidecarLetInSeed{}
	// one that can't be judged is none's by consent, and so serves no program page from here on
	acl, _ := state.Acl()
	for _, sidecarId := range state.SidecarIds() {
		row := state.SidecarRow(sidecarId)
		if row == nil || row.GetRevokedAt() != 0 || row.GetEphemeral() || len(row.GetTagIds()) != 0 || len(row.GetMemberId()) == 0 {
			continue
		}
		limited := row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY|bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED) != 0
		seeds = append(seeds, &sidecarLetInSeed{
			sidecarId: server.Id(sidecarId),
			browser:   row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_BROWSER) != 0,
			parked:    row.GetParkedAt() != 0,
			consented: acl != nil && acl.Consented(sidecarId) && !limited,
			limited:   limited,
			keys:      state.LiveKeys(sidecarId),
		})
	}
	return seeds
}

// Takes over who stood in the log that api held as it moves home at position at, in the transaction that stops it: from then
// on api can't ask it any more. A device whose row api holds no person for stands no longer, and neither does any other
// that counted from an earlier time at home and doesn't stand in the log now: it waits for a confirmation there, as one that
// is parked does. What was signed before at is behind the log's own word.
func seedSidecarLetInsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, seeds []*sidecarLetInSeed, at uint64, now time.Time) {
	if !server.SidecarMg1Linked() {
		return
	}
	standingIds := []server.Id{}
	// a statement at home is signed at the log's end or later, so one from this position on counts beside the log's own word
	before := max(at, 2) - 1
	for _, seed := range seeds {
		if !seed.parked {
			standingIds = append(standingIds, seed.sidecarId)
		}
		way := sidecarLetInLog
		if seed.parked {
			way = sidecarLetInParked
		}
		consented, consentAt := seed.consented && !seed.parked, uint64(0)
		if consented {
			consentAt = before + 1
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_let_in (
					sidecar_id, network_id, user_id, way, browser, let_in_time, confirm_n, consented, limited, limited_n, consent_n, consent_end_n
				)
				SELECT sidecar_identity.sidecar_id, sidecar_identity.network_id, network_client_owner.owner_user_id, $4, $5, $6, $7, $8, $9, $10, $11, $10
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
				ON CONFLICT (sidecar_id) DO UPDATE
				SET browser = EXCLUDED.browser, park_n = 0, confirm_n = EXCLUDED.confirm_n, confirm_signer_sidecar_id = NULL, consented = EXCLUDED.consented,
					limited = EXCLUDED.limited, limited_n = EXCLUDED.limited_n, consent_n = EXCLUDED.consent_n, consent_end_n = EXCLUDED.consent_end_n
			`,
			seed.sidecarId,
			networkId,
			SidecarIdentityStatusActive,
			way,
			seed.browser,
			now.UTC(),
			int64(at),
			consented,
			seed.limited,
			int64(before),
			int64(consentAt),
		))
		if tag.RowsAffected() == 0 || seed.parked {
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
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE sidecar_let_in
			SET park_n = $3, park_time = $4, confirm_n = 0, confirm_signer_sidecar_id = NULL, consented = false,
				consent_n = 0, consent_end_n = $3
			FROM sidecar_identity
			WHERE
				sidecar_identity.sidecar_id = sidecar_let_in.sidecar_id AND
				sidecar_identity.status = $5 AND
				sidecar_let_in.network_id = $1 AND
				NOT (sidecar_let_in.sidecar_id = ANY($2))
		`,
		networkId,
		standingIds,
		int64(before),
		now.UTC(),
		SidecarIdentityStatusActive,
	))
	dropParkedPresenceKeysInTx(ctx, tx, networkId)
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
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM sidecar_enclave_let_in WHERE network_id = $1`, networkId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM sidecar_let_in WHERE network_id = $1`, networkId))
}

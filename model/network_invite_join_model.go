package model

// The proof an invited person's first device sends the device that invited
// them (§7.5, §8.5's invited clause; TEAM-ACCESS.md), carried by the server and
// judged by devices alone.
//
//	post     POST /network/member-invite-join {invite_id, sidecar_id, mac}, the
//	         joining device's own client credential: a device of a live member,
//	         neither tagged nor ephemeral, for the sidecar its client is bound
//	         to now. The mac is the join's HMAC under the invite fragment's
//	         one-time secret (sidecar's config_invite.go), which no request
//	         carries. A device has one row, which a later post replaces
//	list     GET /network/member-invite-joins?after=<sidecar_id>, a person's own
//	         sign-in whose role may create an invite, never an API key's or an
//	         admin token's (networkInviterInTx is both routes'). A device's own
//	         credential, `ur`'s daemon's, reads the joins for the invites its
//	         member made and no other, under the same role at that moment
//
// The proof itself is checked by no one here: the server never has the secret it
// is made with. The answer calls the joins unverified, and only the device that
// holds the invite's secret can say more. No device is admitted by a row here.
//
// A row goes when its device is admitted (the log's effects,
// removeAdmittedNetworkInviteJoins), when the device, its client or its member
// is removed (§7.10's chain), with its network, and MaxAge after the device
// first sent it for its invite. The mac is in no log and no admin event.
//
// Nothing here reads or writes network_invite_join unless the binary links MG6.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The bytes of a join's mac, HMAC-SHA-256's.
const networkInviteJoinMacByteCount = 32

// The budget of POST /network/member-invite-join, by the person.
const AccountActionMemberInviteJoin = "member_invite_join"

func init() {
	actionDisplayNames[AccountActionMemberInviteJoin] = "asking to join a team"
	RegisterRemovalEffect(RemovalEffectNetworkInviteJoin, applyNetworkInviteJoinRemovalEffectInTx)
}

// Tunables of the joins.
type NetworkInviteJoinSettings struct {
	// The largest body a post may have, 1 KiB: two ids and a mac take 180 bytes.
	MaxBodyByteCount int64
	// The posts one person may make in PostWindow.
	PostLimit  int
	PostWindow time.Duration
	// The most joins one read answers.
	ReadLimit int
	// The longest a row lives, an invite's own longest life.
	MaxAge time.Duration
}

func DefaultNetworkInviteJoinSettings() *NetworkInviteJoinSettings {
	return &NetworkInviteJoinSettings{
		MaxBodyByteCount: 1024,
		PostLimit:        20,
		PostWindow:       AccountActionDailyWindow,
		ReadLimit:        100,
		MaxAge:           30 * 24 * time.Hour,
	}
}

const (
	networkInviteJoinInvalidMessage    = "A join names its invite and its device, with a 32-byte proof."
	networkInviteJoinDeviceMessage     = "A join is sent by the member's own device that it names."
	networkInviteJoinsRefusedMessage   = "Only the team's Owners and Admins may read who asks to join."
	networkInviteJoinCredentialMessage = "A join is sent with a device's own credential."
)

// What the joins depend on apart from the database, so tests can replace it.
type networkInviteJoins struct {
	settings *NetworkInviteJoinSettings
	now      func() time.Time
	tierOf   func(ctx context.Context, networkId server.Id) NetworkTier
	// the sidecar whose current client clientId is, false for none
	clientSidecar func(ctx context.Context, networkId server.Id, clientId server.Id) (server.Id, bool)
}

func newNetworkInviteJoins() *networkInviteJoins {
	return &networkInviteJoins{
		settings:      DefaultNetworkInviteJoinSettings(),
		now:           server.NowUtc,
		tierOf:        NetworkTierOf,
		clientSidecar: currentClientSidecar,
	}
}

type NetworkMemberInviteJoinArgs struct {
	InviteId  server.Id `json:"invite_id"`
	SidecarId server.Id `json:"sidecar_id"`
	Mac       []byte    `json:"mac"`
}

// Leaves the mac out of a log line.
func (self *NetworkMemberInviteJoinArgs) String() string {
	return fmt.Sprintf("join of %s for invite %s", self.SidecarId, self.InviteId)
}

// Leaves the mac out of a %#v.
func (self *NetworkMemberInviteJoinArgs) GoString() string {
	return self.String()
}

type NetworkMemberInviteJoinResult struct {
	// when the server drops the join if nobody admits the device before
	ExpireTime time.Time `json:"expire_time"`
}

// POST /network/member-invite-join (the file header).
func NetworkMemberInviteJoin(args *NetworkMemberInviteJoinArgs, clientSession *session.ClientSession) (*NetworkMemberInviteJoinResult, error) {
	return newNetworkInviteJoins().post(args, clientSession)
}

func (self *networkInviteJoins) post(args *NetworkMemberInviteJoinArgs, clientSession *session.ClientSession) (*NetworkMemberInviteJoinResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId == nil || byJwt.MemberId == nil || clientSession.ApiKeyAuthenticated ||
		clientSession.UnsignedIdentity || clientSession.AdminCommand != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteJoinCredentialMessage)
	}
	if args == nil || args.InviteId == (server.Id{}) || args.SidecarId == (server.Id{}) || len(args.Mac) != networkInviteJoinMacByteCount {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, networkInviteJoinInvalidMessage)
	}
	notItsDevice := fmt.Errorf("%d %s", http.StatusForbidden, networkInviteJoinDeviceMessage)
	if sidecarId, ok := self.clientSidecar(ctx, byJwt.NetworkId, *byJwt.ClientId); !ok || sidecarId != args.SidecarId {
		return nil, notItsDevice
	}

	now := self.now().UTC().Truncate(time.Microsecond)
	var result *NetworkMemberInviteJoinResult
	var refusedErr error
	server.Tx(ctx, func(tx server.PgTx) {
		result, refusedErr = nil, nil
		if !networkInviteJoinStandsInTx(ctx, tx, byJwt, args.SidecarId) {
			refusedErr = notItsDevice
			return
		}
		if err := CheckAndRecordAccountActionRateLimitInTx(
			ctx, tx, byJwt.UserId, AccountActionMemberInviteJoin, self.settings.PostLimit, self.settings.PostWindow,
		); err != nil {
			refusedErr = fmt.Errorf("%d %s", http.StatusTooManyRequests, err)
			return
		}
		// a device that sends a join again for its invite gains no time
		var createTime time.Time
		server.Raise(tx.QueryRow(
			ctx,
			`
				INSERT INTO network_invite_join (sidecar_id, network_id, member_id, invite_id, mac, create_time)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (sidecar_id) DO UPDATE
				SET
					network_id = EXCLUDED.network_id,
					member_id = EXCLUDED.member_id,
					invite_id = EXCLUDED.invite_id,
					mac = EXCLUDED.mac,
					create_time = CASE
						WHEN network_invite_join.invite_id = EXCLUDED.invite_id THEN network_invite_join.create_time
						ELSE EXCLUDED.create_time
					END
				RETURNING create_time
			`,
			args.SidecarId,
			byJwt.NetworkId,
			*byJwt.MemberId,
			args.InviteId,
			args.Mac,
			now,
		).Scan(&createTime))
		result = &NetworkMemberInviteJoinResult{ExpireTime: createTime.Add(self.settings.MaxAge)}
	})
	if refusedErr != nil {
		return nil, refusedErr
	}
	return result, nil
}

// Whether the credential's member, its client and sidecarId all stand, each
// row held to the end of tx in the order a removal takes them, so a removal
// waits for a join and then deletes it, or ends it first.
func networkInviteJoinStandsInTx(ctx context.Context, tx server.PgTx, byJwt *session.ByJwt, sidecarId server.Id) bool {
	stands := func(sql string, args ...any) (found bool) {
		result, err := tx.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			found = result.Next()
		})
		return
	}
	return stands(
		`
			SELECT 1
			FROM network_member
			WHERE network_id = $1 AND user_id = $2 AND member_id = $3 AND NOT pending
			FOR SHARE
		`,
		byJwt.NetworkId, byJwt.UserId, *byJwt.MemberId,
	) && stands(
		`
			SELECT 1
			FROM network_client
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				network_client.client_id = $1 AND
				network_client.network_id = $2 AND
				network_client.active AND
				network_client_owner.member_id = $3 AND
				NOT network_client_owner.tagged AND
				NOT network_client_owner.ephemeral
			FOR SHARE OF network_client
		`,
		*byJwt.ClientId, byJwt.NetworkId, *byJwt.MemberId,
	) && stands(
		`
			SELECT 1
			FROM sidecar_identity
			WHERE sidecar_id = $1 AND network_id = $2 AND status = $3
			FOR SHARE
		`,
		sidecarId, byJwt.NetworkId, SidecarIdentityStatusActive,
	)
}

type GetNetworkMemberInviteJoinsArgs struct {
	// the sidecar_id to read after, in sidecar_id order; nil from the first
	After *server.Id
}

// One device that asks to join, as it said it.
type UnverifiedNetworkInviteJoin struct {
	SidecarId server.Id `json:"sidecar_id"`
	// the member the device is one of, which the server knows from its credential
	MemberId server.Id `json:"member_id"`
	// the invite the device names, which the server cannot check
	InviteId   server.Id `json:"invite_id"`
	Mac        []byte    `json:"mac"`
	CreateTime time.Time `json:"create_time"`
}

// Leaves the mac out of a log line.
func (self *UnverifiedNetworkInviteJoin) String() string {
	return fmt.Sprintf("unverified join of %s for invite %s", self.SidecarId, self.InviteId)
}

// Leaves the mac out of a %#v.
func (self *UnverifiedNetworkInviteJoin) GoString() string {
	return self.String()
}

type GetNetworkMemberInviteJoinsResult struct {
	UnverifiedJoins []*UnverifiedNetworkInviteJoin `json:"unverified_joins"`
	// joins follow the last one: read again after it
	More bool `json:"more,omitempty"`
}

// GET /network/member-invite-joins (the file header), at most ReadLimit at a
// time, for a device's credential among the joins of its own member's invites.
func GetNetworkMemberInviteJoins(args *GetNetworkMemberInviteJoinsArgs, clientSession *session.ClientSession) (*GetNetworkMemberInviteJoinsResult, error) {
	return newNetworkInviteJoins().get(args, clientSession)
}

func (self *networkInviteJoins) get(args *GetNetworkMemberInviteJoinsArgs, clientSession *session.ClientSession) (*GetNetworkMemberInviteJoinsResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	refused := fmt.Errorf("%d %s", http.StatusForbidden, networkInviteJoinsRefusedMessage)
	if byJwt == nil || clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity || clientSession.AdminCommand != nil {
		return nil, refused
	}
	var inviterMemberId *server.Id
	var deviceSidecarId server.Id
	if byJwt.ClientId != nil {
		sidecarId, ok := self.clientSidecar(ctx, byJwt.NetworkId, *byJwt.ClientId)
		if !ok || byJwt.MemberId == nil {
			return nil, refused
		}
		inviterMemberId, deviceSidecarId = byJwt.MemberId, sidecarId
	}
	if err := requireTeamTierOf(self.tierOf(ctx, byJwt.NetworkId)); err != nil {
		return nil, err
	}
	now := self.now()
	limit := max(self.settings.ReadLimit, 1)
	var result *GetNetworkMemberInviteJoinsResult
	server.Tx(ctx, func(tx server.PgTx) {
		result = nil
		if !networkInviterInTx(ctx, tx, byJwt, now) ||
			(inviterMemberId != nil && !networkInviteJoinStandsInTx(ctx, tx, byJwt, deviceSidecarId)) {
			return
		}
		result = &GetNetworkMemberInviteJoinsResult{UnverifiedJoins: []*UnverifiedNetworkInviteJoin{}}
		rows, err := tx.Query(
			ctx,
			`
				SELECT sidecar_id, member_id, invite_id, mac, create_time
				FROM network_invite_join
				WHERE network_id = $1 AND $2 < create_time AND ($3::uuid IS NULL OR $3::uuid < sidecar_id) AND
					($5::uuid IS NULL OR EXISTS (
						SELECT 1
						FROM network_invite
						WHERE
							network_invite.invite_id = network_invite_join.invite_id AND
							network_invite.network_id = $1 AND
							network_invite.inviter_member_id = $5::uuid
					))
				ORDER BY sidecar_id
				LIMIT $4
			`,
			byJwt.NetworkId,
			now.Add(-self.settings.MaxAge).UTC(),
			args.After,
			limit+1,
			inviterMemberId,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				join := &UnverifiedNetworkInviteJoin{}
				server.Raise(rows.Scan(&join.SidecarId, &join.MemberId, &join.InviteId, &join.Mac, &join.CreateTime))
				if limit <= len(result.UnverifiedJoins) {
					result.More = true
					continue
				}
				result.UnverifiedJoins = append(result.UnverifiedJoins, join)
			}
		})
	})
	if result == nil {
		return nil, refused
	}
	return result, nil
}

// The name the joins' removal effect registers under.
const RemovalEffectNetworkInviteJoin = "network_invite_join"

// Drops the joins of every member and device a removal ends, and of every
// device whose newest client it ends: a person or a device an admin refused is
// not asked about again. The invite a removed person had accepted goes too,
// which would name them until its end. A device that moved on to another client keeps its
// join when the old client goes. Nothing while MG6 is not linked.
func applyNetworkInviteJoinRemovalEffectInTx(ctx context.Context, tx server.PgTx, removal *Removal) error {
	if !server.SidecarMg6Linked() {
		return nil
	}
	remove := func(kind sidecar.RevocationKind, sql string) error {
		networkIds, subjectIds := []server.Id{}, []server.Id{}
		for _, subject := range removal.SubjectsOf(kind) {
			networkIds, subjectIds = append(networkIds, subject.NetworkId), append(subjectIds, subject.SubjectId)
		}
		if len(subjectIds) == 0 {
			return nil
		}
		_, err := tx.Exec(ctx, sql, networkIds, subjectIds)
		return err
	}
	if err := remove(sidecar.RevocationKindMember, `
		DELETE FROM network_invite_join
		USING unnest($1::uuid[], $2::uuid[]) AS subject (network_id, member_id)
		WHERE network_invite_join.network_id = subject.network_id AND network_invite_join.member_id = subject.member_id
	`); err != nil {
		return err
	}
	if err := remove(sidecar.RevocationKindMember, `
		DELETE FROM network_invite
		USING unnest($1::uuid[], $2::uuid[]) AS subject (network_id, member_id)
		WHERE network_invite.network_id = subject.network_id AND network_invite.accept_member_id = subject.member_id
	`); err != nil {
		return err
	}
	if err := remove(sidecar.RevocationKindSidecar, `
		DELETE FROM network_invite_join
		USING unnest($1::uuid[], $2::uuid[]) AS subject (network_id, sidecar_id)
		WHERE network_invite_join.network_id = subject.network_id AND network_invite_join.sidecar_id = subject.sidecar_id
	`); err != nil {
		return err
	}
	return remove(sidecar.RevocationKindClient, `
		DELETE FROM network_invite_join
		USING unnest($1::uuid[], $2::uuid[]) AS subject (network_id, client_id), sidecar_identity_binding
		WHERE
			sidecar_identity_binding.client_id = subject.client_id AND
			network_invite_join.sidecar_id = sidecar_identity_binding.sidecar_id AND
			network_invite_join.network_id = subject.network_id AND
			NOT EXISTS (
				SELECT 1
				FROM sidecar_identity_binding AS newer
				WHERE
					newer.sidecar_id = sidecar_identity_binding.sidecar_id AND
					sidecar_identity_binding.generation < newer.generation
			)
	`)
}

// Drops the joins of the devices the log has admitted, now or before: a run of
// the log's effects asks after it applied its entries. It holds no Postgres
// connection while it reads the log.
func removeAdmittedNetworkInviteJoins(ctx context.Context, sequencer *ConfigLogSequencer, networkId server.Id) error {
	if !server.SidecarMg6Linked() {
		return nil
	}
	waiting := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT sidecar_id FROM network_invite_join WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				waiting = append(waiting, sidecarId)
			}
		})
	})
	if len(waiting) == 0 {
		return nil
	}
	state, err := sequencer.CaughtUpState(ctx, networkId)
	if err != nil || state == nil {
		return err
	}
	admitted := []server.Id{}
	for _, sidecarId := range waiting {
		if state.SidecarRow(sidecar.Id(sidecarId)) != nil {
			admitted = append(admitted, sidecarId)
		}
	}
	if len(admitted) == 0 {
		return nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_invite_join WHERE network_id = $1 AND sidecar_id = ANY($2)`,
			networkId,
			admitted,
		))
	})
	return nil
}

// Deletes the joins first sent before minCreateTime, everywhere: what a sweep
// runs with now less MaxAge. A no-op without MG6.
func RemoveExpiredNetworkInviteJoins(ctx context.Context, minCreateTime time.Time) (removedCount int64) {
	if !server.SidecarMg6Linked() {
		return 0
	}
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_invite_join WHERE create_time <= $1`,
			minCreateTime.UTC(),
		))
		removedCount = tag.RowsAffected()
	})
	return
}

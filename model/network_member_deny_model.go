package model

// §7.10's server half of a member's removal (TEAM-M6-11, TEAM-M6-07; R-TEAM-11,
// D-TEAM-10, D-TEAM-25, I-4, I-15): what api ends at once when a team removes a
// member, by POST /network/member-remove or SCIM's active=false, before any
// admin device signs the member's MemberRevoke. It is a denial, the one kind of
// statement a server originates (I-4):
//
//	row      the member's network_member row is deleted in the caller's
//	         transaction, so every credential naming its member_id stops at
//	         once: its network and admin tokens, and the reach of the OAuth
//	         clients it created, which is their scopes ∩ a role it no longer
//	         holds (TEAM-M6-02, TEAM-M6-03)
//	clients  its untagged clients are deactivated through the deactivation
//	         path, which runs §7.10's chain for each, tokens, keys, listeners,
//	         publishes and certificates, and owes their rev/ objects, the hosted
//	         proxies its user opened among them, which name the user and no
//	         membership and would work again once the same person re-joined; its
//	         tagged agents stay, keeping their tags' grants (owner decision 83)
//	keys     every auth key the member's user made in the network is deleted
//	         (QD-1211): a key names its creator by user, never by membership,
//	         so a key that outlived the removal would enroll again once the
//	         same person re-joined under a new member_id, against §7.5's "a
//	         re-invite never revives an old token". The removal owes the auth
//	         key notice once, listing every key it ended, and an auth_key.revoke
//	         admin event for each, naming the removal's actor and request, as a
//	         revoke does. Deleting a pre-approved key stops its bearer only: a
//	         copy of its bundle still admits devices until its Delegation ends
//	         (D-TEAM-31), which the removal's answer says (BundleStillAdmits)
//	api keys every API key the member's user made in the network is deleted,
//	         with the auth codes that descend from it, as a key's deletion
//	         does (QD-1214): a key names its creator by user, and in a team
//	         it acts as whatever membership that user holds now
//	         (apikey.GetNetworkByApiKey), so a key that outlived the removal
//	         would act again, with the new role's reach, once the same person
//	         re-joined. The removal owes the API key notice once, listing
//	         every key it deleted, and an api_key.delete admin event for each,
//	         naming the removal's actor and request, after the auth keys'
//	         events. The network tokens a key minted name it, so they end with
//	         its row
//	apps     every application the member's user approved for the network at
//	         the consent page ends (oauth_application_model.go): its remembered
//	         approval, its codes and its refresh tokens go in this
//	         transaction, and the mark that stops the access tokens it still
//	         holds is owed with it and set once it has committed. An
//	         application acts as its approver, and a renewal reads no
//	         membership row on its way, so one that outlived the removal would
//	         renew its access to the team every hour
//	payments every charge the member let the network pay for at a site it
//	         signed in to ends (tls_charge_grant_model.go's left): its grants
//	         are revoked in this transaction, its sign-ins there ask again,
//	         and the marks that stop tlsedge from charging the network follow
//	         the commit. A grant outlives the sign-in it was given at by 30
//	         days, and tlsedge asks no membership
//	invites  every invitation the person could still accept, those to the
//	         membership's email or to an address they sign in with, ends
//	         (EndNetworkInvitesOfUserInTx): one sent twice, or one they opened
//	         as a member already, would let them in again after the team
//	         removed them. An invitation made after the removal stands: it is
//	         an Owner's or Admin's word. Those the member made end with it too
//	         (network_invite_end.go)
//	rev/     §7.10's chain on the member itself owes rev/<network>/member/
//	         <member_id> (TEAM-M1-07), which voids its service tokens at evs and
//	         gkm within their 15 minutes
//	hold     what a legal hold on the network keeps of the keys, their issuance
//	         and never a secret, is copied before they are deleted, whoever ends
//	         the membership (account_removal_hold.go)
//	network  a person the removal leaves with no network to sign in to, the
//	         first Owner of a network converted into this team, is given a new,
//	         empty personal network (network_member_leave_model.go; QD-1722)
//	admins   once an Owner or Admin is gone, a task tells the others where one
//	         more who goes before the end is signed would leave too few to
//	         change the team's admins (network_member_own_leave_model.go)
//	event    the removal's own admin event, member.remove or scim.deactivate,
//	         recorded last
//
// A key made while its member is being removed is ended too, an auth key or an
// API key. Its creation reads the creator's membership under a share lock in
// its own transaction (createAuthKeyAt, CreateApiKey), so a creation that
// reaches the row after the denial locked it meets the deleted row and makes
// nothing, and the denial's lock waits for a creation that locked the row
// first. Under read committed the denial's delete then sees that key. Under
// repeatable read, server.Tx's default, a creation that commits after the
// denial's snapshot is not in what the delete sees, but it appended its
// auth_key.create or api_key.create event to the network's admin event chain,
// and the denial's own events, which it always appends after the deletes, meet
// that event as a serialization failure (network_admin_event_model.go), so
// server.Tx runs the denial again, and the rerun deletes the key.
//
// It changes no reader. The config repo still admits the member's devices and
// members still encrypt to them until an admin device, or the indexer
// ServiceSettings.scim_signer names for a member outside the AdminSet, signs
// the MemberRevoke, which is the removal (owner decisions 5, 59). An admin
// device finds the removals still owed as the config's members that the server
// no longer lists (sidecar's ConfigState.UnsignedMemberRemovals), and SCIM's
// queue names its own (network_scim_model.go). When the MemberRevoke lands,
// config_log_effects.go ends the member again, which is idempotent, its keys
// and invitations included (removeConfigMemberInTx), so a MemberRevoke an admin
// device signed with no denial before it ends them too.
//
// Nothing here reads or writes network_member unless the binary links MG6, nor
// network_auth_key unless it links MG1, nor account_api_key's creators and
// auth_code's keys unless it links MG0.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The admin event words of a member's removal.
const (
	AdminEventActionMemberRemove = "member.remove"
)

// One member's denial.
type NetworkMemberDenial struct {
	NetworkId server.Id
	MemberId  server.Id
	// when it took effect, the not_before of the rev/ objects it owes
	Time time.Time
	// the removal's own admin event of the network: member.remove from POST
	// /network/member-remove, scim.deactivate from SCIM. The denial records it
	// last, after an auth_key.revoke event for each auth key and an
	// api_key.delete event for each API key it ends, each naming this event's
	// actor and request. A denial without one is refused.
	Event *AdminEvent
}

// What a denial ended.
type NetworkMemberDenied struct {
	// the membership as it was
	Member *NetworkMember
	// the untagged clients it deactivated, descendants included by the
	// deactivation path
	DeactivatedClientCount int64
	// the auth keys the member's user made in the network, which the denial
	// deleted, in auth_key_id order, without their secrets
	RevokedAuthKeys []*NetworkAuthKey
	// the API keys the member's user made in the network, which the denial
	// deleted with their auth codes, in api_key_id order, as the key listing
	// shows them
	DeletedApiKeys []*PublicAccountApiKey
	// the applications the member's user approved for the network, which the
	// denial ended
	EndedApplicationCount int64
	// the charges the member let the network pay for at sites it signed in
	// to, which the denial ended
	EndedChargeGrantCount int64
	// the invitations the person could still accept, which the denial ended
	EndedInvites []*NetworkScimUserInvite
}

// Whether a key the denial ended was pre-approved, so that a copy of its
// bundle still admits devices until its Delegation ends (D-TEAM-31): what the
// removal's answer says, as a revoke's does.
func (self *NetworkMemberDenied) BundleStillAdmits() bool {
	return slices.ContainsFunc(self.RevokedAuthKeys, func(authKey *NetworkAuthKey) bool {
		return authKey.PreApproved
	})
}

// Refused: no membership of that member_id in the network.
var ErrNetworkMemberNotFound = errors.New("No such member of the team.")

// Ends a member at the server in the caller's transaction (the file header):
// its untagged clients deactivated, every auth key and API key its user made
// in the network deleted, every application it approved and every charge it
// accepted for the network ended, §7.10's chain on the member, its
// network_member row and the invitations its person could still accept deleted,
// and the removal's own admin event recorded. ErrNetworkMemberNotFound
// when the network holds no such membership, which a removal racing this one
// also answers, after its commit. A binary that does not link MG6 refuses.
func DenyNetworkMemberInTx(ctx context.Context, tx server.PgTx, denial *NetworkMemberDenial) (*NetworkMemberDenied, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if denial.Time.IsZero() {
		return nil, errors.New("a member's denial with no time")
	}
	if denial.Event == nil || denial.Event.NetworkId != denial.NetworkId {
		return nil, errors.New("a member's denial with no admin event of its network")
	}
	var member *NetworkMember
	result, err := tx.Query(
		ctx,
		`
			SELECT `+networkMemberColumns+`
			FROM network_member
			WHERE member_id = $1 AND network_id = $2
			FOR UPDATE
		`,
		denial.MemberId,
		denial.NetworkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			member = scanNetworkMember(result)
		}
	})
	if member == nil {
		return nil, ErrNetworkMemberNotFound
	}

	denied := &NetworkMemberDenied{Member: member}
	if server.SidecarMg0Linked() {
		clientIds := networkMemberClientIdsWithQuery(ctx, tx, denial.NetworkId, denial.MemberId, false)
		if 0 < len(clientIds) {
			count, err := deactivateNetworkClientsInTx(withRemovalReason(ctx, sidecar.RevocationReasonRemoved), tx, clientIds, denial.NetworkId)
			if err != nil {
				return nil, err
			}
			denied.DeactivatedClientCount = count
		}
	}
	// before the keys go
	copyHeldMemberKeysInTx(ctx, tx, member, denial.Time)
	denied.RevokedAuthKeys = endNetworkMemberAuthKeysInTx(ctx, tx, denial.NetworkId, member.UserId, denial.Event, denial.Time)
	denied.DeletedApiKeys = endNetworkMemberApiKeysInTx(ctx, tx, denial.NetworkId, member.UserId, denial.Event, denial.Time)
	denied.EndedApplicationCount = endNetworkMemberApplicationsInTx(ctx, tx, denial.NetworkId, member.UserId, denial.Time)
	denied.EndedChargeGrantCount = endNetworkMemberChargeGrantsInTx(ctx, tx, denial.NetworkId, member.UserId, member.MemberId)
	// before the removal's effects, which end them too: who sent them learns which
	denied.EndedInvites = EndNetworkInvitesOfUserInTx(ctx, tx, denial.NetworkId, member.UserId, member.Email)
	if err := ApplyRemovalEffectsInTx(ctx, tx, &Removal{
		Subjects: []*RemovalSubject{{NetworkId: denial.NetworkId, Kind: sidecar.RevocationKindMember, SubjectId: denial.MemberId}},
		Reason:   sidecar.RevocationReasonRemoved,
		Time:     denial.Time,
	}); err != nil {
		return nil, err
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM network_member WHERE member_id = $1 AND network_id = $2`,
		denial.MemberId,
		denial.NetworkId,
	))
	keepNetworkOfLeftUserInTx(ctx, tx, member.UserId, denial.Time)
	if member.Role.SignsForAdmins() {
		scheduleNoticeNetworkAdminsStandingInTx(ctx, tx, denial.NetworkId)
	}
	// the seat the member held is free for the join that waits longest
	AdmitWaitingTeamMembersInTx(ctx, tx, denial.NetworkId, denial.Time)
	AddAdminEventInTx(ctx, tx, denial.Event)
	return denied, nil
}

// The network's active clients that are the member's own, in client id order,
// while the membership's row stands: their devices, which name the membership,
// and what they opened that names them and no membership, the hosted proxies
// (mintNetworkClient), which are loaded as whatever membership the person has
// (session.LoadByJwtFromClientId), so one that outlived the removal would come
// back with them. proxiesOnly leaves the devices out. Tagged agents are the
// network's, not the member's, and stay (owner decision 83). It reads from the
// network's active clients, so the scan stays the network's. The caller has
// checked that the binary links MG0 and MG6.
func networkMemberClientIdsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, memberId server.Id, proxiesOnly bool) []server.Id {
	own := `(network_client_owner.member_id IS NULL AND network_client_owner.owner_user_id = network_member.user_id)`
	if !proxiesOnly {
		own = `(network_client_owner.member_id = network_member.member_id OR ` + own + `)`
	}
	clientIds := []server.Id{}
	result, err := query.Query(
		ctx,
		`
			SELECT network_client.client_id
			FROM network_member
			INNER JOIN network_client ON network_client.network_id = network_member.network_id
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			WHERE
				network_member.member_id = $2 AND
				network_member.network_id = $1 AND
				network_client.active AND
				NOT network_client_owner.tagged AND
				`+own+`
			ORDER BY network_client.client_id
		`,
		networkId,
		memberId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			server.Raise(result.Scan(&clientId))
			clientIds = append(clientIds, clientId)
		}
	})
	return clientIds
}

// Ends the auth keys creatorUserId made in networkId, in tx, the removal's
// own transaction (the file header's keys row): every such row is deleted,
// expired or not, and the removal owes one auth key notice listing each key as
// revoked at the removal's time, and an auth_key.revoke admin event for each,
// with removalEvent's actor and request. Answers the keys it deleted, in
// auth_key_id order; none in a binary that does not link MG1, which holds no
// key. The caller holds the membership's row locked, so an enrollment's spend,
// which reads that row first, waits for the removal or fails it.
func endNetworkMemberAuthKeysInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	creatorUserId server.Id,
	removalEvent *AdminEvent,
	at time.Time,
) []*NetworkAuthKey {
	revoked := []*NetworkAuthKey{}
	if !server.SidecarMg1Linked() {
		return revoked
	}
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM network_auth_key
			WHERE network_id = $1 AND creator_user_id = $2
			RETURNING
				auth_key_id,
				network_id,
				creator_user_id,
				tag_ids,
				create_time,
				expire_time,
				max_uses,
				use_count,
				ephemeral,
				pre_approved
		`,
		networkId,
		creatorUserId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			authKey := &NetworkAuthKey{}
			server.Raise(result.Scan(
				&authKey.AuthKeyId,
				&authKey.NetworkId,
				&authKey.CreatorUserId,
				&authKey.TagIds,
				&authKey.CreateTime,
				&authKey.ExpireTime,
				&authKey.MaxUses,
				&authKey.UseCount,
				&authKey.Ephemeral,
				&authKey.PreApproved,
			))
			revoked = append(revoked, authKey)
		}
	})
	if len(revoked) == 0 {
		return revoked
	}
	slices.SortFunc(revoked, func(a *NetworkAuthKey, b *NetworkAuthKey) int {
		return a.AuthKeyId.Cmp(b.AuthKeyId)
	})
	changes := make([]*SecurityAuthKeyChange, 0, len(revoked))
	for _, authKey := range revoked {
		changes = append(changes, newSecurityAuthKeyChange(ctx, SecurityAuthKeyRevoked, authKey, at))
	}
	oweSecurityAuthKeyNoticeInTx(ctx, tx, networkId, changes...)
	for _, authKey := range revoked {
		authKeyId := authKey.AuthKeyId
		AddAdminEventInTx(ctx, tx, &AdminEvent{
			NetworkId:  networkId,
			ActorKind:  removalEvent.ActorKind,
			ActorId:    removalEvent.ActorId,
			Action:     AdminEventActionAuthKeyRevoke,
			TargetKind: AdminEventTargetAuthKey,
			TargetId:   &authKeyId,
			Result:     AdminEventResultOk,
			RequestId:  removalEvent.RequestId,
		})
	}
	return revoked
}

// Ends the API keys creatorUserId made in networkId, in tx, the removal's own
// transaction (the file header's api keys row): every such row is deleted,
// expired or not, with the auth codes that descend from it, as DeleteApiKey
// deletes a key's, and the removal owes one API key notice listing each key as
// deleted at the removal's time, and an api_key.delete admin event for each,
// with removalEvent's actor and request. Answers the keys it deleted, in
// api_key_id order; none in a binary that does not link MG0, whose keys name
// no creator. The caller holds the membership's row locked, so a creation,
// which reads that row under a share lock first, waits for the removal and is
// refused, or the removal waits for it and its delete or its rerun takes the
// key (the file header).
func endNetworkMemberApiKeysInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	creatorUserId server.Id,
	removalEvent *AdminEvent,
	at time.Time,
) []*PublicAccountApiKey {
	deleted := []*PublicAccountApiKey{}
	if !server.SidecarMg0Linked() {
		return deleted
	}
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM account_api_key
			WHERE network_id = $1 AND creator_user_id = $2
			RETURNING
				api_key_id,
				name,
				create_time,
				scopes::text,
				expire_time,
				creator_user_id
		`,
		networkId,
		creatorUserId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			apiKey := &PublicAccountApiKey{}
			var scopesJson *string
			server.Raise(result.Scan(
				&apiKey.Id,
				&apiKey.Name,
				&apiKey.CreateTime,
				&scopesJson,
				&apiKey.ExpireTime,
				&apiKey.Creator,
			))
			if scopesJson != nil {
				// a column that does not parse lists no scope, as it reaches
				// none; the key is deleted all the same
				scopes := []string{}
				if json.Unmarshal([]byte(*scopesJson), &scopes) != nil {
					scopes = []string{}
				}
				apiKey.Scopes = scopes
			}
			deleted = append(deleted, apiKey)
		}
	})
	if len(deleted) == 0 {
		return deleted
	}
	slices.SortFunc(deleted, func(a *PublicAccountApiKey, b *PublicAccountApiKey) int {
		return a.Id.Cmp(b.Id)
	})
	changes := make([]*SecurityApiKeyChange, 0, len(deleted))
	for _, apiKey := range deleted {
		// the key's auth codes die with it (§2.8 api-11)
		removeApiKeyAuthCodesInTx(ctx, tx, apiKey.Id)
		createTime := apiKey.CreateTime
		change := newSecurityApiKeyChange(ctx, SecurityApiKeyDeleted, apiKey.Name, &createTime)
		// the removal's time, which its auth key notice names too
		change.ChangeTime = at.UTC()
		changes = append(changes, change)
	}
	oweSecurityApiKeyNoticeInTx(ctx, tx, networkId, changes...)
	for _, apiKey := range deleted {
		apiKeyId := apiKey.Id
		AddAdminEventInTx(ctx, tx, &AdminEvent{
			NetworkId:  networkId,
			ActorKind:  removalEvent.ActorKind,
			ActorId:    removalEvent.ActorId,
			Action:     AdminEventActionApiKeyDelete,
			TargetKind: AdminEventTargetApiKey,
			TargetId:   &apiKeyId,
			Result:     AdminEventResultOk,
			RequestId:  removalEvent.RequestId,
		})
	}
	return deleted
}

// How many live Owners the team holds, read in tx: what a removal of an Owner
// must leave at least one of. Their rows stay locked FOR UPDATE until tx ends,
// taken in member_id order, the order an account deletion locks a team's Owners
// in (account_last_owner_model.go), so a deletion, removal or role change of
// another Owner waits for tx, or tx for it, and no two of them each leave the
// other's Owner as the last. Under RepeatableRead a row the winner changed
// fails tx with a serialization failure, which server.Tx reruns.
func CountNetworkOwnersInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (count int) {
	if !server.SidecarMg6Linked() {
		return 0
	}
	result, err := tx.Query(
		ctx,
		`
			/* team-owner-count-lock */
			SELECT member_id
			FROM network_member
			WHERE network_id = $1 AND role = $2 AND NOT pending
			ORDER BY member_id
			FOR UPDATE
		`,
		networkId,
		string(NetworkMemberRoleOwner),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			count += 1
		}
	})
	return
}

// What the team loses with its Owner memberId, read in tx, for a removal to
// refuse: last, no other live Owner; lastThroughIdp, others hold the role, but
// the team signs in only through its IdP (§7.6) and this Owner alone has signed
// in through it, so whether any of the others can is not known and nobody might
// be left to change the rule. An Owner who never signed in there is no such
// loss. The live Owners' rows stay locked FOR UPDATE until tx ends, taken in
// member_id order, the order an account deletion locks a team's Owners in
// (account_last_owner_model.go), so a deletion, removal or role change of
// another Owner waits for tx, or tx for it, and no two of them each leave the
// other's Owner as the last. Under RepeatableRead a row the winner changed
// fails tx with a serialization failure, which server.Tx reruns.
func LastNetworkOwnerInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) (last bool, lastThroughIdp bool) {
	if !server.SidecarMg6Linked() {
		return false, false
	}
	owner, ownerLinked, otherOwner, otherLinked := false, false, false, false
	result, err := tx.Query(
		ctx,
		`
			/* team-owner-count-lock */
			SELECT member_id, `+networkMemberSsoLinkedSql+`
			FROM network_member
			WHERE network_id = $1 AND role = $2 AND NOT pending
			ORDER BY member_id
			FOR UPDATE
		`,
		networkId,
		string(NetworkMemberRoleOwner),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var ownerMemberId server.Id
			var linked bool
			server.Raise(result.Scan(&ownerMemberId, &linked))
			if ownerMemberId == memberId {
				owner, ownerLinked = true, linked
			} else {
				otherOwner, otherLinked = true, otherLinked || linked
			}
		}
	})
	if !owner {
		return false, false
	}
	if !otherOwner {
		return true, false
	}
	return false, ownerLinked && !otherLinked && lockNetworkSsoRuleInTx(ctx, tx, networkId)
}

// Owes the network authority notice for a member the server denied who was in
// the AdminSet or held a right by an own role, and nothing for any other: who
// manages the network changed at the server, before the log's MemberRevoke,
// which owes it again (config_log_effects.go), the two joining one email inside
// the coalescing window. It never fails the removal.
func OweNetworkMemberDeniedNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, access NetworkMemberAccess, at time.Time) {
	action := ""
	switch {
	case access.Role.AdminSet():
		action = SecurityNetworkAuthorityAdminSet
	case access.HoldsRights():
		action = SecurityNetworkAuthorityRoleRights
	default:
		return
	}
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: at,
		Action:     action,
		Via:        securityNoticeVia(ctx),
	})
}

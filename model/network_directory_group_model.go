package model

// The groups at a team's sign-in provider, and who the provider said is in them
// (§7.6): what the devices of the team's Owners and Admins, and the scim_signer,
// read of them (GET /sidecar/directory-groups) to give or to end a role that
// follows a group. The server signs nothing and gives nobody a role: a group
// grants nothing here, a person's going into one is only asked about on a
// device, and only a signed statement ends a role.
//
//	sync     SCIM told of the group (scim/scim.go): whole, as it changes. Its
//	         people are SCIM's users, a member or somebody who isn't one
//	sign_in  the groups claim of members' ID tokens did: each sign-in says the
//	         groups of that member alone
//
// A row of a person stays when they leave, with is_in false and the time, since
// somebody who left is another thing than somebody the provider never named.
//
// Where the directory sync tells of groups, sign-ins start no new ones, and a
// group that the sync names by the same external id, or by the same name, takes
// over the row that sign-ins made, so that the team's policy, which names a group
// by its group_id, keeps meaning it. Groups of a sync that is off aren't answered,
// so nobody loses a role by them, and one that is connected again finds them.
//
// Nothing here reads or writes these tables unless the binary links MG6.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of the groups.
type NetworkDirectoryGroupSettings struct {
	// the most groups an answer holds: 200, what a device asks for
	ReadLimit int
	// the most groups kept of a team: 10,000, what a device reads in all
	MaxGroupCount int
	// the most groups of one ID token: 1,000. A token of more says nothing here,
	// since a part would read as the person's having left the rest
	SignInMaxGroupCount int
	// the longest name or external id of a group, in bytes
	NameMaxLength int
}

func DefaultNetworkDirectoryGroupSettings() *NetworkDirectoryGroupSettings {
	return &NetworkDirectoryGroupSettings{
		ReadLimit:           200,
		MaxGroupCount:       10000,
		SignInMaxGroupCount: 1000,
		NameMaxLength:       256,
	}
}

// Who told of a group, one network_directory_group row's source.
type NetworkDirectoryGroupSource string

const (
	NetworkDirectoryGroupSourceSync   NetworkDirectoryGroupSource = "sync"
	NetworkDirectoryGroupSourceSignIn NetworkDirectoryGroupSource = "sign_in"
)

// One group, and SCIM's users in it now.
type NetworkDirectoryGroup struct {
	GroupId server.Id
	Source  NetworkDirectoryGroupSource
	// the provider's own id of it: SCIM's externalId, or the claim's value. "" for none
	ExternalId string
	Name       string
	// the SCIM user ids in it, a member's id or a queued user_create's
	UserIds []server.Id
}

// The groups that SCIM told of, in group_id order; groupId alone where it is set.
func GetSyncedNetworkDirectoryGroupsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, groupId *server.Id) []*NetworkDirectoryGroup {
	groups := []*NetworkDirectoryGroup{}
	byId := map[server.Id]*NetworkDirectoryGroup{}
	result, err := tx.Query(
		ctx,
		`
			SELECT group_id, source, external_id, name
			FROM network_directory_group
			WHERE network_id = $1 AND source = $2 AND ($3::uuid IS NULL OR group_id = $3::uuid)
			ORDER BY group_id
		`,
		networkId,
		string(NetworkDirectoryGroupSourceSync),
		groupId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			group := &NetworkDirectoryGroup{UserIds: []server.Id{}}
			server.Raise(result.Scan(&group.GroupId, &group.Source, &group.ExternalId, &group.Name))
			groups = append(groups, group)
			byId[group.GroupId] = group
		}
	})
	result, err = tx.Query(
		ctx,
		`
			SELECT group_id, user_ref
			FROM network_directory_group_member
			WHERE network_id = $1 AND is_in AND ($2::uuid IS NULL OR group_id = $2::uuid)
			ORDER BY group_id, user_ref
		`,
		networkId,
		groupId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberGroupId, userRef server.Id
			server.Raise(result.Scan(&memberGroupId, &userRef))
			if group := byId[memberGroupId]; group != nil {
				group.UserIds = append(group.UserIds, userRef)
			}
		}
	})
	return groups
}

var (
	// The most groups are there already.
	ErrNetworkDirectoryGroupsFull = errors.New("the team has as many groups as it can have")
	// SCIM told of this group before: by its external id, or by its name where one of the two has none.
	ErrNetworkDirectoryGroupExists = errors.New("the group exists")
)

// Starts a group that SCIM creates, and answers its id: the one of a group that
// sign-ins told of by the same external id, else by the same name, and a new one
// where there is none.
func AddSyncedNetworkDirectoryGroupInTx(ctx context.Context, tx server.PgTx, networkId server.Id, externalId string, name string, now time.Time) (groupId server.Id, returnErr error) {
	settings := DefaultNetworkDirectoryGroupSettings()
	// one at a time in a team: two creates of a group are one
	lockNetworkDirectoryGroupsInTx(ctx, tx, networkId)
	exists, count := false, 0
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				COUNT(*),
				COALESCE(bool_or(source = $4 AND ($2 <> '' AND external_id = $2 OR name = $3 AND (external_id = '' OR $2 = ''))), false)
			FROM network_directory_group
			WHERE network_id = $1
		`,
		networkId,
		externalId,
		name,
		string(NetworkDirectoryGroupSourceSync),
	).Scan(&count, &exists))
	if exists {
		return server.Id{}, ErrNetworkDirectoryGroupExists
	}
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT group_id
			FROM network_directory_group
			WHERE network_id = $1 AND source = $4 AND external_id = ANY(ARRAY[$2, $3]::text[])
			ORDER BY (external_id = $2) DESC, group_id
			LIMIT 1
		`,
		networkId,
		externalId,
		name,
		string(NetworkDirectoryGroupSourceSignIn),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&groupId))
			found = true
		}
	})
	if !found {
		if settings.MaxGroupCount <= count {
			return server.Id{}, ErrNetworkDirectoryGroupsFull
		}
		groupId = server.NewId()
	}
	SetSyncedNetworkDirectoryGroupInTx(ctx, tx, networkId, groupId, &externalId, &name, now)
	return groupId, nil
}

func lockNetworkDirectoryGroupsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "network_directory_group:"+networkId.String()))
}

// Writes what SCIM says of a group itself, nil for what it leaves, and makes the
// group SCIM's. The value that sign-ins knew the group by is no external id of
// SCIM's: one that SCIM names without an id has none, and is found by its name.
// False where another team has the id.
func SetSyncedNetworkDirectoryGroupInTx(ctx context.Context, tx server.PgTx, networkId server.Id, groupId server.Id, externalId *string, name *string, now time.Time) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_directory_group (group_id, network_id, source, external_id, name, create_time)
			VALUES ($1, $2, $3, COALESCE($4, ''), COALESCE($5, ''), $6)
			ON CONFLICT (group_id) DO UPDATE
			SET
				source = $3,
				idp_id = NULL,
				external_id = CASE
					WHEN network_directory_group.source = $3 THEN COALESCE(NULLIF($4, ''), network_directory_group.external_id)
					ELSE COALESCE($4, '')
				END,
				name = COALESCE($5, network_directory_group.name)
			WHERE network_directory_group.network_id = $2
		`,
		groupId,
		networkId,
		string(NetworkDirectoryGroupSourceSync),
		externalId,
		name,
		now.UTC(),
	))
	return tag.RowsAffected() == 1
}

// The group's people by SCIM: add and remove, and where whole is set, add is all of them.
func ChangeNetworkDirectoryGroupPeopleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, groupId server.Id, add []server.Id, remove []server.Id, whole bool, now time.Time) {
	if whole {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_directory_group_member
				SET is_in = false, change_time = $3
				WHERE group_id = $1 AND is_in AND NOT user_ref = ANY($2::uuid[])
			`,
			groupId,
			add,
			now.UTC(),
		))
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_directory_group_member
			SET is_in = false, change_time = $3
			WHERE group_id = $1 AND is_in AND user_ref = ANY($2::uuid[])
		`,
		groupId,
		remove,
		now.UTC(),
	))
	// the address of a person who is no member yet says who they are once they
	// are one: the one that the provider created them with
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_directory_group_member (group_id, user_ref, network_id, email, is_in, change_time)
			SELECT $1, person.user_ref, $2, lower(network_scim_change.detail->>'user_name'), true, $4
			FROM unnest($3::uuid[]) AS person (user_ref)
			LEFT JOIN network_scim_change ON
				network_scim_change.change_id = person.user_ref AND
				network_scim_change.network_id = $2 AND
				network_scim_change.kind = 'user_create'
			ON CONFLICT (group_id, user_ref) DO UPDATE
			SET is_in = true, change_time = $4, email = COALESCE(EXCLUDED.email, network_directory_group_member.email)
			WHERE NOT network_directory_group_member.is_in
		`,
		groupId,
		networkId,
		add,
		now.UTC(),
	))
}

// Removes a group that SCIM deletes. A role that followed it follows a group that
// is no more, and nobody loses it by that.
func RemoveSyncedNetworkDirectoryGroupInTx(ctx context.Context, tx server.PgTx, networkId server.Id, groupId server.Id) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM network_directory_group WHERE network_id = $1 AND group_id = $2 AND source = $3`,
		networkId,
		groupId,
		string(NetworkDirectoryGroupSourceSync),
	))
	if tag.RowsAffected() != 1 {
		return false
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_directory_group_member WHERE group_id = $1`, groupId))
	return true
}

// Removes the groups that sign-ins by the IdP told of, with it.
func removeNetworkDirectoryGroupsOfIdpInTx(ctx context.Context, tx server.PgTx, networkId server.Id, idpId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_directory_group_member
			USING network_directory_group
			WHERE
				network_directory_group.network_id = $1 AND
				network_directory_group.idp_id = $2 AND
				network_directory_group_member.group_id = network_directory_group.group_id
		`,
		networkId,
		idpId,
	))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_directory_group WHERE network_id = $1 AND idp_id = $2`, networkId, idpId))
}

// The groups of an ID token's claim as they are kept, in order and each once. Nil
// where they are more, or longer, than are kept: the claim then says nothing,
// since a part would read as the person's having left the rest.
func NetworkOidcGroupsOfClaim(claimed []string) []string {
	settings := DefaultNetworkDirectoryGroupSettings()
	groups := []string{}
	for _, name := range claimed {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if settings.NameMaxLength < len(name) || strings.ContainsRune(name, 0) || !utf8.ValidString(name) {
			return nil
		}
		groups = append(groups, name)
	}
	slices.Sort(groups)
	if groups = slices.Compact(groups); settings.SignInMaxGroupCount < len(groups) {
		return nil
	}
	return groups
}

// What a member's sign-in says of their groups (NetworkOidcGroupsOfClaim), nil for
// nothing: they are in each of names, and in no other that sign-ins by this IdP
// told of.
func setSignInNetworkDirectoryGroupsInTx(ctx context.Context, tx server.PgTx, idp *NetworkIdp, memberId server.Id, names []string, now time.Time) {
	if names == nil {
		return
	}
	settings := DefaultNetworkDirectoryGroupSettings()
	lockNetworkDirectoryGroupsInTx(ctx, tx, idp.NetworkId)
	synced, count := false, 0
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT COALESCE(bool_or(source = $2), false), COUNT(*) FROM network_directory_group WHERE network_id = $1`,
		idp.NetworkId,
		string(NetworkDirectoryGroupSourceSync),
	).Scan(&synced, &count))
	if !synced && 0 < len(names) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_directory_group (group_id, network_id, source, idp_id, external_id, name, create_time)
				SELECT gen_random_uuid(), $1, $2, $3, named.name, named.name, $5
				FROM unnest($4::text[]) AS named (name)
				WHERE NOT EXISTS (
					SELECT 1
					FROM network_directory_group
					WHERE network_id = $1 AND idp_id = $3 AND external_id = named.name
				)
				LIMIT $6
			`,
			idp.NetworkId,
			string(NetworkDirectoryGroupSourceSignIn),
			idp.IdpId,
			names,
			now.UTC(),
			max(0, settings.MaxGroupCount-count),
		))
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_directory_group_member
			SET is_in = false, change_time = $4
			FROM network_directory_group
			WHERE
				network_directory_group.network_id = $1 AND
				network_directory_group.idp_id = $2 AND
				NOT network_directory_group.external_id = ANY($5::text[]) AND
				network_directory_group_member.group_id = network_directory_group.group_id AND
				network_directory_group_member.user_ref = $3 AND
				network_directory_group_member.is_in
		`,
		idp.NetworkId,
		idp.IdpId,
		memberId,
		now.UTC(),
		names,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_directory_group_member (group_id, user_ref, network_id, is_in, change_time)
			SELECT group_id, $3, $1, true, $4
			FROM network_directory_group
			WHERE network_id = $1 AND idp_id = $2 AND external_id = ANY($5::text[])
			ON CONFLICT (group_id, user_ref) DO UPDATE
			SET is_in = true, change_time = $4
			WHERE NOT network_directory_group_member.is_in
		`,
		idp.NetworkId,
		idp.IdpId,
		memberId,
		now.UTC(),
		names,
	))
}

// Ends a team's groups with it, in the deletion's transaction.
func removeNetworkDirectoryGroupsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_directory_group_member WHERE network_id = $1`, networkId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_directory_group WHERE network_id = $1`, networkId))
}

// GET /sidecar/directory-groups?after=<group_id>&limit=<n>.
type GetSidecarDirectoryGroupsArgs struct {
	// the group_id to read after, nil from the first
	After *server.Id
	// the most groups to answer, at most ReadLimit; 0 for ReadLimit
	Limit int
}

type SidecarDirectoryGroupPerson struct {
	MemberId server.Id `json:"member_id"`
	Email    string    `json:"email"`
	In       bool      `json:"in"`
	// when the provider said so, ms since the epoch
	SinceMillis int64 `json:"since_millis"`
}

type SidecarDirectoryGroup struct {
	GroupId server.Id                   `json:"group_id"`
	Name    string                      `json:"name"`
	Source  NetworkDirectoryGroupSource `json:"source"`
	// its people who aren't members
	OutsideCount int64                          `json:"outside_count,omitempty"`
	People       []*SidecarDirectoryGroupPerson `json:"people"`
}

type GetSidecarDirectoryGroupsResult struct {
	Connected bool                     `json:"connected"`
	SyncOn    bool                     `json:"sync_on"`
	Domain    string                   `json:"domain,omitempty"`
	Groups    []*SidecarDirectoryGroup `json:"groups"`
	More      bool                     `json:"more,omitempty"`
}

const sidecarDirectoryGroupsRefusedMessage = "Only the devices of the team's Owners and Admins read the groups at its sign-in provider."

// The groups at the provider with the members in them, or who left them, in
// group_id order, a page at a time: for a standing device of an Owner or Admin,
// whose signature gives or ends a role, and for the scim_signer, by the rows api
// judges statements by. Every other credential is refused 403, as on GET
// /sidecar/scim-changes. No tier is asked, since what follows of it on a team of a
// lower tier is an end alone.
func GetSidecarDirectoryGroups(args *GetSidecarDirectoryGroupsArgs, clientSession *session.ClientSession) (*GetSidecarDirectoryGroupsResult, error) {
	return newNetworkScimChanges().directoryGroups(args, clientSession)
}

func (self *networkScimChanges) directoryGroups(args *GetSidecarDirectoryGroupsArgs, clientSession *session.ClientSession) (*GetSidecarDirectoryGroupsResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if args == nil {
		args = &GetSidecarDirectoryGroupsArgs{}
	}
	refused := fmt.Errorf("%d %s", http.StatusForbidden, sidecarDirectoryGroupsRefusedMessage)
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId == nil || clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity {
		return nil, refused
	}
	sidecarId, ok := self.clientSidecar(ctx, byJwt.NetworkId, *byJwt.ClientId)
	if !ok {
		return nil, refused
	}
	// the store's reads first, holding no Postgres connection across them
	state, err := self.tipState(ctx, byJwt.NetworkId)
	if err != nil {
		glog.Infof("[idp]%s: the log's tip did not read for the groups: %s\n", byJwt.NetworkId, err)
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, "The authorization log is unavailable.")
	}
	if state == nil || !state.DirectoryGroupsReader(sidecar.Id(sidecarId), self.now()) {
		return nil, refused
	}
	settings := DefaultNetworkDirectoryGroupSettings()
	limit := settings.ReadLimit
	if 0 < args.Limit {
		limit = min(args.Limit, limit)
	}
	var answer *GetSidecarDirectoryGroupsResult
	server.Tx(ctx, func(tx server.PgTx) {
		answer = readSidecarDirectoryGroupsInTx(ctx, tx, byJwt.NetworkId, args.After, max(limit, 1))
	})
	return answer, nil
}

func readSidecarDirectoryGroupsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, after *server.Id, limit int) *GetSidecarDirectoryGroupsResult {
	answer := &GetSidecarDirectoryGroupsResult{Groups: []*SidecarDirectoryGroup{}}
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				EXISTS (SELECT 1 FROM network_idp WHERE network_id = $1),
				EXISTS (SELECT 1 FROM network_team WHERE network_id = $1 AND scim_token_sha256 IS NOT NULL),
				COALESCE((
					SELECT MIN(domain) FROM network_domain WHERE network_id = $1 AND verify_time IS NOT NULL
				), '')
		`,
		networkId,
	).Scan(&answer.Connected, &answer.SyncOn, &answer.Domain))
	answer.Connected = answer.Connected || answer.SyncOn
	groupIds := []server.Id{}
	byId := map[server.Id]*SidecarDirectoryGroup{}
	result, err := tx.Query(
		ctx,
		`
			SELECT group_id, name, source
			FROM network_directory_group
			WHERE
				network_id = $1 AND
				($2::uuid IS NULL OR $2::uuid < group_id) AND
				($3 OR source <> $4)
			ORDER BY group_id
			LIMIT $5
		`,
		networkId,
		after,
		answer.SyncOn,
		string(NetworkDirectoryGroupSourceSync),
		limit+1,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			group := &SidecarDirectoryGroup{People: []*SidecarDirectoryGroupPerson{}}
			server.Raise(result.Scan(&group.GroupId, &group.Name, &group.Source))
			if limit <= len(answer.Groups) {
				answer.More = true
				continue
			}
			answer.Groups = append(answer.Groups, group)
			groupIds = append(groupIds, group.GroupId)
			byId[group.GroupId] = group
		}
	})
	if len(groupIds) == 0 {
		return answer
	}
	// a person is the member by id, else the one member with the address that the
	// provider created them with. Of two rows of one member the newer says it
	result, err = tx.Query(
		ctx,
		`
			SELECT DISTINCT ON (group_member.group_id, COALESCE(network_member.member_id, group_member.user_ref))
				group_member.group_id,
				network_member.member_id,
				COALESCE(network_member.email, ''),
				group_member.is_in,
				group_member.change_time
			FROM network_directory_group_member AS group_member
			LEFT JOIN network_member ON
				network_member.network_id = $1 AND
				NOT network_member.pending AND
				(
					network_member.member_id = group_member.user_ref OR
					group_member.email IS NOT NULL AND lower(network_member.email) = group_member.email
				)
			WHERE group_member.group_id = ANY($2::uuid[])
			ORDER BY
				group_member.group_id,
				COALESCE(network_member.member_id, group_member.user_ref),
				group_member.change_time DESC,
				group_member.is_in DESC
		`,
		networkId,
		groupIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var groupId server.Id
			var memberId *server.Id
			person := &SidecarDirectoryGroupPerson{}
			var changeTime time.Time
			server.Raise(result.Scan(&groupId, &memberId, &person.Email, &person.In, &changeTime))
			group := byId[groupId]
			if memberId == nil {
				if person.In {
					group.OutsideCount += 1
				}
				continue
			}
			person.MemberId, person.SinceMillis = *memberId, changeTime.UnixMilli()
			group.People = append(group.People, person)
		}
	})
	return answer
}

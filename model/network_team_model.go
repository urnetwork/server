package model

// §7.5's team networks (R-TEAM-2, D-TEAM-2, Q-TEAM-2, Q-TEAM-7; §2.8 api-2): a
// team is one network whose members' sidecars are its clients, beside each
// other member's personal network. POST /network/team-create converts the
// caller's personal network into a team in place (owner decisions 831, 840,
// 854; QD-1487), which withdrew TEAM-M6-01's "personal networks are never
// converted":
//
//	owner     admin_user_id moves, once, from the person to a synthetic owner of
//	          record made at the conversion, and is immutable from then on
//	          (D-TEAM-2): the refusal cache and every check keyed on it stay
//	          sound, while the humans are network_member rows that a removal
//	          can delete, so every human is removable
//	first     the caller becomes the team's first Owner and first seat (§20.5).
//	Owner     Its membership keeps the user's id as its member_id: the member
//	          that the personal network's config genesis, its clients' owner
//	          rows, its edge logins and its admin tokens already name (§7.8), so
//	          the config repo's authority, whose one member is the person,
//	          holds the team's first Owner as it stands, owner-bound repos keep
//	          their owner, and no device is admitted again. One membership alone
//	          can hold that member_id, so a user converts one network
//	keeps     the network keeps its id, name, clients, config repo, mail
//	          addresses and storage: nothing keyed by the network or the
//	          person's member moves. The owner's untagged clients whose owner
//	          rows name no member name the membership, as a team's untagged
//	          devices do, so a removal ends them; the owner's hosted proxies,
//	          which have no owner row, name the person who opened them, as one
//	          opened in a team does; the network's legacy API keys, which name
//	          no creator, name the person, as a team key's acts as its
//	          creator's membership
//	tokens    every credential minted before, which names the person and no
//	          member, is that membership's: the state check takes it as the
//	          Owner's membership and the session renewed from it carries the
//	          member_id (session's convertedOwnerMemberSql), so
//	          none keeps the personal owner's authority; the revocation record
//	          names the owner of record before the change commits
//	          (session.MoveNetworkRecordsUser). The caller's own credential is
//	          answered re-minted as the Owner's, by_jwt, so the app needs no
//	          switch before the team routes answer
//	refused   a network that is a team already, a user that converted another
//	          network, a member's credential and every credential but the
//	          owner's own signed-in session; and, until its log can move here,
//	          a network whose own devices hold it (network_plan_sale.go)
//
// A team network made beside a personal network, as team-create did before the
// conversion, still exists for those made then, and fixtures make one with
// Testing_CreateNetworkTeamBeside.
//
// The owner of record is a network_user with no sign-in method, which never
// authenticates. Its row holds no user_auth, password, wallet or seed phrase, no
// sign-in table holds a row for it, and its credential_change_time lies past any
// token's creation time, so the state check that every api and connect
// credential passes refuses a token naming it whatever path minted one.
//
// A team holds network_team, kept for the network's life, and the server holds
// only its users, emails and roles; groups, tags, device names and admissions
// live in the config repo (owner decision 46).
//
// network_team also keeps §7.6's SCIM bearer, the credential a team's IdP
// presents at /scim/v2/<network_id>/..., only as the SHA-256 of the whole
// bearer, and only while SCIM is on (QD-828; §2.8 api-2):
//
//	issue    POST /network/scim-token {}, the Owner's: secret random bytes,
//	         written ur-scim-<secret> as an invite's bearer is (lowercase RFC
//	         4648 base32, no padding) and answered this once with the base URL
//	         the IdP calls. Its SHA-256 replaces any earlier bearer's in the
//	         same statement, so the earlier bearer stops working at once
//	remove   POST /network/scim-token {remove: true} clears the hash, which
//	         turns SCIM off: every SCIM request then answers 401
//	read     scim's bearer source reads the hash from the primary at each SCIM
//	         request (GetNetworkTeamScimTokenSha256), so an issue or a removal
//	         holds from its commit on
//
// A new bearer owes Owners and Admins the network authority notice (R-TEAM-12),
// and an issue or a removal writes an admin event. The bearer never enters a
// log, an error or an admin token use's stored answer: a replay answers that
// SCIM is on without it, and whoever lost the first answer issues another. An
// API key or an OAuth client's token mints no bearer, which would outlive it.
//
// §7.5's Team routes (members, invitations, IdPs, domains, SCIM, OAuth clients,
// admin events and audit webhooks) refuse a network outside the team tier with a
// QuotaRefusal whose upgrade is set (RequireTeamTier). team-create is not one: it
// makes the team that POST /network/team-checkout then buys the tier for, a Pro
// subscription's unused time credited to it (§20.5's Becoming Team).
//
// Nothing here reads or writes the Team tables unless the binary links MG6
// (server.SidecarMg6Linked); until then each route answers 503.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"time"

	goaway "github.com/TwiN/go-away"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of team networks.
type NetworkTeamSettings struct {
	// The teams one user may create in CreateWindow, each a conversion of a
	// network the user owns into a team, with its owner of record and its first
	// Owner's membership kept for the network's life, so creation spends a
	// budget as a name change does. A refused create spends none. Non-positive
	// creates none.
	CreateLimit int
	// The trailing window CreateLimit counts over. Attempts are kept
	// AccountActionAttemptRetention, twice the longest window that reads them,
	// so this is at most 24 hours.
	CreateWindow time.Duration
	// The most members one GET /network/members answers. Non-positive answers
	// one.
	MemberReadLimit int
	// The most members one POST /network/idp-remove names. Its counts count
	// them all, and the team's log names each one it frees. Non-positive names
	// one.
	IdpRemoveMemberReadLimit int
	// The random bytes in a team's SCIM bearer: 32, which is 256 bits, as an
	// invite's. Non-positive issues no bearer: POST /network/scim-token
	// answers 503, and only removal works.
	ScimBearerSecretByteCount int
}

func DefaultNetworkTeamSettings() *NetworkTeamSettings {
	return &NetworkTeamSettings{
		CreateLimit:               5,
		CreateWindow:              24 * time.Hour,
		MemberReadLimit:           1000,
		IdpRemoveMemberReadLimit:  100,
		ScimBearerSecretByteCount: 32,
	}
}

// network_user.auth_type of a team's synthetic owner of record. No sign-in path
// looks a user up by it: they look users up by a sign-in, which this user has
// none of.
const AuthTypeTeamOwnerOfRecord AuthType = "owner_of_record"

// network_user.user_name of a team's owner of record.
const teamOwnerOfRecordUserName = "owner-of-record"

// network_user.credential_change_time of a team's owner of record: after the
// creation time any token can carry, so the state check refuses every token that
// names the user (session.ValidateByJwtState). A timestamp, not infinity, which
// scans into no time.Time.
var teamOwnerOfRecordCredentialChangeTime = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

// QuotaRefusal.limit_key of a route only the team tier includes (§20.7's
// "members, SSO" row): no pro.yml key, since a tier, not a count, lifts it.
const TeamTierLimitKey = "team"

// The account action budget team-create spends.
const AccountActionTeamCreate = "team_create"

// What the team routes depend on apart from the database, so tests can replace
// it.
type networkTeams struct {
	settings       *NetworkTeamSettings
	renameSettings *NetworkRenameSettings
	now            func() time.Time
	tierOf         func(ctx context.Context, networkId server.Id) NetworkTier
	labelHolder    NetworkLabelHolder
	screen         func(name string) error
}

func newNetworkTeams() *networkTeams {
	return &networkTeams{
		settings:       DefaultNetworkTeamSettings(),
		renameSettings: DefaultNetworkRenameSettings(),
		now:            server.NowUtc,
		tierOf:         NetworkTierOf,
		labelHolder:    defaultNetworkLabelHolder(),
		screen:         screenRenamedNetworkName,
	}
}

// Nil when the network is on the team tier, else the refusal every Team route
// answers (§7.5): a *QuotaRefusalError naming TeamTierLimitKey with upgrade set,
// which the router answers 402 with the QuotaRefusal as its body. Reads the tier
// through NetworkTierOf's caches.
func RequireTeamTier(ctx context.Context, networkId server.Id) error {
	return requireTeamTierOf(NetworkTierOf(ctx, networkId))
}

// RequireTeamTier for a caller holding a transaction, through NetworkTierOfInTx.
func RequireTeamTierInTx(ctx context.Context, tx server.PgTx, networkId server.Id) error {
	return requireTeamTierOf(NetworkTierOfInTx(ctx, tx, networkId))
}

func (self *networkTeams) requireTeamTier(ctx context.Context, networkId server.Id) error {
	return requireTeamTierOf(self.tierOf(ctx, networkId))
}

// Nil for a team on any tier, else tierErr, what the tier check answered of the
// network. A route that ends an access or reads what the team holds asks this
// instead of the tier: a team whose plan lapsed keeps its members and their
// sign-ins (§20.7's downgrade row), so its Owners and Admins still see them and
// take them away. A route that gives access asks the tier alone.
func allowTeamOffTier(ctx context.Context, networkId server.Id, tierErr error) error {
	if tierErr != nil && NetworkIsTeam(ctx, networkId) {
		return nil
	}
	return tierErr
}

// Nil for a team on any tier, else what RequireTeamTier answers of the network
// (allowTeamOffTier).
func RequireTeam(ctx context.Context, networkId server.Id) error {
	return allowTeamOffTier(ctx, networkId, RequireTeamTier(ctx, networkId))
}

func requireTeamTierOf(tier NetworkTier) error {
	if tier == NetworkTierTeam {
		return nil
	}
	return NewQuotaRefusalError(&sidecar.QuotaRefusal{
		LimitKey: TeamTierLimitKey,
		Upgrade:  true,
	})
}

// A team as network_team holds it.
type NetworkTeam struct {
	NetworkId server.Id
	// §7.6: the team refuses every sign-in but its IdP's
	SsoRequired bool
}

// The network's team, nil for a network team-create did not make or while the
// binary does not link MG6.
func GetNetworkTeam(ctx context.Context, networkId server.Id) (team *NetworkTeam) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		team = getNetworkTeamWithQuery(ctx, conn, networkId)
	})
	return
}

// GetNetworkTeam in the caller's transaction.
func GetNetworkTeamInTx(ctx context.Context, tx server.PgTx, networkId server.Id) *NetworkTeam {
	if !server.SidecarMg6Linked() {
		return nil
	}
	return getNetworkTeamWithQuery(ctx, tx, networkId)
}

func getNetworkTeamWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) (team *NetworkTeam) {
	result, err := query.Query(
		ctx,
		`SELECT network_id, sso_required FROM network_team WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			team = &NetworkTeam{}
			server.Raise(result.Scan(&team.NetworkId, &team.SsoRequired))
		}
	})
	return
}

type CreateNetworkTeamArgs struct {
	// The network's name as the caller knows it. The conversion keeps the
	// network's name, with the DNS labels and mail addresses it holds, and
	// reads none from here; a rename is its own route. A team made beside, as
	// fixtures make one (Testing_CreateNetworkTeamBeside), is named so.
	NetworkName string `json:"network_name,omitempty"`
}

// Why team-create refused.
const (
	// the name fails ValidateNetworkName or §12.5's label rules
	CreateNetworkTeamRefusalInvalid = "invalid"
	// another network, a reclaim tombstone or dns_label holds the name, or
	// another network's name is within the near distance
	CreateNetworkTeamRefusalNotAvailable = "not_available"
	// the caller's creation budget is spent
	CreateNetworkTeamRefusalRateLimited = "rate_limited"
	// the caller's network is a team already, or the caller converted another
	// network, whose first Owner's member_id is its user's id already
	CreateNetworkTeamRefusalAlreadyTeam = "already_team"
	// the caller is not the network's owner: its credential names a network
	// another user administers, or one that is gone
	CreateNetworkTeamRefusalNotOwner = "not_owner"
	// the network's own devices hold its log, which a team needs here
	// (network_plan_sale.go)
	CreateNetworkTeamRefusalOwnStorage = NetworkPlanSaleRefusalOwnStorage
)

type CreateNetworkTeamError struct {
	// one of CreateNetworkTeamRefusal*
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Prints without the credential.
type CreateNetworkTeamResult struct {
	// the team's network: the caller's own, converted
	NetworkId   *server.Id `json:"network_id,omitempty"`
	NetworkName string     `json:"network_name,omitempty"`
	// the caller's membership, its first Owner, whose member_id is the
	// caller's user id
	MemberId *server.Id        `json:"member_id,omitempty"`
	Role     NetworkMemberRole `json:"role,omitempty"`
	// the caller's network credential re-minted as the Owner's membership, the
	// session it renews kept; empty where the renewal failed, which leaves the
	// caller's earlier credential to stand as the Owner's until its own refresh
	ByJwt string                  `json:"by_jwt,omitempty"`
	Error *CreateNetworkTeamError `json:"error,omitempty"`
}

// Never the credential.
func (self *CreateNetworkTeamResult) String() string {
	if self == nil {
		return "CreateNetworkTeamResult(nil)"
	}
	return fmt.Sprintf(
		"CreateNetworkTeamResult{NetworkId:%v NetworkName:%q MemberId:%v Role:%s ByJwt:%t Error:%+v}",
		self.NetworkId, self.NetworkName, self.MemberId, self.Role, self.ByJwt != "", self.Error,
	)
}

// As String, for %#v.
func (self *CreateNetworkTeamResult) GoString() string {
	return self.String()
}

// The refusal of team-create to a credential that is no person's.
const createNetworkTeamClientMessage = "A client credential cannot create a team."

// The refusals of a conversion, fixed text naming no id.
const (
	createNetworkTeamSignedInMessage    = "Only the network's owner, signed in, converts it into a team."
	createNetworkTeamAlreadyMessage     = "This network is a team already."
	createNetworkTeamConvertedMessage   = "You converted another network into a team already."
	createNetworkTeamNotOwnerMessage    = "Only the network's owner converts it into a team."
	createNetworkTeamUnavailableMessage = "The team could not be created now. Try again."
)

// POST /network/team-create: converts the caller's personal network into a team
// in place (the file header), in one transaction: the owner of record, its
// network_team row, the caller's membership as its first Owner, its owner's
// member-less clients and creator-less API keys named for that membership, two
// admin events in the network's own chain and one attempt of the caller's
// creation budget. The revocation record names the owner of record before the
// change commits. Then the caller's own network credential is renewed as the
// Owner's membership, the answer's by_jwt.
func CreateNetworkTeam(args *CreateNetworkTeamArgs, clientSession *session.ClientSession) (*CreateNetworkTeamResult, error) {
	return newNetworkTeams().convert(args, clientSession)
}

func (self *networkTeams) convert(args *CreateNetworkTeamArgs, clientSession *session.ClientSession) (*CreateNetworkTeamResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	// the router refuses client tokens on this Network route; this holds without it
	if byJwt == nil || byJwt.ClientId != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, createNetworkTeamClientMessage)
	}
	// the network's authority moves once and for good: the owner's own signed-in
	// act, never an API key's, an OAuth client's, an admin token's or an MCP
	// identity's, none of which a session renews
	if clientSession.ApiKeyAuthenticated || clientSession.OauthClient != nil || clientSession.UnsignedIdentity {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, createNetworkTeamSignedInMessage)
	}
	refuse := func(code string, message string) (*CreateNetworkTeamResult, error) {
		return &CreateNetworkTeamResult{
			Error: &CreateNetworkTeamError{
				Code:    code,
				Message: message,
			},
		}, nil
	}
	// a member's credential names a team, never a personal network
	if byJwt.MemberId != nil {
		return refuse(CreateNetworkTeamRefusalAlreadyTeam, createNetworkTeamAlreadyMessage)
	}
	userId := byJwt.UserId
	networkId := byJwt.NetworkId

	name := ""
	refusal := ""
	refusalMessage := ""
	var retryAfter time.Duration
	var recordErr error
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		name, refusal, refusalMessage, retryAfter, recordErr = "", "", "", 0, nil
		now := self.now()

		// the network, locked against a concurrent conversion, rename or deletion
		var adminUserId *server.Id
		found := false
		result, err := tx.Query(
			ctx,
			`SELECT admin_user_id, network_name FROM network WHERE network_id = $1 FOR UPDATE`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&adminUserId, &name))
				found = true
			}
		})
		switch {
		case !found:
			refusal, refusalMessage = CreateNetworkTeamRefusalNotOwner, createNetworkTeamNotOwnerMessage
			return
		case getNetworkTeamWithQuery(ctx, tx, networkId) != nil:
			refusal, refusalMessage = CreateNetworkTeamRefusalAlreadyTeam, createNetworkTeamAlreadyMessage
			return
		case adminUserId == nil || *adminUserId != userId:
			refusal, refusalMessage = CreateNetworkTeamRefusalNotOwner, createNetworkTeamNotOwnerMessage
			return
		case getNetworkMemberWithQuery(ctx, tx, userId) != nil:
			// the first Owner's member_id is its user's id, which one
			// membership alone holds: the user converted another network
			refusal, refusalMessage = CreateNetworkTeamRefusalAlreadyTeam, createNetworkTeamConvertedMessage
			return
		case networkPlanSaleCheckWithQuery(ctx, tx, networkId, NetworkPlanSaleTeam) != nil:
			refusal, refusalMessage = CreateNetworkTeamRefusalOwnStorage, NetworkPlanSaleOwnStorageMessage
			return
		}
		allow, wait := readAccountActionBudgetInTx(ctx, tx, userId, AccountActionTeamCreate, self.settings.CreateLimit, self.settings.CreateWindow, now)
		if !allow {
			refusal = CreateNetworkTeamRefusalRateLimited
			retryAfter = wait
			return
		}

		var member *NetworkMember
		member, recordErr = convertNetworkToTeamWritesInTx(ctx, tx, networkId, userId)
		if recordErr != nil {
			return
		}
		insertAccountActionAttemptInTx(ctx, tx, userId, AccountActionTeamCreate, now)

		teamEvent := NewSessionAdminEvent(clientSession, AdminEventActionTeamCreate, AdminEventTargetNetwork, &networkId)
		teamEvent.NetworkId = networkId
		addAdminEventInTxAt(ctx, tx, teamEvent, now)
		memberEvent := NewSessionAdminEvent(clientSession, AdminEventActionMemberAdd, AdminEventTargetMember, &member.MemberId)
		memberEvent.NetworkId = networkId
		addAdminEventInTxAt(ctx, tx, memberEvent, now)
	})
	switch {
	case recordErr != nil:
		glog.Infof("[team]network %s's conversion found its revocation record unwritable: %s\n", networkId, recordErr)
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, createNetworkTeamUnavailableMessage)
	case refusal == CreateNetworkTeamRefusalRateLimited:
		return refuse(CreateNetworkTeamRefusalRateLimited, maxAccountActionAttemptsRetryError(AccountActionTeamCreate, self.settings.CreateWindow, retryAfter).Error())
	case refusal != "":
		return refuse(refusal, refusalMessage)
	}

	// the caller's own credential, its session kept, as the Owner's membership,
	// as the state check takes it from here on
	memberId := userId
	clientSession.ByJwt.MemberId = &memberId
	signed, err := session.RenewSessionCredential(clientSession, name, IsProFresh(ctx, &networkId), nil)
	if err != nil {
		// the conversion stands: the earlier credential passes as the Owner's
		// until its own refresh re-mints it
		glog.Infof("[team]network %s converted; its caller's credential was not renewed: %s\n", networkId, err)
		signed = ""
	}
	return &CreateNetworkTeamResult{
		NetworkId:   &networkId,
		NetworkName: name,
		MemberId:    &memberId,
		Role:        NetworkMemberRoleOwner,
		ByJwt:       signed,
	}, nil
}

// The conversion's writes (the file header), in the caller's transaction, which
// holds the network FOR UPDATE and has checked that it is no team, that userId
// administers it and that userId holds no membership: the owner of record,
// which the revocation record names before the change commits; network_team;
// userId's membership as the first Owner under its own id; and, under MG0, the
// owner's member-less untagged clients and creator-less API keys named for that
// membership, and its hosted proxies named for userId. Both conversions run it: team-create's and an agent-only network's
// first Team month bought by x402 (team_x402_model.go). recordErr, with
// nothing written, when the revocation record could not be written.
func convertNetworkToTeamWritesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id) (member *NetworkMember, recordErr error) {
	// the owner of record: no user_auth, password, wallet or seed phrase, and
	// no sign-in table row
	ownerOfRecordUserId := server.NewId()
	// the revocation record names it before the change commits, so no record
	// keeps taking the person's credentials as the network's owner's
	if recordErr = session.MoveNetworkRecordsUser(ctx, networkId, ownerOfRecordUserId); recordErr != nil {
		return nil, recordErr
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_user (user_id, user_name, auth_type, credential_change_time)
			VALUES ($1, $2, $3, $4)
		`,
		ownerOfRecordUserId,
		teamOwnerOfRecordUserName,
		AuthTypeTeamOwnerOfRecord,
		teamOwnerOfRecordCredentialChangeTime,
	))
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network SET admin_user_id = $2 WHERE network_id = $1 AND admin_user_id = $3`,
		networkId,
		ownerOfRecordUserId,
		userId,
	))
	if tag.RowsAffected() != 1 {
		panic(fmt.Errorf("the network's admin user moved during its conversion"))
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`INSERT INTO network_team (network_id) VALUES ($1)`,
		networkId,
	))

	// the first Owner keeps the member the personal network named: its user
	memberId := userId
	member, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
		MemberId:  &memberId,
		NetworkId: networkId,
		UserId:    userId,
		Email:     networkMemberEmailOfUserInTx(ctx, tx, userId),
		Role:      NetworkMemberRoleOwner,
	})
	server.Raise(err)

	if server.SidecarMg0Linked() {
		// the owner's untagged clients that name no member are the
		// membership's devices, as a team's untagged clients are, so a
		// removal ends them (network_member_deny_model.go)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_client_owner
				SET member_id = $2
				FROM network_client
				WHERE
					network_client.client_id = network_client_owner.client_id AND
					network_client.network_id = $1 AND
					network_client_owner.owner_user_id = $2 AND
					network_client_owner.member_id IS NULL AND
					NOT network_client_owner.tagged
			`,
			networkId,
			userId,
		))
		// a personal network's hosted proxies have no owner row. In a team each
		// names who opened it and no membership, as one opened there does
		// (mintNetworkClient), so the owner's keep working and end with them
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client_owner (client_id, owner_user_id)
				SELECT network_client.client_id, $2::uuid
				FROM network_client
				WHERE
					network_client.network_id = $1 AND
					network_client.active AND
					EXISTS (SELECT 1 FROM proxy_device_config WHERE proxy_device_config.client_id = network_client.client_id) AND
					NOT EXISTS (SELECT 1 FROM network_client_owner WHERE network_client_owner.client_id = network_client.client_id)
			`,
			networkId,
			userId,
		))
		// a legacy API key named no creator and acted as the network's owner;
		// in a team a key acts as its creator's membership (apikey's
		// GetNetworkByApiKey), so it names the person
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE account_api_key
				SET creator_user_id = $2
				WHERE network_id = $1 AND creator_user_id IS NULL
			`,
			networkId,
			userId,
		))
	}
	return member, nil
}

// A team network made beside the caller's personal network, named
// network_name, with a synthetic owner of record and the caller its first
// Owner under a new member_id, as team-create made one before it converted in
// place (owner decision 854): for fixtures of a team whose creator keeps a
// personal network. No route reaches it.
func Testing_CreateNetworkTeamBeside(args *CreateNetworkTeamArgs, clientSession *session.ClientSession) (*CreateNetworkTeamResult, error) {
	return newNetworkTeams().createBeside(args, clientSession)
}

// Testing_CreateNetworkTeamBeside's network: in one transaction with its
// network_team row, two admin events in the new network's chain and one attempt
// of the caller's creation budget. The name meets a rename's rules
// (network_rename_model.go). The caller's own network is unchanged.
func (self *networkTeams) createBeside(args *CreateNetworkTeamArgs, clientSession *session.ClientSession) (*CreateNetworkTeamResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, createNetworkTeamClientMessage)
	}
	userId := byJwt.UserId
	refuse := func(code string, message string) (*CreateNetworkTeamResult, error) {
		return &CreateNetworkTeamResult{
			Error: &CreateNetworkTeamError{
				Code:    code,
				Message: message,
			},
		}, nil
	}

	name, err := ValidateNetworkName(args.NetworkName)
	if err != nil {
		return refuse(CreateNetworkTeamRefusalInvalid, err.Error())
	}
	if err := self.screen(name); err != nil {
		return refuse(CreateNetworkTeamRefusalInvalid, err.Error())
	}
	// a name within the near distance of any network's is refused, as at a rename
	if 0 < len(networkNameSearch().AroundIds(ctx, name, self.renameSettings.NearDistance)) {
		return refuse(CreateNetworkTeamRefusalNotAvailable, renameNetworkNotAvailableMessage)
	}
	containsProfanity := goaway.IsProfane(name)

	var networkId server.Id
	var member *NetworkMember
	refusal := ""
	var retryAfter time.Duration
	var posts []server.PostFunction
	taken := NetworkNameTx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		refusal = ""
		retryAfter = 0
		posts = nil
		member = nil
		now := self.now()

		// availability before the budget, so a taken name costs no attempt
		if self.nameTakenInTx(ctx, tx, name, now) {
			refusal = CreateNetworkTeamRefusalNotAvailable
			return
		}
		allow, wait := readAccountActionBudgetInTx(ctx, tx, userId, AccountActionTeamCreate, self.settings.CreateLimit, self.settings.CreateWindow, now)
		if !allow {
			refusal = CreateNetworkTeamRefusalRateLimited
			retryAfter = wait
			return
		}
		insertAccountActionAttemptInTx(ctx, tx, userId, AccountActionTeamCreate, now)

		networkId = server.NewId()
		ownerOfRecordUserId := server.NewId()
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user (user_id, user_name, auth_type, credential_change_time)
				VALUES ($1, $2, $3, $4)
			`,
			ownerOfRecordUserId,
			teamOwnerOfRecordUserName,
			AuthTypeTeamOwnerOfRecord,
			teamOwnerOfRecordCredentialChangeTime,
		))
		RaiseNetworkNameWrite(tx.Exec(
			ctx,
			`
				INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, $4)
			`,
			networkId,
			name,
			ownerOfRecordUserId,
			containsProfanity,
		))
		CreateNetworkReferralCodeInTx(ctx, tx, networkId)
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_team (network_id) VALUES ($1)`,
			networkId,
		))

		var err error
		member, err = AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
			NetworkId: networkId,
			UserId:    userId,
			Email:     networkMemberEmailOfUserInTx(ctx, tx, userId),
			Role:      NetworkMemberRoleOwner,
		})
		server.Raise(err)

		teamEvent := NewSessionAdminEvent(clientSession, AdminEventActionTeamCreate, AdminEventTargetNetwork, &networkId)
		teamEvent.NetworkId = networkId
		addAdminEventInTxAt(ctx, tx, teamEvent, now)
		memberEvent := NewSessionAdminEvent(clientSession, AdminEventActionMemberAdd, AdminEventTargetMember, &member.MemberId)
		memberEvent.NetworkId = networkId
		addAdminEventInTxAt(ctx, tx, memberEvent, now)

		posts = append(posts, IndexNetworkNameInTx(ctx, tx, networkId, name))
	})
	switch {
	case taken || refusal == CreateNetworkTeamRefusalNotAvailable:
		return refuse(CreateNetworkTeamRefusalNotAvailable, renameNetworkNotAvailableMessage)
	case refusal == CreateNetworkTeamRefusalRateLimited:
		return refuse(CreateNetworkTeamRefusalRateLimited, maxAccountActionAttemptsRetryError(AccountActionTeamCreate, self.settings.CreateWindow, retryAfter).Error())
	}
	// the team committed
	server.RunPosts(ctx, posts...)
	// the networks statistics replay created and deleted events, and a team is a
	// network; the deletion writes its event as any network's does
	auditNetworkEvent := NewAuditNetworkEvent(AuditEventTypeNetworkCreated)
	auditNetworkEvent.NetworkId = networkId
	AddAuditEvent(ctx, auditNetworkEvent)

	memberId := member.MemberId
	return &CreateNetworkTeamResult{
		NetworkId:   &networkId,
		NetworkName: name,
		MemberId:    &memberId,
		Role:        member.Role,
	}, nil
}

// Whether a network create may not take the name at now: a network holds it, a
// reclaim tombstone holds it, a claim or a decision keeps it, or dns_label holds
// it.
func (self *networkTeams) nameTakenInTx(ctx context.Context, tx server.PgTx, name string, now time.Time) bool {
	return networkNameHeldInTx(ctx, tx, name) ||
		networkNameReclaimHeldInTx(ctx, tx, name, now) ||
		networkNameKeptInTx(ctx, tx, nil, name, now) ||
		self.labelHolder.HoldsNameInTx(ctx, tx, name)
}

// A team network's Team rows go with it, in the caller's transaction: its
// network_team row, members, invitations, IdPs with their identities and the
// team's keys at them, domains,
// OAuth clients, SCIM changes and webhooks. Each domain's custom hosts and ACME
// account go before its row (QD-1621; removeDeletedNetworkDomainRowsInTx), so
// the custom-host map's version moves in the deletion's commit. Its owner of
// record goes as every network's admin user does, and a member the deletion
// leaves with no network to sign in to, the first Owner of a network converted
// into this team, is given a new one (network_member_leave_model.go; QD-1722). A
// no-op while the binary does not link MG6.
func removeNetworkTeamInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	if !server.SidecarMg6Linked() {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_idp_identity
			USING network_idp
			WHERE network_idp.network_id = $1 AND network_idp_identity.idp_id = network_idp.idp_id
		`,
		networkId,
	))
	removeDeletedNetworkDomainRowsInTx(ctx, tx, networkId)
	removeNetworkDirectoryGroupsInTx(ctx, tx, networkId)
	type removedMember struct {
		memberId server.Id
		userId   server.Id
	}
	members := []*removedMember{}
	result, err := tx.Query(
		ctx,
		`DELETE FROM network_member WHERE network_id = $1 RETURNING member_id, user_id`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			member := &removedMember{}
			server.Raise(result.Scan(&member.memberId, &member.userId))
			members = append(members, member)
		}
	})
	// in one order, so two deletions lock two members' users in one order
	slices.SortFunc(members, func(a *removedMember, b *removedMember) int {
		return a.userId.Cmp(b.userId)
	})
	for _, member := range members {
		// what its members approved for the team, and let it pay for, ends with it
		endNetworkMemberApplicationsInTx(ctx, tx, networkId, member.userId, server.NowUtc())
		endNetworkMemberChargeGrantsInTx(ctx, tx, networkId, member.userId, member.memberId)
		keepNetworkOfLeftUserInTx(ctx, tx, member.userId, server.NowUtc())
	}
	for _, table := range []string{
		"network_idp",
		"network_idp_key",
		"network_invite",
		"network_invite_join",
		"network_domain",
		"network_oauth_client",
		"network_scim_change",
		"network_audit_webhook",
		"network_team",
	} {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM `+table+` WHERE network_id = $1`, networkId))
	}
}

// The SCIM bearer's prefix: ur-scim-<secret>.
const networkScimBearerPrefix = "ur-scim-"

// The admin event words of the team's SCIM bearer. The target carries no id.
const (
	AdminEventTargetScimToken       = "scim_token"
	AdminEventActionScimTokenIssue  = "scim_token.issue"
	AdminEventActionScimTokenRemove = "scim_token.remove"
)

// The SCIM bearer route's refusals, fixed text that names no bearer.
const (
	networkScimTokenRefusedMessage     = "Only the team's Owners may issue or remove its SCIM bearer."
	networkScimTokenUnavailableMessage = "SCIM bearers are not available."
	networkScimTokenNoTeamMessage      = "Only a team network has a SCIM bearer."
)

func init() {
	// `ur admin scim-token` (QD-828): a one-command admin token reaches the
	// route, its use spent in the route's transaction
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/scim-token")
}

// The SHA-256 network_team keeps of the team's SCIM bearer; false while SCIM
// is off, for a network team-create did not make, and while the binary does
// not link MG6. scim's bearer source reads it at each request, from the
// primary, so an issue or a removal holds from its commit on.
func GetNetworkTeamScimTokenSha256(ctx context.Context, networkId server.Id) (scimTokenSha256 []byte, ok bool) {
	if !server.SidecarMg6Linked() {
		return nil, false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT scim_token_sha256 FROM network_team WHERE network_id = $1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&scimTokenSha256))
			}
		})
	})
	// a hash of any other length matches no bearer, so SCIM is off
	if len(scimTokenSha256) != sha256.Size {
		return nil, false
	}
	return scimTokenSha256, true
}

// POST /network/scim-token's body.
type NetworkScimTokenArgs struct {
	// turns SCIM off, clearing the bearer; without it a new bearer replaces any
	// earlier one
	Remove bool `json:"remove,omitempty"`
}

type NetworkScimTokenError struct {
	Message string `json:"message"`
}

// Prints without the bearer.
type NetworkScimTokenResult struct {
	// ur-scim-<secret>, the team's new SCIM bearer, which this answer alone
	// holds
	ScimBearer string `json:"scim_bearer,omitempty"`
	// the SCIM base URL the team's IdP calls with the bearer
	ScimUrl string `json:"scim_url,omitempty"`
	// whether SCIM is on for the team after the call: it holds a bearer's
	// SHA-256
	ScimOn bool `json:"scim_on"`
	// the call turned SCIM off; false when it was off already
	Removed bool                   `json:"removed,omitempty"`
	Error   *NetworkScimTokenError `json:"error,omitempty"`
}

// Never the bearer.
func (self *NetworkScimTokenResult) String() string {
	return "NetworkScimTokenResult{}"
}

// As String, for %#v.
func (self *NetworkScimTokenResult) GoString() string {
	return self.String()
}

// POST /network/scim-token (§7.6; QD-828): issues the caller's team a new SCIM
// bearer, answered once, or with remove turns SCIM off (the file header). The
// Owner's: the route's role gate asks the Owner's permission, and the update's
// transaction checks it again. A one-command admin token with the all scope
// runs it once (`ur admin scim-token`), its use spent in the update's
// transaction and a replay answering the first without the bearer. Turning SCIM
// off needs no team tier.
func SetNetworkScimToken(args *NetworkScimTokenArgs, clientSession *session.ClientSession) (*NetworkScimTokenResult, error) {
	return newNetworkTeams().setScimToken(args, clientSession)
}

// POST /network/scim-token at a clock and tier a test gives.
func Testing_SetNetworkScimToken(
	args *NetworkScimTokenArgs,
	clientSession *session.ClientSession,
	now func() time.Time,
	tierOf func(ctx context.Context, networkId server.Id) NetworkTier,
) (*NetworkScimTokenResult, error) {
	teams := newNetworkTeams()
	teams.now = now
	teams.tierOf = tierOf
	return teams.setScimToken(args, clientSession)
}

func (self *networkTeams) setScimToken(args *NetworkScimTokenArgs, clientSession *session.ClientSession) (*NetworkScimTokenResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	// the router refuses client tokens on this Network route; this holds without
	// it, and no API key or OAuth client mints a bearer that would outlive it
	if byJwt == nil || byJwt.ClientId != nil || clientSession.ApiKeyAuthenticated || clientSession.OauthClient != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkScimTokenRefusedMessage)
	}
	if err := requireAdminCommandTeamScope(clientSession); err != nil {
		return nil, err
	}
	adminCommand := clientSession.AdminCommand
	// an OAuth or MCP request's identity is unsigned too; of those only an
	// admin token's command runs here
	if clientSession.UnsignedIdentity && adminCommand == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkScimTokenRefusedMessage)
	}
	networkId := byJwt.NetworkId
	tierErr := self.requireTeamTier(ctx, networkId)
	if args.Remove {
		tierErr = allowTeamOffTier(ctx, networkId, tierErr)
	}
	if tierErr != nil {
		return nil, tierErr
	}

	bearer := ""
	var bearerSha256 []byte
	if !args.Remove {
		if self.settings.ScimBearerSecretByteCount < 1 {
			return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkScimTokenUnavailableMessage)
		}
		secret := make([]byte, self.settings.ScimBearerSecretByteCount)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		bearer = networkScimBearerPrefix + networkInviteEncoding.EncodeToString(secret)
		clear(secret)
		// the whole bearer, as scim hashes the one an IdP presents
		bearerSum := sha256.Sum256([]byte(bearer))
		bearerSha256 = bearerSum[:]
	}
	now := self.now().UTC().Truncate(time.Microsecond)
	// the SCIM base URL at the api's public origin, or its path where the
	// origin is unknown, as scim answers its resources' locations
	scimUrl := "/scim/v2/" + networkId.String()
	if origin, err := session.DpopApiOrigin(); err == nil {
		scimUrl = origin + scimUrl
	}

	refused, replayed := false, false
	var answer *NetworkScimTokenResult
	server.Tx(ctx, func(tx server.PgTx) {
		refused, replayed, answer = false, false, nil
		// the caller first, so a refused caller spends no admin token use
		if !teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionOwner) {
			refused = true
			return
		}
		if adminCommand != nil {
			stored := &NetworkScimTokenResult{}
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, stored)
			server.Raise(err)
			if replay {
				// the first use's answer, which holds no bearer, and nothing runs
				answer, replayed = stored, true
				return
			}
		}
		if args.Remove {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_team
					SET scim_token_sha256 = NULL
					WHERE network_id = $1 AND scim_token_sha256 IS NOT NULL
				`,
				networkId,
			))
			answer = &NetworkScimTokenResult{Removed: tag.RowsAffected() == 1}
			if answer.Removed {
				AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionScimTokenRemove, AdminEventTargetScimToken, nil))
			}
		} else {
			// replaces any earlier bearer's hash, which then matches nothing
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_team
					SET scim_token_sha256 = $2
					WHERE network_id = $1
				`,
				networkId,
				bearerSha256,
			))
			if tag.RowsAffected() != 1 {
				answer = &NetworkScimTokenResult{Error: &NetworkScimTokenError{Message: networkScimTokenNoTeamMessage}}
			} else {
				AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionScimTokenIssue, AdminEventTargetScimToken, nil))
				// a new credential, which denies members at once (R-TEAM-12)
				oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
					ChangeTime: now,
					Action:     SecurityNetworkAuthorityScimToken,
					Via:        securityNoticeVia(ctx),
				})
				answer = &NetworkScimTokenResult{ScimUrl: scimUrl, ScimOn: true}
			}
		}
		if adminCommand != nil {
			// without the bearer, which no answer but the first holds
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
		}
	})
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkScimTokenRefusedMessage)
	}
	if !replayed && answer.ScimOn {
		answer.ScimBearer = bearer
	}
	return answer, nil
}

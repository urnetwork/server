package model

// GET /network/team-settings (AN-12; §7.5, §7.6, §20.5): what a team's Owners
// and Admins see of how people come into the team and what it pays for, for
// the apps' Team screens (DESIGN-UI TM1, TM8, TM9), read from what the server
// already keeps, with no column of its own:
//
//	idp      the team's OIDC IdPs (network_idp, network_idp_model.go): each
//	         one's id, issuer, client id and how it authenticates at the IdP's
//	         token endpoint, never its client secret, which api keeps sealed
//	         and never answers; and network_team.sso_required, whether the team
//	         refuses every sign-in but its IdP's
//	scim     whether SCIM is enabled: network_team holds a bearer's SHA-256
//	         while it is (QD-828), and the read answers only that one is held,
//	         never the hash
//	domains  every domain the team added (network_domain_model.go), verified
//	         or still waiting, each with the TXT record that proves it, as
//	         POST /network/domain-add answers it to the Owner
//	seats    paid: the seats bought up front, whoever bills them, 0 while no
//	         plan is live; used: the members who hold one, Auditor and Billing
//	         admin aside; waiting: those who joined while every paid seat was
//	         taken (team_seat_model.go; owner decision 929). A team
//	         whose plan was sold before seats were bought up front reads the
//	         seats of that plan's base price, and CountTeamSeatsInTx's members
//	         active within 30 days, whom its meter counts
//
// The caller is the team's Owner or Admin, the roles RolePermissionMembers
// holds, which the route's role gate asks too, signed in as a person, or by the
// one command they agreed to on ur.io (requirePersonOrAdminCommand; `ur admin
// idp`): any other role, a JIT pending member and a personal network's owner are
// refused 403, as are a client token, an API key and a network OAuth client's
// token. A team reads them on every tier, since its Owners may stop its sign-in
// rule and take its IdP away on every one; any other network outside the team
// tier is refused with the Team routes' QuotaRefusal, upgrade set (402), and a
// binary that does not link MG6 answers 503.
//
// The caller's membership and every row are read in one transaction, which
// writes nothing but a command's use, whose replay answers the first read. The
// only people the answer names are its late members, those whom a removed IdP
// left outside (network_idp_change_model.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of the team settings read.
type NetworkTeamSettingsReadSettings struct {
	// The most IdPs one answer lists: 100. An Owner adds IdPs one at a time
	// and nothing caps them, so past it the answer's idp sets more.
	// Non-positive lists one.
	IdpReadLimit int
	// The most domains one answer lists: 100, past NetworkDomainSettings'
	// DomainLimit of 20, so an answer lists every domain a team may hold.
	// Past it the answer sets more_domains. Non-positive lists one.
	DomainReadLimit int
}

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodGet, "/network/team-settings", func(body []byte) error {
		if 0 < len(body) {
			return errors.New("The Team settings' command has no body.")
		}
		return nil
	})
}

// The defaults, a fresh value each call.
func DefaultNetworkTeamSettingsReadSettings() *NetworkTeamSettingsReadSettings {
	return &NetworkTeamSettingsReadSettings{
		IdpReadLimit:    100,
		DomainReadLimit: 100,
	}
}

// The refusal of a caller that is not the team's Owner or Admin, fixed text
// naming no id.
const networkTeamSettingsRefusedMessage = "Only the team's Owners and Admins may read its settings."

// One of the team's IdPs as its Owners and Admins see it.
type NetworkTeamIdpProvider struct {
	IdpId  server.Id `json:"idp_id"`
	Issuer string    `json:"issuer"`
	// the client the team registered at its IdP, an identifier and no secret
	ClientId string `json:"client_id"`
	// how api authenticates at the IdP's token endpoint: private_key_jwt or
	// client_secret, whose secret is never answered
	ClientAuth string `json:"client_auth"`
	// the team's sign-ins go to this one (networkIdpUsedSql); one of them, where
	// it has any
	Used bool `json:"used,omitempty"`
}

// The team's identity provider state.
type NetworkTeamIdpState struct {
	// the team has at least one IdP
	Connected bool `json:"connected"`
	// the team refuses every sign-in but its IdP's (§7.6)
	SsoRequired bool                      `json:"sso_required"`
	Providers   []*NetworkTeamIdpProvider `json:"providers"`
	// IdPs follow the last one listed
	More bool `json:"more,omitempty"`
	// for how many days a sign-in through the IdP gives access, so for how long
	// somebody whom it turned off may still have it
	AccessDays int `json:"access_days"`
	// the keys the team signs in to an IdP with (network_idp_key_model.go): the
	// used one, the next one, then the past ones, the newest first
	Keys []*NetworkTeamIdpKey `json:"keys,omitempty"`
	// where an IdP reads their public halves
	KeyUrl string `json:"key_url,omitempty"`
}

// The team's SCIM state.
type NetworkTeamScimState struct {
	// a SCIM bearer is held, so the team's IdP reaches /scim/v2/<network_id>/
	// with it; the bearer is answered once, when issued, and never again
	Enabled bool `json:"enabled"`
}

// The team's seats.
type NetworkTeamSeats struct {
	// the seats paid for, whoever bills them (team_seat_model.go); 0 while no plan is live
	Paid int64 `json:"paid"`
	// the members who hold one, Auditor and Billing admin aside. In a team made before seats were
	// sold, those active within the seat window, whom its meter counts
	Used int64 `json:"used"`
	// the members who joined while every paid seat was taken, and wait for one
	Waiting int64 `json:"waiting,omitempty"`
}

type GetNetworkTeamSettingsResult struct {
	Idp *NetworkTeamIdpState `json:"idp"`
	// the members whose access ended with an IdP that the team removed since, as
	// its removal names them, the longest first
	LateMembers     []*NetworkIdpLateMember `json:"late_members,omitempty"`
	MoreLateMembers bool                    `json:"more_late_members,omitempty"`
	Scim            *NetworkTeamScimState   `json:"scim"`
	// in name order, verified or waiting to verify
	Domains []*NetworkDomainState `json:"domains"`
	// domains follow the last one listed
	MoreDomains bool              `json:"more_domains,omitempty"`
	Seats       *NetworkTeamSeats `json:"seats"`
}

// What the read depends on apart from the database, so tests can replace it.
type networkTeamSettingsReader struct {
	settings *NetworkTeamSettingsReadSettings
	now      func() time.Time
	tierOf   func(ctx context.Context, networkId server.Id) NetworkTier
	// the seats of a plan sold before seats were bought up front
	includedSeats func() int64
}

func newNetworkTeamSettingsReader() *networkTeamSettingsReader {
	return &networkTeamSettingsReader{
		settings: DefaultNetworkTeamSettingsReadSettings(),
		now:      server.NowUtc,
		tierOf:   NetworkTierOf,
		includedSeats: func() int64 {
			return teamFixedIncludedSeats
		},
	}
}

// GET /network/team-settings (the file header).
func GetNetworkTeamSettings(clientSession *session.ClientSession) (*GetNetworkTeamSettingsResult, error) {
	return newNetworkTeamSettingsReader().get(clientSession)
}

func (self *networkTeamSettingsReader) get(clientSession *session.ClientSession) (*GetNetworkTeamSettingsResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonOrAdminCommand(clientSession); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if err := allowTeamOffTier(ctx, networkId, requireTeamTierOf(self.tierOf(ctx, networkId))); err != nil {
		return nil, err
	}

	idpReadLimit := max(self.settings.IdpReadLimit, 1)
	includedSeats := max(self.includedSeats(), 0)
	now := self.now().UTC()
	adminCommand := clientSession.AdminCommand
	change := &networkIdpChange{ctx: ctx, networkId: networkId, userId: clientSession.ByJwt.UserId, now: now}
	var result *GetNetworkTeamSettingsResult
	refused := false
	server.Tx(ctx, func(tx server.PgTx) {
		result, refused = nil, false
		if !change.callerPermitsInTx(tx, clientSession, RolePermissionMembers) {
			refused = true
			return
		}
		if adminCommand != nil {
			replayed := &GetNetworkTeamSettingsResult{}
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, replayed)
			server.Raise(err)
			if replay {
				result = replayed
				return
			}
		}
		team := false
		ssoRequired := false
		scimEnabled := false
		rows, err := tx.Query(
			ctx,
			`
				SELECT sso_required, scim_token_sha256 IS NOT NULL
				FROM network_team
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				team = true
				server.Raise(rows.Scan(&ssoRequired, &scimEnabled))
			}
		})
		if !team {
			// a member of no team: only team-create writes network_team
			refused = true
			return
		}

		idp := networkTeamIdpStateInTx(ctx, tx, networkId, ssoRequired, idpReadLimit)

		domains, moreDomains := networkDomainStatesInTx(ctx, tx, networkId, self.settings.DomainReadLimit)

		seats := &NetworkTeamSeats{}
		if teamSeats := TeamSeatsInTx(ctx, tx, networkId, now); teamSeats.Fixed {
			// made before seats were sold: the seats of its base price, and the members who used
			// it lately, whom its meter counts
			seats.Used = CountTeamSeatsInTx(ctx, tx, networkId, now)
			if 0 < teamSeats.Paid {
				seats.Paid = includedSeats
			}
		} else {
			seats.Paid, seats.Used, seats.Waiting = teamSeats.Paid, teamSeats.Used, teamSeats.Waiting
		}

		result = &GetNetworkTeamSettingsResult{
			Idp:         idp,
			Scim:        &NetworkTeamScimState{Enabled: scimEnabled},
			Domains:     domains,
			MoreDomains: moreDomains,
			Seats:       seats,
		}
		result.LateMembers, result.MoreLateMembers = change.lateMembersInTx(tx, networkIdpMemberReadmitMaxCount)
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, result))
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkTeamSettingsRefusedMessage)
	}
	return result, nil
}

// The team's first limit IdPs, oldest first, and whether more follow: never a
// client_secret_ciphertext.
func networkIdpProvidersWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, limit int) (providers []*NetworkTeamIdpProvider, more bool) {
	providers = []*NetworkTeamIdpProvider{}
	result, err := query.Query(
		ctx,
		`
			SELECT idp_id, issuer, client_id, client_auth
			FROM network_idp
			WHERE network_id = $1
			ORDER BY idp_id
			LIMIT $2
		`,
		networkId,
		limit+1,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			provider := &NetworkTeamIdpProvider{}
			server.Raise(result.Scan(&provider.IdpId, &provider.Issuer, &provider.ClientId, &provider.ClientAuth))
			if limit <= len(providers) {
				more = true
				continue
			}
			providers = append(providers, provider)
		}
	})
	return
}

// GET /network/team-settings with the test's settings, clock, tier and included
// seats; a nil one keeps the default.
func Testing_GetNetworkTeamSettings(
	clientSession *session.ClientSession,
	settings *NetworkTeamSettingsReadSettings,
	now func() time.Time,
	tierOf func(ctx context.Context, networkId server.Id) NetworkTier,
	includedSeats func() int64,
) (*GetNetworkTeamSettingsResult, error) {
	reader := newNetworkTeamSettingsReader()
	if settings != nil {
		reader.settings = settings
	}
	if now != nil {
		reader.now = now
	}
	if tierOf != nil {
		reader.tierOf = tierOf
	}
	if includedSeats != nil {
		reader.includedSeats = includedSeats
	}
	return reader.get(clientSession)
}

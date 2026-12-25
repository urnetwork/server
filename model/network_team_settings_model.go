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
//	seats    paid: the seats every market bills together, the bases'
//	         included ones and the further ones, 0 for a team granted by hand;
//	         used: the members holding one, Auditor and Billing admin aside
//	         (team_seat_model.go; owner decision 929). In a binary that does
//	         not link the seats' group, the included seats of a live
//	         subscription and the members active within 30 days
//
// The caller is the team's Owner or Admin, the roles RolePermissionMembers
// holds, which the route's role gate asks too, signed in as a person
// (requirePersonNetworkSignIn): any other role, a JIT pending member and a
// personal network's owner are refused 403, as are a client token, an API key,
// an admin token and a network OAuth client's token. A team reads them on every
// tier, since its Owners may stop its sign-in rule and take its IdP away on every
// one; any other network outside the team tier is refused with the Team routes'
// QuotaRefusal, upgrade set (402), and a binary that does not link MG6 answers
// 503.
//
// The caller's membership and every row are read in one transaction, which
// writes nothing. The answer names no person: no member, email or user.

import (
	"context"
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
}

// The team's SCIM state.
type NetworkTeamScimState struct {
	// a SCIM bearer is held, so the team's IdP reaches /scim/v2/<network_id>/
	// with it; the bearer is answered once, when issued, and never again
	Enabled bool `json:"enabled"`
}

// The team's seats.
type NetworkTeamSeats struct {
	// the seats bought, paid now, in every market together; 0 for none
	Paid int64 `json:"paid"`
	// the members holding one, Auditor and Billing admin aside
	Used int64 `json:"used"`
}

type GetNetworkTeamSettingsResult struct {
	Idp  *NetworkTeamIdpState  `json:"idp"`
	Scim *NetworkTeamScimState `json:"scim"`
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
	// the seats a live subscription includes
	includedSeats func() int64
}

func newNetworkTeamSettingsReader() *networkTeamSettingsReader {
	return &networkTeamSettingsReader{
		settings: DefaultNetworkTeamSettingsReadSettings(),
		now:      server.NowUtc,
		tierOf:   NetworkTierOf,
		includedSeats: func() int64 {
			return Pro().Team.IncludedSeats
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
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if err := allowTeamOffTier(ctx, networkId, requireTeamTierOf(self.tierOf(ctx, networkId))); err != nil {
		return nil, err
	}

	idpReadLimit := max(self.settings.IdpReadLimit, 1)
	domainReadLimit := max(self.settings.DomainReadLimit, 1)
	includedSeats := max(self.includedSeats(), 0)
	now := self.now().UTC()
	var result *GetNetworkTeamSettingsResult
	refused := false
	server.Tx(ctx, func(tx server.PgTx) {
		result, refused = nil, false
		if !teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionMembers) {
			refused = true
			return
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

		idp := &NetworkTeamIdpState{SsoRequired: ssoRequired}
		idp.Providers, idp.More = networkIdpProvidersWithQuery(ctx, tx, networkId, idpReadLimit)
		idp.Connected = 0 < len(idp.Providers)

		domains := []*NetworkDomainState{}
		moreDomains := false
		rows, err = tx.Query(
			ctx,
			`
				SELECT `+networkDomainColumns+`
				FROM network_domain
				WHERE network_id = $1
				ORDER BY domain
				LIMIT $2
			`,
			networkId,
			domainReadLimit+1,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				networkDomain := scanNetworkDomain(rows)
				if domainReadLimit <= len(domains) {
					moreDomains = true
					continue
				}
				domains = append(domains, networkDomainStateOf(networkDomain))
			}
		})

		seats := &NetworkTeamSeats{
			Used: CountTeamSeatsInTx(ctx, tx, networkId, now),
		}
		if GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil {
			seats.Paid = includedSeats
		} else if plan := getTeamPlanInTx(ctx, tx, networkId, now); plan.Live {
			// a Team bought by x402: its month's seats and every live seat's
			// month (team_x402_model.go)
			seats.Paid = int64(plan.Seats)
		}
		if server.SidecarTeamSeatLinked() {
			bought := GetTeamSeatsWithQuery(ctx, tx, networkId, now)
			seats.Paid, seats.Used = bought.PaidCount(), bought.UsedCount
		}

		result = &GetNetworkTeamSettingsResult{
			Idp:         idp,
			Scim:        &NetworkTeamScimState{Enabled: scimEnabled},
			Domains:     domains,
			MoreDomains: moreDomains,
			Seats:       seats,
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

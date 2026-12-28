package model

// §7.6's rule that a team signs in only through its IdP: network_team's
// sso_required, which MintNetworkSignIn and session.RefuseOutsideTeamIdpInTx
// read at each sign-in and GET /network/team-settings answers.
//
//	require   POST /network/sso-required {required: true}, the Owner's: from its
//	          commit on every sign-in to the team but its IdP's is refused.
//	          Sessions signed in before it stay, as any member's do
//	stop      {required: false} takes the person's other sign-ins again, on
//	          every tier: a team that fell off its plan has to get out of a rule
//	          that shuts its people out
//	end       the daily recheck drops the team's last verified domain
//	          (network_domain_model.go): no address reaches the IdP any more, so
//	          the rule ends in the drop's transaction, by the system
//	gone      the IdP itself is gone for good while the domain still verifies:
//	          the operator ends the rule for a team that proves the domain
//	          afresh (network_idp_gone_model.go)
//	next      an Owner takes the IdP away while another is left
//	          (network_idp_remove_model.go): the rule goes on for that one, or
//	          the IdP stays. The last IdP takes the rule with it
//
// The rule stands only with a way in. A sign-in reaches the IdP through a
// verified domain alone (NetworkSsoIdpOfEmail), so requiring is refused while
// the team has no IdP or no verified domain, and until the caller itself has
// signed in through the IdP its domains route to, within a ReauthWindow. The first Owner of a team
// converted in place (owner decision 854) signs in to that team with its own
// account, and an unlinked identity links only from a sign-in of its person's
// own, so with none linked there the rule would shut that person out for good
// once its sessions end: whoever calls, requiring is refused until that person
// has signed in through the IdP too. Anybody else has a network of its own to
// link from. While the rule stands the team's last verified domain is not
// removed, Owners and Admins hear on the first day its record is missing, or
// when only such domains are left to the rule, and the one Owner who has signed in through the IdP is kept
// (LastNetworkOwnerInTx, GetLastOwnerTeam).
//
// An IdP sign-in bounds a membership by its reauth_deadline, which only the next
// one moves. An Owner past it signs in with nothing else either, so the Owners'
// deadlines go once no domain routes to the IdP or the IdP is gone
// (networkOwnersOfReauth.freed). Stopping the rule by a full sign-in moves nobody's:
// an Owner whose own then ends gets a repair (network_team_repair_model.go).
//
// Each change writes an admin event and owes Owners and Admins the network
// authority notice (R-TEAM-12): stopping adds ways to sign in, and requiring
// takes them from every member. A call that changes nothing does neither.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The rule's refusals beside network_idp_change_model.go's, fixed text that names
// no id.
const (
	networkSsoRequiredNoDomainMessage = "Verify a domain of the team before you require its IdP: people reach the IdP through it."
	networkSsoRequiredFounderMessage  = "The person whose account became this team must sign in through its IdP once before you require it: they have no other way in."
)

// Sets in tx whether the team signs in only through its IdP, ssoRequired being the
// rule as lockTeamInTx holds it (the file header). A call that changes nothing is
// no refusal, and writes nothing.
func (self *networkIdpChange) changeSsoRequiredInTx(tx server.PgTx, required bool, ssoRequired bool) (refusal string) {
	if required == ssoRequired {
		return ""
	}
	if required {
		connected, routed, founderUnlinked := false, false, false
		server.Raise(tx.QueryRow(
			self.ctx,
			`
				SELECT
					EXISTS (SELECT 1 FROM network_idp WHERE network_id = $1),
					EXISTS (SELECT 1 FROM network_domain WHERE network_id = $1 AND verify_time IS NOT NULL),
					EXISTS (
						SELECT 1 FROM network_member
						WHERE network_id = $1 AND member_id = user_id AND NOT pending AND NOT `+networkMemberSsoLinkedSql+`
					)
			`,
			self.networkId,
		).Scan(&connected, &routed, &founderUnlinked))
		switch {
		case !connected:
			return networkIdpNoneMessage
		case !routed:
			return networkSsoRequiredNoDomainMessage
		case !self.signedInThroughUsedIdpInTx(tx):
			return networkIdpOwnSignInMessage
		case founderUnlinked:
			return networkSsoRequiredFounderMessage
		}
	}
	self.setSsoRequiredInTx(tx, required)
	if required {
		// a rule set on failing domains alone ends with them within days
		oweSsoRouteFailingInTx(self.ctx, tx, self.networkId, self.now)
	}
	return ""
}

// Whether the network_member row a statement reads belongs to a person who has
// signed in through the IdP its team's domains route to, the oldest
// (NetworkSsoIdpOfEmail): an identity at a later IdP is no way in.
const networkMemberSsoLinkedSql = `EXISTS (
	SELECT 1 FROM network_idp_identity
	WHERE
		network_idp_identity.user_id = network_member.user_id AND
		network_idp_identity.idp_id = (
			SELECT network_idp.idp_id
			FROM network_idp
			WHERE network_idp.network_id = network_member.network_id
			ORDER BY network_idp.idp_id
			LIMIT 1
		)
)`

// Whether the team signs in only through its IdP, its row held to tx's end;
// false for a network that is no team. The write changes nothing but the row's
// version, as lockTeamSeatsInTx's does: a call that sets the rule on a snapshot
// from before tx fails and runs again, on the domains and Owners tx leaves.
func lockNetworkSsoRuleInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (required bool) {
	result, err := tx.Query(ctx, `UPDATE network_team SET sso_required = sso_required WHERE network_id = $1 RETURNING sso_required`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&required))
		}
	})
	return
}

// Ends the team's rule, held as required, once tx took its last verified
// domain: no address reaches the IdP, so neither the rule nor an Owner's
// deadline can ask for a sign-in there.
func endNetworkSsoRouteInTx(ctx context.Context, tx server.PgTx, networkId server.Id, required bool, now time.Time) {
	freeNetworkOwnersOfReauthInTx(ctx, tx, networkId, now)
	if required {
		endNetworkSsoRuleInTx(ctx, tx, networkId, now)
	}
}

// Ends a standing rule by the server's own hand, no Owner of the team asking.
func endNetworkSsoRuleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = false WHERE network_id = $1`, networkId))
	AddAdminEventInTx(ctx, tx, &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorSystem,
		Action:     AdminEventActionSsoRequiredOff,
		TargetKind: AdminEventTargetNetwork,
		TargetId:   &networkId,
		Result:     AdminEventResultOk,
	})
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: now,
		Action:     SecurityNetworkAuthoritySsoNotRequired,
		Via:        securityNoticeVia(ctx),
	})
}

// Clears the reauth_deadline of the team's Owners who stand at now, so their
// own sign-ins go on taking them in (networkOwnersOfReauth.freed).
func freeNetworkOwnersOfReauthInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	clearNetworkMembersReauthInTx(ctx, tx, networkOwnersOfReauthWithQuery(ctx, tx, networkId, now, true).freed())
}

// Clears the members' reauth_deadline, so no IdP sign-in is asked of them any more.
func clearNetworkMembersReauthInTx(ctx context.Context, tx server.PgTx, memberIds []server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_member SET reauth_deadline = NULL WHERE member_id = ANY($1)`,
		memberIds,
	))
}

// A team's Owners by their reauth_deadline, each list in member_id order.
type networkOwnersOfReauth struct {
	// no deadline
	unbounded []server.Id
	// a deadline still ahead
	standing []server.Id
	// a deadline that has passed
	lapsed []server.Id
}

// The Owners whose deadline goes with the IdP sign-in it waits for: those who
// stand. One already past it may be a person the IdP has ended, and stays out
// while another Owner stands to decide that; with none left, every Owner's
// goes, since nobody else could ever let one in.
func (self *networkOwnersOfReauth) freed() []server.Id {
	if len(self.unbounded) == 0 && len(self.standing) == 0 {
		return self.lapsed
	}
	return self.standing
}

// The Owners who stay out.
func (self *networkOwnersOfReauth) kept() []server.Id {
	if len(self.unbounded) == 0 && len(self.standing) == 0 {
		return []server.Id{}
	}
	return self.lapsed
}

// The team's Owners at now, pending ones left out; with hold, their rows stay
// as they are to the transaction's end.
func networkOwnersOfReauthWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time, hold bool) *networkOwnersOfReauth {
	owners := &networkOwnersOfReauth{unbounded: []server.Id{}, standing: []server.Id{}, lapsed: []server.Id{}}
	// in member_id order, as every path that locks a team's Owners
	sql := `
		SELECT member_id, reauth_deadline IS NOT NULL, COALESCE($3 < reauth_deadline, false)
		FROM network_member
		WHERE network_id = $1 AND role = $2 AND NOT pending
		ORDER BY member_id
	`
	if hold {
		sql += ` FOR UPDATE`
	}
	result, err := query.Query(ctx, sql, networkId, string(NetworkMemberRoleOwner), now)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			var bounded, ahead bool
			server.Raise(result.Scan(&memberId, &bounded, &ahead))
			switch {
			case !bounded:
				owners.unbounded = append(owners.unbounded, memberId)
			case ahead:
				owners.standing = append(owners.standing, memberId)
			default:
				owners.lapsed = append(owners.lapsed, memberId)
			}
		}
	})
	return owners
}

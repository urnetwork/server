package model

// The way out for a team whose own sign-in service, its IdP, is gone for good
// (§7.6): the provider closed or its keys were lost, while the team's domain
// still verifies, so nothing ends the rule by itself (network_team_sso_model.go).
// A member's reauth_deadline moves only with an IdP sign-in, so within 7 days no
// Owner reaches the team, whether it requires the IdP or not.
//
//	value    IssueProof makes a random value for one of the team's verified
//	         domains, which the team publishes as a second TXT record at the
//	         domain's challenge name. It is not the domain's standing challenge,
//	         which proves what the domain was and not who asks today. Asking
//	         again answers the value that stands, so a record already published
//	         stays good
//	end      End looks the record up itself, so no caller goes round the proof.
//	         Found, one transaction ends the rule and clears the Owners'
//	         reauth_deadline, and the value is used up
//
// The Owners it frees are those the domain's drop frees
// (networkOwnersOfReauthWithQuery). One already past its deadline may be a
// person the IdP had ended, so while another Owner stands it stays out unless
// the caller names it. Nobody gains a role: an Owner whose deadline goes was one.
//
// The rule's end writes the admin event and owes the authority notice that every
// other end of it does, and each Owner freed is an admin event of its own. Where
// the team had no such rule, the Owners freed owe the notice instead. An end that
// finds nothing to change asks for no proof and does neither, so a second run is
// safe.
//
// The value waits in Redis, one per network and domain, for ProofTtl. It is soft
// state: a lost one is made again.
//
// `sidecarctl team idp-gone` is the only caller (sidecarctl/cmd_team_idp_gone.go).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// A reauth_deadline was cleared: an Owner's by the operator, the target that
// member, or those that waited for an IdP an Owner took away, the target that IdP
// (network_idp_remove_model.go).
const AdminEventActionMemberReauthClear = "member.reauth_clear"

// Why a team was not let out of its gone IdP. Each leaves everything as it was.
var (
	ErrNetworkIdpGoneNoTeam   = errors.New("the network is no team")
	ErrNetworkIdpGoneDomain   = errors.New("the team has no such verified domain")
	ErrNetworkIdpGoneOwner    = errors.New("the member named is not an Owner of the team")
	ErrNetworkIdpGoneNoProof  = errors.New("no value stands for this domain: none was made, or it ran out or was used")
	ErrNetworkIdpGoneNotFound = errors.New("the domain's TXT records do not hold the value, or could not be looked up")
)

// Tunables of the way out.
type NetworkIdpGoneSettings struct {
	// How long a value stands once it is made: 48 h, the longest a Redis key of
	// this design lives (§19.7), and time for a DNS change.
	ProofTtl time.Duration
}

// The defaults, the only place one is set.
func DefaultNetworkIdpGoneSettings() *NetworkIdpGoneSettings {
	return &NetworkIdpGoneSettings{
		ProofTtl: 48 * time.Hour,
	}
}

// Which team, and by which of its domains it proves itself.
type NetworkIdpGoneArgs struct {
	NetworkId server.Id
	Domain    string
	// an Owner past its deadline to free too while another Owner stands; nil for
	// none
	OwnerMemberId *server.Id
}

// The TXT record that proves a team asks.
type NetworkIdpGoneProof struct {
	TxtName    string
	TxtValue   string
	ExpireTime time.Time
}

// What an end changes, or changed.
type NetworkIdpGoneChange struct {
	// the team's rule to sign in only through its IdP ends
	EndsSsoRequired bool
	// the Owners whose reauth_deadline is cleared, in member_id order
	FreedMemberIds []server.Id
	// the Owners past their deadline who stay out, since another Owner stands
	KeptMemberIds []server.Id
}

// Whether there is anything to change.
func (self *NetworkIdpGoneChange) Changes() bool {
	return self.EndsSsoRequired || 0 < len(self.FreedMemberIds)
}

// The way out over the env's stores, with the domains' resolver, lookup bound
// and clock.
type NetworkIdpGone struct {
	settings *NetworkIdpGoneSettings
	domains  *networkDomains
}

// The way out by settings, over the process's own stores and resolver.
func NewNetworkIdpGone(settings *NetworkIdpGoneSettings) *NetworkIdpGone {
	return &NetworkIdpGone{settings: settings, domains: newNetworkDomains()}
}

// Checks the args against what the env holds and answers what an end would
// change now. It writes nothing.
func (self *NetworkIdpGone) Preview(ctx context.Context, args *NetworkIdpGoneArgs) (change *NetworkIdpGoneChange, returnErr error) {
	domain, err := self.domain(args)
	if err != nil {
		return nil, err
	}
	server.Db(ctx, func(conn server.PgConn) {
		change, returnErr = networkIdpGoneChangeWithQuery(ctx, conn, args, domain, self.domains.now(), false)
	})
	return
}

// The value the team publishes: the one that stands, or a new one.
func (self *NetworkIdpGone) IssueProof(ctx context.Context, args *NetworkIdpGoneArgs) (*NetworkIdpGoneProof, error) {
	if _, err := self.Preview(ctx, args); err != nil {
		return nil, err
	}
	domain, err := self.domain(args)
	if err != nil {
		return nil, err
	}
	value, err := newNetworkDomainChallenge()
	if err != nil {
		return nil, err
	}
	if self.settings.ProofTtl <= 0 {
		// Redis would keep it for good
		return nil, errors.New("a proof needs a positive ttl")
	}
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.SetNX(ctx, networkIdpGoneProofKey(args.NetworkId, domain), value, self.settings.ProofTtl).Err())
	})
	return self.standingProof(ctx, args.NetworkId, domain)
}

// Looks the standing value up in the domain's TXT records, and changes nothing.
func (self *NetworkIdpGone) CheckProof(ctx context.Context, args *NetworkIdpGoneArgs) error {
	domain, err := self.domain(args)
	if err != nil {
		return err
	}
	proof, err := self.standingProof(ctx, args.NetworkId, domain)
	if err != nil {
		return err
	}
	if !self.domains.lookup(ctx, &NetworkDomain{Domain: domain, Challenge: proof.TxtValue}) {
		return ErrNetworkIdpGoneNotFound
	}
	return nil
}

// Lets the team out once its domain's TXT records hold the standing value, and
// uses the value up. With nothing to change it answers so and asks for no proof.
// A change with an error was made, and its value could not be taken back.
func (self *NetworkIdpGone) End(ctx context.Context, args *NetworkIdpGoneArgs) (change *NetworkIdpGoneChange, returnErr error) {
	change, err := self.Preview(ctx, args)
	if err != nil || !change.Changes() {
		return change, err
	}
	domain, err := self.domain(args)
	if err != nil {
		return nil, err
	}
	// the lookup, holding no connection
	if err := self.CheckProof(ctx, args); err != nil {
		return nil, err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		// a removal or a drop of the domain meanwhile is seen, in their lock order
		lockNetworkDomainInTx(ctx, tx, domain)
		now := self.domains.now()
		change, returnErr = networkIdpGoneChangeWithQuery(ctx, tx, args, domain, now, true)
		if returnErr != nil {
			return
		}
		clearNetworkMembersReauthInTx(ctx, tx, change.FreedMemberIds)
		for _, memberId := range change.FreedMemberIds {
			AddAdminEventInTx(ctx, tx, &AdminEvent{
				NetworkId:  args.NetworkId,
				ActorKind:  AdminEventActorSystem,
				Action:     AdminEventActionMemberReauthClear,
				TargetKind: AdminEventTargetMember,
				TargetId:   &memberId,
				Result:     AdminEventResultOk,
			})
		}
		switch {
		case change.EndsSsoRequired:
			endNetworkSsoRuleInTx(ctx, tx, args.NetworkId, now)
		case 0 < len(change.FreedMemberIds):
			oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, args.NetworkId, &SecurityNetworkAuthorityChange{
				ChangeTime: now,
				Action:     SecurityNetworkAuthorityOwnerReauth,
				Via:        securityNoticeVia(ctx),
			})
		}
	}, server.TxReadCommitted)
	if returnErr != nil {
		return nil, returnErr
	}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, networkIdpGoneProofKey(args.NetworkId, domain)).Err())
		})
	}, func(err error) {
		returnErr = fmt.Errorf("the change was made, and its value stays good for up to %s: %w", self.settings.ProofTtl, err)
	})
	return
}

// The args' domain as network_domain holds it.
func (self *NetworkIdpGone) domain(args *NetworkIdpGoneArgs) (string, error) {
	if !server.SidecarMg6Linked() {
		return "", errors.New("the team tables (MG6) are not linked in this binary")
	}
	return normalizeNetworkDomain(args.Domain, self.domains.settings)
}

// The value that stands for the network and domain, ErrNetworkIdpGoneNoProof for
// none.
func (self *NetworkIdpGone) standingProof(ctx context.Context, networkId server.Id, domain string) (proof *NetworkIdpGoneProof, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		proof, returnErr = nil, nil
		key := networkIdpGoneProofKey(networkId, domain)
		value, err := r.Get(ctx, key).Result()
		if errors.Is(err, server.RedisNil) {
			returnErr = ErrNetworkIdpGoneNoProof
			return
		}
		server.Raise(err)
		ttl, err := r.PTTL(ctx, key).Result()
		server.Raise(err)
		if ttl <= 0 {
			// it ran out between the two reads
			returnErr = ErrNetworkIdpGoneNoProof
			return
		}
		proof = &NetworkIdpGoneProof{
			TxtName:    NetworkDomainChallengeName(domain),
			TxtValue:   value,
			ExpireTime: self.domains.now().Add(ttl),
		}
	})
	return
}

// The Redis key a value waits under. It is of the {sso_} family (§19.7), and no
// sign-in flow's, whose state holds no dot (validNetworkSsoFlowState).
func networkIdpGoneProofKey(networkId server.Id, domain string) string {
	return "{sso_gone_" + networkId.String() + "_" + domain + "}"
}

// Checks the args and reads what an end changes at now; with hold, the rows it
// reads stay as they are to the transaction's end.
func networkIdpGoneChangeWithQuery(
	ctx context.Context,
	query server.PgCanQuery,
	args *NetworkIdpGoneArgs,
	domain string,
	now time.Time,
	hold bool,
) (*NetworkIdpGoneChange, error) {
	forUpdate := ""
	if hold {
		forUpdate = " FOR UPDATE"
	}
	networkDomain := getNetworkDomainWithQuery(ctx, query, args.NetworkId, domain, hold)
	team := false
	change := &NetworkIdpGoneChange{}
	result, err := query.Query(ctx, `SELECT sso_required FROM network_team WHERE network_id = $1`+forUpdate, args.NetworkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			team = true
			server.Raise(result.Scan(&change.EndsSsoRequired))
		}
	})
	if !team {
		return nil, ErrNetworkIdpGoneNoTeam
	}
	if networkDomain == nil || networkDomain.VerifyTime == nil {
		return nil, ErrNetworkIdpGoneDomain
	}
	owners := networkOwnersOfReauthWithQuery(ctx, query, args.NetworkId, now, hold)
	change.FreedMemberIds, change.KeptMemberIds = owners.freed(), owners.kept()
	if args.OwnerMemberId != nil {
		memberId := *args.OwnerMemberId
		if !slices.Contains(owners.unbounded, memberId) && !slices.Contains(owners.standing, memberId) && !slices.Contains(owners.lapsed, memberId) {
			return nil, ErrNetworkIdpGoneOwner
		}
		if index := slices.Index(change.KeptMemberIds, memberId); 0 <= index {
			change.KeptMemberIds = slices.Delete(change.KeptMemberIds, index, index+1)
			change.FreedMemberIds = append(change.FreedMemberIds, memberId)
			slices.SortFunc(change.FreedMemberIds, server.Id.Cmp)
		}
	}
	return change, nil
}

//go:build sidecar_pending

package model

// §7.6's way out for a team whose IdP is gone for good: what proves the team, what an end changes and writes, and
// whom it leaves out.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The way out over the domain tests' clock and resolver.
func newTestNetworkIdpGone(domains *testDomains) *NetworkIdpGone {
	return &NetworkIdpGone{settings: DefaultNetworkIdpGoneSettings(), domains: domains.networkDomains}
}

// Sets the user's deadline in the team, nil for none.
func testIdpGoneDeadline(ctx context.Context, networkId server.Id, userId server.Id, deadline *time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $3 WHERE network_id = $1 AND user_id = $2`, networkId, userId, deadline))
	})
}

// What the team's authority notices say, oldest first: each of its two Owners and Admins is told, and reads the same.
func testIdpGoneNotices(t testing.TB, ctx context.Context, networkId server.Id) []string {
	t.Helper()
	recipientActions := map[string][]string{}
	for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
		for _, change := range notice.changes(t) {
			action, _ := change["action"].(string)
			if action != SecurityNetworkAuthorityDomain && action != SecurityNetworkAuthorityDomainVerified {
				recipientActions[notice.userAuth] = append(recipientActions[notice.userAuth], action)
			}
		}
	}
	noticed := []string{}
	for _, actions := range recipientActions {
		if len(noticed) != 0 && !slices.Equal(noticed, actions) || len(recipientActions) != 2 {
			t.Fatalf("the Owners and Admins read %v", recipientActions)
		}
		noticed = actions
	}
	return noticed
}

// Only a fresh value in the domain's TXT records lets the team out: with none made, the standing challenge alone, another
// value, one that has run out or a failed lookup, the rule and the deadline stand and nothing is written. The value
// found, the Owner signs in with its password again in the role it had; the rule's end, the deadline cleared and one
// notice are recorded; an Admin's deadline is as it was. A second run asks for no record and writes nothing, and the
// value used is good for no other end.
func TestNetworkIdpGoneTakesTheFreshValueAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		const domain = "team.example"
		network := newTestConvertNetwork(t, ctx, "convert-idp-gone")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		networkId := network.networkId
		domains := newTestDomains()
		domains.clock = server.NowUtc().Truncate(time.Microsecond)
		past := domains.clock.Add(-time.Hour)
		testSsoRequiredIdp(ctx, networkId)
		testSsoRequiredDomain(ctx, networkId, domain, domains.clock.Add(-30*24*time.Hour))
		admin := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false).ByJwt.UserId
		for _, userId := range []server.Id{network.userId, admin} {
			testIdpGoneDeadline(ctx, networkId, userId, &past)
		}
		requireRule := func(required bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = $2 WHERE network_id = $1`, networkId, required))
			})
		}
		requireRule(true)
		owner := GetNetworkMemberOfUser(ctx, networkId, network.userId)
		eventCount := len(GetNetworkAdminEvents(ctx, networkId, 0, 0))
		signsIn := func() bool {
			result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
			return err == nil && result.Network != nil && result.Network.ByJwt != nil
		}

		gone := newTestNetworkIdpGone(domains)
		args := &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "Team.Example."}
		refuses := func(when string, want error) {
			t.Helper()
			if err := gone.CheckProof(ctx, args); !errors.Is(err, want) {
				t.Fatalf("%s: the check answers %v, want %v", when, err, want)
			}
			if change, err := gone.End(ctx, args); change != nil || !errors.Is(err, want) {
				t.Fatalf("%s: %+v %v, want %v", when, change, err, want)
			}
			if !testSsoRequiredColumn(ctx, networkId) || signsIn() || GetNetworkMemberOfUser(ctx, networkId, network.userId).ReauthDeadline == nil {
				t.Fatalf("%s: the team was let out", when)
			}
			if events := GetNetworkAdminEvents(ctx, networkId, 0, 0); len(events) != eventCount {
				t.Fatalf("%s: %+v", when, events[eventCount:])
			}
			connect.AssertEqual(t, testIdpGoneNotices(t, ctx, networkId), []string{})
		}
		name := NetworkDomainChallengeName(domain)
		standing := GetNetworkDomain(ctx, networkId, domain).Challenge
		domains.resolver.set(name, standing)
		refuses("no value made", ErrNetworkIdpGoneNoProof)

		old, err := gone.IssueProof(ctx, args)
		if err != nil || old.TxtName != name || len(old.TxtValue) != 43 || old.TxtValue == standing ||
			!old.ExpireTime.After(domains.clock) || domains.clock.Add(48*time.Hour).Before(old.ExpireTime) {
			t.Fatalf("the value: %+v %v", old, err)
		}
		if again, err := gone.IssueProof(ctx, args); err != nil || again.TxtValue != old.TxtValue {
			t.Fatalf("asked again: %+v %v", again, err)
		}
		refuses("the standing challenge alone", ErrNetworkIdpGoneNotFound)
		domains.resolver.set(name, standing, "another value")
		refuses("another value", ErrNetworkIdpGoneNotFound)

		// its time over, as Redis ends it
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, networkIdpGoneProofKey(networkId, domain)).Err())
		})
		domains.resolver.set(name, standing, old.TxtValue)
		refuses("a value that ran out", ErrNetworkIdpGoneNoProof)
		proof, err := gone.IssueProof(ctx, args)
		if err != nil || proof.TxtValue == old.TxtValue {
			t.Fatalf("a new value: %+v %v", proof, err)
		}
		refuses("the old value", ErrNetworkIdpGoneNotFound)
		domains.resolver.set(name, standing, proof.TxtValue)
		domains.resolver.fail(errors.New("synthetic lookup failure"))
		refuses("a failed lookup", ErrNetworkIdpGoneNotFound)
		domains.resolver.fail(nil)

		preview, err := gone.Preview(ctx, args)
		if err != nil || !preview.EndsSsoRequired || len(preview.FreedMemberIds) != 1 || !testSsoRequiredColumn(ctx, networkId) {
			t.Fatalf("the preview: %+v %v", preview, err)
		}
		change, err := gone.End(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, change, preview)
		connect.AssertEqual(t, change.FreedMemberIds, []server.Id{owner.MemberId})
		connect.AssertEqual(t, change.KeptMemberIds, []server.Id{})
		if testSsoRequiredColumn(ctx, networkId) || !signsIn() {
			t.Fatal("the Owner has no way in to its own account")
		}
		freed := *owner
		freed.ReauthDeadline = nil
		connect.AssertEqual(t, *GetNetworkMemberOfUser(ctx, networkId, network.userId), freed)
		if held := GetNetworkMemberOfUser(ctx, networkId, admin); held.ReauthDeadline == nil || held.Role != NetworkMemberRoleAdmin {
			t.Fatalf("the Admin: %+v", held)
		}
		events := GetNetworkAdminEvents(ctx, networkId, 0, 0)[eventCount:]
		if len(events) != 2 || events[0].Action != AdminEventActionMemberReauthClear || events[0].TargetId == nil || *events[0].TargetId != owner.MemberId ||
			events[1].Action != AdminEventActionSsoRequiredOff || events[0].ActorKind != AdminEventActorSystem || events[1].ActorKind != AdminEventActorSystem {
			t.Fatalf("the events: %+v", events)
		}
		connect.AssertEqual(t, testIdpGoneNotices(t, ctx, networkId), []string{SecurityNetworkAuthoritySsoNotRequired})

		// the second run
		lookupCount := domains.resolver.lookupCount()
		if again, err := gone.End(ctx, args); err != nil || again.Changes() || domains.resolver.lookupCount() != lookupCount {
			t.Fatalf("a second run: %+v %v", again, err)
		}
		if after := GetNetworkAdminEvents(ctx, networkId, 0, 0); len(after) != eventCount+2 {
			t.Fatalf("a second run wrote %+v", after[eventCount+2:])
		}
		connect.AssertEqual(t, testIdpGoneNotices(t, ctx, networkId), []string{SecurityNetworkAuthoritySsoNotRequired})

		// the value was used, though its record is still published
		requireRule(true)
		if change, err := gone.End(ctx, args); change != nil || !errors.Is(err, ErrNetworkIdpGoneNoProof) || !testSsoRequiredColumn(ctx, networkId) {
			t.Fatalf("the used value: %+v %v", change, err)
		}
	})
}

// A team proves itself by a verified domain of its own: another team's, one it never verified and one nobody holds are
// refused, as are a network that is no team and an Owner of another team; none makes a value or changes either team.
func TestNetworkIdpGoneIsForTheTeamsOwnVerifiedDomain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := newTestDomains()
		past := domains.nowTime().Add(-time.Hour)
		networkId, ownerSession, _ := newTestVerifiedDomain(t, ctx, domains, "team.example")
		otherId, otherSession, _ := newTestVerifiedDomain(t, ctx, domains, "other.example")
		if added, err := domains.add(&NetworkDomainArgs{Domain: "unproven.example"}, ownerSession); err != nil || added.Error != nil {
			t.Fatalf("add: %v %+v", err, added)
		}
		personalId, personalUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, personalId, "personal-"+personalId.String(), personalUserId)
		testIdpGoneDeadline(ctx, networkId, ownerSession.ByJwt.UserId, &past)
		testIdpGoneDeadline(ctx, otherId, otherSession.ByJwt.UserId, &past)

		gone := newTestNetworkIdpGone(domains)
		for _, refused := range []struct {
			args *NetworkIdpGoneArgs
			want error
		}{
			{args: &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "other.example"}, want: ErrNetworkIdpGoneDomain},
			{args: &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "unproven.example"}, want: ErrNetworkIdpGoneDomain},
			{args: &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "nobody.example"}, want: ErrNetworkIdpGoneDomain},
			{args: &NetworkIdpGoneArgs{NetworkId: personalId, Domain: "team.example"}, want: ErrNetworkIdpGoneNoTeam},
			{args: &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "team.example", OwnerMemberId: otherSession.ByJwt.MemberId}, want: ErrNetworkIdpGoneOwner},
		} {
			if proof, err := gone.IssueProof(ctx, refused.args); proof != nil || !errors.Is(err, refused.want) {
				t.Errorf("%+v made %+v: %v", refused.args, proof, err)
			}
			if change, err := gone.End(ctx, refused.args); change != nil || !errors.Is(err, refused.want) {
				t.Errorf("%+v changed %+v: %v", refused.args, change, err)
			}
		}

		// a value made for one team is none of another's
		proof, err := gone.IssueProof(ctx, &NetworkIdpGoneArgs{NetworkId: networkId, Domain: "team.example"})
		if err != nil {
			t.Fatal(err)
		}
		domains.resolver.set(NetworkDomainChallengeName("other.example"), proof.TxtValue)
		if change, err := gone.End(ctx, &NetworkIdpGoneArgs{NetworkId: otherId, Domain: "other.example"}); change != nil || !errors.Is(err, ErrNetworkIdpGoneNoProof) {
			t.Fatalf("the other team by this team's value: %+v %v", change, err)
		}
		for _, clientSession := range []*session.ClientSession{ownerSession, otherSession} {
			if member := GetNetworkMemberOfUser(ctx, clientSession.ByJwt.NetworkId, clientSession.ByJwt.UserId); member.ReauthDeadline == nil {
				t.Fatalf("an Owner was freed: %+v", member)
			}
		}
	})
}

// The domain tests' resolver with something that happens once, while a run waits for its first answer.
type testIdpGoneResolver struct {
	*testDomainResolver
	meanwhile func()
}

// See NetworkDomainResolver. meanwhile runs once, while the first lookup is under way.
func (self *testIdpGoneResolver) LookupTxt(ctx context.Context, name string) ([]string, error) {
	if meanwhile := self.meanwhile; meanwhile != nil {
		self.meanwhile = nil
		meanwhile()
	}
	return self.testDomainResolver.LookupTxt(ctx, name)
}

// A run holds nothing while it looks the record up, and what changed meanwhile is seen. Of two runs at once the later
// finds nothing left to change and writes nothing, though both found the record. A domain the team lost during the
// lookup lets no Owner in.
func TestNetworkIdpGoneSeesWhatChangedDuringItsLookup(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team.example"
		domains := newTestDomains()
		ahead := domains.nowTime().Add(time.Hour)
		networkId, ownerSession, _ := newTestVerifiedDomain(t, ctx, domains, domain)
		args := &NetworkIdpGoneArgs{NetworkId: networkId, Domain: domain}
		other := newTestNetworkIdpGone(domains)
		// a run with a value of its own published, and what happens during its lookup
		run := func(meanwhile func()) (*NetworkIdpGoneChange, error) {
			testIdpGoneDeadline(ctx, networkId, ownerSession.ByJwt.UserId, &ahead)
			proof, err := other.IssueProof(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			domains.resolver.set(proof.TxtName, proof.TxtValue)
			resolver := &testIdpGoneResolver{testDomainResolver: domains.resolver, meanwhile: meanwhile}
			return (&NetworkIdpGone{settings: DefaultNetworkIdpGoneSettings(), domains: &networkDomains{
				settings: domains.settings,
				now:      domains.nowTime,
				resolver: func() NetworkDomainResolver { return resolver },
			}}).End(ctx, args)
		}

		eventCount := len(GetNetworkAdminEvents(ctx, networkId, 0, 0))
		change, err := run(func() {
			if first, err := other.End(ctx, args); err != nil || !slices.Equal(first.FreedMemberIds, []server.Id{*ownerSession.ByJwt.MemberId}) {
				t.Fatalf("the first of two runs: %+v %v", first, err)
			}
		})
		if err != nil || change.Changes() {
			t.Fatalf("the later of two runs: %+v %v", change, err)
		}
		if events := GetNetworkAdminEvents(ctx, networkId, 0, 0)[eventCount:]; len(events) != 1 || events[0].Action != AdminEventActionMemberReauthClear {
			t.Fatalf("two runs at once wrote %+v", events)
		}

		change, err = run(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_domain WHERE network_id = $1 AND domain = $2`, networkId, domain))
			})
		})
		if change != nil || !errors.Is(err, ErrNetworkIdpGoneDomain) {
			t.Fatalf("a domain lost during the lookup: %+v %v", change, err)
		}
		if member := GetNetworkMemberOfUser(ctx, networkId, ownerSession.ByJwt.UserId); member.ReauthDeadline == nil {
			t.Fatalf("a domain lost during the lookup let the Owner in: %+v", member)
		}
	})
}

// A team that never required its IdP has its Owners bound by it all the same. Those who stand are freed; one past its
// deadline is named and stays out while another stands, and goes free once the operator names it, under a proof of its
// own. Each Owner freed is an event, and each run owes one notice of its own words. With no deadline there is nothing to
// change and no record is asked for.
func TestNetworkIdpGoneOfATeamWithoutTheRule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team.example"
		domains := newTestDomains()
		past, ahead := domains.nowTime().Add(-time.Hour), domains.nowTime().Add(time.Hour)
		networkId, ownerSession, _ := newTestVerifiedDomain(t, ctx, domains, domain)
		lapsedSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false)
		standing, lapsed := *ownerSession.ByJwt.MemberId, *lapsedSession.ByJwt.MemberId
		eventCount := len(GetNetworkAdminEvents(ctx, networkId, 0, 0))
		gone := newTestNetworkIdpGone(domains)
		args := &NetworkIdpGoneArgs{NetworkId: networkId, Domain: domain}

		if change, err := gone.End(ctx, args); err != nil || change.Changes() {
			t.Fatalf("a team its IdP binds nobody of: %+v %v", change, err)
		}
		connect.AssertEqual(t, testIdpGoneNotices(t, ctx, networkId), []string{})

		testIdpGoneDeadline(ctx, networkId, ownerSession.ByJwt.UserId, &ahead)
		testIdpGoneDeadline(ctx, networkId, lapsedSession.ByJwt.UserId, &past)
		for index, run := range []struct {
			owner *server.Id
			want  *NetworkIdpGoneChange
		}{
			{want: &NetworkIdpGoneChange{FreedMemberIds: []server.Id{standing}, KeptMemberIds: []server.Id{lapsed}}},
			{owner: &lapsed, want: &NetworkIdpGoneChange{FreedMemberIds: []server.Id{lapsed}, KeptMemberIds: []server.Id{}}},
		} {
			args.OwnerMemberId = run.owner
			if change, err := gone.End(ctx, args); change != nil || !errors.Is(err, ErrNetworkIdpGoneNoProof) {
				t.Fatalf("run %d with no value: %+v %v", index, change, err)
			}
			proof, err := gone.IssueProof(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			domains.resolver.set(proof.TxtName, proof.TxtValue)
			change, err := gone.End(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, change, run.want)
			events := GetNetworkAdminEvents(ctx, networkId, 0, 0)[eventCount+index:]
			if len(events) != 1 || events[0].Action != AdminEventActionMemberReauthClear || *events[0].TargetId != run.want.FreedMemberIds[0] {
				t.Fatalf("run %d's events: %+v", index, events)
			}
			if notices := testIdpGoneNotices(t, ctx, networkId); len(notices) != index+1 || notices[index] != SecurityNetworkAuthorityOwnerReauth {
				t.Fatalf("run %d's notices: %q", index, notices)
			}
			if member := GetNetworkMember(ctx, run.want.FreedMemberIds[0]); member.ReauthDeadline != nil || member.Role != NetworkMemberRoleOwner {
				t.Fatalf("run %d left %+v", index, member)
			}
		}
	})
}

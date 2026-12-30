//go:build sidecar_pending

package model

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

type testDirectoryGroups struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	idp       *NetworkIdp
	now       time.Time
}

// A team with its IdP at a domain of its own: no two teams hold one (§7.6).
func newTestDirectoryGroups(t testing.TB, domain string) *testDirectoryGroups {
	t.Helper()
	self := &testDirectoryGroups{t: t, ctx: t.Context(), now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	self.networkId, _ = newTestSignInTeam(t, self.ctx, false)
	testWriteTeamDomain(self.ctx, self.networkId, domain)
	self.idp = GetNetworkIdp(self.ctx, testSsoRequiredIdp(self.ctx, self.networkId))
	return self
}

// A member with an account of their own, linked at the team's IdP.
func (self *testDirectoryGroups) member(email string, pending bool) *NetworkMember {
	userId := server.NewId()
	Testing_CreateNetwork(self.ctx, server.NewId(), "person-"+userId.String(), userId)
	var member *NetworkMember
	server.Tx(self.ctx, func(tx server.PgTx) {
		var err error
		member, err = AddNetworkMemberInTx(self.ctx, tx, &AddNetworkMemberArgs{NetworkId: self.networkId, UserId: userId, Email: &email, Role: NetworkMemberRoleMember, Pending: pending})
		server.Raise(err)
		server.Raise(LinkIdpIdentityInTx(self.ctx, tx, self.idp.IdpId, email, member.UserId))
	})
	return member
}

// A sign-in of the linked member whose token names groups.
func (self *testDirectoryGroups) signIn(email string, groups []string) {
	self.t.Helper()
	self.now = self.now.Add(time.Hour)
	server.Tx(self.ctx, func(tx server.PgTx) {
		_, err := ResolveNetworkSsoLoginInTx(self.ctx, tx, self.idp, &NetworkOidcIdentity{Sub: email, Email: email, EmailVerified: true, Groups: groups}, nil, self.now, DefaultNetworkIdpSettings())
		server.Raise(err)
	})
}

func (self *testDirectoryGroups) read(after *server.Id, limit int) (answer *GetSidecarDirectoryGroupsResult) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		answer = readSidecarDirectoryGroupsInTx(self.ctx, tx, self.networkId, after, limit)
	})
	return
}

func (self *testDirectoryGroups) group(name string) *SidecarDirectoryGroup {
	for _, group := range self.read(nil, 200).Groups {
		if group.Name == name {
			return group
		}
	}
	return nil
}

func (self *testDirectoryGroups) expect(name string, in []string, left []string) {
	self.t.Helper()
	group := self.group(name)
	if group == nil {
		self.t.Fatalf("no group %q", name)
	}
	gotIn, gotLeft := []string{}, []string{}
	for _, person := range group.People {
		if person.In {
			gotIn = append(gotIn, person.Email)
		} else {
			gotLeft = append(gotLeft, person.Email)
		}
	}
	slices.Sort(gotIn)
	slices.Sort(gotLeft)
	if !slices.Equal(gotIn, in) || !slices.Equal(gotLeft, left) {
		self.t.Fatalf("%q has %v, left by %v", name, gotIn, gotLeft)
	}
}

func (self *testDirectoryGroups) syncOn(on bool) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_team SET scim_token_sha256 = CASE WHEN $2 THEN decode(repeat('ab', 32), 'hex') END WHERE network_id = $1`, self.networkId, on))
	})
}

// A sign-in says the groups of its own person: who is in one, who left one, and nothing where the token doesn't tell.
func TestDirectoryGroupsOfSignIns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDirectoryGroups(t, "team.example")
		self.member("ana@team.example", false)
		self.member("ben@team.example", false)
		self.member("wait@team.example", true)

		self.signIn("ana@team.example", nil)
		connect.AssertEqual(t, len(self.read(nil, 200).Groups), 0)

		self.signIn("ana@team.example", []string{"design", "ops"})
		self.signIn("ben@team.example", []string{"ops"})
		self.signIn("wait@team.example", []string{"ops"})
		self.expect("design", []string{"ana@team.example"}, []string{})
		self.expect("ops", []string{"ana@team.example", "ben@team.example"}, []string{})
		// somebody who waits to be let in is no member
		connect.AssertEqual(t, self.group("ops").OutsideCount, int64(1))
		groupId, since := self.group("ops").GroupId, self.group("ops").People[0].SinceMillis

		// the same again changes no time, and a token that doesn't tell changes nothing
		self.signIn("ana@team.example", []string{"design", "ops"})
		self.signIn("ana@team.example", nil)
		connect.AssertEqual(t, self.group("ops").People[0].SinceMillis, since)

		self.signIn("ana@team.example", []string{"design"})
		self.expect("ops", []string{"ben@team.example"}, []string{"ana@team.example"})
		self.signIn("ben@team.example", []string{})
		self.expect("ops", []string{}, []string{"ana@team.example", "ben@team.example"})
		self.signIn("ana@team.example", []string{"ops"})
		self.expect("ops", []string{"ana@team.example"}, []string{"ben@team.example"})
		connect.AssertEqual(t, self.group("ops").GroupId, groupId)

		// another team reads none of them
		other := newTestDirectoryGroups(t, "other-team.example")
		connect.AssertEqual(t, len(other.read(nil, 200).Groups), 0)

		// a page at a time, in order
		page := self.read(nil, 1)
		connect.AssertEqual(t, len(page.Groups), 1)
		connect.AssertEqual(t, page.More, true)
		last := self.read(&page.Groups[0].GroupId, 1)
		connect.AssertEqual(t, len(last.Groups), 1)
		connect.AssertEqual(t, last.More, false)
		connect.AssertEqual(t, page.Groups[0].GroupId.Cmp(last.Groups[0].GroupId) < 0, true)
		connect.AssertEqual(t, last.Domain, "team.example")

		// the provider goes, and its groups with it
		server.Tx(self.ctx, func(tx server.PgTx) {
			removeNetworkDirectoryGroupsOfIdpInTx(self.ctx, tx, self.networkId, self.idp.IdpId)
		})
		connect.AssertEqual(t, len(self.read(nil, 200).Groups), 0)
	})
}

// The directory sync takes over the group that sign-ins told of, sign-ins say nothing of it from then on, and a sync that
// is off answers none.
func TestDirectoryGroupsOfTheSync(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDirectoryGroups(t, "team.example")
		ana := self.member("ana@team.example", false)
		self.signIn("ana@team.example", []string{"0a1b", "ops"})
		byExternalId, byName := self.group("0a1b").GroupId, self.group("ops").GroupId

		add := func(externalId string, name string) (groupId server.Id, err error) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				groupId, err = AddSyncedNetworkDirectoryGroupInTx(self.ctx, tx, self.networkId, externalId, name, self.now)
			})
			return
		}
		people := func(groupId server.Id, add []server.Id, remove []server.Id, whole bool) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				ChangeNetworkDirectoryGroupPeopleInTx(self.ctx, tx, self.networkId, groupId, add, remove, whole, self.now)
			})
		}
		self.syncOn(true)
		design, err := add("0a1b", "Design")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, design, byExternalId)
		ops, err := add("", "ops")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ops, byName)
		// the claim's value is no id that the provider's sync gave the group
		server.Tx(self.ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, GetSyncedNetworkDirectoryGroupsInTx(self.ctx, tx, self.networkId, &ops)[0].ExternalId, "")
			connect.AssertEqual(t, GetSyncedNetworkDirectoryGroupsInTx(self.ctx, tx, self.networkId, &design)[0].ExternalId, "0a1b")
		})
		for _, again := range [][2]string{{"0a1b", "Other"}, {"9f9f", "ops"}, {"", "Design"}} {
			_, err := add(again[0], again[1])
			connect.AssertEqual(t, err, ErrNetworkDirectoryGroupExists)
		}
		// two groups of one name are two where the provider has an id for each
		second, err := add("77aa", "Design")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, second != design, true)

		// somebody whom the provider created before they are a member is outside, and is the member once they are one
		var created *NetworkScimChange
		server.Tx(self.ctx, func(tx server.PgTx) {
			var err error
			created, err = AddNetworkScimChangeInTx(self.ctx, tx, self.networkId, nil, NetworkScimChangeKindUserCreate, &NetworkScimUserCreateDetail{UserName: "Cleo@team.example"}, server.NowUtc())
			server.Raise(err)
		})
		people(design, []server.Id{ana.MemberId, created.ChangeId}, []server.Id{}, true)
		connect.AssertEqual(t, self.read(nil, 200).SyncOn, true)
		group := func() *SidecarDirectoryGroup {
			groups := self.read(nil, 200).Groups
			return groups[slices.IndexFunc(groups, func(group *SidecarDirectoryGroup) bool { return group.GroupId == design })]
		}
		connect.AssertEqual(t, len(group().People), 1)
		connect.AssertEqual(t, group().OutsideCount, int64(1))
		self.member("cleo@team.example", false)
		connect.AssertEqual(t, len(group().People), 2)
		connect.AssertEqual(t, group().OutsideCount, int64(0))

		// a sign-in that names neither changes neither, and starts none
		self.signIn("ana@team.example", []string{"new"})
		connect.AssertEqual(t, self.group("new") == nil, true)
		connect.AssertEqual(t, group().People[slices.IndexFunc(group().People, func(person *SidecarDirectoryGroupPerson) bool { return person.MemberId == ana.MemberId })].In, true)

		people(design, []server.Id{}, []server.Id{ana.MemberId}, false)
		connect.AssertEqual(t, group().People[slices.IndexFunc(group().People, func(person *SidecarDirectoryGroupPerson) bool { return person.MemberId == ana.MemberId })].In, false)
		people(design, []server.Id{ana.MemberId}, []server.Id{}, true)
		connect.AssertEqual(t, len(group().People), 2)
		connect.AssertEqual(t, group().People[slices.IndexFunc(group().People, func(person *SidecarDirectoryGroupPerson) bool { return person.MemberId != ana.MemberId })].In, false)

		self.syncOn(false)
		connect.AssertEqual(t, len(self.read(nil, 200).Groups), 0)
		self.syncOn(true)
		connect.AssertEqual(t, len(self.read(nil, 200).Groups), 3)

		// another team changes and removes none of them
		server.Tx(self.ctx, func(tx server.PgTx) {
			name := "taken"
			connect.AssertEqual(t, SetSyncedNetworkDirectoryGroupInTx(self.ctx, tx, server.NewId(), design, nil, &name, self.now), false)
			connect.AssertEqual(t, RemoveSyncedNetworkDirectoryGroupInTx(self.ctx, tx, server.NewId(), design), false)
			connect.AssertEqual(t, RemoveSyncedNetworkDirectoryGroupInTx(self.ctx, tx, self.networkId, design), true)
		})
		connect.AssertEqual(t, len(self.read(nil, 200).Groups), 2)
	})
}

// The team goes, and nothing of its groups stays.
func TestDirectoryGroupsGoWithTheTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDirectoryGroups(t, "team.example")
		self.member("ana@team.example", false)
		self.signIn("ana@team.example", []string{"ops"})
		server.Tx(self.ctx, func(tx server.PgTx) {
			removeNetworkTeamInTx(self.ctx, tx, self.networkId)
		})
		server.Db(self.ctx, func(conn server.PgConn) {
			for _, table := range []string{"network_directory_group", "network_directory_group_member"} {
				count := 0
				server.Raise(conn.QueryRow(self.ctx, `SELECT COUNT(*) FROM `+table+` WHERE network_id = $1`, self.networkId).Scan(&count))
				connect.AssertEqual(t, count, 0)
			}
		})
	})
}

func TestNetworkOidcGroupsOfClaim(t *testing.T) {
	settings := DefaultNetworkDirectoryGroupSettings()
	connect.AssertEqual(t, NetworkOidcGroupsOfClaim([]string{" ops ", "", "design", "ops"}), []string{"design", "ops"})
	connect.AssertEqual(t, NetworkOidcGroupsOfClaim(nil), []string{})
	for _, claimed := range [][]string{{"ops", strings.Repeat("a", settings.NameMaxLength+1)}, {"a\x00b"}, {"\xff"}} {
		if NetworkOidcGroupsOfClaim(claimed) != nil {
			t.Fatalf("%q was read", claimed)
		}
	}
	many := []string{}
	for i := range settings.SignInMaxGroupCount + 1 {
		many = append(many, server.NewId().String()+string(rune('a'+i%26)))
	}
	if NetworkOidcGroupsOfClaim(many) != nil {
		t.Fatal("more groups than are kept were read as all of them")
	}
}

//go:build sidecar_pending

package model

// Whom of a team its IdP means by a person it provisioned (§7.6, network_scim_model.go), over a transaction with no database
// behind it: a person is no single address, so one who joined by an invitation to an address of theirs that the IdP doesn't
// list is found by the one it does, where they sign in with it or the IdP vouches for it. What the IdP's active=false then
// ends is scim's to show, on a database (scim_join_test.go).

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Rows held in memory, each value of the type its column is scanned into, nil for a null.
type scimPersonRows struct {
	pgx.Rows
	rows [][]any
	row  []any
}

func (self *scimPersonRows) Next() bool {
	if len(self.rows) == 0 {
		return false
	}
	self.row, self.rows = self.rows[0], self.rows[1:]
	return true
}

func (self *scimPersonRows) Scan(dest ...any) error {
	for i, value := range self.row {
		switch target := dest[i].(type) {
		case *server.Id:
			*target = value.(server.Id)
		case *string:
			*target = value.(string)
		case **string:
			email := value.(string)
			*target = &email
		}
	}
	return nil
}

func (self *scimPersonRows) Close() {}

func (self *scimPersonRows) Err() error { return nil }

// A team and its IdP's directory in memory, which answers the statements that tie the two by their text. A statement it
// doesn't know fails the test.
type scimPersonTx struct {
	pgx.Tx
	t         testing.TB
	networkId server.Id
	// each account's verified sign-in addresses
	userIdSignInEmails map[server.Id][]string
	// the ids the IdP was answered, by the address it provisioned: those the queue holds, and those that invitations keep
	queuedEmailScimUserIds  map[string]server.Id
	invitedEmailScimUserIds map[string]server.Id
	members                 []*NetworkMember
	// the ids of the IdP that memberships keep beside their own
	keptMemberIdScimUserIds map[server.Id]server.Id
	// the account that the IdP's identity is linked to
	idpUserId server.Id
}

func (self *scimPersonTx) memberRows(is func(member *NetworkMember) bool) (rows [][]any) {
	for _, member := range self.members {
		if is(member) {
			rows = append(rows, []any{member.MemberId, member.NetworkId, member.UserId, *member.Email, string(member.Role), nil, nil, nil, nil})
		}
	}
	return
}

func (self *scimPersonTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows := [][]any{}
	holds := func(parts ...string) bool {
		return !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(sql, part) })
	}
	switch {
	case holds("FROM network_scim_change", "detail->>'user_name'"):
		if scimUserId, ok := self.queuedEmailScimUserIds[args[3].(string)]; ok {
			rows = append(rows, []any{scimUserId})
		}
	case holds("SELECT scim_user_id", "FROM network_invite"):
		if scimUserId, ok := self.invitedEmailScimUserIds[args[1].(string)]; ok {
			rows = append(rows, []any{scimUserId})
		}
	case holds("SELECT lower(user_auth) AS email"):
		for _, email := range self.userIdSignInEmails[args[0].(server.Id)] {
			rows = append(rows, []any{email})
		}
	case holds("SELECT user_id", "WHERE user_auth = lower($1)"):
		for userId, emails := range self.userIdSignInEmails {
			if slices.Contains(emails, args[0].(string)) {
				rows = append(rows, []any{userId})
			}
		}
	case holds("FROM network_member", "lower(email) = lower($2)"):
		rows = self.memberRows(func(member *NetworkMember) bool { return *member.Email == args[1].(string) })
	case holds("FROM network_member", "scim_user_id = $2"):
		rows = self.memberRows(func(member *NetworkMember) bool {
			return self.keptMemberIdScimUserIds[member.MemberId] == args[1].(server.Id)
		})
	case holds("FROM network_member", "user_id = $2"):
		rows = self.memberRows(func(member *NetworkMember) bool { return member.UserId == args[1].(server.Id) })
	case holds("FROM network_idp_identity"):
		rows = append(rows, []any{self.idpUserId})
	case holds("FROM network_idp"), holds("FROM network n, network_user u"):
		rows = append(rows, []any{})
	default:
		self.t.Fatalf("a query this directory doesn't know: %s", sql)
	}
	return &scimPersonRows{rows: rows}, nil
}

func (self *scimPersonTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	forget := func(emailScimUserIds map[string]server.Id, scimUserId server.Id) {
		for email, id := range emailScimUserIds {
			if id == scimUserId {
				delete(emailScimUserIds, email)
			}
		}
	}
	switch {
	case strings.Contains(sql, "DELETE FROM network_scim_change"):
		forget(self.queuedEmailScimUserIds, args[1].(server.Id))
	case strings.Contains(sql, "UPDATE network_invite SET scim_user_id = NULL"):
		forget(self.invitedEmailScimUserIds, args[1].(server.Id))
	case strings.Contains(sql, "UPDATE network_invite SET scim_user_id = $2"):
	case strings.Contains(sql, "UPDATE network_member SET scim_user_id = $3"):
		for _, member := range self.members {
			if member.MemberId == args[1].(server.Id) || member.UserId == args[1].(server.Id) {
				self.keptMemberIdScimUserIds[member.MemberId] = args[2].(server.Id)
			}
		}
	case strings.Contains(sql, "UPDATE network_member SET reauth_deadline"):
	default:
		self.t.Fatalf("a statement this directory doesn't know: %s", sql)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func newScimPersonTx(t testing.TB) *scimPersonTx {
	return &scimPersonTx{
		t: t, networkId: server.NewId(), userIdSignInEmails: map[server.Id][]string{},
		queuedEmailScimUserIds: map[string]server.Id{}, invitedEmailScimUserIds: map[string]server.Id{},
		keptMemberIdScimUserIds: map[server.Id]server.Id{},
	}
}

// Somebody who signs in with emails and joined the team as the first of them.
func (self *scimPersonTx) addMember(emails ...string) *NetworkMember {
	member := &NetworkMember{MemberId: server.NewId(), NetworkId: self.networkId, UserId: server.NewId(), Email: &emails[0], Role: NetworkMemberRoleMember}
	self.userIdSignInEmails[member.UserId] = emails
	self.members = append(self.members, member)
	return member
}

// A join by an invitation to a person's own address takes the id that the IdP was answered for their work address, whether
// the queue holds the provisioning or an invitation to the work address keeps it, and takes it once. The address of the
// join itself goes first. Somebody who doesn't sign in with the work address is another person.
func TestAJoinByAnotherAddressTakesTheIdOfThePersonTheIdpProvisioned(t *testing.T) {
	const own, work = "dee@own.example", "dee@work.example"
	for _, late := range []bool{false, true} {
		self := newScimPersonTx(t)
		scimUserId, userId, strangerUserId := server.NewId(), server.NewId(), server.NewId()
		self.userIdSignInEmails[userId] = []string{own, work}
		self.userIdSignInEmails[strangerUserId] = []string{"stranger@own.example"}
		provisioned := self.queuedEmailScimUserIds
		if late {
			provisioned = self.invitedEmailScimUserIds
		}
		provisioned[work] = scimUserId
		ctx, now := context.Background(), time.Unix(1_800_000_000, 0)

		if taken := takeNetworkScimUserIdInTx(ctx, self, self.networkId, strangerUserId, "stranger@own.example", now); taken != nil {
			t.Fatalf("late %t: a stranger's join took the id of a person the IdP provisioned", late)
		}
		taken := takeNetworkScimUserIdInTx(ctx, self, self.networkId, userId, own, now)
		if taken == nil || *taken != scimUserId {
			t.Fatalf("late %t: the join by another address took %v, not the id the IdP holds, %s: its active=false finds nobody", late, taken, scimUserId)
		}
		if again := takeNetworkScimUserIdInTx(ctx, self, self.networkId, userId, own, now); again != nil {
			t.Fatalf("late %t: the id was taken twice", late)
		}

		ownScimUserId := server.NewId()
		provisioned[work], provisioned[own] = server.NewId(), ownScimUserId
		if taken := takeNetworkScimUserIdInTx(ctx, self, self.networkId, userId, own, now); taken == nil || *taken != ownScimUserId {
			t.Fatalf("late %t: the join took %v, not the id of the address it was invited by", late, taken)
		}
	}
}

// The members who are the person of a provisioning: one who joined as an address of it, one who signs in with one and joined
// as another, and one who keeps its id; each once, and nobody else. A member who signs in with an address of a provisioning
// keeps its id from then on, which outlives the queue.
func TestAMemberByAnotherAddressIsThePersonTheIdpProvisioned(t *testing.T) {
	const work, workToo = "dee@work.example", "d.doe@work.example"
	self := newScimPersonTx(t)
	scimUserId := server.NewId()
	joinedAsIt := self.addMember(workToo)
	signsInWithIt := self.addMember("dee@own.example", work)
	bystander := self.addMember("bystander@own.example", "bystander@work.example")
	ctx := context.Background()
	memberIds := func(emails ...string) (memberIds []server.Id) {
		for _, member := range GetNetworkMembersOfScimPersonInTx(ctx, self, self.networkId, scimUserId, emails) {
			memberIds = append(memberIds, member.MemberId)
		}
		return
	}
	connect.AssertEqual(t, memberIds(work, workToo), []server.Id{joinedAsIt.MemberId, signsInWithIt.MemberId})

	RememberNetworkScimUserInTx(ctx, self, self.networkId, scimUserId, []string{work})
	connect.AssertEqual(t, self.keptMemberIdScimUserIds, map[server.Id]server.Id{signsInWithIt.MemberId: scimUserId})
	connect.AssertEqual(t, memberIds(), []server.Id{signsInWithIt.MemberId})
	connect.AssertEqual(t, memberIds(work), []server.Id{signsInWithIt.MemberId})
	connect.AssertEqual(t, slices.Contains(memberIds(work, workToo), bystander.MemberId), false)
}

// A member who joined by an address of their own and signs in through the team's IdP, which vouches for the work address it
// provisioned, keeps the id it was answered: it says itself who they are. An address it doesn't vouch for says nothing.
func TestASignInThroughTheIdpTiesAMemberToThePersonItProvisioned(t *testing.T) {
	const work = "dee@work.example"
	for _, emailVerified := range []bool{false, true} {
		self := newScimPersonTx(t)
		scimUserId := server.NewId()
		self.queuedEmailScimUserIds[work] = scimUserId
		member := self.addMember("dee@own.example")
		self.idpUserId = member.UserId
		login, err := ResolveNetworkSsoLoginInTx(context.Background(), self, &NetworkIdp{IdpId: server.NewId(), NetworkId: self.networkId},
			&NetworkOidcIdentity{Sub: "employee-7", Email: work, EmailVerified: emailVerified}, nil, time.Unix(1_800_000_000, 0), DefaultNetworkIdpSettings())
		if err != nil || login.MemberId != member.MemberId {
			t.Fatalf("verified %t: the sign-in: %v %+v", emailVerified, err, login)
		}
		kept, ok := self.keptMemberIdScimUserIds[member.MemberId]
		if ok != emailVerified || ok && kept != scimUserId {
			t.Fatalf("verified %t: the membership keeps %s, %t, and the IdP knows its person by %s", emailVerified, kept, ok, scimUserId)
		}
	}
}

//go:build sidecar_pending

package model

// A role that takes a paid seat (team_seat_role_model.go; DESIGN.md 20.9), through api's sequencer as a device posts it: a
// full Team refuses it and nothing lands, one free seat goes to one of two changes, a proposal that found a seat free
// needs one where it lands, and whatever takes no further seat passes.

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// The seats' Team with its config repo's log, which its Owner's device signs and api's own limits judge.
type teamSeatRoleFixture struct {
	*teamSeatFixture
	cluster   sidecar.BlobCluster
	world     *sidecartest.ConfigLogSuiteWorld
	sequencer *ConfigLogSequencer
}

func newTeamSeatRoleFixture(t testing.TB) *teamSeatRoleFixture {
	t.Helper()
	self := &teamSeatRoleFixture{teamSeatFixture: newTeamSeatFixture(t), cluster: testAdmissionFakeCluster(t)}
	self.world = sidecartest.NewConfigLogSuiteWorldFor(self.ctx, self.cluster, sidecar.Id(self.teamNetworkId), sidecar.Id(self.ownerMemberId), sidecar.NewId())
	self.sequencer = self.newSequencer(CheckConfigAppendLimits)
	if err := self.world.Start(testConfigLogSuiteSequencer{sequencer: self.sequencer}); err != nil {
		t.Fatal(err)
	}
	return self
}

// A sequencer of the Team's log, as another instance of api holds one.
func (self *teamSeatRoleFixture) newSequencer(admissionCap func(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signed []byte, verdict sidecar.ConfigVerdict, timeMs int64) error) *ConfigLogSequencer {
	settings := DefaultConfigLogSettings()
	settings.Clock = self.world.Clock()
	settings.AdmissionCap = admissionCap
	return NewConfigLogSequencer(self.cluster, settings, nil)
}

// The Owner's MemberAdmit of the member at role, signed at the tip.
func (self *teamSeatRoleFixture) memberAdmit(memberId server.Id, role bridge.MemberRole) []byte {
	return self.world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		Header: self.world.Header(), MemberId: sidecar.Id(memberId).Bytes(), Role: role,
	})
}

// An AdminSet of the Owner and admins.
func (self *teamSeatRoleFixture) adminSet(adminIds ...server.Id) *protocol.AdminSet {
	adminSet := &protocol.AdminSet{Header: self.world.Header(), Owners: [][]byte{sidecar.Id(self.ownerMemberId).Bytes()}}
	for _, adminId := range adminIds {
		adminSet.Admins = append(adminSet.Admins, sidecar.Id(adminId).Bytes())
	}
	return adminSet
}

// Appends signed as a device's post does.
func (self *teamSeatRoleFixture) post(signed []byte) error {
	pin, err := self.sequencer.AppendStatement(self.ctx, self.teamNetworkId, signed)
	if err == nil {
		self.world.SetTip(pin)
	}
	return err
}

// Appends the statements in turn, each of which passes.
func (self *teamSeatRoleFixture) mustPost(t testing.TB, name string, signed []byte) {
	t.Helper()
	if err := self.post(signed); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// The signed role of the member at the tip.
func (self *teamSeatRoleFixture) signedRole(t testing.TB, memberId server.Id) bridge.MemberRole {
	t.Helper()
	return self.state(t).Member(sidecar.Id(memberId)).GetRole()
}

func (self *teamSeatRoleFixture) state(t testing.TB) *sidecar.ConfigState {
	t.Helper()
	state, err := self.sequencer.CaughtUpState(self.ctx, self.teamNetworkId)
	if err != nil || state == nil {
		t.Fatalf("the log's state: %v", err)
	}
	return state
}

// What the effects task does with the roles the log signs.
func (self *teamSeatRoleFixture) mirror(memberRoles map[server.Id]bridge.MemberRole) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.Raise(mirrorConfigMemberRolesInTx(self.ctx, tx, self.teamNetworkId, memberRoles))
	})
}

// Whether err refuses for want of a seat, limit of them paid and used held, as a join's refusal is answered.
func requireTeamSeatRefusal(t testing.TB, name string, err error, limit int64, used int64) {
	t.Helper()
	quotaRefusal := &QuotaRefusalError{}
	if !errors.As(err, &quotaRefusal) {
		t.Fatalf("%s with no seat free: %v", name, err)
	}
	connect.AssertEqual(t, quotaRefusal.Refusal, sidecar.QuotaRefusal{LimitKey: TeamSeatLimitKey, Limit: limit, Used: used, Upgrade: true})
	connect.AssertEqual(t, quotaRefusal.HttpStatus(), http.StatusPaymentRequired)
}

// The roles that take a seat are the same at api and on the devices that ask before they sign.
func TestTeamSeatRolesAreTheDevices(t *testing.T) {
	for role, signedRole := range networkMemberRoleBridgeRoles {
		connect.AssertEqual(t, sidecar.MemberRoleTakesSeat(signedRole), TeamSeatRole(role))
	}
	connect.AssertEqual(t, sidecar.QuotaLimitKeyTeamSeats, TeamSeatLimitKey)
}

// A full Team's Auditor and Billing admin get no role that takes a seat, however the change is signed, and the log stands
// as it was; everyone who joined with a seat is admitted, a role that takes no further seat goes through, a seat freed or
// bought lets the refused change land, and a Team over its seats keeps everyone and gets no larger.
func TestTeamSeatRoleNeedsAFreeSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatRoleFixture(t)
		second := *self.join(t, "second", NetworkMemberRoleMember).MemberId
		third := *self.join(t, "third", NetworkMemberRoleMember).MemberId
		auditor := *self.join(t, "auditor", NetworkMemberRoleAuditor).MemberId
		payer := *self.join(t, "payer", NetworkMemberRoleBillingAdmin).MemberId
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))
		// an invited Auditor who is admitted as a Member would take a seat nobody paid for
		requireTeamSeatRefusal(t, "an Auditor's admission as a Member", self.post(self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 3)
		for memberId, role := range map[server.Id]bridge.MemberRole{
			second: bridge.MemberRole_MEMBER_ROLE_MEMBER, third: bridge.MemberRole_MEMBER_ROLE_MEMBER,
			auditor: bridge.MemberRole_MEMBER_ROLE_AUDITOR, payer: bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN,
		} {
			self.mustPost(t, "a join's admission as "+role.String(), self.memberAdmit(memberId, role))
			self.mirror(map[server.Id]bridge.MemberRole{memberId: role})
		}

		before, err := self.sequencer.Tip(self.ctx, self.teamNetworkId)
		connect.AssertEqual(t, err, nil)
		requireTeamSeatRefusal(t, "an Auditor made a Member", self.post(self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 3)
		requireTeamSeatRefusal(t, "a Billing admin made a Member", self.post(self.memberAdmit(payer, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 3)
		requireTeamSeatRefusal(t, "an Auditor made an Admin", self.post(self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(auditor))), 3, 3)
		after, err := self.sequencer.Tip(self.ctx, self.teamNetworkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, after.GetVersion(), before.GetVersion())
		connect.AssertEqual(t, self.signedRole(t, auditor), bridge.MemberRole_MEMBER_ROLE_AUDITOR)

		// no further seat: between the two roles that take none, and between two that take one
		self.mustPost(t, "an Auditor made a Billing admin", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN))
		self.mustPost(t, "a Billing admin made an Auditor", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		self.mustPost(t, "a Member made an Admin", self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(second)))
		self.mustPost(t, "an Admin made a Member", self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet()))

		// a role lowered frees its seat where the log signs it, before any row mirrors it, and the next change takes it there
		self.mustPost(t, "a Member made an Auditor", self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		self.mustPost(t, "an Auditor made a Member with a seat free", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))
		requireTeamSeatRefusal(t, "a second change for the one seat", self.post(self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 3)
		self.mirror(map[server.Id]bridge.MemberRole{second: bridge.MemberRole_MEMBER_ROLE_AUDITOR, auditor: bridge.MemberRole_MEMBER_ROLE_MEMBER})
		requireTeamSeatRefusal(t, "the same change once the rows are mirrored", self.post(self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 3)

		// a seat is bought between the refusal and the next try
		RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		self.mustPost(t, "the same change with a bought seat", self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		self.mirror(map[server.Id]bridge.MemberRole{second: bridge.MemberRole_MEMBER_ROLE_MEMBER})
		connect.AssertEqual(t, self.seats().UsedCount, int64(4))

		// the seat does not renew: the Team is over what it goes on paying for
		RecordTeamSeatReading(self.ctx, self.reading(0), self.now)
		requireTeamSeatRefusal(t, "a change in a Team over its seats", self.post(self.memberAdmit(payer, bridge.MemberRole_MEMBER_ROLE_MEMBER)), 3, 4)
		self.mustPost(t, "a Member made an Admin in a Team over its seats", self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(third)))
		self.mustPost(t, "an Admin made an Auditor in a Team over its seats", self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
	})
}

// One free seat and two changes that take it. In one statement they are refused together. In two, the second lands in the
// moment between the first's check and its write, through another instance of api: the first is judged again at the new
// tip, where the seat is gone, though no row mirrors the other's role yet.
func TestTeamSeatRoleOneSeatIsTakenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatRoleFixture(t)
		second := *self.join(t, "second", NetworkMemberRoleMember).MemberId
		cleo := *self.join(t, "cleo", NetworkMemberRoleAuditor).MemberId
		dee := *self.join(t, "dee", NetworkMemberRoleAuditor).MemberId
		self.mustPost(t, "second", self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		self.mustPost(t, "cleo", self.memberAdmit(cleo, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		self.mustPost(t, "dee", self.memberAdmit(dee, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		self.mirror(map[server.Id]bridge.MemberRole{
			second: bridge.MemberRole_MEMBER_ROLE_MEMBER, cleo: bridge.MemberRole_MEMBER_ROLE_AUDITOR, dee: bridge.MemberRole_MEMBER_ROLE_AUDITOR,
		})
		requireTeamSeatRefusal(t, "two Auditors made Admins at once", self.post(self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(cleo, dee))), 3, 2)

		first, other := self.memberAdmit(cleo, bridge.MemberRole_MEMBER_ROLE_MEMBER), self.memberAdmit(dee, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		var otherErr error
		var between sync.Once
		checks := 0
		racing := self.newSequencer(func(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signed []byte, verdict sidecar.ConfigVerdict, timeMs int64) error {
			checks += 1
			err := CheckConfigAppendLimits(ctx, networkId, state, signed, verdict, timeMs)
			if err == nil {
				between.Do(func() { otherErr = self.post(other) })
			}
			return err
		})
		_, err := racing.AppendStatement(self.ctx, self.teamNetworkId, first)
		connect.AssertEqual(t, otherErr, nil)
		requireTeamSeatRefusal(t, "the change that came second", err, 3, 3)
		connect.AssertEqual(t, checks, 2)
		connect.AssertEqual(t, self.signedRole(t, dee), bridge.MemberRole_MEMBER_ROLE_MEMBER)
		connect.AssertEqual(t, self.signedRole(t, cleo), bridge.MemberRole_MEMBER_ROLE_AUDITOR)
		connect.AssertEqual(t, self.seats().UsedCount, int64(2))
	})
}

// A change proposed while a seat was free needs one where it lands: with the last one taken since, the admin's cosign and
// the tick that ends a recovery's window are refused, and the proposal stands as it did; with a seat bought both pass.
func TestTeamSeatRoleProposalNeedsASeatWhereItLands(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatRoleFixture(t)
		second := *self.join(t, "second", NetworkMemberRoleAdmin).MemberId
		third := *self.join(t, "third", NetworkMemberRoleAdmin).MemberId
		auditor := *self.join(t, "auditor", NetworkMemberRoleAuditor).MemberId
		self.mustPost(t, "second", self.memberAdmit(second, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		self.mustPost(t, "third", self.memberAdmit(third, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		self.mustPost(t, "auditor", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		self.mustPost(t, "the admins", self.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(second, third)))
		propose := func() []byte {
			statement, err := proto.Marshal(self.adminSet(second, third, auditor))
			connect.AssertEqual(t, err, nil)
			return self.world.SignAsOwner(bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, &protocol.AuthorityProposal{
				Header: self.world.Header(), StatementType: uint32(bridge.SignedType_SIGNED_ADMIN_SET), Statement: statement,
			})
		}
		requireTeamSeatRefusal(t, "a proposal", self.post(propose()), 3, 3)
		RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		self.mustPost(t, "a proposal with a seat free", propose())
		connect.AssertEqual(t, self.signedRole(t, auditor), bridge.MemberRole_MEMBER_ROLE_AUDITOR)
		open := self.state(t).PendingProposals()
		connect.AssertEqual(t, len(open), 1)
		proposalId := open[0].GetProposalId()

		// the admins' own devices are not in this log, so what each would post is judged as api's hooks judge it
		cosign := self.world.SignAsOwner(bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{Header: self.world.Header(), ProposalId: proposalId})
		land := func() []error {
			timeMs := self.world.Clock().Now().UnixMilli()
			return []error{
				CheckConfigAppendLimits(self.ctx, self.teamNetworkId, self.state(t), cosign, sidecar.ConfigVerdict{SignedType: bridge.SignedType_SIGNED_AUTHORITY_COSIGN}, timeMs),
				CheckConfigActivationCap(self.ctx, self.teamNetworkId, self.state(t), &bridge.ApiTick{ActivatedProposalIds: [][]byte{proposalId}}, timeMs),
			}
		}
		for _, err := range land() {
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, self.join(t, "fourth", NetworkMemberRoleMember).WaitingForSeat, false)
		for i, err := range land() {
			requireTeamSeatRefusal(t, []string{"the cosign", "the tick"}[i], err, 4, 4)
		}
		connect.AssertEqual(t, len(self.state(t).PendingProposals()), 1)
		RecordTeamSeatReading(self.ctx, self.reading(2), self.now)
		for _, err := range land() {
			connect.AssertEqual(t, err, nil)
		}
	})
}

// What a device is told before it signs: an Owner's reads the seats that renew and those held at the log's tip, a role that
// landed and is not mirrored yet among them; a Member's and a tagged one's read nothing, and nobody of a Team that no market
// bills.
func TestTeamSeatRoomIsTheOwnersToRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatRoleFixture(t)
		SetConfigLogSequencer(self.sequencer)
		t.Cleanup(func() { SetConfigLogSequencer(nil) })
		member := self.join(t, "second", NetworkMemberRoleMember)
		auditor := *self.join(t, "auditor", NetworkMemberRoleAuditor).MemberId
		self.mustPost(t, "auditor", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR))
		device := func(networkId server.Id, memberId server.Id, tagged bool) *server.Id {
			deviceId, clientId, sidecarId := server.NewId(), server.NewId(), server.NewId()
			Testing_CreateDevice(self.ctx, networkId, deviceId, clientId, "daemon", "seats")
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `
					INSERT INTO network_client_owner (client_id, owner_user_id, member_id, tagged)
					SELECT $1, user_id, member_id, $3 FROM network_member WHERE member_id = $2
					ON CONFLICT (client_id) DO UPDATE SET owner_user_id = EXCLUDED.owner_user_id, member_id = EXCLUDED.member_id, tagged = EXCLUDED.tagged
				`, clientId, memberId, tagged))
				server.RaisePgResult(tx.Exec(self.ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
				`, sidecarId, networkId, make([]byte, 32), server.NowUtc()))
				server.RaisePgResult(tx.Exec(self.ctx, `
					INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
					VALUES ($1, 1, $2, $3, $4, $5)
				`, sidecarId, clientId, make([]byte, 32), []byte{1}, server.NowUtc()))
			})
			return &clientId
		}
		owner := device(self.teamNetworkId, self.ownerMemberId, false)
		connect.AssertEqual(t, *TeamSeatRoomForClient(self.ctx, self.teamNetworkId, owner), TeamSeatRoom{Limit: 3, Used: 2})
		self.mustPost(t, "an Auditor made a Member", self.memberAdmit(auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER))
		connect.AssertEqual(t, self.seats().UsedCount, int64(2))
		connect.AssertEqual(t, *TeamSeatRoomForClient(self.ctx, self.teamNetworkId, owner), TeamSeatRoom{Limit: 3, Used: 3})
		for name, clientId := range map[string]*server.Id{
			"a Member's device": device(self.teamNetworkId, *member.MemberId, false), "a tagged device": device(self.teamNetworkId, self.ownerMemberId, true), "no device": nil,
		} {
			if room := TeamSeatRoomForClient(self.ctx, self.teamNetworkId, clientId); room != nil {
				t.Errorf("%s reads the Team's seats: %+v", name, room)
			}
		}

		// a Team that no market ever billed is held to no number, and its Auditors become Members
		unbilled := newInviteFixture(t)
		if room := TeamSeatRoomForClient(self.ctx, unbilled.teamNetworkId, device(unbilled.teamNetworkId, unbilled.ownerMemberId, false)); room != nil {
			t.Errorf("a Team held to no number reads %+v", room)
		}
		connect.AssertEqual(t, CheckTeamSeatMoves(self.ctx, unbilled.teamNetworkId, nil, []sidecar.MemberRoleMove{{
			MemberId: sidecar.Id(unbilled.ownerMemberId), Role: bridge.MemberRole_MEMBER_ROLE_AUDITOR, NewRole: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		}}), nil)
	})
}

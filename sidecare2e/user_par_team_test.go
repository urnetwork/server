//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// acme, the Team of PAR-1: Cleo, a Member, at the desk of user_par_laptop_test.go with her phone beside it, and Ben, an
// Admin with a device of his own. The phone is the app in process, admitted from the laptop, and it reads and answers
// what waits on her from the signed record, as it does with the laptop out of reach.
package sidecare2e

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The other side of a Team desk.
type userParTeam struct {
	team *WorldTeam
	// the desk's person
	person *WorldTeamMember
	ben    *WorldTeamMember
	// Ben's own device, no part of the desk
	admin *sidecart3.T3Device
	gate  *sidecar.ApprovalGate
	phone *userSdkPhone
	// the phone's own copy of the person's signed record
	answers *sidecar.SidecarRecord
}

// Makes the Team, its Admin and the desk's person with two devices, the laptop and the witness.
func (self *userParDesk) enrollTeam(ctx context.Context, t testing.TB, args *userParDeskArgs) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("make acme: %v", err)
	}
	owner := team.Owner.Devices()[0]
	if _, err := team.SaveAclPolicy(ctx, owner, `{"evidenceDefault":["device"]}`); err != nil {
		t.Fatalf("have acme's approvals answered on a device: %v", err)
	}
	side := &userParTeam{team: team}
	var benDevices, devices []*sidecart3.T3Device
	side.ben, benDevices = userTeamJoin(ctx, t, self.world, team, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, 1, nil)
	if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{side.ben}); err != nil {
		t.Fatalf("make Ben an Admin: %v", err)
	}
	if err := team.AwaitServerRole(ctx, side.ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatalf("have the server know Ben as an Admin: %v", err)
	}
	side.admin = benDevices[0]
	side.person, devices = userTeamJoin(ctx, t, self.world, team, args.Who, bridge.MemberRole_MEMBER_ROLE_MEMBER, 2, func(name string, settings *sidecar.SidecarSettings) {
		self.policy(args, settings, name)
	})
	self.network, self.witness, self.team = team.WorldNetwork, devices[1], side
	self.vaultId = makeUserDayTeamVault(ctx, t, devices[0], side.person.MemberId)
	for _, device := range devices {
		if _, err := worldKeysAwaitGeneration(ctx, device, self.vaultId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("give %s's devices her vault: %v", args.Who, err)
		}
	}
	self.laptop = newUserParMachine(ctx, t, self, devices[0], nil)
	if side.gate, err = self.world.InstallApprovalGate(ctx, devices[0]); err != nil {
		t.Fatalf("give the laptop its approval gate: %v", err)
	}
	root := strings.TrimPrefix(side.person.Root, "Bearer ")
	side.phone = openUserSdkPhoneWithRoot(ctx, t, self.space, root, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, devices[0], side.phone.app)
	repo := self.laptop.core.EvsClient().Repo(self.vaultId)
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote)),
	}); err != nil {
		t.Fatalf("write a note in the vault: %v", err)
	}
	side.answers = userBot5ApprovalReplica(ctx, t, side.phone.app, devices[0], self.vaultId)
}

// Adds a person to the Team by an invitation, with their devices.
func userTeamJoin(ctx context.Context, t testing.TB, world *World, team *WorldTeam, name string, role bridge.MemberRole, count int,
	settings func(string, *sidecar.SidecarSettings)) (*WorldTeamMember, []*sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatalf("sign %s up: %v", name, err)
	}
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, role)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: member.Root, MemberId: member.MemberId, Count: count, Name: name, Settings: settings})
	if err != nil {
		t.Fatalf("enroll %s's devices: %v", name, err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatalf("admit %s's devices: %v", name, err)
	}
	return member, devices
}

// A repo of the Team's that Ben made and the desk's person may write, with files at the first version she wrote. Were
// AGENTS.md another member's, its words would taint every run that touched the repo.
func (self *userParTeam) repo(ctx context.Context, t testing.TB, desk *userParDesk, pathTexts map[string]string) sidecar.Id {
	t.Helper()
	repo, err := self.team.CreateRepo(ctx, self.admin, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("Ben makes a repo: %v", err)
	}
	for _, member := range []*WorldTeamMember{self.ben, self.person} {
		if _, err := self.team.Grant(ctx, self.admin, repo.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("Ben lets %s write the repo: %v", member.MemberId, err)
		}
	}
	for _, device := range []*sidecart3.T3Device{self.admin, desk.laptop.device, desk.witness} {
		if _, err := worldKeysAwaitGeneration(ctx, device, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("give acme's devices the repo: %v", err)
		}
	}
	for path, text := range pathTexts {
		if _, err := desk.laptop.core.EvsClient().Repo(repo.RepoId()).Write(ctx, &sidecar.EvsWriteArgs{
			Path: path, Content: strings.NewReader(text), Size: int64(len(text)),
		}); err != nil {
			t.Fatalf("write the first %s: %v", path, err)
		}
	}
	return repo.RepoId()
}

// Ben writes path himself, over version base.
func (self *userParTeam) write(ctx context.Context, t testing.TB, repoId sidecar.Id, path, text string, base uint64) {
	t.Helper()
	if _, err := self.admin.Sidecar().EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: path, Content: strings.NewReader(text), Size: int64(len(text)), IfBaseVersion: &base,
	}); err != nil {
		t.Fatalf("Ben writes %s: %v", path, err)
	}
}

// The parked call as her phone shows it, bound to its run.
func (self *userParTeam) shows(ctx context.Context, t testing.TB, desk *userParDesk, parked *sidecar.HarnessParkedCall) (*sdk.SidecarApprovalItem, *sidecar.StoredApprovalRequest) {
	t.Helper()
	item, request := self.pending(ctx, t, desk, parked.ApprovalId)
	if !bytes.Equal(request.Request.GetRunId(), parked.RunId.Bytes()) {
		t.Fatalf("the phone shows %q for another run", item.Text)
	}
	return item, request
}

// One approval that waits on the person as her phone shows it, read from the laptop's signed request.
func (self *userParTeam) pending(ctx context.Context, t testing.TB, desk *userParDesk, approvalId sidecar.Id) (*sdk.SidecarApprovalItem, *sidecar.StoredApprovalRequest) {
	t.Helper()
	if err := flushCaseRecord(ctx, desk.laptop.writer); err != nil {
		t.Fatalf("send the approval request: %v", err)
	}
	item := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), approvalId)
	rows, err := self.answers.Approvals().Pending(ctx)
	if err != nil {
		t.Fatalf("read what waits on the phone: %v", err)
	}
	var request *sidecar.StoredApprovalRequest
	for _, row := range rows {
		if row.Request != nil && row.Refused == nil && row.Request.ApprovalId() == approvalId {
			request = row.Request
		}
	}
	if request == nil || request.Action == nil || item.Kind != sdk.SidecarApprovalKindRequest || item.Channel != "device" || item.Uses != 1 {
		t.Fatalf("the phone shows %q", item.Text)
	}
	return item, request
}

// The person answers the parked call on her phone, and the laptop hears of it.
func (self *userParTeam) decide(ctx context.Context, t testing.TB, desk *userParDesk, parked *sidecar.HarnessParkedCall, decision string) {
	t.Helper()
	self.shows(ctx, t, desk, parked)
	self.answer(ctx, t, desk, parked.ApprovalId, decision)
}

// The person answers one approval on her phone, and the laptop hears of it.
func (self *userParTeam) answer(ctx context.Context, t testing.TB, desk *userParDesk, approvalId sidecar.Id, decision string) {
	t.Helper()
	item, request := self.pending(ctx, t, desk, approvalId)
	s12SdkResult(ctx, t, decision+" what waits on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(self.phone.app.GetApprovals(), item, decision, callback)
	})
	if err := flushCaseRecord(ctx, self.answers); err != nil {
		t.Fatalf("send the phone's answer: %v", err)
	}
	signed, err := desk.laptop.writer.Approvals().Decision(ctx, approvalId)
	phoneId := self.phone.app.Core().Identity().SidecarId
	if err != nil || signed == nil || !signed.Binds(request) || !bytes.Equal(signed.Signed.GetSignerId(), phoneId.Bytes()) {
		t.Fatalf("the laptop did not verify the phone's decision: %v", err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatalf("have the laptop read the answer: %v", err)
	}
}

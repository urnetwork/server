//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-5 as its people meet it. Cleo asks for the report on her phone and Ana answers on hers, Cleo revokes a tablet she
// lost at her terminal, and Ana's agent lists who is in the team. Ana then removes Cleo in the app while the key service
// is away: her next write waits for the new generation, and her terminal rewrites the file nobody has touched since.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam5NotesPath   = "reports/notes.txt"
	userTeam5OutlinePath = "reports/outline.txt"
	// what no server may learn: a line of the notes and what Cleo writes with her request
	userTeam5NotesLine    = "The team's notes, as Ana first wrote them."
	userTeam5AccessReason = "Cleo writes the harbor's part."
	// how long a write is given while the key service is away
	userTeam5HeldTimeout = 10 * time.Second
	// how long a person's answer may take to reach every device of the person it is about
	userTeam5AnswerTimeout = 90 * time.Second
	// how long the terminal's job may take to rewrite one file
	userTeam5RekeyTimeout = time.Minute
)

// Ana's team, the report, and what Ana and Cleo each hold.
type userTeam5People struct {
	closing *caseClose
	world   *World
	team    *WorldTeam

	ana, cleoLaptop, cleoTablet *sidecart3.T3Device
	cleo                        *WorldTeamMember
	anaPhone, cleoPhone         *sdk.Sidecar
	anaTerminal, cleoTerminal   *userVariantNative
	agentId                     sidecar.Id

	repo  *sidecar.EvsRepo
	files *sidecar.EvsClient
	notes []userTeam5Version
}

// Every act of the case goes through the surface its person uses, and the app and the terminal both say before they act
// that a device keeps what it had already downloaded.
func TestE2eUserTeam5AppAndTerminal(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-5", 3, "")
	closing := newCaseClose(t, "TEAM-5", nil)
	closing.leaveOut("the case moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case checks each signed statement as it lands", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		base := newUserVariantBase(t, variant)
		people := &userTeam5People{closing: closing, world: base.World}
		ctx, cancel := people.world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		defer people.open(ctx, t, base)()
		people.shareReport(ctx, t)
		people.loseTablet(ctx, t, qualification)
		people.listTeam(ctx, t, true)
		people.removeCleo(ctx, t, qualification)
		people.rewriteOutline(ctx, t)
		people.listTeam(ctx, t, false)

		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// The team with Ana's laptop, phone and stock ur, Cleo's laptop, tablet, phone and stock ur, and the agent she
// sponsors. Answers what closes the phones.
func (self *userTeam5People) open(ctx context.Context, t testing.TB, base *userVariantWorld) func() {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "report-team", 1, []string{userTeam5AgentTag}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPending] = 20
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerDay] = 50
	settings.SidecarLimits[sidecar.DirectoryLimitTargetPending] = 100
	settings.Grants = []string{`{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}`}
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.world.FailProgress(t, "create Ana's team", err, nil)
	}
	self.team, self.ana = team, team.Owner.Devices()[0]
	self.cleo = joinTeamAuditMember(ctx, t, self.world, team, self.ana, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 2)
	self.cleoLaptop, self.cleoTablet = self.cleo.Devices()[0], self.cleo.Devices()[1]

	closers := []func(){}
	for _, each := range []struct {
		app      **sdk.Sidecar
		native   **userVariantNative
		name     string
		member   *WorldTeamMember
		approver *sidecart3.T3Device
	}{
		{app: &self.anaPhone, native: &self.anaTerminal, name: "ana-laptop", member: team.Owner, approver: self.ana},
		{app: &self.cleoPhone, native: &self.cleoTerminal, name: "cleo-laptop", member: self.cleo, approver: self.cleoLaptop},
	} {
		root := strings.TrimPrefix(each.member.Root, "Bearer ")
		phone, closePhone := openUserDecTeamPhone(ctx, t, self.world, root)
		closers = append(closers, closePhone)
		userFindAdmitPhone(ctx, t, each.approver, phone.app)
		*each.app = phone.app
		handles := *base
		handles.Network, handles.Credential = team.T3Network, root
		native := handles.openNative(ctx, t, each.name)
		approveUserStartSelectionDevice(ctx, t, each.approver, native.Binding, each.member.MemberId)
		native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		*each.native = native
	}
	// every device of Cleo's is out by the end, and the others may still have had something for one
	for _, clientId := range []sidecar.Id{
		self.cleoLaptop.Sidecar().Identity().ClientId, self.cleoTablet.Sidecar().Identity().ClientId,
		self.cleoPhone.Core().Identity().ClientId, self.cleoTerminal.Binding.ClientId,
	} {
		expectUserStartGone(t, self.closing, "a device of Cleo's, who is removed", clientId.String())
	}

	agents, err := team.AddTagged(ctx, self.ana, userTeam5AgentTag, 1)
	if err != nil || len(agents) != 1 {
		t.Fatalf("enroll the team's report agent: %v", err)
	}
	self.agentId = agents[0].Sidecar().Identity().SidecarId
	if _, err := team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_SPONSOR_SET, &protocol.SponsorSet{
		SidecarId: self.agentId.Bytes(), SponsorMemberId: self.cleo.MemberId.Bytes(),
	}); err != nil {
		t.Fatalf("name Cleo the agent's sponsor: %v", err)
	}
	return func() {
		for _, closePhone := range slices.Backward(closers) {
			closePhone()
		}
	}
}

// Ana writes a version of a file of the report, and the close expects each of the notes once.
func (self *userTeam5People) write(ctx context.Context, t testing.TB, path string, content string) userTeam5Version {
	t.Helper()
	version := userTeam5Version{
		path: path, content: content, signer: self.ana.Sidecar().Identity().SidecarId,
		ack: writeUserTeam5Version(ctx, t, self.repo, path, content),
	}
	self.landed(version)
	return version
}

// Notes a version that evs took, where it is one of the notes.
func (self *userTeam5People) landed(version userTeam5Version) {
	if version.path == userTeam5NotesPath {
		self.notes = append(self.notes, version)
		self.closing.Effects().Did(userTeam5VersionEffect, version.ack.PushId.String())
	}
}

// Whether the newest verified state config holds lets deviceId read and write the report.
func (self *userTeam5People) mayWrite(config *sidecar.ConfigClient, deviceId sidecar.Id) (bool, error) {
	acl, err := config.State().Acl()
	if err != nil {
		return false, err
	}
	rights := acl.EvsAccess(sidecar.AclSidecarSubject(deviceId), self.repo.RepoId(), sidecar.AclTokenAudienceEvs, time.Now()).Rights
	return rights.Has(sidecar.AclEvsRead) && rights.Has(sidecar.AclEvsWrite), nil
}

// Cleo asks for the report on her phone, Ana allows it on hers, and Cleo reads what was written before she had access
// and writes the next version.
func (self *userTeam5People) shareReport(ctx context.Context, t testing.TB) {
	t.Helper()
	repo, err := self.team.CreateRepo(ctx, self.ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create the report: %v", err)
	}
	if self.files, err = self.ana.EvsClient(); err != nil {
		t.Fatal(err)
	}
	self.repo = repo
	repoId, sdkRepoId := repo.RepoId(), userTeam6SdkId(t, repo.RepoId())
	if _, err := self.team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: repoId.Bytes(), SidecarId: self.anaPhone.Core().Identity().SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	}); err != nil {
		t.Fatalf("make Ana's phone an admin of the report: %v", err)
	}
	if _, err := self.team.Grant(ctx, self.ana, repoId, self.team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("let Ana's other devices write the report: %v", err)
	}
	capture := self.world.T3().Net().Capture()
	self.closing.Plant(capture, "a line of the notes", userTeam5NotesLine)
	self.closing.Plant(capture, "a request's reason", userTeam5AccessReason)
	self.closing.Screens().Says("cleo's phone", "the notes", userTeam5NotesLine, "Ana added the harbor.")
	first := self.write(ctx, t, userTeam5NotesPath, strings.Repeat(userTeam5NotesLine+"\n", 64))
	second := self.write(ctx, t, userTeam5NotesPath, first.content+"Ana added the harbor.\n")
	self.write(ctx, t, userTeam5OutlinePath, strings.Repeat("The outline of the report.\n", 64))
	self.closing.Effects().Read(userTeam5VersionEffect, func(readCtx context.Context) ([]string, error) {
		history, err := self.repo.History(readCtx, &sidecar.EvsReadArgs{Path: userTeam5NotesPath, Fresh: true})
		if err != nil {
			return nil, err
		}
		pushIds := []string{}
		for _, version := range history.Versions {
			pushIds = append(pushIds, version.PushId.String())
		}
		return pushIds, nil
	})

	openUserTeam6Phone(ctx, t, self.anaPhone)
	_, cleoConfig := openUserTeam6Phone(ctx, t, self.cleoPhone)
	cleoPhoneId := self.cleoPhone.Core().Identity().SidecarId
	if may, err := self.mayWrite(cleoConfig, cleoPhoneId); err != nil || may {
		t.Fatalf("Cleo's phone may write the report before Ana shared it: %t, %v", may, err)
	}
	answer := make(chan *sdk.SidecarResult, 1)
	s12SdkResult(ctx, t, "ask for the report on Cleo's phone", func(callback sdk.SidecarResultCallback) {
		self.cleoPhone.GetDirectory().Request(&sdk.SidecarAccessRequest{
			TargetKind: sdk.SidecarAccessTargetRepo, RepoId: sdkRepoId, Access: "writer", Reason: userTeam5AccessReason,
		}, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			answer <- result
			callback.Result(result, err)
		}))
	})
	requestId, err := sidecar.ParseId((<-answer).Value)
	if err != nil {
		t.Fatalf("Cleo's phone filed no request: %v", err)
	}
	approvals := self.anaPhone.GetApprovals()
	item := awaitUserTeam6AskedItem(ctx, t, approvals, requestId, "Cleo's request on Ana's phone")
	if asked := item.AccessRequest; item.Kind != sdk.SidecarApprovalKindAccessRequest || asked == nil || asked.RepoId == nil || asked.RepoId.String() != repoId.String() ||
		asked.Access != "writer" || !asked.SubjectIsMember || asked.SubjectId == nil || asked.SubjectId.String() != self.cleo.MemberId.String() {
		t.Fatalf("Ana's phone shows Cleo's request as %+v", item.AccessRequest)
	}
	asked, err := json.Marshal(item.AccessRequest)
	if err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed("ana's phone", "Cleo's request", string(asked))
	self.closing.Screens().Says("ana's phone", "Cleo's request", userTeam5AccessReason)
	s12SdkResult(ctx, t, "give Cleo the report on Ana's phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	// the grant is Cleo's, so each of her devices has it
	for _, reader := range []struct {
		name   string
		core   *sidecar.Sidecar
		config *sidecar.ConfigClient
	}{
		{name: "phone", core: self.cleoPhone.Core(), config: cleoConfig},
		{name: "laptop", core: self.cleoLaptop.Sidecar(), config: self.cleoLaptop.Follower().Client()},
		{name: "tablet", core: self.cleoTablet.Sidecar(), config: self.cleoTablet.Follower().Client()},
	} {
		awaitPassiveVaultWithinT3(t, ctx, userTeam5AnswerTimeout, "the report on Cleo's "+reader.name, func(context.Context) (bool, error) {
			return self.mayWrite(reader.config, reader.core.Identity().SidecarId)
		})
	}
	if err := self.team.Sync(ctx, cleoConfig.Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}

	files := self.cleoPhone.Core().EvsClient().Repo(repoId)
	userTeam1AwaitReadable(ctx, t, files, userTeam5NotesPath, second.ack.PathVersion)
	for _, version := range self.notes {
		if shown := userFindRead(ctx, t, self.cleoPhone.GetEvs(), sdkRepoId, version.path, int64(version.ack.PathVersion)); string(shown.Data) != version.content {
			t.Fatalf("Cleo's phone shows another version %d of the notes", version.ack.PathVersion)
		}
		self.closing.Screens().Showed("cleo's phone", "the notes", version.content)
	}
	edit := second.content + "Cleo added the ferries.\n"
	s12SdkResult(ctx, t, "write Cleo's part on her phone", func(callback sdk.SidecarResultCallback) {
		self.cleoPhone.GetEvs().Write(sdkRepoId, userTeam5NotesPath, []byte(edit), sidecar.EvsVersioningOn, callback)
	})
	self.landed(self.readNewest(ctx, t, userTeam5NotesPath, edit, cleoPhoneId))
}

// Ana's laptop reads the newest version of path, and it is content, signed by signer.
func (self *userTeam5People) readNewest(ctx context.Context, t testing.TB, path string, content string, signer sidecar.Id) userTeam5Version {
	t.Helper()
	var body bytes.Buffer
	info, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || info == nil || body.String() != content || info.SignerSidecarId != signer {
		t.Fatalf("Ana's laptop does not read the newest %s of %s: %v", path, signer, err)
	}
	return userTeam5Version{path: path, content: content, signer: signer,
		ack: &sidecar.EvsWriteResult{PushId: info.PushId, Version: info.CommitVersion, PathVersion: info.Version}}
}

// A device that lost its access gets nothing of a version written since, in the time a person would wait.
func (self *userTeam5People) refused(ctx context.Context, t testing.TB, who string, files *sidecar.EvsClient, version userTeam5Version) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var body bytes.Buffer
	info, err := files.Repo(self.repo.RepoId()).ReadVersion(step, &sidecar.EvsReadArgs{Path: version.path, Version: version.ack.PathVersion, Fresh: true}, &body)
	if err == nil || info != nil || body.Len() != 0 || step.Err() != nil {
		t.Fatalf("%s was not refused version %d of %s: %d bytes, %v", who, version.ack.PathVersion, version.path, body.Len(), err)
	}
}

// Cleo revokes the tablet she lost at her terminal, which says what that can't take back. The tablet reads no version
// written since, and her phone does. A chaos run loses api's answer to her signature: her terminal says so, and the
// tablet is out all the same.
func (self *userTeam5People) loseTablet(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	tabletFiles, err := self.cleoTablet.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	newest := self.notes[len(self.notes)-1]
	if _, err := worldKeysAwaitGeneration(ctx, self.cleoTablet, self.repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Cleo's tablet has no key of the report: %v", err)
	}
	readUserTeam5Version(ctx, t, tabletFiles.Repo(self.repo.RepoId()), newest)

	tabletId := self.cleoTablet.Sidecar().Identity().SidecarId
	self.team.Retire(self.cleoTablet)
	revoking := self.cleoTerminal.Revoke(ctx, t, tabletId.String(), time.Now())
	plan := revoking.Await("Revoke it?")
	self.closing.Screens().Showed("cleo's laptop", "ur devices revoke", plan)
	self.closing.Screens().Says("cleo's laptop", "ur devices revoke", tabletId.String(), "keeps what it had already downloaded")
	revoking.Await("[y/N] ")
	done, lost := "device "+tabletId.String()+" revoked at entry ", func() {}
	if qualification.falls() {
		done = "signed: the network's answer was lost, so the same statements are sent again until they land"
		lost = qualification.put(t, self.world, userLostStatement(self.cleoTerminal.Binding.ClientId))
	}
	revoking.Answer("yes")
	words := revoking.Finish()
	lost()
	if !strings.Contains(words, done) {
		t.Fatalf("ur devices revoke does not say %q: %q", done, words)
	}
	config := self.ana.Follower().Client()
	awaitPassiveVaultT3(t, ctx, "the tablet's revocation", func(context.Context) (bool, error) {
		row := config.State().SidecarRow(tabletId)
		return row != nil && row.GetRevokedAt() != 0, nil
	})
	version := self.write(ctx, t, userTeam5NotesPath, newest.content+"Ana added the tides.\n")
	self.refused(ctx, t, "Cleo's lost tablet", tabletFiles, version)
	phoneFiles := self.cleoPhone.Core().EvsClient().Repo(self.repo.RepoId())
	userTeam1AwaitReadable(ctx, t, phoneFiles, version.path, version.ack.PathVersion)
	readUserTeam5Version(ctx, t, phoneFiles, version)
}

// What Ana's agent is told of the team: Cleo with her devices while she is in it, and the agent she sponsored, which
// stays when she goes.
func (self *userTeam5People) listTeam(ctx context.Context, t testing.TB, cleoIn bool) {
	t.Helper()
	self.anaTerminal.AwaitConfig(ctx, t, self.ana.Follower().Client().Pin().GetVersion())
	members := &struct {
		Members []struct {
			MemberId string `json:"member_id"`
			Role     string `json:"role"`
			Devices  []struct {
				SidecarId string `json:"sidecar_id"`
				Revoked   bool   `json:"revoked"`
			} `json:"devices"`
		} `json:"members"`
	}{}
	callHomeMcp(ctx, t, self.anaTerminal, "team_members", map[string]any{}, members)
	standing, listed := []string{}, false
	for _, member := range members.Members {
		if member.MemberId != self.cleo.MemberId.String() {
			continue
		}
		listed = true
		for _, device := range member.Devices {
			if !device.Revoked {
				standing = append(standing, device.SidecarId)
			}
		}
	}
	want := []string{}
	if cleoIn {
		want = append(want, self.cleoLaptop.Sidecar().Identity().SidecarId.String(), self.cleoPhone.Core().Identity().SidecarId.String(),
			self.cleoTerminal.Binding.SidecarId.String())
	}
	slices.Sort(standing)
	slices.Sort(want)
	if listed != cleoIn || !slices.Equal(standing, want) {
		t.Errorf("team_members lists Cleo %t with the devices %v, want %t with %v", listed, standing, cleoIn, want)
	}

	agents := &struct {
		Agents []struct {
			SidecarId       string `json:"sidecar_id"`
			SponsorMemberId string `json:"sponsor_member_id"`
			Revoked         bool   `json:"revoked"`
			Parked          bool   `json:"parked"`
		} `json:"agents"`
	}{}
	callHomeMcp(ctx, t, self.anaTerminal, "team_agents", map[string]any{}, agents)
	sponsor := ""
	if cleoIn {
		sponsor = self.cleo.MemberId.String()
	}
	if len(agents.Agents) != 1 || agents.Agents[0].SidecarId != self.agentId.String() || agents.Agents[0].Revoked || agents.Agents[0].Parked ||
		agents.Agents[0].SponsorMemberId != sponsor {
		t.Errorf("team_agents lists %+v, want the report agent with the sponsor %q", agents.Agents, sponsor)
	}
}

// Ana removes Cleo in the app, which first says what her devices keep and which agents stay. The key service is away,
// so Ana's next write waits: it lands only under a generation none of Cleo's devices is given. A chaos run loses api's
// answer to the removal, which her app doesn't call done and she asks for again, or to the signature that goes with it,
// which her app calls pending. Cleo is out from that request on either way.
func (self *userTeam5People) removeCleo(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	repoId := self.repo.RepoId()
	before, err := self.ana.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || before == nil {
		t.Fatalf("read the report's generation: %v", err)
	}
	request := fmt.Sprintf(`{"member_id":%q}`, self.cleo.MemberId)
	answer, err := self.anaPhone.Team().PlanRemoveMember(request)
	planned := &struct {
		userDecTeamAnswer
		Plan struct {
			PlanId        string   `json:"plan_id"`
			DeviceIds     []string `json:"device_ids"`
			AgentIds      []string `json:"agent_ids"`
			ReposRotating []string `json:"repos_rotating"`
			KeepsNote     string   `json:"keeps_note"`
		} `json:"plan"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), planned) != nil || !planned.Ok || planned.Plan.PlanId == "" || len(planned.Plan.DeviceIds) != 3 ||
		!slices.Equal(planned.Plan.AgentIds, []string{self.agentId.String()}) || !slices.Contains(planned.Plan.ReposRotating, repoId.String()) {
		t.Fatalf("Ana's app plans Cleo's removal as %s, %v", answer, err)
	}
	self.closing.Screens().Showed("ana's phone", "remove Cleo", planned.Plan.KeepsNote)
	self.closing.Screens().Says("ana's phone", "remove Cleo", "nothing new from this network", "keep what they had already downloaded")
	// the store's client that Cleo's phone holds: once the phone has read that she is out it gives out none
	phoneFiles := self.cleoPhone.Core().EvsClient()
	if phoneFiles == nil {
		t.Fatal("Cleo's phone has no client of the store before she is removed")
	}

	if err := self.world.Stop(WorldBlockGkm); err != nil {
		t.Fatal(err)
	}
	type removal struct {
		userDecTeamAnswer
		Denied        bool `json:"denied"`
		DeniedAlready bool `json:"denied_already"`
		Revocation    *struct {
			EntryVersion uint64 `json:"entry_version"`
			Pending      bool   `json:"pending"`
		} `json:"revocation"`
	}
	remove := func() *removal {
		t.Helper()
		answer, err := self.anaPhone.Team().RemoveMember(userTeamPlannedRemoval(self.cleo.MemberId, planned.Plan.PlanId))
		removed := &removal{}
		if err != nil || json.Unmarshal([]byte(answer), removed) != nil {
			t.Fatalf("Ana's app removes Cleo: %s, %v", answer, err)
		}
		t.Logf("Ana's app says of Cleo's removal: %s", answer)
		return removed
	}
	askedTwice := qualification.falls()
	if askedTwice {
		lost := qualification.put(t, self.world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/member-remove", Count: 1})
		unanswered := remove()
		lost()
		if unanswered.Ok || unanswered.Denied || unanswered.DeniedAlready || unanswered.Revocation != nil || unanswered.Message == "" {
			t.Fatalf("Ana's app says of a removal nobody answered: %+v", unanswered)
		}
		if model.GetNetworkMemberOfUser(ctx, self.team.NetworkId, self.cleo.UserId) != nil {
			t.Error("the removal whose answer was lost left Cleo a member")
		}
	}
	pending := qualification.falls()
	lost := func() {}
	if pending {
		lost = qualification.put(t, self.world, userLostStatement(self.anaPhone.Core().Identity().ClientId))
	}
	removed := remove()
	lost()
	if !removed.Ok || removed.Denied == askedTwice || removed.DeniedAlready != askedTwice || removed.Revocation == nil ||
		removed.Revocation.Pending != pending || pending != (removed.Revocation.EntryVersion == 0) {
		t.Fatalf("Ana's app removes Cleo, asked twice %t and the signature's answer lost %t: %+v", askedTwice, pending, removed)
	}
	for _, device := range self.cleo.Devices() {
		self.team.Retire(device)
	}
	entryVersion := removed.Revocation.EntryVersion
	if pending {
		userPostAgain(ctx, t, self.anaPhone.Core())
		entryVersion = userTeamTip(ctx, t, self.ana)
	}
	if state, err := self.ana.Follower().Client().WaitFor(ctx, entryVersion); err != nil || state.Member(self.cleo.MemberId) != nil {
		t.Fatalf("Ana's laptop still has Cleo in the team: %v", err)
	}
	newest := self.notes[len(self.notes)-1]
	content := newest.content + "Ana added the lighthouse.\n"
	held, cancel := context.WithTimeout(ctx, userTeam5HeldTimeout)
	written, err := self.repo.Write(held, &sidecar.EvsWriteArgs{
		Path: userTeam5NotesPath, Content: strings.NewReader(content), Size: int64(len(content)), Versioning: sidecar.EvsVersioningOn,
	})
	cancel()
	if err == nil || written != nil {
		t.Fatalf("a write landed before the generation that leaves Cleo out: %+v", written)
	}
	self.readNewest(ctx, t, userTeam5NotesPath, newest.content, newest.signer)
	if err := self.world.Start(WorldBlockGkm); err != nil {
		t.Fatal(err)
	}

	version := self.write(ctx, t, userTeam5NotesPath, content)
	key, err := self.ana.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || key == nil || key.Generation() <= before.Generation() || key.Cause() != sidecar.GkmCauseRemove ||
		key.Auth().GetVersion() < entryVersion {
		t.Fatalf("Ana's write is not under a generation that leaves Cleo out: %v", err)
	}
	laptopFiles, err := self.cleoLaptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	self.refused(ctx, t, "Cleo's laptop", laptopFiles, version)
	self.refused(ctx, t, "Cleo's phone", phoneFiles, version)
	for _, core := range []*sidecar.Sidecar{self.cleoLaptop.Sidecar(), self.cleoPhone.Core()} {
		if core.GkmHeldKey(repoId, key.Generation()) != nil {
			t.Error("a device of Cleo's holds the generation that leaves her out")
		}
	}
}

// Nobody has written the outline since Cleo left, so it still opens with a key she held. Ana's terminal rewrites it
// under the new generation, and counts the notes as rewritten already.
func (self *userTeam5People) rewriteOutline(ctx context.Context, t testing.TB) {
	t.Helper()
	repoId := self.repo.RepoId()
	key, err := self.ana.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || key == nil {
		t.Fatalf("read the report's generation: %v", err)
	}
	self.anaTerminal.AwaitConfig(ctx, t, self.ana.Follower().Client().Pin().GetVersion())
	started, err := self.anaTerminal.run(ctx, "evs", "rekey", repoId.String())
	if err != nil {
		t.Fatalf("start the rewrite at Ana's terminal: %v\n%s", err, self.anaTerminal.recentLogs())
	}
	if !strings.Contains(started, fmt.Sprintf("rekey to generation %d", key.Generation())) {
		t.Fatalf("Ana's terminal started %q, want generation %d", started, key.Generation())
	}
	status := ""
	awaitPassiveVaultWithinT3(t, ctx, userTeam5RekeyTimeout, "the rewrite of the outline", func(wait context.Context) (bool, error) {
		var err error
		if status, err = self.anaTerminal.run(wait, "evs", "rekey", repoId.String(), "--status"); err != nil {
			return false, err
		}
		if strings.Contains(status, ", stopped") {
			return false, fmt.Errorf("the job stopped: %s", status)
		}
		return strings.Contains(status, ", done"), nil
	})
	self.closing.Screens().Showed("ana's laptop", "ur evs rekey", status)
	self.closing.Screens().Says("ana's laptop", "ur evs rekey", "1 file(s) rewritten in 1 push(es), 1 already of the generation")

	terminalId := self.anaTerminal.Binding.SidecarId
	outline := self.readNewest(ctx, t, userTeam5OutlinePath, strings.Repeat("The outline of the report.\n", 64), terminalId)
	info := readUserTeam5Version(ctx, t, self.repo, outline)
	commits, err := self.files.Verifier().Walk(ctx, repoId, info.RefId, 0, sidecar.EvsChainStart(repoId, info.RefId), info.CommitVersion)
	if err != nil || len(commits) == 0 {
		t.Fatalf("walk the report's log to the rewrite: %v", err)
	}
	if push := commits[len(commits)-1].Statement.Push; push.GetGeneration() != key.Generation() || !bytes.Equal(push.GetPushId(), info.PushId.Bytes()) {
		t.Fatalf("the rewrite is under generation %d, want %d", push.GetGeneration(), key.Generation())
	}
}

//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-5's hosted repo path. A member's late SDK phone opens encrypted history,
// writes a revision and loses access to the next generation after revocation.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Ana shares a report with Cleo, who reads and edits it from a new phone. Ana
// revokes the repo grant and removes Cleo from the team after writing again.
func TestE2eUserTeam5HostedSdkRepo(t *testing.T) {
	runUserTeam5HostedRepo(t, false, nil)
}

// Cleo's devices and tagged agent read shared history before losing repo
// access. Ben edits the outline under the covering key and sponsors the agent.
func TestE2eUserTeam5(t *testing.T) {
	runUserTeam5HostedRepo(t, true, newUserTeam5Qualification(t))
}

const (
	userTeam5AgentTag         = "report-reader"
	userTeam5BeforePhoneEdit  = "before Cleo's signed edit"
	userTeam5AfterTabletJoin  = "after Cleo's tablet joined"
	userTeam5AfterTeamRemoval = "after Cleo's signed team removal"
	// the effect the close holds to one version for each write that landed
	userTeam5VersionEffect = "file version"
)

type userTeam5Qualification struct {
	checkpoint   string
	verifiedCuts int
	storeFaults  atomic.Int64
	completed    bool
}

func newUserTeam5Qualification(t *testing.T) *userTeam5Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("TEAM-5 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	qualification := &userTeam5Qualification{}
	chaos := chaosMode == "1"
	wantCuts := 0
	if chaos {
		checkpoints := [...]string{userTeam5BeforePhoneEdit, userTeam5AfterTabletJoin, userTeam5AfterTeamRemoval}
		qualification.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if storeFaults := qualification.storeFaults.Load(); !qualification.completed ||
			qualification.verifiedCuts != wantCuts || storeFaults != 0 {
			t.Fatalf("TEAM-5 finished=%t, verified %d EVS cuts (want %d), and observed %d extra store faults",
				qualification.completed, qualification.verifiedCuts, wantCuts, storeFaults)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-5","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, chaos, qualification.verifiedCuts)
	})
	return qualification
}

// Shares the tested hosted setup and primary write across both TEAM-5 selectors.
func runUserTeam5HostedRepo(t *testing.T, collaborate bool, qualification *userTeam5Qualification) {
	requireUserSdkFixture(t)
	var closing *caseClose
	if collaborate {
		closing = newCaseClose(t, "TEAM-5", nil)
		closing.leaveOut("the case moves no metered file", sidecartest.CaseCheckMoney)
		closing.leaveOut("the case checks each signed statement as it lands", sidecartest.CaseCheckRecord)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if qualification != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				qualification.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "shared-report"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		if collaborate {
			settings.Tags = []string{userTeam5AgentTag}
		}
		// The team uses explicit repo grants for its general repos.
		settings.Grants = []string{
			`{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}`,
		}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "set up Ana's team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		member, laptop := addUserTeam5Member(ctx, t, world, team, ana, "cleo")

		repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create Ana's report repo: %v", err)
		}
		repoId := repo.RepoId()
		sdkRepoId, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		const path = "reports/notes.txt"
		const notesLine = "Initial notes for the team's fixture report."
		initial := strings.Repeat(notesLine+"\n", 2048)
		second := initial[:1024] + "2" + initial[1025:]
		cleoEdit := second[:2048] + "3" + second[2049:]
		afterRevoke := cleoEdit[:4096] + "4" + cleoEdit[4097:]
		writeForAna := func(content string) *sidecar.EvsWriteResult {
			t.Helper()
			return writeUserTeam5Version(ctx, t, repo, path, content)
		}
		first := writeForAna(initial)
		secondAck := writeForAna(second)
		anaId := ana.Sidecar().Identity().SidecarId
		laptopId := laptop.Sidecar().Identity().SidecarId
		requireUserTeamRepoRights(t, laptop.Follower().VerifiedState(), laptopId, repoId, false)
		grant, err := team.Grant(ctx, ana, repoId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("Ana grants Cleo read and write access: %v", err)
		}
		requireUserTeamRepoRights(t, laptop.Follower().VerifiedState(), laptopId, repoId, true)
		if _, err := worldKeysAwaitGeneration(ctx, laptop, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Cleo's first device receives its repo key: %v", err)
		}

		// Cleo's existing device approves her new phone as the same team member.
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(member.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		phoneConfig := approveUserTeam5Phone(ctx, t, laptop, phone, member, repoId, grant)
		phoneIdentity := phone.app.Core().Identity()
		phoneEvs := phone.app.GetEvs()
		phoneClient := phone.app.Core().EvsClient()
		if phoneEvs == nil || phoneClient == nil {
			t.Fatal("Cleo's phone has no SDK repo client")
		}
		// The signed grant may reach the phone before its independent GKM delivery.
		userTeam1AwaitReadable(ctx, t, phoneClient.Repo(repoId), path, secondAck.PathVersion)
		for _, version := range []struct {
			ack  *sidecar.EvsWriteResult
			body string
		}{
			{ack: first, body: initial},
			{ack: secondAck, body: second},
		} {
			opened := userFindRead(ctx, t, phoneEvs, sdkRepoId, path, int64(version.ack.PathVersion))
			if string(opened.Data) != version.body || opened.CommitVersion != int64(version.ack.Version) ||
				opened.SignerSidecarId == nil || opened.SignerSidecarId.String() != anaId.String() {
				t.Fatalf("Cleo opened a different body or signer for history version %d", version.ack.PathVersion)
			}
		}
		qualification.checkEvsAvailability(ctx, t, world, userTeam5BeforePhoneEdit, "Cleo's first phone",
			phone.app.Core(), phoneClient.Repo(repoId), userTeam5Version{path: path, ack: secondAck, content: second, signer: anaId})
		s12SdkResult(ctx, t, "write Cleo's edit", func(callback sdk.SidecarResultCallback) {
			phoneEvs.Write(sdkRepoId, path, []byte(cleoEdit), sidecar.EvsVersioningOn, callback)
		})
		var edited bytes.Buffer
		before, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &edited)
		if err != nil || before == nil || edited.String() != cleoEdit || before.SignerSidecarId != phoneIdentity.SidecarId ||
			before.Version != secondAck.PathVersion+1 {
			t.Fatalf("Ana did not read Cleo's signed edit: %v", err)
		}
		previous := &sidecar.EvsWriteResult{PushId: before.PushId, Version: before.CommitVersion, PathVersion: before.Version}
		var readers *userTeam5Collaboration
		if collaborate {
			secondPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(member.Root, "Bearer "), sdk.SidecarComponentEvs)
			defer secondPhone.close(t)
			approveUserTeam5Phone(ctx, t, laptop, secondPhone, member, repoId, grant)
			history := []userTeam5Version{
				{path: path, ack: first, content: initial, signer: anaId},
				{path: path, ack: secondAck, content: second, signer: anaId},
				{path: path, ack: previous, content: cleoEdit, signer: phoneIdentity.SidecarId},
			}
			readers = prepareUserTeam5Collaboration(ctx, t, world, team, member, ana, repo, laptop, phone, secondPhone, history, qualification)
		}
		oldKey, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || oldKey == nil {
			t.Fatalf("read Ana's generation before removal: %v", err)
		}

		revoked, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
			RepoId: repoId.Bytes(), Subject: member.MemberId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Ana removes Cleo from the repo: %v", err)
		}
		removedState, err := phoneConfig.WaitFor(ctx, revoked.GetVersion())
		if err != nil {
			t.Fatalf("apply the repo's revocation on the phone: %v", err)
		}
		requireUserTeamRepoRights(t, removedState, phoneIdentity.SidecarId, repoId, false)
		requireUserTeamRepoRights(t, laptop.Follower().VerifiedState(), laptopId, repoId, false)

		latest := writeForAna(afterRevoke)
		key, err := worldKeysAwaitGeneration(ctx, ana, repoId, oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || key == nil || key.Generation() != oldKey.Generation()+1 || key.GroupId() != oldKey.GroupId() ||
			key.Cause() != sidecar.GkmCauseRemove || key.Auth().GetVersion() < revoked.GetVersion() || bytes.Equal(key.Commitment(), oldKey.Commitment()) {
			t.Fatalf("Ana's next write did not use a new REMOVE generation: %v", err)
		}
		chain := storedEvsRemovalChain(t, ctx, world, repoId, before.RefId, ana.Sidecar().Identity(), latest, previous, key, revoked.GetVersion())
		if len(chain) != 1 || chain[0].header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT ||
			chain[0].header.BodyLength != uint64(len(afterRevoke)) || chain[0].header.BaseRecordId != (sidecar.Id{}) || !chain[0].introduced {
			t.Fatal("the first write after repo revocation did not store a full checkpoint")
		}
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		phoneEvs.ReadVersion(sdkRepoId, path, int64(latest.PathVersion), callback)
		select {
		case reply := <-results:
			if reply.Error != nil || reply.Result == nil || reply.Result.Ok || len(reply.Result.Data) != 0 {
				t.Fatalf("Cleo's phone did not refuse the post-revocation version: %v", reply.Error)
			}
			if reply.Result.Code != "EVS_SCOPE" && !strings.Contains(reply.Result.Message, string(sidecar.ServiceCodeScopeRefused)) {
				t.Fatalf("the phone refused for a different reason: %s (%s)", reply.Result.Message, reply.Result.Code)
			}
		case <-ctx.Done():
			t.Fatalf("wait for the SDK's repo refusal: %v", ctx.Err())
		}
		latestVersion := userTeam5Version{path: path, ack: latest, content: afterRevoke, signer: anaId}
		if readers != nil {
			readers.checkRepoRemoval(ctx, t, world, repo, revoked, key, latestVersion)
		}

		removed, err := team.RemoveMember(ctx, team.Owner, ana, member)
		if err != nil {
			t.Fatalf("Ana removes Cleo from the team: %v", err)
		}
		ownerState, err := ana.Follower().Client().WaitFor(ctx, removed.GetVersion())
		if err != nil || ownerState.Member(member.MemberId) != nil {
			t.Fatalf("the team's verified state still includes Cleo after removal: %v", err)
		}
		if readers != nil {
			readers.checkTeamRemoval(ctx, t, world, repoId, member.MemberId, removed, ownerState)
			readers.reassignAgentSponsor(ctx, t, world, team, ana, repoId, member.MemberId, removed)
			qualification.checkEvsAvailability(ctx, t, world, userTeam5AfterTeamRemoval, "Ben's device",
				readers.ben.Sidecar(), readers.benRepo, latestVersion)
		}
		if closing != nil {
			closing.Plant(world.T3().Net().Capture(), "a line of the report", notesLine)
			closing.Screens().Showed("cleo's phone", "the report", second)
			closing.Screens().Says("cleo's phone", "the report", notesLine)
			for _, landed := range []*sidecar.EvsWriteResult{first, secondAck, previous, latest} {
				closing.Effects().Did(userTeam5VersionEffect, landed.PushId.String())
			}
			closing.Effects().Read(userTeam5VersionEffect, func(readCtx context.Context) ([]string, error) {
				history, err := repo.History(readCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
				if err != nil {
					return nil, err
				}
				pushIds := []string{}
				for _, version := range history.Versions {
					pushIds = append(pushIds, version.PushId.String())
				}
				return pushIds, nil
			})
			closing.finish(ctx, t)
		}
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// Uses the Team invitation, account acceptance, and signed device admission.
func addUserTeam5Member(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device, name string) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatalf("create %s's fixture account: %v", name, err)
	}
	invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite %s to the team: %v", name, err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts the team invitation: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, ana, member); err != nil {
		t.Fatalf("admit %s as a team member: %v", name, err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatalf("%s enrolls a first device through the invitation: %v", name, err)
	}
	return member, devices[0]
}

// Confirms Cleo's already-enrolled phone with her existing consented device.
func approveUserTeam5Phone(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, phone *userSdkPhone,
	member *WorldTeamMember, repoId sidecar.Id, grant *bridge.AuthPin,
) *sidecar.ConfigClient {
	t.Helper()
	core := phone.app.Core()
	identity := core.Identity()
	laptopIdentity := laptop.Sidecar().Identity()
	if identity == nil || identity.SidecarId == laptopIdentity.SidecarId || identity.NetworkId != laptopIdentity.NetworkId || core.Admitted() {
		t.Fatal("Cleo's phone must start with its own unadmitted team identity")
	}
	approval, err := laptop.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: member.MemberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatalf("open Cleo's device approval: %v", err)
	}
	if err := laptop.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve Cleo's new phone: %v", err)
	}
	follower := core.ConfigFollower()
	if follower == nil {
		t.Fatal("Cleo's phone has no config follower")
	}
	client, err := follower.WaitStanding(ctx)
	if err != nil {
		t.Fatalf("Cleo's phone follows the team: %v", err)
	}
	state, err := client.WaitFor(ctx, grant.GetVersion())
	if err != nil || state == nil || !state.OnChain(grant) {
		t.Fatalf("apply the repo grant on the phone: %v", err)
	}
	acl, err := state.Acl()
	if err != nil || !acl.ConsentedFor(identity.SidecarId, member.MemberId) {
		t.Fatalf("Cleo's phone did not verify its signed consent: %v", err)
	}
	requireUserTeamRepoRights(t, state, identity.SidecarId, repoId, true)
	return client
}

// One expected signed file version in the shared team repo.
type userTeam5Version struct {
	path    string
	ack     *sidecar.EvsWriteResult
	content string
	signer  sidecar.Id
}

// Commits the shared team's changes using ordinary retained history.
func writeUserTeam5Version(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, content string) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content)), Versioning: sidecar.EvsVersioningOn})
	if err != nil || ack == nil {
		t.Fatalf("write %s in the team repo: %v", path, err)
	}
	return ack
}

// Checks the observer's own signed read, including the first writer's identity.
func readUserTeam5Version(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, want userTeam5Version) *sidecar.EvsFileInfo {
	t.Helper()
	var data bytes.Buffer
	info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: want.path, Version: want.ack.PathVersion, Fresh: true}, &data)
	if err != nil || info == nil || info.CommitVersion != want.ack.Version || info.Version != want.ack.PathVersion ||
		info.PushId != want.ack.PushId || info.SignerSidecarId != want.signer || data.String() != want.content {
		t.Fatalf("verify the signed team file %s at commit %d: %v", want.path, want.ack.Version, err)
	}
	return info
}

// Stops the private EVS while a separately admitted device opens a signed revision.
func (self *userTeam5Qualification) checkEvsAvailability(ctx context.Context, t testing.TB, world *World,
	checkpoint, readerName string, reader *sidecar.Sidecar, repo *sidecar.EvsRepo, want userTeam5Version,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	identity := reader.Identity()
	if identity == nil || !reader.Admitted() || identity.SidecarId == want.signer {
		t.Fatalf("%s must have its own signed admission to witness EVS recovery %s", readerName, checkpoint)
	}
	verify := func() *sidecar.EvsFileInfo {
		t.Helper()
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return readUserTeam5Version(step, t, repo, want)
	}
	before := verify()
	evs := world.Block(WorldBlockEvs)
	run := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS %s: %v", checkpoint, err)
	}
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	var data bytes.Buffer
	info, err := repo.ReadVersion(step, &sidecar.EvsReadArgs{Path: want.path, Version: want.ack.PathVersion, Fresh: true}, &data)
	cancel()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || data.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("%s did not see a retryable EVS 503 with zero bytes %s: %v", readerName, checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != run {
		t.Fatalf("the private EVS did not stay stopped until %s witnessed the outage %s", readerName, checkpoint)
	}
	t.Logf("TEAM-5 %s observed a retryable EVS 503 with zero bytes %s", readerName, checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS %s: %v", checkpoint, err)
	}
	if evs.RunCount() != run+1 {
		t.Fatalf("the private EVS did not start exactly one new run %s", checkpoint)
	}
	after := verify()
	if before.Path != want.path || after.Path != want.path || before.RefId == (sidecar.Id{}) || before.RefId != after.RefId {
		t.Fatalf("%s did not recover the original signed path and ref %s", readerName, checkpoint)
	}
	t.Logf("TEAM-5 %s recovered the exact bytes of %s at signed commit %d with push %s and signer %s %s",
		readerName, want.path, after.CommitVersion, after.PushId, after.SignerSidecarId, checkpoint)
	self.verifiedCuts++
}

// A device's signed repo reader and original client credential.
type userTeam5Reader struct {
	core      *sidecar.Sidecar
	repo      *sidecar.EvsRepo
	sidecarId sidecar.Id
	bearer    string
}

// The additional readers, Ben's independent writer, and Cleo's downloaded file.
type userTeam5Collaboration struct {
	cleoReaders []userTeam5Reader
	agent       userTeam5Reader
	benMember   *WorldTeamMember
	ben         *sidecart3.T3Device
	benRepo     *sidecar.EvsRepo
	outline     userTeam5Version
	outlineRef  sidecar.Id
	localPath   string
	localBytes  []byte
}

// Enrolls the late tablet only after both files have landed. No fixture
// copies a group key into a member device.
func prepareUserTeam5Collaboration(ctx context.Context, t testing.TB, world *World, team *WorldTeam, cleo *WorldTeamMember,
	ana *sidecart3.T3Device, repo *sidecar.EvsRepo, laptop *sidecart3.T3Device, firstPhone, secondPhone *userSdkPhone, history []userTeam5Version,
	qualification *userTeam5Qualification,
) *userTeam5Collaboration {
	t.Helper()
	repoId := repo.RepoId()
	benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
	benGrant, err := team.Grant(ctx, ana, repoId, benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil || benGrant == nil {
		t.Fatalf("Ana grants Ben a separate writer's role: %v", err)
	}
	benState := ben.Follower().VerifiedState()
	if benState == nil || !benState.OnChain(benGrant) {
		t.Fatal("Ben did not independently verify his own writer grant")
	}
	requireUserTeamRepoRights(t, benState, ben.Sidecar().Identity().SidecarId, repoId, true)
	outline := userTeam5Version{
		path:    "reports/outline.txt",
		content: strings.Repeat("Outline for the shared report.\n", 2600),
		signer:  ana.Sidecar().Identity().SidecarId,
	}
	outline.ack = writeUserTeam5Version(ctx, t, repo, outline.path, outline.content)
	history = append(history, outline)
	key, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || key == nil {
		t.Fatalf("read the repo generation already in use: %v", err)
	}
	tablets, err := team.EnrollMemberDevices(ctx, cleo, 1, "cleo-tablet")
	if err != nil {
		t.Fatalf("enroll Cleo's later tablet: %v", err)
	}
	tablet := tablets[0]
	tabletCore := tablet.Sidecar()
	tabletIdentity := tabletCore.Identity()
	if tabletIdentity == nil || tabletCore.Admitted() || tabletCore.GkmRepoKeyHeld(repoId) ||
		ana.Follower().VerifiedState().SidecarRow(tabletIdentity.SidecarId) != nil {
		t.Fatal("Cleo's tablet must start enrolled without signed admission or a held repo key")
	}
	if err := team.AdmitMemberDevices(ctx, cleo, nil, tablets); err != nil {
		t.Fatalf("approve Cleo's tablet through her existing team device: %v", err)
	}
	tabletState := tablet.Follower().VerifiedState()
	if tabletState == nil {
		t.Fatal("Cleo's tablet has no verified config after admission")
	}
	tabletRow := tabletState.SidecarRow(tabletIdentity.SidecarId)
	if tabletRow == nil || !bytes.Equal(tabletRow.GetMemberId(), cleo.MemberId.Bytes()) ||
		!worldAdmissionKeyEqual(tabletState.IdentityKey(tabletIdentity.SidecarId), tabletIdentity.IdentityPublicKey) {
		t.Fatal("Cleo's tablet did not verify its own signed member admission")
	}
	for _, device := range []*sidecart3.T3Device{ben, tablet} {
		if _, err := worldKeysAwaitGeneration(ctx, device, repoId, key.Generation(), defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s asks for its already-published repo generation: %v", device.Name, err)
		}
		held, err := device.Gkm.RepoKey(ctx, repoId, key.Generation())
		if err != nil || held == nil || !bytes.Equal(held.Commitment(), key.Commitment()) {
			t.Fatalf("%s did not open its own delivery of the original generation: %v", device.Name, err)
		}
	}
	api := world.T3().Api()
	laptopClient, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	tabletClient, err := tablet.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	benClient, err := ben.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	cores := []*sidecar.Sidecar{laptop.Sidecar(), firstPhone.app.Core(), secondPhone.app.Core(), tabletCore}
	clients := []*sidecar.EvsClient{laptopClient, firstPhone.app.Core().EvsClient(), secondPhone.app.Core().EvsClient(), tabletClient}
	seen := map[sidecar.Id]bool{}
	readers := make([]userTeam5Reader, 0, len(cores))
	for index, core := range cores {
		identity := core.Identity()
		if identity == nil || seen[identity.SidecarId] || clients[index] == nil {
			t.Fatal("Cleo's devices must use distinct enrolled identities and live EVS clients")
		}
		seen[identity.SidecarId] = true
		token := api.ClientToken(identity.ClientId)
		if token == "" {
			t.Fatal("the private API did not record this device's own enrolled client")
		}
		reader := userTeam5Reader{core: core, repo: clients[index].Repo(repoId), sidecarId: identity.SidecarId, bearer: "Bearer " + token}
		requireUserLife4Identity(ctx, t, api, identity.SidecarId, reader.bearer, true)
		userTeam1AwaitReadable(ctx, t, reader.repo, outline.path, outline.ack.PathVersion)
		for _, version := range history {
			readUserTeam5Version(ctx, t, reader.repo, version)
		}
		readers = append(readers, reader)
	}
	benRepo := benClient.Repo(repoId)
	outlineInfo := readUserTeam5Version(ctx, t, benRepo, outline)
	var saved bytes.Buffer
	info, err := tabletClient.Repo(repoId).ReadVersion(ctx, &sidecar.EvsReadArgs{Path: outline.path, Version: outline.ack.PathVersion, Fresh: true}, &saved)
	if err != nil || info == nil || info.PushId != outline.ack.PushId || saved.String() != outline.content {
		t.Fatalf("Cleo downloads the verified old outline: %v", err)
	}
	localPath := filepath.Join(t.TempDir(), "cleo-downloaded-outline.txt")
	if err := os.WriteFile(localPath, saved.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Log("both phones, the laptop and the later tablet read the same signed shared history")
	qualification.checkEvsAvailability(ctx, t, world, userTeam5AfterTabletJoin, "Cleo's late tablet",
		tabletCore, tabletClient.Repo(repoId), outline)
	agent := prepareUserTeam5Agent(ctx, t, world, team, ana, repoId, cleo.MemberId, history[0])
	return &userTeam5Collaboration{
		cleoReaders: readers, agent: agent, benMember: benMember, ben: ben, benRepo: benRepo, outline: outline, outlineRef: outlineInfo.RefId,
		localPath: localPath, localBytes: bytes.Clone(saved.Bytes()),
	}
}

// The team enrolls a fresh agent, assigns Cleo as its sponsor, and grants
// just that agent read access after Ana's historical revision is committed.
func prepareUserTeam5Agent(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device,
	repoId, cleoMemberId sidecar.Id, version userTeam5Version,
) userTeam5Reader {
	t.Helper()
	tagId, ok := team.TagId(userTeam5AgentTag)
	if !ok {
		t.Fatal("the team policy does not name the report reader tag")
	}
	devices, err := team.AddTagged(ctx, ana, userTeam5AgentTag, 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("enroll and admit one tagged report agent: %v", err)
	}
	device := devices[0]
	core := device.Sidecar()
	identity := core.Identity()
	follower := device.Follower()
	if follower == nil || follower.Client() == nil {
		t.Fatal("the tagged agent has no independent verified config follower")
	}
	state := follower.VerifiedState()
	if identity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) || state == nil {
		t.Fatal("the report agent did not verify its own team enrollment")
	}
	agentId := identity.SidecarId
	row := state.SidecarRow(agentId)
	if row == nil || row.GetRevokedAt() != 0 || len(row.GetMemberId()) != 0 || len(row.GetTagIds()) != 1 ||
		len(row.GetDelegationId()) != 0 || !bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) ||
		!worldAdmissionKeyEqual(state.IdentityKey(agentId), identity.IdentityPublicKey) ||
		core.GkmRepoKeyHeld(repoId) {
		t.Fatal("the report agent did not start with a distinct signed tagged admission and an empty repo keychain")
	}
	requireUserTeamRepoRights(t, state, agentId, repoId, false)
	bearer := device.Bearer()
	requireUserLife4Identity(ctx, t, world.T3().Api(), agentId, bearer, true)

	sponsored, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_SPONSOR_SET, &protocol.SponsorSet{
		SidecarId: agentId.Bytes(), SponsorMemberId: cleoMemberId.Bytes(),
	})
	if err != nil || sponsored == nil {
		t.Fatalf("Ana names Cleo as the report agent's sponsor: %v", err)
	}
	state = follower.VerifiedState()
	sponsorId, hasSponsor := state.Sponsor(agentId)
	if !state.OnChain(sponsored) || !hasSponsor || sponsorId != cleoMemberId {
		t.Fatal("the report agent did not independently verify Cleo as its signed sponsor")
	}
	requireUserTeamRepoRights(t, state, agentId, repoId, false)

	grant, err := team.Grant(ctx, ana, repoId, agentId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	if err != nil || grant == nil {
		t.Fatalf("Ana grants the report agent read access: %v", err)
	}
	state = follower.VerifiedState()
	if !state.OnChain(grant) {
		t.Fatal("the agent did not independently verify its own repo grant")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	for _, audience := range []sidecar.AclTokenAudience{sidecar.AclTokenAudienceEvs, sidecar.AclTokenAudienceGkm} {
		rights := acl.EvsAccess(sidecar.AclSidecarSubject(agentId), repoId, audience, time.Now()).Rights
		if !rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) {
			t.Fatalf("the report agent lacks an independent read-only repo grant for audience %d", audience)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the report agent did not receive an authorized repo key: %v", err)
	}
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := evs.Repo(repoId)
	opened := readUserTeam5Version(ctx, t, repo, version)
	if opened.HeadVersion <= opened.CommitVersion {
		t.Fatal("the report agent did not verify a head newer than the original revision")
	}

	// The agent's verified commit names the exact generation used to seal
	// this revision. A newer opened key can reach it through the ladder.
	walked, err := evs.Verifier().Walk(ctx, repoId, opened.RefId, 0, sidecar.EvsChainStart(repoId, opened.RefId), opened.CommitVersion)
	if err != nil || len(walked) == 0 {
		t.Fatalf("the report agent did not verify the log through the original commit: %v", err)
	}
	commit := walked[len(walked)-1]
	push := commit.Statement.Push
	if commit.Version != opened.CommitVersion || !bytes.Equal(push.GetPushId(), opened.PushId.Bytes()) ||
		!bytes.Equal(push.GetSignerSidecarId(), version.signer.Bytes()) || push.GetGeneration() == 0 {
		t.Fatal("the signed EVS commit does not match the historical file read")
	}
	held, err := device.Gkm.RepoKey(ctx, repoId, push.GetGeneration())
	if err != nil || held == nil || held.RepoId() != repoId || held.Generation() != push.GetGeneration() ||
		!bytes.Equal(held.GroupId().Bytes(), push.GetGroupId()) || !bytes.Equal(held.Commitment(), push.GetGenerationCommitment()) {
		t.Fatalf("the agent's exact GKM generation does not match the original signed commit: %v", err)
	}
	verifyUserTeam5AgentWrap(ctx, t, device, held, grant)
	t.Logf("Cleo's tagged agent verified its signed ReaderWrap for generation %d and read Ana's original revision of %s at commit %d",
		held.Generation(), version.path, version.ack.Version)

	// Settle this separate holder removal before the original Cleo removal
	// checks capture the baseline generation for their next two writes.
	before, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || before == nil {
		t.Fatalf("read Ana's current generation before removing the agent's grant: %v", err)
	}
	revoked, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
		RepoId: repoId.Bytes(), Subject: agentId.Bytes(),
	})
	if err != nil || revoked == nil {
		t.Fatalf("Ana removes the report agent's independent repo grant: %v", err)
	}
	state = follower.VerifiedState()
	if !state.OnChain(revoked) {
		t.Fatal("the report agent did not independently verify its signed repo revocation")
	}
	requireUserTeamRepoRights(t, state, agentId, repoId, false)
	key, err := ana.Gkm.EnsureWritable(ctx, repoId)
	if err != nil || key == nil || key.Generation() != before.Generation()+1 || key.GroupId() != before.GroupId() ||
		key.Cause() != sidecar.GkmCauseRemove || key.Auth().GetVersion() < revoked.GetVersion() ||
		bytes.Equal(key.Commitment(), before.Commitment()) {
		t.Fatalf("the report agent's repo revocation did not reach a covering REMOVE generation: %v", err)
	}
	return userTeam5Reader{core: core, repo: repo, sidecarId: agentId, bearer: bearer}
}

// Checks the exact group, generation, recipient key and signer authority on a
// late ReaderWrap served to the tagged agent using its own credentials.
func verifyUserTeam5AgentWrap(ctx context.Context, t testing.TB, device *sidecart3.T3Device, key *sidecar.EvsRepoKey, grant *bridge.AuthPin) {
	t.Helper()
	core := device.Sidecar()
	agentId := core.Identity().SidecarId
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	repoId, groupId, generation := key.RepoId(), key.GroupId(), key.Generation()
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: repoId, Role: sidecar.GkmScopeRoleRead}})

	reply, err := gkm.Generations(ctx, repoId, groupId, generation-1)
	if err != nil || len(reply.GetGenerations()) == 0 {
		t.Fatalf("fetch the historical GenRotate with the agent's own GKM credentials: %v", err)
	}
	genBytes, err := proto.Marshal(reply.GetGenerations()[0])
	if err != nil {
		t.Fatal(err)
	}
	state := device.Follower().VerifiedState()
	keys := sidecar.GkmIdentityKeys(state)
	gen, err := sidecar.ParseGenRotate(genBytes, groupId, generation, keys)
	if err != nil || !bytes.Equal(gen.Rotate.GetRepoId(), repoId.Bytes()) ||
		!bytes.Equal(gen.Rotate.GetCommitment(), key.Commitment()) || !proto.Equal(gen.Rotate.GetAuth(), key.Auth()) ||
		!state.OnChain(gen.Rotate.GetAuth()) || gen.Rotate.GetAuth().GetVersion() >= grant.GetVersion() {
		t.Fatalf("verify the repo, commitment and authorization of the historical GenRotate: %v", err)
	}

	signedReaderKey, err := gkm.ReaderKey(ctx, agentId)
	if err != nil {
		t.Fatalf("fetch the tagged agent's published ReaderKey: %v", err)
	}
	now := time.Now()
	readerKey, err := sidecar.GkmAdmittedReaderKey(state, signedReaderKey, agentId, now.UnixMilli())
	if err != nil {
		t.Fatalf("verify the published ReaderKey against the agent's signed admission: %v", err)
	}
	wraps, err := gkm.Wraps(ctx, repoId, groupId, generation, &sidecar.GkmWrapsQuery{
		Recipient: "s:" + hex.EncodeToString(agentId.Bytes()),
		Want:      readerKey.KeySha256[:8],
		Since:     now,
	})
	if err != nil || len(wraps.GetWraps()) == 0 {
		t.Fatalf("fetch the ReaderWrap addressed to the agent's own ReaderKey: %v", err)
	}
	delivery, err := sidecar.ParseGkmDelivery(wraps.GetWraps()[0], sidecar.GkmWrapTypeReader, keys)
	if err != nil {
		t.Fatalf("verify the tagged agent's ReaderWrap signature: %v", err)
	}
	if body := delivery.Body; !bytes.Equal(body.GetRecipient(), agentId.Bytes()) ||
		!bytes.Equal(body.GetRecipientKeySha256(), readerKey.KeySha256) ||
		sidecar.GkmDeliveryKind(body.GetDeliveryKind()) != sidecar.GkmDeliveryLate ||
		body.GetAuth().GetVersion() < grant.GetVersion() {
		t.Fatal("the ReaderWrap does not name the agent's ReaderKey as a late delivery covered by its repo grant")
	}
	verdict, err := sidecar.CheckDelivery(state, &sidecar.GkmDeliveryCheckArgs{
		RepoId: repoId, GroupId: groupId, Delivery: delivery, Generation: gen, Now: time.Now(),
	})
	if err != nil || !verdict.Passed() {
		t.Fatalf("judge the ReaderWrap's generation and signer authority at delivery: %s (%v)", verdict.Detail, err)
	}
}

// Ben reads Ana's new signed revision and commits the other file's first
// checkpoint under the covering REMOVE. Cleo's devices and agent receive neither.
func (self *userTeam5Collaboration) checkRepoRemoval(ctx context.Context, t testing.TB, world *World, anaRepo *sidecar.EvsRepo,
	revoked *bridge.AuthPin, key *sidecar.EvsRepoKey, latest userTeam5Version,
) {
	t.Helper()
	repoId := anaRepo.RepoId()
	benKey, err := worldKeysAwaitGeneration(ctx, self.ben, repoId, key.Generation(), defaultWorldKeysSettings())
	if err != nil || benKey == nil || benKey.Generation() != key.Generation() || benKey.Cause() != sidecar.GkmCauseRemove ||
		benKey.Auth().GetVersion() < revoked.GetVersion() || !bytes.Equal(benKey.Commitment(), key.Commitment()) {
		t.Fatalf("Ben did not receive the same covering REMOVE generation: %v", err)
	}
	readUserTeam5Version(ctx, t, self.benRepo, latest)
	benIdentity := self.ben.Sidecar().Identity()
	second := userTeam5Version{
		path: self.outline.path, content: self.outline.content[:4096] + "!" + self.outline.content[4097:], signer: benIdentity.SidecarId,
	}
	second.ack = writeUserTeam5Version(ctx, t, self.benRepo, second.path, second.content)
	chain := storedEvsRemovalChain(t, ctx, world, repoId, self.outlineRef, benIdentity, second.ack, self.outline.ack, benKey, revoked.GetVersion())
	if len(chain) != 1 || chain[0].header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT ||
		chain[0].header.BodyLength != uint64(len(second.content)) || chain[0].header.BaseRecordId != (sidecar.Id{}) || !chain[0].introduced {
		t.Fatal("Ben's first update of the other path did not store a full checkpoint after removal")
	}
	readUserTeam5Version(ctx, t, anaRepo, second)
	api := world.T3().Api()
	readScope := "repo:" + repoId.String() + ":r"
	for _, reader := range slices.Concat(self.cleoReaders, []userTeam5Reader{self.agent}) {
		follower := reader.core.ConfigFollower()
		if follower == nil || follower.Client() == nil {
			t.Fatal("each reader must still follow the team when repo access ends")
		}
		removed, err := follower.Client().WaitFor(ctx, revoked.GetVersion())
		if err != nil || removed == nil || !removed.OnChain(revoked) {
			t.Fatalf("a former reader did not verify the repo revocation: %v", err)
		}
		requireUserTeamRepoRights(t, removed, reader.sidecarId, repoId, false)
		requireUserTeam5ScopeDenied(ctx, t, reader.core, api.ServiceOrigin(WorldBlockGkm), readScope)
		origin := api.ServiceOrigin(WorldBlockEvs)
		requireUserTeam5ScopeDenied(ctx, t, reader.core, origin, readScope)
		for _, version := range []userTeam5Version{latest, second} {
			requireUserTeam5VersionRefused(ctx, t, reader.repo, version)
		}
		if reader.core.GkmHeldKey(repoId, key.Generation()) != nil {
			t.Fatal("a former reader stored the post-revocation generation")
		}
	}
	self.outline = second
	t.Log("both first writes after removal were full checkpoints, and Cleo's devices and agent were refused by the live repo and key scope gates")
}

// Requests a fresh repo-scoped service token after the verified repo grant ended.
func requireUserTeam5ScopeDenied(ctx context.Context, t testing.TB, core *sidecar.Sidecar, origin, scope string) {
	t.Helper()
	scopes := []string{scope}
	core.ForgetServiceToken(origin, scopes)
	token, granted, err := core.GrantedServiceToken(ctx, origin, scopes)
	if err == nil {
		if token == "" || slices.Contains(granted, scope) {
			t.Fatal("the fresh exchange did not return a token without the revoked repo scope")
		}
		return
	}
	if !userTeam5ExchangeScopeRefused(err) {
		t.Fatalf("the fresh exchange refused for a reason other than repo scope: %v", err)
	}
}

// Checks the exact new version after independent EVS and GKM scope denials.
// A missing rotated key can stop a normal read before it reaches the service.
func requireUserTeam5VersionRefused(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, version userTeam5Version) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var body bytes.Buffer
	info, err := repo.ReadVersion(step, &sidecar.EvsReadArgs{Path: version.path, Version: version.ack.PathVersion, Fresh: true}, &body)
	if info != nil || body.Len() != 0 || step.Err() != nil {
		t.Fatalf("Cleo's post-revocation read of %s yielded data or failed to settle: %v", version.path, err)
	}
	refusal, ok := sidecar.EvsErrorOf(err)
	evsScope := ok && refusal.Status == http.StatusForbidden && refusal.Code == protocol.EvsRefusalCode_EVS_REFUSAL_SCOPE
	if !evsScope && !userTeam5ExchangeScopeRefused(err) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
		t.Fatalf("Cleo's read of %s lacked a typed scope refusal or missing rotated key: %v", version.path, err)
	}
}

// Distinguishes an OAuth scope denial from stale credentials and transport failures.
func userTeam5ExchangeScopeRefused(err error) bool {
	var refusal *sidecar.SidecarApiError
	return errors.As(err, &refusal) && refusal.Route == "POST /oauth/token" && refusal.Status == http.StatusBadRequest && refusal.Code == "invalid_scope"
}

// Confirms the team's signed removal, old credential refusal, and surviving
// member access. Cleo retains the ordinary file she previously downloaded.
func (self *userTeam5Collaboration) checkTeamRemoval(ctx context.Context, t testing.TB, world *World, repoId, cleoMemberId sidecar.Id,
	removed *bridge.AuthPin, ownerState *sidecar.ConfigState,
) {
	t.Helper()
	if model.GetNetworkMember(ctx, server.Id(cleoMemberId)) != nil || !ownerState.OnChain(removed) {
		t.Fatal("Cleo's team removal did not reach both API state and the signed log")
	}
	api := world.T3().Api()
	for _, reader := range self.cleoReaders {
		if row := ownerState.SidecarRow(reader.sidecarId); row == nil || row.GetRevokedAt() != removed.GetVersion() {
			t.Fatal("the signed team removal did not revoke all of Cleo's devices")
		}
		requireUserLife4Identity(ctx, t, api, reader.sidecarId, reader.bearer, false)
	}
	benState := self.ben.Follower().VerifiedState()
	if benState == nil || !benState.OnChain(removed) || benState.Member(self.benMember.MemberId) == nil {
		t.Fatal("Ben did not independently verify that his own membership survived the removal")
	}
	requireUserTeamRepoRights(t, benState, self.ben.Sidecar().Identity().SidecarId, repoId, true)
	readUserTeam5Version(ctx, t, self.benRepo, self.outline)
	prior, err := os.ReadFile(self.localPath)
	if err != nil || !bytes.Equal(prior, self.localBytes) {
		t.Fatalf("Cleo could not reopen her previously downloaded local file: %v", err)
	}
	t.Log("Cleo's four original client credentials were refused after signed team removal. Ben still read the hosted repo, and Cleo kept the earlier download")
}

// The tagged agent keeps its admission and original credential across Cleo's
// departure. The agent and Ben independently verify the signed reassignment.
func (self *userTeam5Collaboration) reassignAgentSponsor(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device,
	repoId, cleoMemberId sidecar.Id, removed *bridge.AuthPin,
) {
	t.Helper()
	agent := self.agent
	follower := agent.core.ConfigFollower()
	if follower == nil || follower.Client() == nil {
		t.Fatal("the report agent lost its config follower during Cleo's removal")
	}
	state, err := follower.Client().WaitFor(ctx, removed.GetVersion())
	if err != nil || state == nil || !state.OnChain(removed) || state.Member(cleoMemberId) != nil {
		t.Fatalf("the report agent did not independently verify Cleo's signed departure: %v", err)
	}
	row := state.SidecarRow(agent.sidecarId)
	if row == nil || row.GetRevokedAt() != 0 || row.GetParkedAt() != 0 {
		t.Fatal("Cleo's departure did not leave the report agent standing")
	}
	if _, sponsored := state.Sponsor(agent.sidecarId); sponsored {
		t.Fatal("the report agent retained a named sponsor after Cleo's removal")
	}
	api := world.T3().Api()
	requireUserLife4Identity(ctx, t, api, agent.sidecarId, agent.bearer, true)

	reassigned, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_SPONSOR_SET, &protocol.SponsorSet{
		SidecarId: agent.sidecarId.Bytes(), SponsorMemberId: self.benMember.MemberId.Bytes(),
	})
	if err != nil || reassigned == nil {
		t.Fatalf("Ana reassigns the report agent to Ben: %v", err)
	}
	for _, observer := range []*sidecar.SidecarConfigFollower{follower, self.ben.Follower()} {
		state, err := observer.Client().WaitFor(ctx, reassigned.GetVersion())
		if err != nil || state == nil || !state.OnChain(reassigned) {
			t.Fatalf("an independent observer did not verify the sponsor reassignment: %v", err)
		}
		sponsor, sponsored := state.Sponsor(agent.sidecarId)
		after := state.SidecarRow(agent.sidecarId)
		if !sponsored || sponsor != self.benMember.MemberId || after == nil || after.GetRevokedAt() != 0 ||
			after.GetParkedAt() != 0 || !bytes.Equal(after.GetAdmissionSha256(), row.GetAdmissionSha256()) {
			t.Fatal("the signed reassignment did not preserve the tagged admission under Ben's sponsorship")
		}
		requireUserTeamRepoRights(t, state, agent.sidecarId, repoId, false)
	}
	requireUserLife4Identity(ctx, t, api, agent.sidecarId, agent.bearer, true)
	t.Log("Cleo's tagged agent stayed enrolled under its original credential and independently verified Ana's signed reassignment to Ben")
}

// The signed device view exposes both read and write rights only while the member grant stands.
func requireUserTeamRepoRights(t testing.TB, state *sidecar.ConfigState, deviceId sidecar.Id, repoId sidecar.Id, allowed bool) {
	t.Helper()
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	rights := acl.EvsAccess(sidecar.AclSidecarSubject(deviceId), repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if rights.Has(sidecar.AclEvsRead) != allowed || rights.Has(sidecar.AclEvsWrite) != allowed {
		t.Fatalf("repo rights at authorization pin %d were %v, want read and write %t", state.Pin().GetVersion(), rights, allowed)
	}
}

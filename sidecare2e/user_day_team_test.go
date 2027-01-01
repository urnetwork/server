//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-2 composes a single Acme Team's signed membership, EVS Git handoff,
// directory, partner share, team record and compute ledger. The IdP and
// payment processor are the same private fixtures as TEAM-2 and PAY-1.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// The week's work stays on one Team. Each handoff and charge retains the
// same member, device, agent and run identities when Ed leaves on Thursday.
func TestE2eUserDay2(t *testing.T) {
	qualification := userDay2QualificationFor(t)
	requireUserSdkFixture(t)
	t.Setenv("WARP_DOMAIN", userTeamIdpDomain)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git for the Team's worktree handoff")
	}
	var completed bool
	var recoveredBlock string
	closing := newTierWholeClose(t, "DAY-2", true)
	newWorld := func(t testing.TB) *computeLedgerWorld { return newUserDayTeamClosedWorld(t, closing) }
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		settings := DefaultWorldTeamSettings()
		settings.Name = "acme-week"
		settings.OwnerDeviceCount = 2
		settings.OwnerDeviceSettings = world.configureStripeBuyer
		settings.MemberDeviceSettings = turnOnUserTeamDirectory
		settings.Tags = []string{"ci"}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("start Acme's Team: %v", err)
		}
		ana := team.Owner.Devices()[0]
		ben, benDevice := userTeam3Admin(ctx, t, world.World, team, ana)
		cleo, cleoDevice := addUserDayTeamMember(ctx, t, world, team, ana, "cleo")
		ed, edDevice := addUserDayTeamMember(ctx, t, world, team, ana, "ed")
		edSidecarId := edDevice.Sidecar().Identity().SidecarId
		dee, deeDevice := joinUserDayTeamIdp(ctx, t, world, team, ana)
		for _, device := range []*sidecart3.T3Device{ana, edDevice, deeDevice, cleoDevice} {
			world.awaitApiProjection(ctx, device)
		}
		ownerSpend := world.client(ana)
		computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: sidecar.Id(team.NetworkId)})
		_, lot := world.purchase(ctx, ownerSpend, &sidecar.ComputeCheckoutArgs{Credits: userPayPackCredits})

		project := createUserDayTeamRepo(ctx, t, team, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		for _, member := range []*WorldTeamMember{ed, dee} {
			if _, err := team.Grant(ctx, ana, project.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatalf("grant %s the week's project: %v", member.Name, err)
			}
		}
		teamRecordId := team.RecordId()
		if _, err := team.Grant(ctx, ana, teamRecordId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("give the Team's owner an ingester on its record: %v", err)
		}
		anaVault := makeUserDayTeamVault(ctx, t, ana, team.Owner.MemberId)
		edVault := makeUserDayTeamVault(ctx, t, edDevice, ed.MemberId)
		deeVault := makeUserDayTeamVault(ctx, t, deeDevice, dee.MemberId)
		for vault, device := range map[sidecar.Id]*sidecart3.T3Device{anaVault: ana, edVault: edDevice, deeVault: deeDevice} {
			writeUserDayTeamCanary(ctx, t, closing, device, vault)
		}
		anaRecord, anaDirectory := userDayTeamRecord(ctx, t, ana)
		edRecord, edDirectory := userDayTeamRecord(ctx, t, edDevice)
		deeRecord, deeDirectory := userDayTeamRecord(ctx, t, deeDevice)
		_, benDirectory := userDayTeamRecord(ctx, t, benDevice)
		// The standing approval policy is part of Team setup. Wednesday
		// opens and authorizes the share against that signed policy.
		setUserDayTeamDemoPolicy(ctx, t, team, ana)
		if _, err := anaDirectory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{
			RepoId: project.RepoId(), DisplayName: "Acme project", Confirmed: true,
		}); err != nil {
			t.Fatalf("announce the existing project repo: %v", err)
		}
		if err := flushCaseRecord(ctx, anaRecord); err != nil {
			t.Fatalf("publish the project announcement: %v", err)
		}
		anaSidecarId := ana.Sidecar().Identity().SidecarId
		for _, directory := range []*sidecar.DirectoryClient{edDirectory, deeDirectory} {
			if err := directory.Sync(ctx); err != nil {
				t.Fatalf("sync the project's directory announcement: %v", err)
			}
			if item, found := directory.RepoItem(project.RepoId()); !found || item.SignerSidecarId != anaSidecarId {
				t.Fatal("a collaborator did not learn the project from Ana's announcement")
			}
		}

		edAgent := newUserDayTeamAgent(ctx, t, edDevice, edDirectory, project.RepoId(), "builder")
		deeAgent := newUserDayTeamAgent(ctx, t, deeDevice, deeDirectory, project.RepoId(), "reviewer")
		handoffUserDayTeamRun(ctx, t, edDevice, edRecord, edDirectory, deeDirectory, edAgent, ed.MemberId, dee.MemberId, deeAgent.name)
		deeClaim := claimUserDayTeamRun(ctx, t, deeDevice, deeRecord, deeAgent, "Review the demo.")
		readUserDayTeamRun(ctx, t, benDirectory, *deeClaim.AnnouncementId, deeDevice.Sidecar().Identity().SidecarId,
			deeClaim.Version, sidecar.DirectoryItemActive)

		// Monday and Wednesday exchange real Git bundles over the same Team repo.
		// The recorded commit IDs are from those worktrees and their EVS versions.
		const bundlePath = "handoff/project.bundle"
		var edProject, deeProject *sidecar.EvsRepo
		for index, device := range []*sidecart3.T3Device{edDevice, deeDevice} {
			if _, err := worldKeysAwaitGeneration(ctx, device, project.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s did not receive the shared Git bundle key: %v", device.Name, err)
			}
			evs, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			if index == 0 {
				edProject = evs.Repo(project.RepoId())
			} else {
				deeProject = evs.Repo(project.RepoId())
			}
		}
		edTree := newUserRestoreWorktree(ctx, t, git, map[string]string{"demo.txt": "fixture project before handoff\n"})
		writeUserDayTeamBundle(ctx, t, git, edTree, edProject, bundlePath)
		deeTree := openUserDayTeamBundle(ctx, t, git, deeProject, bundlePath, edDevice)
		deeCommit := commitUserDayTeamGit(ctx, t, git, deeTree, "Dee", "Review the demo")
		writeUserDayTeamBundle(ctx, t, git, deeTree, deeProject, bundlePath)
		deeEntry := recordUserDayTeamCommit(ctx, t, deeDevice, deeRecord, teamRecordId, project.RepoId(), deeAgent, deeCommit)
		ingestUserDayTeamRecord(ctx, t, ana, anaRecord, &deeEntry)

		// The approval use belongs to its requester. The normal writer needs
		// Ana's signed private vault as well as the shared Team record.
		approvalAuth := sidecar.NewRecordAuthView(ana.Follower().VerifiedState())
		if vault, ok := approvalAuth.Vault(team.Owner.MemberId); !ok || vault != anaVault ||
			!approvalAuth.Consented(vault, anaSidecarId) || !approvalAuth.Writes(vault, anaSidecarId) {
			t.Fatal("the signed configuration does not give Ana her own approval record vault")
		}
		partner := openUserDayTeamShare(ctx, t, world.World, team, ana, deeCommit)
		defer partner.closeDemo()
		partner.requireNothingElse(ctx, t, project.RepoId(), bundlePath, team.DirectoryId())
		if err := flushCaseRecord(ctx, anaRecord); err != nil {
			t.Fatalf("publish Ana's demo approval record before Ed's next deposit: %v", err)
		}
		edAgent.runId = sidecar.NewId()
		startUserDayTeamDirectoryRun(t, edDirectory, project.RepoId(), edAgent)
		edClaim := claimUserDayTeamRun(ctx, t, edDevice, edRecord, edAgent, "Document the demo port.")
		readUserDayTeamRun(ctx, t, benDirectory, *edClaim.AnnouncementId, edSidecarId,
			edClaim.Version, sidecar.DirectoryItemActive)
		edFinalTree := openUserDayTeamBundle(ctx, t, git, edProject, bundlePath, deeDevice)
		if parent := runUserDayTeamGit(ctx, t, git, edFinalTree, "rev-parse", "HEAD"); parent != deeCommit {
			t.Fatal("Ed's last work did not continue Dee's first commit")
		}
		edCommit := commitUserDayTeamGit(ctx, t, git, edFinalTree, "Ed", "Document the demo port")
		writeUserDayTeamBundle(ctx, t, git, edFinalTree, edProject, bundlePath)
		lastReader := openUserDayTeamBundle(ctx, t, git, deeProject, bundlePath, edDevice)
		if landed := runUserDayTeamGit(ctx, t, git, lastReader, "rev-parse", "HEAD"); landed != edCommit {
			t.Fatal("the retained Team reader did not see Ed's signed last Git bundle")
		}
		edEntry := recordUserDayTeamCommit(ctx, t, edDevice, edRecord, teamRecordId, project.RepoId(), edAgent, edCommit)
		ingestUserDayTeamRecord(ctx, t, ana, anaRecord, &edEntry)
		ci := runUserDayTeamCi(ctx, t, team, ana, edDevice, project, git, bundlePath, edCommit)

		const inferenceAmount, searchAmount = 2 * computeLedgerCredit, int64(12_000_000)
		deeCall := settleUserDayTeamAgent(ctx, t, world, deeDevice, deeAgent, inferenceAmount)
		edCall := settleUserDayTeamAgent(ctx, t, world, edDevice, edAgent, inferenceAmount)
		search := settleUserPaySearch(ctx, world, deeDevice, searchAmount)
		world.book(ctx, sidecar.Id(team.NetworkId), 3)
		room := startUserDayTeamRoom(ctx, t, world, team, ed, edDevice, edVault, project, benDirectory, git, bundlePath, edCommit)
		if _, err := world.client(edDevice).Balance(ctx); err != nil {
			t.Fatalf("Ed does not read the Team's balance while he is a member: %v", err)
		}
		oldKey, err := ana.Gkm.CurrentRepoKey(ctx, project.RepoId())
		if err != nil || oldKey == nil {
			t.Fatalf("open Acme's last project key before Ed leaves: %v", err)
		}
		// The directory alone is unavailable during removal. The same Team's
		// sequencer and EVS workspace remain up.
		team.Retire(room.machine)
		removed := removeUserDayTeamMember(ctx, t, world.World, team, ana, ed, benDirectory)
		saveUserDayTeamRemovalBase(ctx, t, team, ana, removed)
		userTeam1DeadNetworkCredential(t, ctx, world.World, ed.Root)
		const fridayPath, fridayBody = "reports/friday.txt", "Acme's post-removal summary."
		fridayWrite, err := project.Write(ctx, &sidecar.EvsWriteArgs{Path: fridayPath, Content: strings.NewReader(fridayBody), Size: int64(len(fridayBody))})
		if err != nil || fridayWrite == nil {
			t.Fatalf("Acme's project did not stay writable after Ed left: %v", err)
		}
		newKey, err := worldKeysAwaitGeneration(ctx, ana, project.RepoId(), oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || newKey.Auth().GetVersion() < removed.GetVersion() || bytes.Equal(newKey.Commitment(), oldKey.Commitment()) {
			t.Fatalf("the post-removal write did not rotate Acme's existing project repo: %v", err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, deeDevice, project.RepoId(), newKey.Generation(), defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Dee did not receive the post-removal generation: %v", err)
		}
		assertUserHomeUpgradeFile(ctx, t, deeProject, fridayPath, fridayBody, fridayWrite, anaSidecarId)
		userTeam1RefusedRead(ctx, t, edProject, fridayPath, "Ed's removed device")
		if state := ana.Follower().VerifiedState(); state.Member(ed.MemberId) != nil || state.SidecarRow(edSidecarId).GetRevokedAt() == 0 {
			t.Fatal("Ed remains in Acme's verified membership or device set")
		}
		if err := benDirectory.Sync(ctx); err != nil {
			t.Fatalf("the directory did not resume after the fixture outage: %v", err)
		}
		if item, err := benDirectory.Get(*edClaim.AnnouncementId, &edSidecarId); item != nil || !errors.Is(err, sidecar.ErrDirectoryItemNone) {
			t.Fatalf("Ben's directory still exposes Ed's former active run after signed removal: %v", err)
		}

		room.requireGone(ctx, t, ana, benDirectory, fridayPath)
		requireUserDayTeamLeaverIdle(ctx, t, world, project.RepoId(), edDevice, edDirectory, edRecord, benDirectory, edAgent, deeDevice)
		roomCharge := room.rooms.closeFirstSlot(ctx, room.running, userPayRoomSeconds*time.Second)
		world.book(ctx, sidecar.Id(team.NetworkId), 1)

		cleo.Role = bridge.MemberRole_MEMBER_ROLE_AUDITOR
		pin, err := team.AdmitMember(ctx, benDevice, cleo)
		if err != nil {
			t.Fatalf("sign Cleo's Friday Auditor role: %v", err)
		}
		if err := team.AwaitServerRole(ctx, cleo, model.NetworkMemberRoleAuditor); err != nil {
			t.Fatalf("Cleo's Friday Auditor role did not reach the API: %v", err)
		}
		if _, err := cleoDevice.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("Cleo's device did not verify the Auditor role: %v", err)
		}
		readUserDayTeamAudit(ctx, t, world, team, cleo, cleoDevice, ed, []sidecar.Id{anaVault, edVault, deeVault}, deeEntry, edEntry, partner.approval)
		assertUserHomeUpgradeFile(ctx, t, ci.repo, userDayTeamCiReportPath, ci.body, ci.write, ci.runnerId)
		edCharge := userDayTeamAgentCharge{call: edCall, member: ed.MemberId, agent: edAgent}
		deeCharge := userDayTeamAgentCharge{call: deeCall, member: dee.MemberId, agent: deeAgent}
		reconcileUserDayTeamSpend(ctx, t, ownerSpend, lot, edCharge, deeCharge, search, roomCharge, inferenceAmount, searchAmount)
		world.awaitApiProjection(ctx, cleoDevice)
		reconcileUserDayTeamSpend(ctx, t, world.client(cleoDevice), lot, edCharge, deeCharge, search, roomCharge, inferenceAmount, searchAmount)
		readUserDayTeamSpendInApp(ctx, t, cleoDevice, world.client(cleoDevice))
		readUserPaySpend(ctx, t, world.client(deeDevice), map[sidecar.Id]userPayCharge{
			deeCall: {kind: sidecar.ComputeChargeKindInference, member: dee.MemberId, amount: inferenceAmount,
				units: sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}},
			search: {kind: sidecar.ComputeChargeKindWebSearch, member: dee.MemberId, amount: searchAmount,
				units: sidecar.ComputeUnits{Searches: 1}},
		})
		t.Log("The tagged runner's signed CI pass survived Ed's removal. Cleo reconciled the Team's four charges and Dee read only her two.")
		closeUserDayTeamShare(ctx, t, partner)
		verifyUserDayTeamAdminEdit(ctx, t, team, ana, benDevice, cleoDevice, ben.MemberId)
		if block := qualification.extraBlock(); block != "" {
			checkUserDay2Availability(ctx, t, world.World, block, deeDevice, deeProject, fridayPath, fridayBody, fridayWrite, anaSidecarId)
			recoveredBlock = block
		}
		closing.expect(&caseNetwork{network: team.T3Network, client: ana.Follower().Client(), deviceNames: map[sidecar.Id]string{
			anaSidecarId: "Ana's desk", team.Owner.Devices()[1].Sidecar().Identity().SidecarId: "Ana's phone",
			benDevice.Sidecar().Identity().SidecarId: "Ben's desk", cleoDevice.Sidecar().Identity().SidecarId: "Cleo's desk",
			deeDevice.Sidecar().Identity().SidecarId: "Dee's desk", edSidecarId: "Ed's desk",
			room.machine.Sidecar().Identity().SidecarId: "Ed's enclave", ci.runnerId: "the CI runner",
		}, files: []*caseRepoFile{
			{repo: project, path: fridayPath, versions: []*caseFileWrite{{deviceName: "Ana's desk", byteCount: len(fridayBody)}}},
			{repo: ci.repo, path: userDayTeamCiReportPath, versions: []*caseFileWrite{{deviceName: "the CI runner", byteCount: len(ci.body)}}},
		}}, &caseNetwork{network: partner.share.y.network.T3Network, client: partner.guest.Follower().Client(), deviceNames: map[sidecar.Id]string{
			partner.guest.Sidecar().Identity().SidecarId: "Globex's desk",
		}, draws: map[string]int64{sidecar.QuotaMeterEvs: 1}})
		closing.leaveOut("the auditor reads the week's commits and approvals, and the admins' policy edits, from their own signed logs in the steps above",
			sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		completed = true
	})
	finishUserDay2Qualification(t, qualification, childOutput, ranChild, completed, recoveredBlock)
}

// Invites and admits a regular member on the existing Team's signed log.
func addUserDayTeamMember(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, team *WorldTeam,
	ana *sidecart3.T3Device, name string) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, ana, member); err != nil {
		t.Fatal(err)
	}
	return member, userTeamIdpAdmitDevice(t, ctx, team, member, invite)
}

// The first unlinked attempt signs nobody in. The invited identity uses the same
// person's durable subject to obtain a real Team SSO credential.
func joinUserDayTeamIdp(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, team *WorldTeam,
	ana *sidecart3.T3Device) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	dee, err := world.NewPerson(ctx, "dee")
	if err != nil {
		t.Fatal(err)
	}
	idp := newUserTeamIdp(t, world.World)
	idp.connectProvider(ctx, t, team)
	if err := idp.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: dee.Name, Subject: "acme-dee", Email: "dee@" + userTeamIdpStaffDomain}); err != nil {
		t.Fatal(err)
	}
	first := idp.signIn(t, ctx, dee.Name, "")
	if first.ByJwt != "" || first.Error != nil || !first.LinkRequired ||
		model.GetNetworkMemberOfUser(ctx, team.NetworkId, dee.UserId) != nil {
		t.Fatal("Dee's unlinked provider identity received Team membership before approval")
	}
	member, invite := idp.admitInvite(t, ctx, team, ana, dee)
	defer invite.invite.Erase()
	idp.assertCredential(t, ctx, team, member, idp.signIn(t, ctx, dee.Name, ""))
	return member, userTeamIdpAdmitDevice(t, ctx, team, member, invite)
}

// Creates a real EVS repo through the signed Team authority.
func createUserDayTeamRepo(ctx context.Context, t testing.TB, team *WorldTeam, device *sidecart3.T3Device, kind protocol.RepoKind) *sidecar.EvsRepo {
	t.Helper()
	repo, err := team.CreateRepo(ctx, device, kind)
	if err != nil {
		t.Fatalf("create the Team's %s repo: %v", kind, err)
	}
	return repo
}

// Gives the actual speaker a private vault on the Team for the full record.
func makeUserDayTeamVault(ctx context.Context, t testing.TB, device *sidecart3.T3Device, memberId sidecar.Id) sidecar.Id {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vaultId, err := createDeviceMemberVault(ctx, device.Sidecar(), memberId)
	if err != nil {
		t.Fatalf("create %s's private vault: %v", device.Name, err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, device, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("wait for the key of %s's private vault: %v", device.Name, err)
	}
	repo := evs.Repo(vaultId)
	const private = "Private fixture work notes."
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userDayTeamPrivatePath, Content: strings.NewReader(private), Size: int64(len(private))}); err != nil {
		t.Fatalf("write %s's private vault witness: %v", device.Name, err)
	}
	return vaultId
}

const userDayTeamPrivatePath = "private/week.txt"

// Binds the writer and directory to this enrolled device's actual EVS replica.
func userDayTeamRecord(ctx context.Context, t testing.TB, device *sidecart3.T3Device) (*sidecar.SidecarRecord, *sidecar.DirectoryClient) {
	t.Helper()
	core := device.Sidecar()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	config := device.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("%s follows the record repos: %v", device.Name, err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatal(err)
	}
	// a member's new device gets the keys of the Team's logs a moment after its admission
	awaitUserBotRecordWriter(ctx, t, record)
	return record, bindUserTeam1Directory(t, core, evs, config)
}

type userDayTeamAgent struct {
	agentId sidecar.Id
	runId   sidecar.Id
	name    string
}

// Registers a BOT-3 agent as the real worktree's member and starts its directory run.
func newUserDayTeamAgent(ctx context.Context, t testing.TB, device *sidecart3.T3Device, directory *sidecar.DirectoryClient,
	repoId sidecar.Id, name string) userDayTeamAgent {
	t.Helper()
	client := userBotAgentsClient(t, device)
	if _, err := client.RegisterMe(ctx, nil); err != nil {
		t.Fatal(err)
	}
	registered, err := client.Register(ctx, &sidecar.AgentRegisterArgs{Name: name, Harness: "codex", Model: "fixture-model", Host: "acme-host"})
	if err != nil || registered == nil || registered.AgentId == (sidecar.Id{}) {
		t.Fatalf("register Acme's %s agent: %v", name, err)
	}
	agent := userDayTeamAgent{agentId: registered.AgentId, runId: sidecar.NewId(), name: string(registered.Name)}
	startUserDayTeamDirectoryRun(t, directory, repoId, agent)
	return agent
}

func startUserDayTeamDirectoryRun(t testing.TB, directory *sidecar.DirectoryClient, repoId sidecar.Id, agent userDayTeamAgent) {
	t.Helper()
	if err := directory.Runs().Started(&sidecar.DirectoryRunStart{
		RunId: agent.runId, Claims: sidecar.DirectoryRunClaimsPrompt, AgentId: &agent.agentId, AgentLabel: agent.name,
		Harness: "codex", RepoId: &repoId, Project: "acme-project", Branch: "main",
	}); err != nil {
		t.Fatalf("start %s's directory run: %v", agent.name, err)
	}
}

// Publishes the active claim's first signed directory version.
func claimUserDayTeamRun(ctx context.Context, t testing.TB, device *sidecart3.T3Device, record *sidecar.SidecarRecord,
	agent userDayTeamAgent, title string) *sidecar.RecordAppendResult {
	t.Helper()
	projection, err := device.Sidecar().RecordProjection()
	if err != nil {
		t.Fatal(err)
	}
	claim, err := projection.Append(ctx, &sidecar.RecordAppendArgs{
		Kind: sidecar.RecordKindClaim, RunId: &agent.runId, Targets: []string{"demo.txt"}, Text: title,
	})
	if err != nil || claim == nil || claim.AnnouncementId == nil {
		t.Fatalf("%s did not claim the demo in the directory: %v", agent.name, err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("publish %s's signed claim: %v", agent.name, err)
	}
	return claim
}

// Hands the actual signed claim to a specific recipient, then ends the source run.
func handoffUserDayTeamRun(ctx context.Context, t testing.TB, device *sidecart3.T3Device, record *sidecar.SidecarRecord,
	sender, recipient *sidecar.DirectoryClient, agent userDayTeamAgent, fromMember, toMember sidecar.Id, toAgent string) {
	t.Helper()
	claim := claimUserDayTeamRun(ctx, t, device, record, agent, "Prepare the demo.")
	signer := device.Sidecar().Identity().SidecarId
	announced := readUserDayTeamRun(ctx, t, sender, *claim.AnnouncementId, signer, claim.Version, sidecar.DirectoryItemActive)
	claims := announced.Announcement.GetClaims()
	if len(claims) != 1 || len(claims[0].GetClaimId()) != len(signer.Bytes()) || claims[0].GetState() != uint32(sidecar.DirectoryClaimStateActive) {
		t.Fatal("the signed run did not have exactly one active claim")
	}
	claimId := claims[0].GetClaimId()
	projection, err := device.Sidecar().RecordProjection()
	if err != nil {
		t.Fatal(err)
	}
	next, err := projection.Append(ctx, &sidecar.RecordAppendArgs{
		Kind: sidecar.RecordKindHandoff, RunId: &agent.runId,
		Targets: []string{"claim:" + hex.EncodeToString(claimId), "member:" + hex.EncodeToString(toMember.Bytes()), "agent:" + toAgent},
		Text:    "Review the demo.",
	})
	if err != nil || next == nil || next.AnnouncementId == nil || *next.AnnouncementId != *claim.AnnouncementId || next.Version != claim.Version+1 {
		t.Fatalf("the handoff did not advance the signed claim's announcement: %v", err)
	}
	if err := sender.Runs().Ended(agent.runId); err != nil {
		t.Fatalf("end the sender's run after handing off its work: %v", err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("publish the signed directory handoff: %v", err)
	}
	item := readUserDayTeamRun(ctx, t, recipient, *next.AnnouncementId, signer, next.Version+1, sidecar.DirectoryItemHandedOff)
	handoff := item.Announcement.GetHandoff()
	claims = item.Announcement.GetClaims()
	if item.MemberId == nil || *item.MemberId != fromMember || !bytes.Equal(handoff.GetToMemberId(), toMember.Bytes()) ||
		handoff.GetToAgentLabel() != toAgent || len(claims) != 1 || !bytes.Equal(claims[0].GetClaimId(), claimId) ||
		claims[0].GetState() != uint32(sidecar.DirectoryClaimStateHandedOff) {
		t.Fatal("Dee did not see the exact signed claim handed to her reviewer")
	}
}

// A directory reader verifies the requested version and state from the named signer. evs writes a push's head to its
// cache off the reply path (DESIGN 11.9's cache row, evsservice/push_commit.go's step 8), so a sync in the milliseconds
// after another device's push can still be served the head before it: the reader syncs on, as its schedule does, while
// it holds an older version, and any other answer is final.
func readUserDayTeamRun(ctx context.Context, t testing.TB, directory *sidecar.DirectoryClient,
	announcementId, signerId sidecar.Id, version uint64, display sidecar.DirectoryItemDisplay) *sidecar.DirectoryItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var item *sidecar.DirectoryItem
	if err := s5Wait(ctx, func() error {
		if err := directory.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		item, err = directory.Get(announcementId, &signerId)
		if errors.Is(err, sidecar.ErrDirectoryItemNone) {
			return err
		}
		if err != nil {
			t.Fatal(err)
		}
		if item.SignerSidecarId == signerId && item.Announcement.GetVersion() < version {
			return fmt.Errorf("the reader verified the announcement at version %d as %s", item.Announcement.GetVersion(), item.Display)
		}
		return nil
	}); err != nil {
		t.Fatalf("no signed announcement at version %d as %s reached the reader: %v", version, display, err)
	}
	if item.SignerSidecarId != signerId || item.Announcement.GetVersion() != version || item.Display != display {
		t.Fatalf("the reader verified the announcement of %s at version %d as %s, wanted %s's version %d as %s", item.SignerSidecarId,
			item.Announcement.GetVersion(), item.Display, signerId, version, display)
	}
	return item
}

// Runs stock Git on fixture files in an isolated directory.
func runUserDayTeamGit(ctx context.Context, t testing.TB, git, directory, operation string, args ...string) string {
	t.Helper()
	args = append([]string{
		"-c", "user.name=Acme Integration", "-c", "user.email=fixture@acme.example",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull,
		operation,
	}, args...)
	command := exec.CommandContext(ctx, git, args...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	data, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("run Git %s in the fixture worktree: %v (%s)", operation, err, data)
	}
	return strings.TrimSpace(string(data))
}

func commitUserDayTeamGit(ctx context.Context, t testing.TB, git, worktree, author, title string) string {
	t.Helper()
	prior, err := os.ReadFile(filepath.Join(worktree, "demo.txt"))
	if err != nil {
		t.Fatal(err)
	}
	userRestoreWriteFile(t, worktree, "demo.txt", string(prior)+title+"\n")
	runUserDayTeamGit(ctx, t, git, worktree, "add", "demo.txt")
	runUserDayTeamGit(ctx, t, git, worktree, "commit", "-qm", title, "--author", author+" <"+strings.ToLower(author)+"@acme.example>")
	return runUserDayTeamGit(ctx, t, git, worktree, "rev-parse", "HEAD")
}

func writeUserDayTeamBundle(ctx context.Context, t testing.TB, git, worktree string, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	bundle := filepath.Join(t.TempDir(), "project.bundle")
	runUserDayTeamGit(ctx, t, git, worktree, "bundle", "create", bundle, "refs/heads/main")
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(data), Size: int64(len(data))}); err != nil {
		t.Fatalf("publish the actual Git bundle to the shared EVS project: %v", err)
	}
}

func openUserDayTeamBundle(ctx context.Context, t testing.TB, git string, repo *sidecar.EvsRepo, path string, signer *sidecart3.T3Device) string {
	t.Helper()
	var data bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &data)
	if err != nil || info == nil || info.SignerSidecarId != signer.Sidecar().Identity().SidecarId {
		t.Fatalf("read the latest Git bundle from %s's signed EVS push: %v", signer.Name, err)
	}
	directory := t.TempDir()
	bundle, worktree := filepath.Join(directory, "project.bundle"), filepath.Join(directory, "project")
	if err := os.WriteFile(bundle, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	runUserDayTeamGit(ctx, t, git, directory, "clone", "-qb", "main", bundle, worktree)
	return worktree
}

type userDayTeamChange struct {
	ref         *sidecar.RecordEntryRef
	project     sidecar.Id
	writer      sidecar.Id
	authVersion uint64
	agent       userDayTeamAgent
	commit      string
	signed      []byte
	arrival     *sidecar.RecordEntryArrival
	policy      uint64
}

// Sends the Git commit through the same member replica that filed the directory handoff.
func recordUserDayTeamCommit(ctx context.Context, t testing.TB, device *sidecart3.T3Device, record *sidecar.SidecarRecord,
	log, project sidecar.Id, agent userDayTeamAgent, commit string) userDayTeamChange {
	t.Helper()
	// The entry names the position its writer followed the log to, and is judged there once its writer has left.
	if err := device.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("%s's device follows the log before it files its commit: %v", agent.name, err)
	}
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindChange, Source: sidecar.RecordSourceObserved, RunId: &agent.runId, AgentId: &agent.agentId,
		Body: &protocol.ChangeBody{RepoId: project.Bytes(), Commits: []string{commit}, PathCount: 1, EditCount: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if ref.Spooled || ref.LogId != log {
			continue
		}
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatalf("publish the commit's signed record deposit: %v", err)
		}
		return userDayTeamChange{
			ref: ref, project: project, writer: device.Sidecar().Identity().SidecarId,
			authVersion: device.Follower().Client().Pin().GetVersion(), agent: agent, commit: commit,
		}
	}
	t.Fatal("the commit produced no Team record deposit")
	return userDayTeamChange{}
}

// The owner reads the deposit, flushes its queued signed entry into the Team stream, and then consumes the deposit.
func ingestUserDayTeamRecord(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, record *sidecar.SidecarRecord, change *userDayTeamChange) {
	t.Helper()
	log := change.ref.LogId
	if _, err := owner.Follower().Client().WaitFor(ctx, change.authVersion); err != nil {
		t.Fatalf("the Team ingester did not follow the writer's signed position: %v", err)
	}
	if err := record.Ingester().Ingest(ctx, log); err != nil {
		t.Fatalf("read %s's signed deposit: %v", change.agent.name, err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("land %s's queued signed deposit in the Team stream: %v", change.agent.name, err)
	}
	if err := record.Reader().Sync(ctx, log); err != nil {
		t.Fatalf("open the Team record after landing %s's deposit: %v", change.agent.name, err)
	}
	entry, found := record.Reader().EntryOfLeaf(log, change.ref.Leaf)
	if !found || entry.EntryId != change.ref.EntryId || entry.Header == nil || entry.PushTimeMillis <= 0 {
		t.Fatalf("the Team stream did not land the signed leaf named by %s's deposit", change.agent.name)
	}
	ownerId := owner.Sidecar().Identity().SidecarId
	for _, copy := range entry.Copies {
		if copy.StreamSidecarId == ownerId && copy.AuthPin != nil {
			change.arrival = &sidecar.RecordEntryArrival{StreamSidecarId: ownerId, PushPin: copy.AuthPin}
			break
		}
	}
	if change.arrival == nil {
		t.Fatalf("the signed leaf for %s has no verified push by the Team ingester", change.agent.name)
	}
	change.signed, change.policy = entry.SignedBytes, entry.Header.Header.GetPolicyVersion()
	if err := record.Ingester().Ingest(ctx, log); err != nil {
		t.Fatalf("consume %s's landed deposit: %v", change.agent.name, err)
	}
}

// Records synthetic provider metering for the exact signed directory run and agent.
func settleUserDayTeamAgent(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, device *sidecart3.T3Device,
	agent userDayTeamAgent, amount int64) sidecar.Id {
	t.Helper()
	identity := device.Sidecar().Identity()
	lines, err := world.inferenceBudgets(ctx, &computeledger.ComputeBudgetSubjects{
		NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference, SidecarId: identity.SidecarId,
		MemberId: &device.MemberId, AgentId: &agent.agentId,
	})
	if err != nil {
		t.Fatal(err)
	}
	hold, err := computeledger.ComputeHold(world.env, ctx, world.settings, &computeledger.ComputeHoldRequest{
		NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
		SubjectRef: agent.runId, SidecarId: identity.SidecarId, MemberId: &device.MemberId, AgentId: &agent.agentId,
		Provider: 1, HoldNanoUsd: amount, ReserveNanoUsd: amount, Lines: lines, Budgets: world.inferenceBudgets,
	})
	if err != nil || hold == nil || !hold.Admitted {
		t.Fatalf("take the ledger hold for %s's work: %+v, %v", agent.name, hold, err)
	}
	if err := world.reportInference(ctx, &computeledger.ComputeSettleRequest{
		NetworkId: identity.NetworkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: world.inferenceBudgets,
		Outcome: &computeledger.ComputeOutcome{Units: computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20},
			AmountNanoUsd: amount, CostNanoUsd: amount / 2, EndTime: hold.StartTime, SettleTime: hold.StartTime},
	}, true); err != nil {
		t.Fatalf("settle %s's work: %v", agent.name, err)
	}
	return hold.OpKey
}

type userDayTeamAgentCharge struct {
	call   sidecar.Id
	member sidecar.Id
	agent  userDayTeamAgent
}

// The same settled operations must remain visible after one member is removed.
func reconcileUserDayTeamSpend(ctx context.Context, t *testing.T, viewer *sidecar.ComputeClient, lot *sidecar.ComputeLotRow,
	ed, dee userDayTeamAgentCharge, search, room sidecar.Id, inferenceAmount, searchAmount int64) {
	t.Helper()
	units := sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}
	rows := readUserPaySpend(ctx, t, viewer, map[sidecar.Id]userPayCharge{
		ed.call:  {kind: sidecar.ComputeChargeKindInference, member: ed.member, amount: inferenceAmount, units: units},
		dee.call: {kind: sidecar.ComputeChargeKindInference, member: dee.member, amount: inferenceAmount, units: units},
		search:   {kind: sidecar.ComputeChargeKindWebSearch, member: dee.member, amount: searchAmount, units: sidecar.ComputeUnits{Searches: 1}},
		room:     {kind: sidecar.ComputeChargeKindEnclaveRun, member: ed.member, amount: userPay1RoomDebit, units: sidecar.ComputeUnits{Seconds: userPayRoomSeconds}},
	})
	byCall := map[sidecar.Id]userDayTeamAgent{ed.call: ed.agent, dee.call: dee.agent}
	for _, view := range rows {
		row := view.Charge
		if agent, ok := byCall[row.ChargeId]; ok && (row.AgentId == nil || *row.AgentId != agent.agentId || row.SubjectRef != agent.runId) {
			t.Fatalf("%s's charge lost its signed run attribution", agent.name)
		}
	}
	spend, err := viewer.Spend(ctx, sidecar.ComputeSpendByAgent)
	if err != nil || spend == nil || spend.By != sidecar.ComputeSpendByAgent {
		t.Fatalf("read Acme's agent spend: %v", err)
	}
	seen := map[sidecar.Id]bool{}
	members := map[sidecar.Id]sidecar.Id{ed.agent.agentId: ed.member, dee.agent.agentId: dee.member}
	for _, line := range spend.Lines {
		if line.Kind != sidecar.ComputeChargeKindInference {
			continue
		}
		for _, view := range line.Rows {
			row := view.Row
			if row.AgentId == nil || row.MemberId == nil || members[*row.AgentId] != *row.MemberId || seen[*row.AgentId] {
				t.Fatal("the inference breakdown has an unexpected agent or member")
			}
			var amount, count int64
			for _, day := range row.Days {
				if day != nil {
					amount += day.AmountNanoUsd
					count += day.Count
				}
			}
			if amount != inferenceAmount || count != 1 {
				t.Fatal("an agent's spend did not match the one booked run")
			}
			seen[*row.AgentId] = true
		}
	}
	if len(seen) != len(members) {
		t.Fatal("the agent view omitted one of the recorded runs")
	}
	balance, err := viewer.Balance(ctx)
	if err != nil || balance == nil || balance.BalanceNanoUsd != lot.AmountNanoUsd-2*inferenceAmount-searchAmount-userPay1RoomDebit || balance.HeldNanoUsd != 0 {
		t.Fatalf("the four booked charges did not reconcile to the captured purchase: %v", err)
	}
}

// Enrolment, config log and shared repos still have their live endpoints.
func removeUserDayTeamMember(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device,
	ed *WorldTeamMember, directory *sidecar.DirectoryClient) *bridge.AuthPin {
	t.Helper()
	api, block := world.T3().Api(), world.Block(WorldBlockEvs)
	origin := &worldLb{block: block}
	prefix := "/evs/v1/repos/" + sidecar.EvsKeyId(team.DirectoryId()) + "/"
	var down atomic.Int64
	fault := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, prefix) {
			down.Add(1)
			http.Error(w, "fixture directory unavailable", http.StatusServiceUnavailable)
			return
		}
		origin.ServeHTTP(w, request)
	})
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := api.ServeService(block.service, nil); err != nil {
			t.Error(err)
		}
		if err := api.ServeService(block.service, origin); err != nil {
			t.Error(err)
		}
	}()
	if err := api.ServeService(block.service, fault); err != nil {
		t.Fatal(err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := directory.Sync(checkCtx)
	cancel()
	if err == nil || down.Load() == 0 {
		t.Fatalf("Ben's directory did not observe the private directory outage: %v", err)
	}
	removed, err := team.RemoveMember(ctx, team.Owner, ana, ed)
	if err != nil {
		t.Fatalf("remove Ed through the hosted account and signed log during the directory outage: %v", err)
	}
	return removed
}

// Saves the base that Ed's removal owes: the Team's socket key turns once a member is out (§9.4). In the product the
// device that removes one saves it at once (Sidecar.saveRevocationHead). The harness files the MemberRevoke alone, and
// a config writer's watch then saves that base at a random moment of the next minute, in any of the steps that follow.
// From it on, Cleo's device keeps no state from before Wednesday's share.
func saveUserDayTeamRemovalBase(ctx context.Context, t testing.TB, team *WorldTeam, ana *sidecart3.T3Device, removed *bridge.AuthPin) {
	t.Helper()
	client := ana.Follower().Client()
	writer := client.ConfirmedWriter()
	if writer == nil {
		t.Fatal("Ana's desk has no config writer for the base after Ed's removal")
	}
	if _, err := writer.SaveBridgeBlock(ctx); err != nil {
		t.Fatalf("turn Acme's socket key after Ed's removal at %d: %v", removed.GetVersion(), err)
	}
	// it saves none where a writer's watch was first
	if err := client.CatchUp(ctx); err != nil {
		t.Fatalf("follow the base after Ed's removal: %v", err)
	}
	bases := sidecar.AclLog(client.State())
	index := slices.IndexFunc(bases, func(base sidecar.AclLogEntry) bool { return removed.GetVersion() < base.N })
	if index < 0 {
		t.Fatalf("no base turned Acme's socket key after Ed's removal at %d", removed.GetVersion())
	}
	if err := team.Sync(ctx, bases[index].N); err != nil {
		t.Fatalf("sync the base after Ed's removal: %v", err)
	}
}

// Verifies an entry of the Team record on Cleo's device, asking what its own record reader asks (RECORD.md 5.5's right
// step). Her log keeps the states from the base before its newest one on. An entry from before that is judged at the
// state she holds, where its writer and its ingester must have their rights still, as Dee and Ana do. One whose writer
// has left since can't be judged there, and counts here as not verified.
func verifyUserDayTeamEntry(t testing.TB, state *sidecar.ConfigState, logId sidecar.Id, signed []byte, arrival *sidecar.RecordEntryArrival, label string) {
	t.Helper()
	verified, err := sidecar.VerifyRecordEntry(sidecar.NewRecordAuthView(state), logId, signed, &sidecar.RecordEntryArrival{
		StreamSidecarId: arrival.StreamSidecarId, PushPin: arrival.PushPin, UnretainedAtHead: true, RowsPastRetention: true,
	})
	if err == nil && verified.RightUnchecked {
		err = errors.New("its writer's right was not judged")
	}
	if err != nil {
		t.Fatalf("Cleo cannot verify %s, pushed at %d, in her retained window %d–%d: %v",
			label, arrival.PushPin.GetVersion(), state.RetentionPoint(), state.Pin().GetVersion(), err)
	}
}

// Uses the Auditor's account route and her own record replica to read the same week's changes.
func readUserDayTeamAudit(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, team *WorldTeam,
	cleo *WorldTeamMember, device *sidecart3.T3Device, ed *WorldTeamMember, privateVaults []sidecar.Id,
	deeChange, edChange userDayTeamChange, approval userDayTeamApproval) {
	t.Helper()
	var audit model.GetNetworkAdminEventsResult
	userTeamIdpApi(t, ctx, world.World, http.MethodGet, "/network/admin-events", cleo.Root, nil, http.StatusOK, &audit)
	if audit.More || len(audit.Events) == 0 {
		t.Fatal("Cleo did not receive the complete admin event page for the fixture week")
	}
	if err := model.VerifyNetworkAdminEventResults(team.NetworkId, audit.Events); err != nil {
		t.Fatalf("Cleo's admin events did not verify: %v", err)
	}
	edMember := server.Id(ed.MemberId)
	hasRemoval := false
	for _, event := range audit.Events {
		if event.Action == model.AdminEventActionMemberRemove && event.TargetKind == model.AdminEventTargetMember &&
			event.TargetId != nil && *event.TargetId == edMember && event.ActorId != nil && *event.ActorId == team.Owner.UserId {
			hasRemoval = true
			break
		}
	}
	if !hasRemoval {
		t.Fatal("Cleo's admin events omitted Ana's removal of Ed")
	}
	record, _ := userDayTeamRecord(ctx, t, device)
	reader, log := record.Reader(), deeChange.ref.LogId
	// The Auditor verifies the week's signed changes herself, Monday's from before her window among them.
	// Her own stream read still has to produce the signed headers and bodies.
	state := device.Follower().VerifiedState()
	for _, change := range []userDayTeamChange{deeChange, edChange} {
		t.Logf("Cleo's retained window is %d–%d. %s's change was filed at %d and pushed at %d.",
			state.RetentionPoint(), state.Pin().GetVersion(), change.agent.name, change.policy, change.arrival.PushPin.GetVersion())
		verifyUserDayTeamEntry(t, state, log, change.signed, change.arrival, change.agent.name+"'s signed change")
	}
	if err := reader.Sync(ctx, log); err != nil {
		t.Fatalf("sync the Team record as the Auditor: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, log, func(entry *sidecar.RecordReadEntry) bool {
		return entry.EntryId == deeChange.ref.EntryId || entry.EntryId == edChange.ref.EntryId
	}); err != nil {
		t.Fatalf("read the two projected Git changes as the Auditor: %v", err)
	}
	var prior int64
	for _, change := range []userDayTeamChange{deeChange, edChange} {
		entry, ok := reader.Entry(log, change.ref.EntryId)
		if !ok || entry == nil || entry.Header == nil {
			t.Fatalf("Cleo's record view omitted %s's landed entry", change.agent.name)
		}
		if entry.Leaf != change.ref.Leaf || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), change.writer.Bytes()) {
			t.Fatalf("Cleo's entry is not the same signed leaf filed by %s's device", change.agent.name)
		}
		if entry.PushTimeMillis <= prior {
			t.Fatalf("Cleo read %s's entry at %d after an entry at %d", change.agent.name, entry.PushTimeMillis, prior)
		}
		var body protocol.ChangeBody
		header := entry.Header.Header
		if err := proto.Unmarshal(entry.Body, &body); err != nil || len(body.GetCommits()) != 1 || body.GetCommits()[0] != change.commit ||
			!bytes.Equal(body.GetRepoId(), change.project.Bytes()) || !bytes.Equal(header.GetRunId(), change.agent.runId.Bytes()) ||
			!bytes.Equal(header.GetAgentId(), change.agent.agentId.Bytes()) {
			t.Fatalf("Cleo's projected change does not name %s's actual commit, repo and run: %v", change.agent.name, err)
		}
		prior = entry.PushTimeMillis
	}
	readUserDayTeamApproval(ctx, t, reader, state, log, approval, deeChange.ref.EntryId, edChange.ref.EntryId)
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	for _, vault := range privateVaults {
		userTeam1RefusedRead(ctx, t, evs.Repo(vault), userDayTeamPrivatePath, "Cleo's Auditor device")
	}
}

type userDayTeamShare struct {
	share     *itBridgeShare
	target    *itBridgeTarget
	alias     netip.AddrPort
	guest     *sidecart3.T3Device
	publisher *sidecar.BridgeFiler
	recipient *sidecar.BridgeFiler
	id        sidecar.Id
	grant     []byte
	approval  userDayTeamApproval
	closeDemo func()
}

// Installs the ordinary policy under which later cross-network shares require approval.
func setUserDayTeamDemoPolicy(ctx context.Context, t testing.TB, team *WorldTeam, ana *sidecart3.T3Device) {
	t.Helper()
	host := ana.Sidecar().Identity().SidecarId
	policy, err := json.Marshal(map[string]any{
		"grants":    []map[string]any{userDayTeamDemoMapGrant(team.Owner.Devices()[1], ana)},
		"tagOwners": map[string][]string{"tag:ci": {"autogroup:admin"}},
		"requests": []map[string]any{{
			"src": []string{"network:*"}, "dst": []string{"sidecar:" + host.String()},
			"allow": []string{"dial"}, "approver": []string{"autogroup:admin"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.SaveAclPolicy(ctx, ana, string(policy)); err != nil {
		t.Fatalf("save Acme's approval-required share policy: %v", err)
	}
}

// A single TCP demo port is carried in the actual NET-4 invite and its authorized grant.
func openUserDayTeamShare(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device, reviewedCommit string) userDayTeamShare {
	t.Helper()
	settings := DefaultItBridgeSettings()
	globex, err := world.AddNetwork(ctx, "globex", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, globex, true, nil); err != nil {
		t.Fatalf("enable the fixture partner's normal share entitlement: %v", err)
	}
	if err := worldAgeNetwork(ctx, team.NetworkId, settings.ShareNetworkAge); err != nil {
		t.Fatal(err)
	}
	world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
	if _, err := world.InstallApprovalGate(ctx, ana); err != nil {
		t.Fatal(err)
	}
	x := &ItBridgeWorld{t: t, world: world, network: team.WorldNetwork, settings: settings}
	y := &ItBridgeWorld{t: t, world: world, network: globex, settings: settings}
	x.owner = &itBridgeDevice{world: x, t3: ana, name: "ana"}
	x.clients = []*itBridgeDevice{{world: x, t3: team.Owner.Devices()[1], name: "ana-confirmation"}}
	y.owner = &itBridgeDevice{world: y, t3: globex.Owner(), name: "globex"}
	y.clients = []*itBridgeDevice{y.owner}
	x.owner.filer, err = x.newShareFiler(x.owner)
	if err != nil {
		t.Fatal(err)
	}
	y.owner.filer, err = y.newShareFiler(y.owner)
	if err != nil {
		t.Fatal(err)
	}
	host := x.owner.SidecarId()
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	claim, err := x.owner.filer.ClaimAddress(ctx, origin, netip.Addr{})
	if err != nil || claim == nil || !claim.Address.Is4() {
		t.Fatalf("claim a fixture-only demo overlay address: %v", err)
	}
	demoBody := "Acme Wednesday demo\nReviewed revision " + reviewedCommit + "\n"
	demo, closeDemo := startUserDayTeamDemo(ctx, t, x, y, claim.Address, demoBody)
	handedOff := false
	defer func() {
		if !handedOff {
			closeDemo()
		}
	}()
	share := x.NewShare(y, []*itBridgeTarget{demo}, []*itBridgeDevice{y.owner})
	share.name = "Acme demo"
	zone, err := worldDeviceZone(ctx, ana)
	if err != nil {
		t.Fatalf("read Acme's private network label: %v", err)
	}
	share.SaveAcceptingDocument(ctx, t, zone.Label)
	request := &sidecar.BridgeShareInviteRequest{Targets: []*sidecar.BridgeShareTargetRequest{{
		Host: host, Prefix: netip.PrefixFrom(claim.Address, 32), Protocol: 6,
		Ports: []*bridge.BridgePortRange{{First: userDayTeamDemoPort, Last: userDayTeamDemoPort}},
	}}}
	var invite *sidecar.BridgeShareInvite
	for attempt := range settings.ShareInviteTryCount {
		if attempt != 0 {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(settings.ShareInvitePause):
			}
		}
		invite, err = x.owner.filer.Invite(ctx, origin, request)
		var apiErr *sidecar.SidecarApiError
		if err == nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			break
		}
	}
	if err != nil || invite == nil {
		t.Fatalf("invite Globex to Acme's demo share: %v", err)
	}
	accepted, err := itBridgeAcceptInvite(ctx, x, y, origin, invite, len(request.Targets))
	if err != nil || accepted == nil || accepted.ShareId != invite.ShareId || accepted.SharingNetworkId != sidecar.Id(team.NetworkId) ||
		accepted.Status != sidecar.BridgeShareAcceptStatusActive || len(accepted.Aliases) != 1 {
		t.Fatalf("Globex did not accept the one-port Acme share: %v", err)
	}
	preview, err := x.owner.filer.PreviewShare(ctx, origin, invite.ShareId)
	if err != nil || preview == nil || preview.AcceptingNetworkId != sidecar.Id(globex.NetworkId) ||
		preview.Status != sidecar.BridgeShareAcceptStatusActive || len(preview.Aliases) != 1 || len(preview.Targets) != 1 ||
		!proto.Equal(preview.Aliases[0], accepted.Aliases[0]) || !bytes.Equal(preview.SharePublicKey, accepted.SharePublicKey) {
		t.Fatalf("Acme did not verify the exact partner alias and share key: %v", err)
	}
	target := preview.Targets[0]
	ports := target.GetPorts()
	if !bytes.Equal(target.GetHostSidecarId(), host.Bytes()) || !bridgeWirePrefixIs(target.GetPrefix(), request.Targets[0].Prefix) || target.GetProtocol() != 6 ||
		len(ports) != 1 || ports[0].GetFirst() != userDayTeamDemoPort || ports[0].GetLast() != userDayTeamDemoPort {
		t.Fatal("the partner's signed share includes access outside the intended demo port")
	}
	if err := share.checkTables(accepted, preview); err != nil {
		t.Fatalf("verify the admitted partner alias: %v", err)
	}
	grant, approval := approveUserDayTeamShare(ctx, t, x, preview)
	alias := accepted.Aliases[0]
	share.stateLock.Lock()
	share.shareId, share.grantId, share.preview = invite.ShareId, bytes.Clone(grant), preview
	share.targets[0].alias = netip.PrefixFrom(itBridgeAddr(itBridgeIpv4(y.block.Masked().Addr())|alias.GetAliasHostBits()), int(alias.GetLength()))
	share.stateLock.Unlock()
	if err := share.awaitCompiled(ctx, true); err != nil {
		t.Fatalf("adopt the approved demo grant on Ana and Globex: %v", err)
	}
	readUserDayTeamDemo(ctx, t, share, demo, demoBody)
	handedOff = true
	return userDayTeamShare{share: share, target: demo, alias: share.addressOf(share.targets[0]), guest: globex.Owner(), publisher: x.owner.filer, recipient: y.owner.filer, id: invite.ShareId, grant: grant, approval: approval, closeDemo: closeDemo}
}

func closeUserDayTeamShare(ctx context.Context, t testing.TB, share userDayTeamShare) {
	t.Helper()
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	ended, err := share.publisher.RevokeShare(ctx, origin, share.id)
	if err != nil || ended == nil || !bytes.Equal(ended.GrantId, share.grant) {
		t.Fatalf("Friday's share withdrawal did not revoke the Wednesday grant: %v", err)
	}
	released, err := share.recipient.ReleaseShare(ctx, origin, share.id)
	if err != nil || released != 1 {
		t.Fatalf("the partner did not release the one demo alias: released=%d, %v", released, err)
	}
	share.requireEnded(ctx, t)
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-6 from an agent's side. Each laptop's directory is hosted as its daemon hosts it, and Ben's agent has nothing but
// its MCP tools: it asks to read Ana's private repo and to dial her worker's announced port, Ben endorses each ask on
// his phone, and Ana decides on hers. A laptop taken over writes an announcement in Ana's name, and a name she takes
// back is erased wherever it was kept.
//
// A socket's reach takes no request (no grant kind opens one), so the worker asked for is a port. Ana's worker and its
// private names are the main test's.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam6AgentRepoName = "Quay inspection ledger"
	userTeam6AgentPath     = "quay/readings.txt"
	userTeam6AgentBody     = "Quay readings: the north crane is due its yearly check.\n"
	userTeam6AgentReason   = "Compare the crane readings with the plan."
	// what Ana's worker announces, and a port of the same laptop it does not
	userTeam6PreviewPort = 7400
	userTeam6QuietPort   = 7401
	// a decided request reaches its agent at its laptop's next sync, which a listing brings on within 30 s of the last
	userTeam6DecideTimeout = 90 * time.Second
	userTeam6GrantEffect   = "reach grant"
	userTeam6ReadEffect    = "repo grant"
)

// One laptop with its record, approval gate and directory, composed as its daemon composes them.
type userTeam6Laptop struct {
	device    *sidecart3.T3Device
	record    *sidecar.SidecarRecord
	gate      *sidecar.ApprovalGate
	directory *sidecar.DirectoryClient
}

// The team, its two people, and the port Ana's worker serves.
type userTeam6Agents struct {
	closing *caseClose
	world   *World
	team    *WorldTeam

	benMember          *WorldTeamMember
	ana, ben           *userTeam6Laptop
	anaPhone, benPhone *userSdkPhone
	bridges            *ItBridgeWorld
	anaWire, benWire   *itBridgeDevice
	address            netip.Addr
	preview, quiet     *itBridgeService
	repo               *sidecar.EvsRepo
}

// What directory_request answers an agent.
type userTeam6AgentAnswer struct {
	State      string `json:"state"`
	RequestId  string `json:"request_id"`
	ApprovalId string `json:"approval_id"`
}

// See the file's comment.
func TestE2eUserTeam6AgentAsks(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-6", 2, "")
	closing := newCaseClose(t, "TEAM-6", nil)
	closing.leaveOut("the case asks for and grants access, and moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each request, decision and grant where it is signed", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.T3.FollowerSpendCheck = true
			settings.T3.FollowerBridgeBodyJudge = true
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		agents := &userTeam6Agents{closing: closing, world: world}
		defer agents.open(ctx, t, space)()
		agents.openWorker(ctx, t)

		session, runs, runId, closeMcp := userCalendarMcp(ctx, t, agents.ben.device)
		defer closeMcp()
		// api's answer to the grant Ana signs on her phone is lost: the phone posts it again, and the agent is let in once
		granting := qualification.disturb(t, world, userLostStatement(agents.anaPhone.app.Core().Identity().ClientId))
		agents.askToRead(ctx, t, session)
		granting()
		userPostAgain(ctx, t, agents.anaPhone.app.Core())
		agents.askToDial(ctx, t, session)
		if run, err := runs.Get(runId); err != nil || run == nil || run.Tainted {
			t.Fatalf("reading stubs and filing requests tainted Ben's run: %+v, %v", run, err)
		}
		agents.askTainted(ctx, t, session, runs, runId)
		agents.takeNameBack(ctx, t, session, qualification)
		agents.forge(ctx, t)

		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Ana's team, Ben in it, a phone for each, and the rule a team starts with: a member may ask to dial another member's
// device, whose owner decides.
func (self *userTeam6Agents) open(ctx context.Context, t testing.TB, space *sdk.NetworkSpace) func() {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "quay-works", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPending] = 20
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerDay] = 50
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerRun] = 5
	settings.SidecarLimits[sidecar.DirectoryLimitTargetPending] = 100
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.world.FailProgress(t, "create the team", err, nil)
	}
	self.team = team
	ana := team.Owner.Devices()[0]
	benMember, ben := joinUserTeam6Member(ctx, t, self.world, team, "ben")
	self.benMember = benMember
	self.anaPhone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, ana, self.anaPhone.app)
	self.benPhone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, ben, self.benPhone.app)

	// what each records of their own work goes to a vault of theirs, which their phone writes too
	for _, person := range []struct {
		laptop   *sidecart3.T3Device
		phone    *userSdkPhone
		memberId sidecar.Id
	}{
		{laptop: ana, phone: self.anaPhone, memberId: team.Owner.MemberId},
		{laptop: ben, phone: self.benPhone, memberId: benMember.MemberId},
	} {
		vaultId := makeUserDayTeamVault(ctx, t, person.laptop, person.memberId)
		core := person.phone.app.Core()
		awaitPassiveVaultT3(t, ctx, "the vault's key on the phone of "+person.laptop.Name, func(wait context.Context) (bool, error) {
			_, err := core.EvsClient().Repo(vaultId).RefIdOf(wait, sidecar.RecordStreamRefName(core.Identity().SidecarId))
			return err == nil, nil
		})
	}

	capture := self.world.T3().Net().Capture()
	for kind, text := range map[string]string{
		"a private repo's name": userTeam6AgentRepoName, "a private file": userTeam6AgentBody, "an agent's reason": userTeam6AgentReason,
	} {
		self.closing.Plant(capture, kind, text)
	}
	screens := self.closing.Screens()
	screens.Says("ben's phone", "the agent's ask", fmt.Sprint(userTeam6PreviewPort))
	screens.Says("ana's phone", "the agent's request", userTeam6AgentReason, `"filed_by":"agent"`)
	screens.Says("ben's laptop", "the granted file", userTeam6AgentBody)
	screens.Says("ben's laptop", "the team's directory", userTeam6AgentRepoName)

	anaId, anaPhoneId := ana.Sidecar().Identity().SidecarId, self.anaPhone.app.Core().Identity().SidecarId
	document, err := json.Marshal(map[string]any{
		// Ana's own phone opens her laptop's previews, which is why the ports are mapped at all
		"grants": []map[string]any{{
			"src": []string{"sidecar:" + anaPhoneId.String()}, "dst": []string{"sidecar:" + anaId.String()}, "allow": []string{"dial"},
			"ip": []string{fmt.Sprintf("tcp:%d", userTeam6PreviewPort)},
		}},
		"requests": []map[string]any{{
			"src": []string{"autogroup:member", "autogroup:tagged"}, "dst": []string{"autogroup:member", "autogroup:tagged", "sock:*"},
			"allow": []string{"dial"}, "approver": []string{"autogroup:dst-owner"}, "evidence": []string{"device", "presence"}, "maxExpiry": "30d",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.SaveAclPolicy(ctx, ana, string(document)); err != nil {
		self.world.FailProgress(t, "write the team's rules", err, nil)
	}

	repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create Ana's private repo: %v", err)
	}
	self.repo = repo
	if _, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: repo.RepoId().Bytes(), SidecarId: anaPhoneId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	}); err != nil {
		t.Fatalf("let Ana administer the repo from her phone: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, ana, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Ana's repo keys: %v", err)
	}
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: userTeam6AgentPath, Content: strings.NewReader(userTeam6AgentBody), Size: int64(len(userTeam6AgentBody)),
	}); err != nil {
		t.Fatalf("write Ana's readings: %v", err)
	}
	return func() {
		self.benPhone.close(t)
		self.anaPhone.close(t)
	}
}

// Composes device's directory over its follower, evs client and gate. rules answers the bridge rules it filed.
func (self *userTeam6Agents) host(ctx context.Context, t testing.TB, device *sidecart3.T3Device,
	rules func(ctx context.Context) ([]*sidecar.BridgeLedgerRule, error)) *userTeam6Laptop {
	t.Helper()
	core, follower := device.Sidecar(), device.Follower()
	config := follower.Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	gate, err := self.world.InstallApprovalGate(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	grants := sidecar.NewAclGrantFiler(core, follower.AclEngine())
	t.Cleanup(core.RegisterEffectLookup(sidecar.SidecarActionForward, grants.Lookup))
	erasure := sidecar.DefaultDirectoryErasureSettings()
	// the runner waits up to ten minutes so that several admins' daemons do not all work at once; this team has one
	erasure.Delay = 0
	remove, err := core.HostDirectory(&sidecar.DirectoryHostArgs{
		Config: config, Evs: evs, Grants: grants, Worker: sidecar.DirectoryWorkerHostDaemon, Rules: rules, Sync: true, Erasure: erasure,
	})
	if err != nil {
		t.Fatalf("host the directory on %s: %v", device.Name, err)
	}
	self.world.T3().OnClose(remove)
	directory, err := core.DirectoryClient()
	if err != nil {
		t.Fatal(err)
	}
	return &userTeam6Laptop{device: device, record: record, gate: gate, directory: directory}
}

// Both laptops on the team's private addresses. Ana maps two ports as `ur bridge expose` does and withdraws one, so her
// worker announces the other alone.
func (self *userTeam6Agents) openWorker(ctx context.Context, t testing.TB) {
	t.Helper()
	settings := DefaultItBridgeSettings()
	settings.Seed = 6
	exchange := self.world.T3().Settings().Exchange
	// the bridge's random choices come from its seed, so a failed run can be made again
	self.bridges = &ItBridgeWorld{
		t: t, settings: settings, world: self.world, network: self.team.WorldNetwork,
		random: rand.New(rand.NewPCG(settings.Seed, 0)), exchangeSettings: exchange,
		clientStrategy: connect.NewClientStrategy(self.world.T3().Context(), exchange.ClientStrategy), transportSettings: exchange.Transport,
	}
	t.Cleanup(self.bridges.Close)
	root := t.TempDir()
	for _, each := range []struct {
		name   string
		device *sidecart3.T3Device
		wire   **itBridgeDevice
	}{
		{name: "ana", device: self.team.Owner.Devices()[0], wire: &self.anaWire},
		{name: "ben", device: self.benMember.Devices()[0], wire: &self.benWire},
	} {
		self.world.T3().OnClose(each.device.Sidecar().InstallConfigKeys(&itBridgeConfigKeys{follower: each.device.Follower()}))
		peer := &itBridgeDevice{world: self.bridges, t3: each.device, settings: settings.Wire, name: each.name,
			postureDirectory: filepath.Join(root, each.name), dialer: newItBridgeDialer(each.name)}
		self.bridges.devices = append(self.bridges.devices, peer)
		if err := peer.startWire(); err != nil {
			t.Fatal(err)
		}
		*each.wire = peer
	}
	self.bridges.owner = self.anaWire
	for _, each := range []struct {
		name    string
		service **itBridgeService
	}{{name: "ana-preview", service: &self.preview}, {name: "ana-quiet", service: &self.quiet}} {
		service, err := newItBridgeService(each.name, settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.close)
		*each.service = service
	}
	self.anaWire.dialer.AddTarget("tcp", self.preview)
	// a port her laptop answers on its own loopback and maps nowhere
	self.anaWire.dialer.AddSubnet(netip.PrefixFrom(netip.MustParseAddr("127.0.0.1"), 32), userTeam6QuietPort, self.quiet)
	block, err := self.bridges.readBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	self.bridges.block = block
	if self.anaWire.filer, err = self.bridges.newFiler(self.anaWire); err != nil {
		t.Fatal(err)
	}
	self.ana = self.host(ctx, t, self.anaWire.t3, self.anaWire.filer.ListRules)
	self.ben = self.host(ctx, t, self.benWire.t3, nil)

	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	claimed, err := self.anaWire.filer.ClaimAddress(ctx, origin, netip.Addr{})
	if err != nil || claimed == nil || !block.Contains(claimed.Address) {
		t.Fatalf("Ana's laptop takes its private address: %+v, %v", claimed, err)
	}
	self.address = claimed.Address
	bridges := self.daemonBridges(ctx, t)
	core := self.anaWire.t3.Sidecar()
	mapped, err := bridges.Expose(ctx, core.Identity().NetworkId, core, origin, &sidecar.DaemonBridgeExposeParams{
		Port: userTeam6PreviewPort, Target: "127.0.0.1", TargetPort: uint32(self.preview.TcpAddress().Port()),
	})
	if err != nil || mapped == nil || mapped.RuleId == "" || mapped.ApprovalPendingId != nil {
		t.Fatalf("Ana maps her preview: %+v, %v", mapped, err)
	}
	if err := self.bridges.AwaitAdopted(ctx, self.bridges.tip()); err != nil {
		self.bridges.FailProgress(t, "adopt Ana's map", err, nil)
	}

	// her laptop's worker setting, `ur directory worker on`
	on := true
	if err := self.ana.directory.SetWorker(ctx, &sidecar.DirectoryWorkerSetting{On: &on, Requests: sidecar.DirectoryRequestsOpen}); err != nil {
		t.Fatalf("announce Ana's worker: %v", err)
	}
	if err := flushCaseRecord(ctx, self.ana.record); err != nil {
		t.Fatal(err)
	}
}

// The bridges Ana's daemon answers `ur bridge` with.
func (self *userTeam6Agents) daemonBridges(ctx context.Context, t testing.TB) *sidecar.DaemonBridges {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "daemon")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: "ana", StateDirectory: directory, SocketPath: filepath.Join(directory, "ur.sock"),
		Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daemon.Close)
	backend := &net3BridgeBackend{BridgeFiler: self.anaWire.filer, endpoint: self.anaWire}
	bridges, err := sidecar.NewDaemonBridges(ctx, &sidecar.DaemonBridgesArgs{
		Backend: func(context.Context, sidecar.Id, *sidecar.Sidecar) (sidecar.DaemonBridgeBackend, error) {
			return backend, nil
		},
		Listen: daemon.LocalListen,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bridges.Close)
	return bridges
}

// One directory_request of the agent's.
func (self *userTeam6Agents) request(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, arguments map[string]any) *userTeam6AgentAnswer {
	t.Helper()
	answer := &userTeam6AgentAnswer{}
	readUserRecordMcp(ctx, t, session, "directory_request", arguments, answer)
	return answer
}

// The agent's ask as it goes in the product: it is told to wait, its person endorses it on the phone, and the same ask
// again files the one request. Answers the request's id.
func (self *userTeam6Agents) endorsed(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, arguments map[string]any, shown ...string) sidecar.Id {
	t.Helper()
	waits := self.request(ctx, t, session, arguments)
	approvalId, err := sidecar.ParseId(waits.ApprovalId)
	if err != nil || waits.State != "approval_pending" || waits.RequestId != "" {
		t.Fatalf("the agent's ask was not held for Ben: %+v", waits)
	}
	if held := self.request(ctx, t, session, arguments); held.State != "approval_pending" || held.ApprovalId != waits.ApprovalId {
		t.Fatalf("asking again before Ben answered gave %+v, want his one question", held)
	}
	if err := flushCaseRecord(ctx, self.ben.record); err != nil {
		t.Fatal(err)
	}
	approvals := self.benPhone.app.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if item.Kind != sdk.SidecarApprovalKindRequest || item.Action != "access_request" || item.Channel != "device" {
		t.Fatalf("Ben's phone shows the ask as %+v", item)
	}
	self.closing.Screens().Showed("ben's phone", "the agent's ask", item.Text)
	for _, words := range shown {
		if !strings.Contains(item.Text, words) {
			t.Errorf("Ben's phone does not show %q: %q", words, item.Text)
		}
	}
	s12SdkResult(ctx, t, "endorse the agent's ask", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	phoneRecord, err := self.benPhone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, phoneRecord); err != nil {
		t.Fatal(err)
	}
	var filed *userTeam6AgentAnswer
	awaitPassiveVaultT3(t, ctx, "the endorsed ask", func(wait context.Context) (bool, error) {
		if err := self.ben.gate.Inbox().Poll(wait); err != nil {
			return false, err
		}
		filed = self.request(wait, t, session, arguments)
		return filed.State == "pending", nil
	})
	requestId, err := sidecar.ParseId(filed.RequestId)
	if err != nil {
		t.Fatalf("the filed request: %+v", filed)
	}
	if again := self.request(ctx, t, session, arguments); again.State != "pending" || again.RequestId != filed.RequestId {
		t.Fatalf("Ben endorsed one request, and asking again gave %+v beside %s", again, filed.RequestId)
	}
	return requestId
}

// A request for access as the app of somebody who decides it shows it. The app reads the directory at most every 30
// seconds, however often its person looks (§16.11), so a request filed just after such a read shows with the next one.
func awaitUserTeam6AskedItem(ctx context.Context, t testing.TB, approvals *sdk.SidecarApprovals, requestId sidecar.Id, what string) *sdk.SidecarApprovalItem {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, what, func(context.Context) (bool, error) {
		items := approvals.GetPending()
		for i := 0; items != nil && i < items.Len(); i += 1 {
			if id := items.Get(i).ApprovalId; id != nil && id.String() == requestId.String() {
				return true, nil
			}
		}
		return false, nil
	})
	return awaitUserRecordApprovalItem(ctx, t, approvals, requestId)
}

// Ana's answer on her phone, which must show the request as it was asked.
func (self *userTeam6Agents) decide(ctx context.Context, t testing.TB, requestId sidecar.Id, check func(asked *sdk.SidecarAccessRequest) bool, decision string) {
	t.Helper()
	approvals := self.anaPhone.app.GetApprovals()
	item := awaitUserTeam6AskedItem(ctx, t, approvals, requestId, "the agent's request on Ana's phone")
	if item.Kind != sdk.SidecarApprovalKindAccessRequest || item.AccessRequest == nil || !check(item.AccessRequest) {
		t.Fatalf("Ana's phone shows the request as %+v", item.AccessRequest)
	}
	shown, err := json.Marshal(item.AccessRequest)
	if err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed("ana's phone", "the agent's request", string(shown))
	s12SdkResult(ctx, t, "answer the agent's request", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, decision, callback)
	})
}

// How the agent reads its own request, once it has left pending.
func (self *userTeam6Agents) outcome(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, requestId sidecar.Id) *sidecar.DirectoryRequestStub {
	t.Helper()
	var decided *sidecar.DirectoryRequestStub
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, "the agent's request to be decided", func(wait context.Context) (bool, error) {
		var page struct {
			Requests []*sidecar.DirectoryRequestStub `json:"requests"`
		}
		readUserRecordMcp(wait, t, session, "directory_requests", map[string]any{"view": "mine"}, &page)
		index := slices.IndexFunc(page.Requests, func(stub *sidecar.DirectoryRequestStub) bool { return stub.RequestId == requestId.String() })
		if index < 0 {
			return false, nil
		}
		decided = page.Requests[index]
		return decided.State != string(sidecar.DirectoryRequestPending), nil
	})
	return decided
}

// The agent asks to read the private repo it knows only by its id, and Ben's laptop alone may read it afterwards.
func (self *userTeam6Agents) askToRead(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) {
	t.Helper()
	repoId := self.repo.RepoId()
	benEvs, err := self.ben.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	benId := self.ben.device.Sidecar().Identity().SidecarId
	checkUserTeam6Rights(t, self.ben.device.Follower().Client(), benId, repoId, false)
	requestId := self.endorsed(ctx, t, session, map[string]any{
		"target": "repo:" + repoId.String(), "access": "reader", "reason": userTeam6AgentReason,
	})
	self.decide(ctx, t, requestId, func(asked *sdk.SidecarAccessRequest) bool {
		return asked.RepoId != nil && asked.RepoId.String() == repoId.String() && asked.Access == "reader" && !asked.SubjectIsMember &&
			asked.SubjectId != nil && asked.SubjectId.String() == benId.String() && asked.FiledBy == "agent" && !asked.Tainted
	}, sdk.SidecarDecisionApprove)
	self.closing.Effects().Did(userTeam6ReadEffect, requestId.String())
	if decided := self.outcome(ctx, t, session, requestId); decided.State != string(sidecar.DirectoryRequestApproved) || decided.Endorsement != "device" {
		t.Fatalf("the agent reads its request as %+v", decided)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.ben.device, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Ben's laptop has no key of the repo it was granted: %v", err)
	}
	var body bytes.Buffer
	if _, err := benEvs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userTeam6AgentPath, Fresh: true}, &body); err != nil || body.String() != userTeam6AgentBody {
		t.Fatalf("Ben's laptop reads the granted file as %q: %v", body.String(), err)
	}
	self.closing.Screens().Showed("ben's laptop", "the granted file", body.String())
	// the grant is the laptop's the agent runs on, not Ben's phone's
	checkUserTeam6Rights(t, self.benPhone.app.Core().ConfigFollower().Client(), self.benPhone.app.Core().Identity().SidecarId, repoId, false)
	self.closing.Effects().Read(userTeam6ReadEffect, func(context.Context) ([]string, error) { return self.approved(ctx, true) })
	self.closing.Effects().Read(userTeam6GrantEffect, func(context.Context) ([]string, error) { return self.approved(ctx, false) })
}

// Ben's approved requests as his laptop's log and directory hold them: of repos, or of the workers whose grant is
// activated there, each as often as it is.
func (self *userTeam6Agents) approved(ctx context.Context, repos bool) ([]string, error) {
	views, err := self.ben.directory.GetRequests(ctx, &sidecar.DirectoryRequestFilter{Mine: true, States: []sidecar.DirectoryRequestState{sidecar.DirectoryRequestApproved}})
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, view := range views {
		if repos != (len(view.Request.GetTarget().GetRepoId()) != 0) {
			continue
		}
		count := 1
		if !repos {
			count = self.activations(view.Request.GetApproval())
		}
		for range count {
			ids = append(ids, view.RequestId.String())
		}
	}
	return ids, nil
}

// How often the network's log activates the grant approval carries.
func (self *userTeam6Agents) activations(approval *protocol.ApprovalRequest) int {
	client := self.ben.device.Follower().Client()
	grantId := sidecar.AclGrantId(sidecar.Id(approval.GetApprovalId()), [32]byte(approval.GetPayloadSha256()))
	count := 0
	for _, kept := range client.BridgeEntries(1, client.Pin().GetVersion()) {
		entry := &bridge.AuthEntry{}
		if proto.Unmarshal(kept.EntryBytes, entry) != nil || entry.GetKind() != uint32(bridge.AuthEntryKindStatement) {
			continue
		}
		signed, activate := &bridge.Signed{}, &protocol.GrantActivate{}
		if proto.Unmarshal(entry.GetBody(), signed) == nil && signed.GetType() == uint32(bridge.SignedType_SIGNED_GRANT_ACTIVATE) &&
			proto.Unmarshal(signed.GetBody(), activate) == nil && bytes.Equal(activate.GetGrantId(), grantId[:]) {
			count += 1
		}
	}
	return count
}

// The agent finds Ana's worker, asks for the port it announces, and dials it once Ana agreed. No other port of hers
// answers, asked for or not.
func (self *userTeam6Agents) askToDial(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) {
	t.Helper()
	anaId, benId := self.ana.device.Sidecar().Identity().SidecarId, self.ben.device.Sidecar().Identity().SidecarId
	port := fmt.Sprintf("tcp:%d", userTeam6PreviewPort)
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, "Ana's worker in the agent's listing", func(wait context.Context) (bool, error) {
		var page struct {
			Announcements []*sidecar.DirectoryStub `json:"announcements"`
		}
		readUserRecordMcp(wait, t, session, "directory_list", map[string]any{"kind": "worker", "active_only": true}, &page)
		return slices.ContainsFunc(page.Announcements, func(stub *sidecar.DirectoryStub) bool {
			return stub.SidecarId == anaId.String() && stub.Requests == "open" && len(stub.Services) == 1 && stub.Services[0].Name == port
		}), nil
	})
	announced, unannounced := netip.AddrPortFrom(self.address, userTeam6PreviewPort), netip.AddrPortFrom(self.address, userTeam6QuietPort)
	net3Denied(t, ctx, self.bridges, self.benWire, self.preview, announced)

	refused, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "directory_request", Arguments: map[string]any{
		"target": fmt.Sprintf("worker:%s:tcp:%d", anaId, userTeam6QuietPort), "access": "dial",
	}})
	if err == nil && (refused == nil || !refused.IsError) {
		t.Fatal("the agent could ask for a port Ana's worker does not announce")
	}
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	defer func() {
		// the agent is told only that its tool failed, so a red case says why in the directory's own words
		if t.Failed() {
			_, err := self.ben.directory.Request(ctx, &sidecar.DirectoryRequestAsk{
				Target: &protocol.RequestTarget{SidecarId: anaId.Bytes(), TcpPorts: []uint32{userTeam6PreviewPort}},
				Role:   uint32(protocol.AclAction_ACL_ACTION_DIAL), GrantExpiresMillis: expires.UnixMilli(), FiledBy: sidecar.DirectoryFiledByAgent,
			})
			t.Logf("the directory's answer to the same ask: %v", err)
		}
	}()
	requestId := self.endorsed(ctx, t, session, map[string]any{
		"target": fmt.Sprintf("worker:%s:%s", anaId, port), "access": "dial", "expires": expires.Format(time.RFC3339),
	}, fmt.Sprint(userTeam6PreviewPort))
	net3Denied(t, ctx, self.bridges, self.benWire, self.preview, announced)
	self.decide(ctx, t, requestId, func(asked *sdk.SidecarAccessRequest) bool {
		return asked.WorkerSidecarId != nil && asked.WorkerSidecarId.String() == anaId.String() && asked.Access == "dial" &&
			asked.TcpPorts != nil && asked.TcpPorts.Len() == 1 && asked.TcpPorts.Get(0) == userTeam6PreviewPort &&
			asked.SubjectId != nil && asked.SubjectId.String() == benId.String() && asked.GrantExpiresMillis == expires.UnixMilli()
	}, sdk.SidecarDecisionApprove)
	self.closing.Effects().Did(userTeam6GrantEffect, requestId.String())
	if decided := self.outcome(ctx, t, session, requestId); decided.State != string(sidecar.DirectoryRequestApproved) || !slices.Equal(decided.TcpPorts, []uint32{userTeam6PreviewPort}) {
		t.Fatalf("the agent reads its request as %+v", decided)
	}
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, "Ana's approval in the network's log", func(context.Context) (bool, error) {
		activated, err := self.approved(ctx, false)
		return 0 < len(activated), err
	})
	if err := self.bridges.AwaitAdopted(ctx, self.ben.device.Follower().Client().Pin().GetVersion()); err != nil {
		self.bridges.FailProgress(t, "adopt the grant Ana approved", err, nil)
	}
	net3CheckMap(t, ctx, self.bridges, self.benWire, self.preview, announced)
	net3Denied(t, ctx, self.bridges, self.benWire, self.quiet, unannounced)

	var approval struct {
		Rows []struct {
			ApprovalId string   `json:"approval_id"`
			State      string   `json:"state"`
			Channels   []string `json:"channels"`
		} `json:"rows"`
	}
	readUserRecordMcp(ctx, t, session, "approval_status", map[string]any{}, &approval)
	if len(approval.Rows) != 2 {
		t.Fatalf("Ben endorsed two requests, and approval_status lists %+v", approval.Rows)
	}
	for _, row := range approval.Rows {
		if !slices.Equal(row.Channels, []string{"device"}) {
			t.Errorf("Ben's phone endorsed %s, which the agent reads as %+v", row.ApprovalId, row)
		}
	}
}

// Once the run has read what others wrote, its asks say so to both people, and Ana declines this one.
func (self *userTeam6Agents) askTainted(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, runs *sidecar.RunStore, runId sidecar.Id) {
	t.Helper()
	var page struct {
		Announcements []*sidecar.DirectoryStub `json:"announcements"`
	}
	readUserRecordMcp(ctx, t, session, "directory_list", map[string]any{"kind": "worker", "untrusted": "include"}, &page)
	if run, err := runs.Get(runId); err != nil || run == nil || !run.Tainted {
		t.Fatalf("reading others' words did not taint the run: %+v, %v", run, err)
	}
	repoId := self.repo.RepoId()
	requestId := self.endorsed(ctx, t, session, map[string]any{"target": "repo:" + repoId.String(), "access": "writer", "reason": userTeam6AgentReason})
	self.decide(ctx, t, requestId, func(asked *sdk.SidecarAccessRequest) bool {
		return asked.Tainted && asked.Access == "writer" && asked.Endorsement == "device"
	}, sdk.SidecarDecisionDeny)
	decided := self.outcome(ctx, t, session, requestId)
	if decided.State != string(sidecar.DirectoryRequestDenied) || !decided.Tainted || decided.Endorsement != "device" {
		t.Fatalf("the agent reads its declined request as %+v", decided)
	}
	checkUserTeam6Rights(t, self.ben.device.Follower().Client(), self.ben.device.Sidecar().Identity().SidecarId, repoId, true)
}

// An announcement as directory_list answers it: a repo stands by its name or its id, in a field of its own.
type userTeam6Announcement struct {
	sidecar.DirectoryStub
	Repo string `json:"repo"`
}

// The announcement of Ana's repo as the agent lists it, nil for none.
func (self *userTeam6Agents) announcedRepo(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) *userTeam6Announcement {
	t.Helper()
	var page struct {
		Announcements []*userTeam6Announcement `json:"announcements"`
	}
	readUserRecordMcp(ctx, t, session, "directory_list", map[string]any{"kind": "repo", "repo": self.repo.RepoId().String(), "untrusted": "include"}, &page)
	for _, stub := range page.Announcements {
		if stub.Repo == "id:"+self.repo.RepoId().String() {
			return stub
		}
	}
	return nil
}

// Ana names her repo on her phone and takes the name back. The team's directory keeps the id alone, and no version of
// the name's file opens for Ben any more.
func (self *userTeam6Agents) takeNameBack(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, qualification *userTeamQualification) {
	t.Helper()
	directory, repoId := self.anaPhone.app.GetDirectory(), userTeam6SdkId(t, self.repo.RepoId())
	named := func(stub *userTeam6Announcement) bool {
		text, err := json.Marshal(stub)
		return err == nil && bytes.Contains(text, []byte(userTeam6AgentRepoName))
	}
	s12SdkResult(ctx, t, "announce the repo by name", func(callback sdk.SidecarResultCallback) {
		directory.AnnounceRepo(repoId, &sdk.SidecarRepoAnnouncement{DisplayName: userTeam6AgentRepoName}, callback)
	})
	var listed *userTeam6Announcement
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, "the repo's name in the agent's listing", func(wait context.Context) (bool, error) {
		listed = self.announcedRepo(wait, t, session)
		return listed != nil && named(listed), nil
	})
	shown, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed("ben's laptop", "the team's directory", string(shown))
	benEvs, err := self.ben.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	files, path := benEvs.Repo(self.team.DirectoryId()), sidecar.DirectoryRepoPath(self.repo.RepoId())
	// the versions of the name's file Ben's laptop can still open the name in
	readable := func(ctx context.Context) ([]uint64, error) {
		history, err := files.History(ctx, &sidecar.EvsReadArgs{RefName: sidecar.DirectoryCardsRefName(), Path: path, Fresh: true})
		if err != nil {
			return nil, err
		}
		versions := []uint64{}
		for _, version := range history.Versions {
			var content bytes.Buffer
			if _, err := files.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: sidecar.DirectoryCardsRefName(), Path: path, Version: version.Version, Fresh: true}, &content); err == nil &&
				bytes.Contains(content.Bytes(), []byte(userTeam6AgentRepoName)) {
				versions = append(versions, version.Version)
			}
		}
		return versions, nil
	}
	if versions, err := readable(ctx); err != nil || len(versions) == 0 {
		t.Fatalf("Ben's laptop does not find the name it was shown: %v, %v", versions, err)
	}
	answer := make(chan *sdk.SidecarResult, 1)
	// evs's answer to the withdrawal is lost: her phone pushes the same one again and says hidden once evs has it
	withdrawing := qualification.disturb(t, self.world, userLostPushBy(self.anaPhone.app.Core().Identity().ClientId, self.team.DirectoryId()))
	s12SdkResult(ctx, t, "take the repo's name back", func(callback sdk.SidecarResultCallback) {
		directory.RevokeRepo(repoId, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			answer <- result
			callback.Result(result, err)
		}))
	})
	if result := <-answer; result.Value != sdk.SidecarDirectoryRevokeHidden {
		t.Fatalf("Ana's phone says %+v of a name that is hidden and not yet erased", result)
	}
	withdrawing()
	awaitPassiveVaultWithinT3(t, ctx, userTeam6DecideTimeout, "the name to leave the agent's listing", func(wait context.Context) (bool, error) {
		return self.announcedRepo(wait, t, session) == nil, nil
	})
	// an agent is listed no private entry, and Ben's laptop holds the repo's id alone
	id := self.repo.RepoId()
	kept, err := self.ben.directory.List(&sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindRepo, RepoId: &id, IncludePrivate: true})
	if err != nil || len(kept) != 1 || kept[0].Display != sidecar.DirectoryItemPrivate {
		t.Fatalf("Ben's laptop holds %+v of the repo whose name was taken back, want its id as private: %v", kept, err)
	}
	if text, err := proto.Marshal(kept[0].Announcement); err != nil || bytes.Contains(text, []byte(userTeam6AgentRepoName)) {
		t.Fatalf("the private entry still holds the repo's name: %v", err)
	}
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "every readable copy of the name to be erased", func(wait context.Context) (bool, error) {
		// Ana's daemon erases at its next sync, which a listing of hers brings on
		if _, err := self.ana.directory.List(nil); err != nil {
			return false, err
		}
		versions, err := readable(wait)
		return err == nil && len(versions) == 0, err
	})
}

// Ben's laptop is taken over and writes a newer card in Ana's place, which announces her quiet port. Everyone keeps
// what Ana signed, her laptop says whose write it was, and her own next word stands.
func (self *userTeam6Agents) forge(ctx context.Context, t testing.TB) {
	t.Helper()
	anaCore, benCore := self.ana.device.Sidecar(), self.ben.device.Sidecar()
	anaId, benId := anaCore.Identity().SidecarId, benCore.Identity().SidecarId
	benEvs, err := self.ben.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	cards, path := benEvs.Repo(self.team.DirectoryId()), sidecar.DirectoryCardPath(anaId)
	var content bytes.Buffer
	if _, err := cards.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: sidecar.DirectoryCardsRefName(), Path: path, Fresh: true}, &content); err != nil {
		t.Fatalf("read Ana's card: %v", err)
	}
	stored, err := sidecar.DirectoryDecodeCard(content.Bytes(), nil)
	if err != nil {
		t.Fatal(err)
	}
	forged := proto.Clone(stored.Card).(*protocol.DirectoryCard)
	forged.Seq += 1
	index := slices.IndexFunc(forged.GetItems(), func(item *protocol.Announcement) bool {
		return item.GetKind() == uint32(sidecar.DirectoryAnnouncementKindWorker)
	})
	if index < 0 {
		t.Fatalf("Ana's card holds no worker: %+v", forged.GetItems())
	}
	forged.Items[index].Version += 1
	forged.Items[index].What.Services[0].Name = fmt.Sprintf("tcp:%d", userTeam6QuietPort)
	body, err := proto.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := benCore.Sign(sidecar.DirectorySignedPurpose, bridge.SignedType_SIGNED_DIRECTORY_CARD, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	alarms := make(chan sidecar.SidecarEvent, 16)
	defer anaCore.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventRecordAlarm {
			select {
			case alarms <- event:
			default:
			}
		}
	})()
	// each device that reads the card alarms it once
	if err := self.closing.Surprises().Expect("Ben's laptop writes a card in Ana's place", sidecartest.CaseSurpriseAlarm,
		"^"+string(sidecar.SidecarEventRecordAlarm)+" "+string(sidecar.SidecarRecordAlarmPathRule)+`( repo \S+)? peer `+benId.String()+"$", 1, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.Write(ctx, &sidecar.EvsWriteArgs{
		RefName: sidecar.DirectoryCardsRefName(), Path: path, Content: bytes.NewReader(wire), Size: int64(len(wire)),
	}); err != nil {
		t.Fatalf("write the forged card: %v", err)
	}
	if err := self.ana.directory.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case alarm := <-alarms:
		if alarm.RecordAlarm != sidecar.SidecarRecordAlarmPathRule || alarm.SidecarId == nil || *alarm.SidecarId != benId {
			t.Fatalf("Ana's laptop alarmed %+v, want Ben's write in her place", alarm)
		}
	case <-ctx.Done():
		t.Fatalf("Ana's laptop did not alarm the forged card: %v", ctx.Err())
	}
	announced := func(directory *sidecar.DirectoryClient) []string {
		names := []string{}
		items, err := directory.List(&sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindWorker, MemberId: &self.team.Owner.MemberId, ActiveOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			for _, service := range item.Announcement.GetWhat().GetServices() {
				names = append(names, service.GetName())
			}
		}
		return names
	}
	phone, _ := openUserTeam6Phone(ctx, t, self.anaPhone.app)
	for _, directory := range []*sidecar.DirectoryClient{self.ana.directory, phone} {
		if names := announced(directory); !slices.Equal(names, []string{fmt.Sprintf("tcp:%d", userTeam6PreviewPort)}) {
			t.Fatalf("a reader of the forged card lists Ana's worker with %v", names)
		}
	}
	net3Denied(t, ctx, self.bridges, self.benWire, self.quiet, netip.AddrPortFrom(self.address, userTeam6QuietPort))

	// she opts out: her laptop's next card replaces the forged one, and her worker is announced nowhere
	off := false
	if err := self.ana.directory.SetWorker(ctx, &sidecar.DirectoryWorkerSetting{On: &off, Requests: sidecar.DirectoryRequestsOpen}); err != nil {
		t.Fatalf("withdraw Ana's worker over the forged card: %v", err)
	}
	if err := flushCaseRecord(ctx, self.ana.record); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "Ana's phone to read her withdrawal", func(wait context.Context) (bool, error) {
		if err := phone.Sync(wait); err != nil {
			return false, err
		}
		return len(announced(phone)) == 0, nil
	})
}

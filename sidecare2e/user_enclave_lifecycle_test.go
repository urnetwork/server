//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The confirmed kind-19 create drives the synthetic provider lifecycle. The
// fixture starts ordinary household and tagged Team guests only after its
// evidence read. Each guest follows its real admission and repo grants. A
// different device verifies its signed writes through both stops and deletion.
func TestE2eUserEnc1ProviderLifecycle(t *testing.T) {
	stock := readUserEnc1StockRun(t)
	// nil in the parent, whose child has the world
	closing := newTierWholeClose(t, "ENC-1", true)
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
		evsRun, gkmRun := evs.RunCount(), gkm.RunCount()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		registry := newEnclaveFixtureDisclosure(t, world)
		publishEnclaveFixtureCatalog(ctx, world)

		launch := &enclaveFixtureLaunch{name: "dana", vmId: "fixture-enc1-workbench", enclaveId: sidecar.NewId()}
		script := launch.vmScript()
		statusStep := func(state computeservice.ComputeVmState) computetest.FakeEnclaveVmStep {
			return computetest.FakeEnclaveVmStep{
				Operation: computetest.FakeEnclaveStatus,
				Vm:        &computeservice.ComputeVm{VmId: launch.vmId, State: state},
			}
		}
		script.Steps = append(script.Steps[:2], statusStep(computeservice.ComputeVmStopped),
			statusStep(computeservice.ComputeVmRunning), computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveDelete},
			statusStep(computeservice.ComputeVmDeleted))
		fake := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
			Clock: world.clock, Scripts: []computetest.FakeEnclaveVmScript{script},
		})
		provider := computeservice.NewReferenceProvider(fake)
		launch.approve(ctx, world, registry, provider)
		launch.checkBrokerBoundary(ctx, world)

		laptop, phone := launch.approval.requester, launch.approval.approver
		household, err := laptop.Network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "enc1-household-guest", Count: 1})
		if err != nil {
			t.Fatalf("enroll the ordinary household guest: %v", err)
		}
		const workerTag = "enc1-worker"
		settings := DefaultWorldTeamSettings()
		settings.Name = "enc1-team"
		settings.Tags = []string{workerTag}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("open the Team's hosted admission and repos: %v", err)
		}
		tagId, ok := team.TagId(workerTag)
		if !ok {
			t.Fatal("the Team did not verify the worker tag")
		}
		tagged, err := team.EnrollTagged(ctx, team.Owner, workerTag, 1, "enc1-team-guest")
		if err != nil {
			t.Fatalf("enroll the ordinary tagged Team guest: %v", err)
		}
		guests := []*userEnc1Guest{
			{owner: laptop, reader: phone, device: household[0]},
			{owner: team.Clients[0], reader: team.Clients[1], device: tagged[0], team: team, tag: workerTag, tagId: tagId},
		}
		if guests[0].device.Network.NetworkId == guests[1].device.Network.NetworkId {
			t.Fatal("the household and Team guests need separate networks")
		}
		for _, guest := range guests {
			identity := guest.device.Sidecar().Identity()
			if identity == nil || identity.NetworkId != sidecar.Id(guest.device.Network.NetworkId) ||
				guest.device.Sidecar().Admitted() || guest.state(ctx, t).SidecarRow(identity.SidecarId) != nil {
				t.Fatalf("%s held a verified admission before the fixture read evidence", guest.device.Name)
			}
		}
		if len(fake.Calls()) != 0 {
			t.Fatal("the synthetic provider received a call before the approved create was used")
		}
		if err := laptop.Sidecar().Authorize(ctx, launch.action, nil); err != nil {
			t.Fatalf("use Dana's approved create: %v", err)
		}
		outcome := launch.action.Outcome
		if outcome == nil || outcome.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(outcome.EffectRef, []byte(launch.vmId)) {
			t.Fatalf("the approved create did not retain its fixture VM receipt: %+v", outcome)
		}
		userEnc1VmStatus(ctx, t, provider, launch.vmId, computeservice.ComputeVmRunning)
		nonce := sha256.Sum256([]byte(launch.vmId))
		evidence, err := provider.VmEvidence(ctx, launch.vmId, nonce[:])
		if err != nil || evidence == nil || evidence.Scheme != sidecar.ComputePolicySchemeEnclave ||
			!bytes.Equal(evidence.Document, []byte("fixture evidence for "+launch.vmId)) {
			t.Fatalf("read the fixture VM's opaque evidence: %v", err)
		}

		// File the household's explicit policy through the confirmed writer.
		// Its general repo access will come from the individual repo grants.
		householdNetwork := &WorldNetwork{T3Network: laptop.Network, Clients: []*sidecart3.T3Device{laptop, phone}}
		if _, err := world.SaveAclPolicy(ctx, householdNetwork, laptop, `{"grants":[]}`); err != nil {
			t.Fatalf("save Dana's signed household work policy: %v", err)
		}
		for _, guest := range guests {
			guest.admit(ctx, t)
			guest.openWorkRepo(ctx, t)
			guest.write(ctx, t, "work/first.txt", "The admitted guest wrote the first work file.\n")
		}
		userEnc1VmStatus(ctx, t, provider, launch.vmId, computeservice.ComputeVmStopped)
		for _, guest := range guests {
			if err := guest.device.Sidecar().CloseAndWait(ctx); err != nil {
				t.Fatalf("stop %s's ordinary Sidecar: %v", guest.device.Name, err)
			}
			guest.readWrites(ctx, t, guest.readerRepo)
		}
		stock.cut(ctx, t, world.World, userEnc1Stopped, guests)

		userEnc1VmStatus(ctx, t, provider, launch.vmId, computeservice.ComputeVmRunning)
		for _, guest := range guests {
			before := guest.device.Sidecar()
			if err := guest.device.Restart(ctx); err != nil {
				t.Fatalf("restart %s on its kept enrollment: %v", guest.device.Name, err)
			}
			after := guest.device.Sidecar()
			if after == before || after.Identity() == nil || after.Identity().SidecarId != guest.id || !after.Admitted() {
				t.Fatalf("%s did not resume with its original signed identity", guest.device.Name)
			}
			guest.deviceRepo = guest.repo(ctx, t, guest.device)
			guest.readWrites(ctx, t, guest.deviceRepo)
			guest.write(ctx, t, "work/resumed.txt", "The same guest appended work after restart.\n")
		}
		stock.cut(ctx, t, world.World, userEnc1Resumed, guests)
		for _, guest := range guests {
			guest.revoke(ctx, t)
		}

		if err := provider.DeleteVm(ctx, launch.vmId); err != nil {
			t.Fatalf("delete the synthetic VM after withdrawing both ordinary admissions: %v", err)
		}
		userEnc1VmStatus(ctx, t, provider, launch.vmId, computeservice.ComputeVmDeleted)
		for _, guest := range guests {
			guest.readWrites(ctx, t, guest.readerRepo)
		}
		stock.cut(ctx, t, world.World, userEnc1Deleted, guests)
		want := []computetest.FakeEnclaveOperation{
			computetest.FakeEnclaveCreate, computetest.FakeEnclaveStatus, computetest.FakeEnclaveEvidence,
			computetest.FakeEnclaveStatus, computetest.FakeEnclaveStatus, computetest.FakeEnclaveDelete, computetest.FakeEnclaveStatus,
		}
		calls := fake.Calls()
		if len(calls) != len(want) || calls[0].Match != script.Match {
			t.Fatalf("the authorized fixture VM did not use its one scripted incarnation: %v", calls)
		}
		for i, call := range calls {
			if call.Operation != want[i] || call.VmId != launch.vmId || call.Err != nil {
				t.Fatalf("fixture VM lifecycle call %d differs from its script: %+v", i, call)
			}
		}
		if err := world.Restart(worldBlockComputeLedger); err != nil {
			t.Fatalf("restart the broker over Dana's paid lot: %v", err)
		}
		launch.checkPaidBalance(ctx, world)
		for _, guest := range guests {
			for _, write := range guest.writes {
				userEncShowed(closing, guest.reader.Name, write.path, write.body, map[string]string{"line of a work file": strings.TrimSpace(write.body)})
			}
		}
		closing.Effects().Did("machine", launch.vmId)
		closing.Effects().Read("machine", func(context.Context) ([]string, error) {
			made := []string{}
			for _, call := range fake.Calls() {
				if call.Operation == computetest.FakeEnclaveCreate {
					made = append(made, call.VmId)
				}
			}
			return made, nil
		})
		closing.leaveOut("the case reads Dana's paid lot before the launch and after the broker's restart", sidecartest.CaseCheckMoney)
		closing.leaveOut("another device reads each guest's admission, grant and removal in the log as it is made", sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		if stock != nil {
			restarts := evs.RunCount() - evsRun + gkm.RunCount() - gkmRun
			if restarts != stock.faults || stock.storeFaults.Load() != 0 {
				t.Fatal("ENC-1 observed an unexpected hosted block restart or store fault")
			}
			stock.completed = true
		}
	})
	stock.report(t, childOutput, ranChild)
}

func userEnc1VmStatus(ctx context.Context, t testing.TB, provider computeservice.ComputeProvider, vmId string, state computeservice.ComputeVmState) {
	t.Helper()
	report, err := provider.VmStatus(ctx, vmId)
	if err != nil || report == nil || report.VmId != vmId || report.State != state || report.ReadTime.IsZero() {
		t.Fatalf("fixture VM state %d: %+v, %v", state, report, err)
	}
}

type userEnc1Guest struct {
	owner, reader, device  *sidecart3.T3Device
	team                   *WorldTeam
	tag                    string
	tagId, id, repoId      sidecar.Id
	readerRepo, deviceRepo *sidecar.EvsRepo
	readerKey              *sidecar.EvsRepoKey
	writes                 []userEnc1Write
}

type userEnc1Write struct {
	path, body string
	ack        *sidecar.EvsWriteResult
}

func (self *userEnc1Guest) state(ctx context.Context, t testing.TB) *sidecar.ConfigState {
	t.Helper()
	config := self.reader.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("%s's independent config read: %v", self.reader.Name, err)
	}
	state := config.State()
	if state == nil {
		t.Fatalf("%s has no verified config", self.reader.Name)
	}
	return state
}

func (self *userEnc1Guest) admit(ctx context.Context, t testing.TB) {
	t.Helper()
	devices := []*sidecart3.T3Device{self.device}
	if self.team == nil {
		if err := self.device.Network.Admit(ctx, devices); err != nil {
			t.Fatalf("confirm the household guest's normal admission: %v", err)
		}
	} else if err := self.team.AdmitTaggedDevices(ctx, self.owner, self.tag, devices); err != nil {
		t.Fatalf("file the Team guest's normal tagged admission: %v", err)
	}
	identity := self.device.Sidecar().Identity()
	if identity == nil || identity.SidecarId == self.owner.Sidecar().Identity().SidecarId ||
		identity.SidecarId == self.reader.Sidecar().Identity().SidecarId || self.owner == self.reader {
		t.Fatalf("%s needs a guest identity distinct from its signer and reader", self.device.Name)
	}
	self.id = identity.SidecarId
	witness := self.state(ctx, t)
	local := self.device.Follower().VerifiedState()
	if !self.device.Sidecar().Admitted() || local == nil {
		t.Fatalf("%s did not stand on its own verified admission", self.device.Name)
	}
	signer := self.owner.Sidecar().Identity().SidecarId
	for _, state := range []*sidecar.ConfigState{witness, local} {
		row := state.SidecarRow(self.id)
		if row == nil || row.GetAdmittedAt() == 0 || row.GetRevokedAt() != 0 ||
			!worldAdmissionKeyEqual(state.IdentityKey(self.id), identity.IdentityPublicKey) ||
			len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], signer.Bytes()) {
			t.Fatalf("the verified admission for %s did not carry the expected signed identity", self.device.Name)
		}
		if self.team == nil {
			if !bytes.Equal(row.GetMemberId(), self.owner.MemberId.Bytes()) || len(row.GetTagIds()) != 0 {
				t.Fatal("the household guest was admitted outside the sponsor's member")
			}
		} else if len(row.GetMemberId()) != 0 || len(row.GetTagIds()) != 1 ||
			!bytes.Equal(row.GetTagIds()[0], self.tagId.Bytes()) || !bytes.Equal(row.GetSponsor(), self.owner.MemberId.Bytes()) {
			t.Fatal("the Team guest did not receive its sole worker tag and signed sponsor")
		}
	}
}

func (self *userEnc1Guest) openWorkRepo(ctx context.Context, t testing.TB) {
	t.Helper()
	network := self.device.Network
	ownerRepo, err := network.CreateRepo(ctx, self.owner, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create %s's ordinary hosted work repo: %v", self.device.Name, err)
	}
	self.repoId = ownerRepo.RepoId()
	if got := self.access(ctx, t); got.Rights != 0 || got.Reason != sidecar.AclReasonNoGrant {
		t.Fatalf("%s reached the work repo without a signed write grant: %+v", self.device.Name, got)
	}
	if _, err := network.Grant(ctx, self.owner, self.repoId, self.reader.Sidecar().Identity().SidecarId,
		protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatalf("file the independent reader's grant: %v", err)
	}
	if _, err := network.Grant(ctx, self.owner, self.repoId, self.id, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("file %s's work grant: %v", self.device.Name, err)
	}
	if got := self.access(ctx, t); !got.Rights.Has(sidecar.AclEvsRead|sidecar.AclEvsWrite) || got.Rights.Has(sidecar.AclEvsAdmin) {
		t.Fatalf("%s did not receive exactly the required work rights: %+v", self.device.Name, got)
	}

	guestKey, err := worldKeysAwaitGeneration(ctx, self.device, self.repoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatalf("%s did not obtain the hosted work key: %v", self.device.Name, err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.reader, self.repoId, guestKey.Generation(), defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the independent reader did not catch up to %s's work generation: %v", self.device.Name, err)
	}
	readerKey, err := self.reader.Gkm.RepoKey(ctx, self.repoId, guestKey.Generation())
	if err != nil || readerKey == nil || readerKey.Generation() != guestKey.Generation() || !bytes.Equal(readerKey.Commitment(), guestKey.Commitment()) {
		t.Fatalf("the independent reader did not obtain %s's work generation: %v", self.device.Name, err)
	}
	self.readerKey = readerKey
	self.readerRepo = self.repo(ctx, t, self.reader)
	self.deviceRepo = self.repo(ctx, t, self.device)
}

func (self *userEnc1Guest) access(ctx context.Context, t testing.TB) sidecar.AclEvsAccess {
	t.Helper()
	acl, err := self.state(ctx, t).Acl()
	if err != nil {
		t.Fatalf("verify %s's grant in the independent config view: %v", self.device.Name, err)
	}
	return acl.EvsAccess(sidecar.AclSidecarSubject(self.id), self.repoId, sidecar.AclTokenAudienceEvs, time.Now())
}

func (self *userEnc1Guest) repo(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.EvsRepo {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatalf("open %s's normal hosted EVS client: %v", device.Name, err)
	}
	return evs.Repo(self.repoId)
}

func (self *userEnc1Guest) write(ctx context.Context, t testing.TB, path, body string) {
	t.Helper()
	ack, err := self.deviceRepo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil || ack == nil || ack.PushId == (sidecar.Id{}) || ack.Version == 0 || ack.PathVersion == 0 {
		t.Fatalf("%s did not acknowledge its signed work file %s: %v", self.device.Name, path, err)
	}
	if slices.ContainsFunc(self.writes, func(write userEnc1Write) bool { return write.ack.PushId == ack.PushId }) {
		t.Fatal("the resumed guest did not commit a distinct push")
	}
	self.writes = append(self.writes, userEnc1Write{path: path, body: body, ack: ack})
	self.readWrites(ctx, t, self.readerRepo)
}

func (self *userEnc1Guest) readWrites(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) {
	t.Helper()
	for _, write := range self.writes {
		self.readWrite(ctx, t, repo, nil, write)
	}
}

func (self *userEnc1Guest) readWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, refId *sidecar.Id, write userEnc1Write) *sidecar.EvsFileInfo {
	t.Helper()
	var out bytes.Buffer
	read, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefId: refId, Path: write.path, Fresh: true}, &out)
	if err != nil || read == nil || out.String() != write.body || read.Path != write.path || read.SignerSidecarId != self.id ||
		read.PushId != write.ack.PushId || read.CommitVersion != write.ack.Version || read.Version != write.ack.PathVersion {
		t.Fatalf("the hosted reader did not recover %s's exact committed file %s: %v", self.device.Name, write.path, err)
	}
	return read
}

func (self *userEnc1Guest) revoke(ctx context.Context, t testing.TB) {
	t.Helper()
	network := self.device.Network
	network.Retire(self.device)
	pin, err := network.FileStatement(ctx, self.owner, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		SidecarId: self.id.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
	})
	if err != nil {
		t.Fatalf("file %s's signed removal: %v", self.device.Name, err)
	}
	row := self.state(ctx, t).SidecarRow(self.id)
	if row == nil || row.GetRevokedAt() != pin.GetVersion() {
		t.Fatalf("the independent reader did not verify %s's exact removal pin", self.device.Name)
	}
	if got := self.access(ctx, t); got.Rights != 0 || got.Reason != sidecar.AclReasonRevoked {
		t.Fatalf("the independent gate view did not revoke %s's work rights: %+v", self.device.Name, got)
	}
	if err := self.device.Sidecar().CloseAndWait(ctx); err != nil {
		t.Fatalf("close the removed guest %s before provider teardown: %v", self.device.Name, err)
	}
}

const (
	userEnc1Stopped = "stopped"
	userEnc1Resumed = "resumed"
	userEnc1Deleted = "deleted"
)

type userEnc1StockRun struct {
	seed, checkpoint string
	block            string
	faults           int
	storeFaults      atomic.Int64
	completed        bool
}

func readUserEnc1StockRun(t testing.TB) *userEnc1StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "fake-provider" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the ENC-1 schedule requires the fake-provider stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	stock := &userEnc1StockRun{seed: seedText}
	if chaos == "1" {
		checkpoints := [...]struct{ checkpoint, block string }{
			{userEnc1Stopped, WorldBlockEvs},
			{userEnc1Resumed, WorldBlockGkm},
			{userEnc1Deleted, WorldBlockEvs},
		}
		selected := checkpoints[seed%uint64(len(checkpoints))]
		stock.checkpoint, stock.block = selected.checkpoint, selected.block
	}
	return stock
}

type userEnc1RecoveryRead struct {
	guest *userEnc1Guest
	gkm   *sidecar.GkmApi
	state *sidecar.ConfigState
	gen   *bridge.Signed
	files []*sidecar.EvsFileInfo
}

// Call the enrolled reader's authenticated GKM route even though the reader
// already holds the generation.
func (read *userEnc1RecoveryRead) readGeneration(ctx context.Context) (*protocol.GkmGenerationsReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	key := read.guest.readerKey
	return read.gkm.Generations(ctx, read.guest.repoId, key.GroupId(), key.Generation()-1)
}

func (read *userEnc1RecoveryRead) signedGeneration(ctx context.Context, t testing.TB) *bridge.Signed {
	t.Helper()
	guest := read.guest
	reply, err := read.readGeneration(ctx)
	rotations := reply.GetGenerations()
	if err != nil || len(rotations) == 0 {
		t.Fatalf("%s could not read its original work generation from hosted GKM: %v", guest.reader.Name, err)
	}
	encoded, err := proto.Marshal(rotations[0])
	if err != nil {
		t.Fatalf("encode the hosted generation statement: %v", err)
	}
	key := guest.readerKey
	generation, err := sidecar.ParseGenRotate(encoded, key.GroupId(), key.Generation(), sidecar.GkmIdentityKeys(read.state))
	if err != nil || generation == nil || !bytes.Equal(generation.Rotate.GetRepoId(), guest.repoId.Bytes()) ||
		!bytes.Equal(generation.Rotate.GetCommitment(), key.Commitment()) ||
		!proto.Equal(generation.Rotate.GetAuth(), key.Auth()) || !read.state.OnChain(generation.Rotate.GetAuth()) {
		t.Fatalf("%s did not verify the same signed GKM work generation: %v", guest.reader.Name, err)
	}
	return generation.Signed
}

func (stock *userEnc1StockRun) cut(ctx context.Context, t testing.TB, world *World, checkpoint string, guests []*userEnc1Guest) {
	t.Helper()
	if stock == nil || stock.checkpoint != checkpoint {
		return
	}
	peerName := userEnc1Peer(stock.block)
	blocked, peer, compute := world.Block(stock.block), world.Block(peerName), world.Block(worldBlockComputeLedger)
	blockedRun, peerRun, computeRun := blocked.RunCount(), peer.RunCount(), compute.RunCount()
	reads := make([]userEnc1RecoveryRead, 0, len(guests))
	for _, guest := range guests {
		args, err := guest.reader.Sidecar().GkmApiArgs()
		if err != nil || args == nil || args.GkmUrl != world.T3().Api().ServiceOrigin(WorldBlockGkm) {
			t.Fatalf("open %s's authenticated GKM connection to the test-owned service: %v", guest.reader.Name, err)
		}
		api, err := sidecar.NewGkmApi(args)
		if err != nil {
			t.Fatalf("open %s's GKM read client: %v", guest.reader.Name, err)
		}
		api.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: guest.repoId, Role: sidecar.GkmScopeRoleRead}})
		read := userEnc1RecoveryRead{guest: guest, gkm: api, state: guest.state(ctx, t)}
		read.gen = read.signedGeneration(ctx, t)
		for _, write := range guest.writes {
			read.files = append(read.files, guest.readWrite(ctx, t, guest.readerRepo, nil, write))
		}
		if len(read.files) == 0 || read.files[0].RefId == (sidecar.Id{}) {
			t.Fatalf("%s did not verify a signed EVS work ref before the cut", guest.reader.Name)
		}
		reads = append(reads, read)
	}
	if err := world.Stop(stock.block); err != nil {
		t.Fatalf("stop the test-owned %s block at %s: %v", stock.block, checkpoint, err)
	}
	for _, read := range reads {
		if stock.block == WorldBlockEvs {
			read.checkEvsUnavailable(ctx, t, checkpoint)
			read.checkGeneration(ctx, t, checkpoint)
		} else {
			read.checkGkmUnavailable(ctx, t, checkpoint)
			read.checkFiles(ctx, t, checkpoint)
		}
	}
	_, blockedUp := blocked.Status()
	_, peerUp := peer.Status()
	if blockedUp || !peerUp || blocked.RunCount() != blockedRun || peer.RunCount() != peerRun || compute.RunCount() != computeRun {
		t.Fatalf("the private interruption did not keep only %s stopped at %s", stock.block, checkpoint)
	}
	if err := world.Start(stock.block); err != nil {
		t.Fatalf("restore the test-owned %s block at %s: %v", stock.block, checkpoint, err)
	}
	for _, read := range reads {
		reader := read.guest.reader
		pin := reader.Follower().Client().Pin()
		if err := world.T3().SyncGates(ctx, reader.Network.NetworkId, pin.GetVersion()); err != nil {
			t.Fatalf("restore %s's signed gate view at %s: %v", reader.Name, checkpoint, err)
		}
		read.checkGeneration(ctx, t, checkpoint)
		read.checkFiles(ctx, t, checkpoint)
	}
	if blocked.RunCount() != blockedRun+1 || peer.RunCount() != peerRun || compute.RunCount() != computeRun {
		t.Fatalf("the %s cut did not finish with one restart at %s", stock.block, checkpoint)
	}
	stock.faults++
}

func userEnc1Peer(block string) string {
	if block == WorldBlockEvs {
		return WorldBlockGkm
	}
	return WorldBlockEvs
}

func (read *userEnc1RecoveryRead) checkEvsUnavailable(ctx context.Context, t testing.TB, checkpoint string) {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	guest := read.guest
	file := read.files[0]
	var out bytes.Buffer
	info, err := guest.readerRepo.ReadHead(window, &sidecar.EvsReadArgs{RefId: &file.RefId, Path: file.Path, Fresh: true}, &out)
	evsRefusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || out.Len() != 0 || !ok || evsRefusal.Status != http.StatusServiceUnavailable || !evsRefusal.RefusesNothing() {
		t.Fatalf("%s did not observe a retryable EVS 503 with zero file bytes at %s: %v", guest.reader.Name, checkpoint, err)
	}

}

func (read *userEnc1RecoveryRead) checkGkmUnavailable(ctx context.Context, t testing.TB, checkpoint string) {
	t.Helper()
	reply, err := read.readGeneration(ctx)
	gkmRefusal, ok := sidecar.GkmErrorOf(err)
	if reply != nil || !ok || gkmRefusal.Status != http.StatusServiceUnavailable || !gkmRefusal.RefusesNothing() {
		t.Fatalf("%s did not observe a retryable GKM 503 with no generation at %s: %v", read.guest.reader.Name, checkpoint, err)
	}
}

func (read *userEnc1RecoveryRead) checkGeneration(ctx context.Context, t testing.TB, checkpoint string) {
	t.Helper()
	if !proto.Equal(read.gen, read.signedGeneration(ctx, t)) {
		t.Fatalf("%s read a different signed GKM generation at %s", read.guest.reader.Name, checkpoint)
	}
}

func (read *userEnc1RecoveryRead) checkFiles(ctx context.Context, t testing.TB, checkpoint string) {
	t.Helper()
	guest := read.guest
	for i, write := range guest.writes {
		before := read.files[i]
		after := guest.readWrite(ctx, t, guest.readerRepo, &before.RefId, write)
		if after.RefId != before.RefId || after.ClientId != before.ClientId || !after.Time.Equal(before.Time) || after.GitOid != before.GitOid {
			t.Fatalf("%s read a different signed EVS file %s at %s", guest.reader.Name, write.path, checkpoint)
		}
	}
}

const userEnc1ChildResult = "SIDECAR_E2E_ENC1_CHILD_RESULT "

type userEnc1Result struct {
	Seed       string `json:"seed"`
	Checkpoint string `json:"checkpoint"`
	Block      string `json:"block"`
	Faults     int    `json:"faults"`
}

func (stock *userEnc1StockRun) report(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if stock == nil || t.Failed() || t.Skipped() {
		return
	}
	want := userEnc1Result{Seed: stock.seed, Checkpoint: stock.checkpoint, Block: stock.block}
	if stock.checkpoint != "" {
		want.Faults = 1
	}
	if !ranChild {
		if !stock.completed || stock.faults != want.Faults {
			t.Fatal("the ENC-1 Stripe child did not finish the fake-provider lifecycle and its selected availability checks")
		}
		result, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", userEnc1ChildResult, result)
		return
	}

	found := false
	for line := range strings.SplitSeq(string(childOutput), "\n") {
		payload, ok := strings.CutPrefix(line, userEnc1ChildResult)
		if !ok {
			continue
		}
		var result userEnc1Result
		if found || json.Unmarshal([]byte(payload), &result) != nil || result != want {
			t.Fatal("the successful ENC-1 Stripe child returned a duplicate or invalid result")
		}
		found = true
	}
	if !found {
		t.Fatal("the successful ENC-1 Stripe child did not report completion")
	}
	t.Log("ENC-1 verified the fake-provider VM lifecycle, household and Team signed work, and the paid balance after broker restart")
	if want.Faults == 1 {
		t.Logf("ENC-1 %s: both readers observed retryable %s 503s, verified signed reads from %s during the cut, and recovered the same signed work and key generation",
			want.Checkpoint, strings.ToUpper(want.Block), strings.ToUpper(userEnc1Peer(want.Block)))
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"ENC-1","leg":"stack","variant":"fake-provider","seed":%q,"chaos":%t,"faults":%d}`,
		want.Seed, want.Faults == 1, want.Faults)
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The worlds FL-1 to FL-5 stand in: a person's phone and laptop, or a team
// with an Owner and a member's devices, each enrolled and admitted for real,
// holding the member's vault keys, the signed harness disclosures and a TEE
// model. Also the checks every one of these cases ends with (§10.3).
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFlClaudeSession = "dana-claude-review"
	userFlCodexSession  = "dana-codex-review"
	userFlHarnessGroup  = "In your harnesses"
	userFlTeeOnlyText   = "TEE only is on"
	userFlTeeOnlyNotice = "With TEE only on, ur sends Claude Code no task, and gives it none of your files, mail or history unless its model calls go through ur."
	userFlFloorText     = "Your team allows models in a TEE or on your device"
)

// What a scheduled run of one FL case has to say of itself. Nil outside a run
// the schedule started.
type userFlQualification struct {
	name       string
	variant    string
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	completed  bool
}

// Reads the leg the schedule set. The seed picks which checkpoint a chaos run
// loses the store at.
func readUserFlQualification(t *testing.T, name string, variants []string, checkpoints ...string) *userFlQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || !slices.Contains(variants, variant) || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the stack leg's %v with an explicit chaos mode and a canonical decimal seed", name, variants)
	}
	run := &userFlQualification{name: name, variant: variant, seed: seedText, chaos: chaos == "1",
		checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
	t.Cleanup(func() { run.report(t) })
	return run
}

// Whether the runner asked for the Community network whose NAS is its store.
func (self *userFlQualification) onStore() bool {
	return self != nil && self.variant == "store"
}

// At the seed's checkpoint of a chaos run, takes the store away under one signed
// file, sees the refusal that gives no byte, brings the store back on what it
// holds and reads the same signed version again.
func (self *userFlQualification) at(t testing.TB, ctx context.Context, store userPlanStore, checkpoint string, device *userFlDevice, repoId sidecar.Id, path string) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	if self.faults != 0 {
		t.Fatalf("%s already took its store away", self.name)
	}
	repo := device.Sidecar().EvsClient().Repo(repoId)
	read := func(version uint64) (*sidecar.EvsFileInfo, string, error) {
		ctx, cancel := context.WithTimeout(ctx, store.answerLimit())
		defer cancel()
		var body strings.Builder
		if version == 0 {
			file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
			return file, body.String(), err
		}
		file, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: version, Fresh: true, NoWait: true}, &body)
		return file, body.String(), err
	}
	signed, before, err := read(0)
	if err != nil || signed == nil || signed.Version == 0 || before == "" {
		t.Fatalf("read the signed file %s: %v", checkpoint, err)
	}
	store.stop(t)
	file, body, err := read(signed.Version)
	if file != nil || body != "" {
		t.Fatalf("a read with the store away gave %d bytes %s: %v", len(body), checkpoint, err)
	}
	store.requireAway(t, err)
	store.start(t, ctx)
	file, body, err = read(signed.Version)
	if err != nil || file == nil || file.PushId != signed.PushId || file.CommitVersion != signed.CommitVersion ||
		file.SignerSidecarId != signed.SignerSidecarId || body != before {
		t.Fatalf("the store came back without the same signed file %s: %v", checkpoint, err)
	}
	self.faults++
	t.Logf("%s seed %s lost its store once and read the same signed file back %s", self.name, self.seed, checkpoint)
}

// Marks that the case ran to its end.
func (self *userFlQualification) complete() {
	if self != nil {
		self.completed = true
	}
}

// Prints the qualification line of a case that passed whole, with the outages its chaos asked for.
func (self *userFlQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.completed || self.faults != want {
		t.Fatalf("%s completed=%t with %d verified outages, want %d", self.name, self.completed, self.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.variant, self.seed, self.chaos, self.faults)
}

// Dana's own agent's model at Chutes: the enrolled router chooses it and checks
// the policy, and this path stands for the attested instance, so that what the
// broker is asked for is the harness tasks' alone.
type userFlTeePath struct {
	model *computetest.ScriptedModel
}

// The path with a scripted model of its own behind it.
func newUserFlTeePath(t testing.TB) *userFlTeePath {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
	if err != nil {
		t.Fatal(err)
	}
	return &userFlTeePath{model: model}
}

// Runs one call the router let through, its attestation before any token.
func (self *userFlTeePath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	provider := call.Policy.Provider(call.Entry.Provider)
	if call.Name != teeWorldModel || provider == nil || len(provider.Profiles) == 0 || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
		return &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.Name, Message: "the recorded instance serves one model of a listed profile"}
	}
	profile := provider.Profiles[0]
	evidence, key := sha256.Sum256([]byte(userTeeEvidence)), sha256.Sum256([]byte(userTeeKeyLabel))
	attested := false
	return self.model.Generate(ctx, call, func(event *sidecar.InferEvent) {
		emit(event)
		if attested || event.Kind != sidecar.InferEventStart {
			return
		}
		attested = true
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
			Provider: provider.Id, Label: string(provider.Label), Scheme: userTeeScheme, Cpu: profile.Cpu,
			ProfileId: profile.Id, ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidence[:],
			KeySha256: key[:], InstanceId: userTeeInstance, VerifiedMillis: time.Now().UnixMilli(), Verifier: "fixture",
			ProviderModelId: provider.ProviderModelId(call.Entry.Model),
		}})
	})
}

// Runs one case over the hosted world: the config log's blocks and the case's
// own, the compute broker, a direct seller, and Chutes with its attested
// machines. The signed policy carries the harness disclosures, as a release's.
func runUserFlWorld(t *testing.T, closing *caseClose, texts []*sidecar.ComputePolicyDisclosure, configure func(*WorldSettings), run func(context.Context, testing.TB, *teeComputeWorld)) {
	t.Helper()
	runUserFlWorldWith(t, closing, texts, configure, nil, run)
}

// The same with its direct seller edited by direct, where that is not nil.
func runUserFlWorldWith(t *testing.T, closing *caseClose, texts []*sidecar.ComputePolicyDisclosure, configure func(*WorldSettings),
	direct func(*directComputeExtension), run func(context.Context, testing.TB, *teeComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 60
		// a device offers its sessions in a versionless file, which only the second format holds (§7.12)
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		if configure != nil {
			configure(settings)
		}
		configureComputeLedgerWorld(settings, "")
		closing.join(settings)
		ledger := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, t, newUserFlComputeWorldWith(t, ctx, ledger, texts, nil, direct))
	})
}

// The broker, the direct seller and Chutes' machines beside a running ledger.
func newUserFlComputeWorld(t testing.TB, ctx context.Context, ledger *computeLedgerWorld, texts []*sidecar.ComputePolicyDisclosure,
	deps func(*computeservice.ComputeEngineDeps)) *teeComputeWorld {
	t.Helper()
	return newUserFlComputeWorldWith(t, ctx, ledger, texts, deps, nil)
}

// The same with its direct seller edited by direct, where that is not nil.
func newUserFlComputeWorldWith(t testing.TB, ctx context.Context, ledger *computeLedgerWorld, texts []*sidecar.ComputePolicyDisclosure,
	deps func(*computeservice.ComputeEngineDeps), direct func(*directComputeExtension)) *teeComputeWorld {
	t.Helper()
	settings := defaultTeeComputeWorldSettings()
	// a coding harness's tier takes only a model that calls tools
	settings.CatalogModel = func(row *protocol.InferCatalogModel) { row.Tools = true }
	settings.ContextWindow, settings.MaxOutput = 200_000, 8192
	settings.Direct = &directComputeExtension{deps: deps, policy: func(policy *sidecar.ComputePolicy) {
		policy.Disclosures = append(policy.Disclosures, texts...)
	}}
	if direct != nil {
		direct(settings.Direct)
	}
	world := newTeeComputeWorld(t, ctx, ledger, settings)
	t.Cleanup(func() {
		if t.Failed() {
			world.logCalls()
		}
	})
	return world
}

// An access policy with this compute block. Nothing in these worlds proves
// where a machine or the network is, which only an Owner may accept (QD-2143).
func userFlPolicy(t testing.TB, compute map[string]any, rest map[string]any) []byte {
	t.Helper()
	document, block := maps.Clone(rest), maps.Clone(compute)
	block["anonymous_eu"] = true
	document["compute"] = block
	source, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// Checks that no harness task made the broker prepare, authorize or relay a
// call, and that no seller was sent one.
func requireUserFlBrokerIdle(t testing.TB, world *teeComputeWorld) {
	t.Helper()
	requireUserDirectCalls(t, world.directComputeWorld, 0)
	if prepared, sealed, calls := len(world.faults.PreparedCounts()), len(world.faults.Envelopes()), len(world.chutes.Calls()); prepared+sealed+calls != 0 {
		t.Fatalf("the broker prepared %d TEE calls and relayed %d, and Chutes took %d", prepared, sealed, calls)
	}
}

// One of a person's devices, however it was enrolled: a device of the world, or
// an app the SDK opened.
type userFlDevice struct {
	Name     string
	MemberId sidecar.Id
	core     *sidecar.Sidecar
	settings *sidecar.SidecarSettings
	// The world's device, nil for the SDK's app, which binds its own record and
	// its own search as every app does.
	t3 *sidecart3.T3Device
	// Its verified copy of the signed policy, once attached.
	policy *computetest.FakePolicyDevice
	// How its daemon hears of a changed file in a session's folder, nil for one that watches none.
	watch mcp.IngestFileWatch
}

// See T3Device.
func (self *userFlDevice) Sidecar() *sidecar.Sidecar {
	return self.core
}

// The newest version of the network's configuration this device has verified.
func (self *userFlDevice) configVersion() uint64 {
	return self.core.ConfigFollower().Client().Pin().GetVersion()
}

// The world's devices with their EVS clients open.
func userFlDevicesOf(t testing.TB, devices ...*sidecart3.T3Device) []*userFlDevice {
	t.Helper()
	opened := []*userFlDevice{}
	for _, device := range devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatalf("open %s's EVS client: %v", device.Name, err)
		}
		opened = append(opened, &userFlDevice{Name: device.Name, MemberId: device.MemberId, core: device.Sidecar(), settings: device.Settings, t3: device})
	}
	return opened
}

// Names devices in the network's configuration from its Owner's device, as they
// call them, and waits until each of them reads its own name there. A session's
// offer and a task's card say where they run by it.
func nameUserFlDevices(t testing.TB, ctx context.Context, owner *userFlDevice, names []string, devices ...*userFlDevice) {
	t.Helper()
	writer := owner.Sidecar().ConfigFollower().Client().ConfirmedWriter()
	pin, err := saveWorldBase(ctx, DefaultWorldSettings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			table, err := head.Names()
			if err != nil {
				return nil, err
			}
			for i, device := range devices {
				table.Names = append(table.Names, &protocol.ConfigName{SidecarId: device.Sidecar().Identity().SidecarId.Bytes(), Name: names[i]})
			}
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
			if err != nil {
				return nil, err
			}
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name the devices %v: %v", names, err)
	}
	for i, device := range devices {
		if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("%s follows the devices' names: %v", device.Name, err)
		}
		device.Name = names[i]
	}
}

// Waits until the device holds the repo's key.
func (self *userFlDevice) awaitKey(t testing.TB, ctx context.Context, repoId sidecar.Id) {
	t.Helper()
	settings := defaultWorldKeysSettings()
	if self.t3 != nil {
		if _, err := worldKeysAwaitGeneration(ctx, self.t3, repoId, 1, settings); err != nil {
			t.Fatalf("wait for %s's key to %s: %v", self.Name, repoId, err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(ctx, settings.GenerationTimeout)
	defer cancel()
	ref := sidecar.RecordStreamRefName(self.core.Identity().SidecarId)
	awaitUserHelp(t, ctx, self.Name+"'s key to "+repoId.String(), func() bool {
		// the name of a ref in the repo is sealed, so deriving it opens the key's delivery. The repo itself is
		// new to this device until it has read the log to the entry another device made it with.
		_, err := self.core.EvsClient().Repo(repoId).RefIdOf(ctx, ref)
		if err != nil && !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) && !errors.Is(err, sidecar.ErrGkmNoRepo) {
			t.Fatalf("open %s's key to %s: %v", self.Name, repoId, err)
		}
		return err == nil && self.core.GkmHeldKey(repoId, 1) != nil
	})
}

// One member's devices and what the person set up on them.
type userFlMember struct {
	devices []*userFlDevice
	infers  []*sidecar.EnrolledDirectInferTest
	vaultId sidecar.Id
	records []*sidecar.SidecarRecord
}

// Gives the devices the member's vault and its keys, a record bound to it, the
// member's own agent and the verified policy. The first device creates what
// the rest then join. A nil recorded leaves the devices the product's own path
// to Chutes' machines.
func setUpUserFlMember(t testing.TB, ctx context.Context, world *teeComputeWorld, recorded *userFlTeePath, devices ...*userFlDevice) *userFlMember {
	t.Helper()
	member := &userFlMember{devices: devices}
	first := devices[0]
	if first.t3 == nil {
		// her app makes her vault by itself, and her devices write her record to that one alone
		member.vaultId = awaitWorldMemberVault(ctx, t, first.Sidecar().ConfigFollower(), first.MemberId)
	} else {
		vault, err := first.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &first.MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatalf("create the member's vault: %v", err)
		}
		member.vaultId = vault.RepoId()
	}
	awaitUserFlKeys(t, ctx, devices, member.vaultId)
	for _, device := range devices {
		if device.t3 != nil {
			// a device offers its open sessions in a versionless file. A device's own store admits none by default
			// (SidecarStorageSettings.Format2), and no case there sends a task to a session.
			awaitUserHelp(t, ctx, device.Name+"'s signed file format", device.Sidecar().EvsClient().Format2Admitted)
		}
		// the record writes only to a vault its device's configuration names
		if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, first.configVersion()); err != nil {
			t.Fatalf("%s follows the member's vault: %v", device.Name, err)
		}
		member.records = append(member.records, bindUserFlRecord(t, ctx, device))
	}
	agents, err := first.Sidecar().AgentsClient()
	if err != nil {
		t.Fatalf("open the member's agents: %v", err)
	}
	me, err := agents.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("register the member's own agent: %v", err)
	}
	awaitUserFlKeys(t, ctx, devices, me.AgentsRepoId, me.InboxRepoId)
	member.infers = attachUserFlPolicy(t, ctx, world, recorded, devices...)
	return member
}

// What FL-4 and FL-5 run on, whichever store the network keeps.
type userFlPlace struct {
	world     *teeComputeWorld
	store     userPlanStore
	networkId sidecar.Id
	// The person whose harness runs, the laptop first.
	member *userFlMember
	// Makes a repo of the network that the member's devices read, and answers
	// once each of them holds its key.
	share func(t testing.TB, ctx context.Context) sidecar.Id
	// Reads what each of the network's charges came to, as someone who may see them all. Nil is the laptop.
	charges func(t testing.TB, ctx context.Context) []int64
	closing *caseClose
	// What the network's compute balance came to before the first call.
	openingNanoUsd int64
}

// Puts the network's compute balance where its gateway calls draw from.
func (self *userFlPlace) fund(t testing.TB, ctx context.Context) {
	t.Helper()
	self.world.ledger.allowNetwork(self.networkId)
	self.world.paidLot(ctx, self.networkId, self.world.teeSettings.FundingNanoUsd)
	client, err := self.member.devices[0].Sidecar().ComputeClient()
	if err != nil {
		t.Fatal(err)
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd < self.world.teeSettings.FundingNanoUsd {
		t.Fatalf("the network's balance before its first call: %+v, %v", balance, err)
	}
	self.openingNanoUsd = balance.BalanceNanoUsd
}

// Waits until each device holds each repo's key.
func awaitUserFlKeys(t testing.TB, ctx context.Context, devices []*userFlDevice, repoIds ...sidecar.Id) {
	t.Helper()
	for _, repoId := range repoIds {
		for _, device := range devices {
			device.awaitKey(t, ctx, repoId)
		}
	}
}

// Dana's phone and laptop. The phone is the device that founded her network.
type userFlStack struct {
	world  *teeComputeWorld
	store  userPlanStore
	member *userFlMember
	phone  *userFlPhone
	laptop *userFlLaptop
	tee    *userFlTeePath
	local  *computetest.ScriptedModel
	// All that the laptop's terminal showed of each install, by its harness.
	installs map[string]string
}

// Runs one case over Dana's two devices. The laptop has ur installed in Claude
// Code and in Codex, and no session open yet.
func runUserFlStack(t *testing.T, closing *caseClose, run func(testing.TB, context.Context, *userFlStack)) {
	t.Helper()
	runUserFlStackWith(t, closing, userFlHarnessDisclosures(t), run)
}

// As runUserFlStack, with these texts in the signed policy.
func runUserFlStackWith(t *testing.T, closing *caseClose, texts []*sidecar.ComputePolicyDisclosure, run func(testing.TB, context.Context, *userFlStack)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		network := world.addNetwork(ctx, "dana", 1, world.configureDirectDevice)
		laptops, err := network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana-laptop", Count: 1, Settings: world.configureDirectDevice})
		if err != nil {
			t.Fatalf("enroll Dana's laptop: %v", err)
		}
		if err := network.Admit(ctx, laptops); err != nil {
			t.Fatalf("admit Dana's laptop: %v", err)
		}
		network.Clients = append(network.Clients, laptops...)
		tee := newUserFlTeePath(t)
		devices := userFlDevicesOf(t, network.Owner(), laptops[0])
		phone, laptop := devices[0], devices[1]
		nameUserFlDevices(t, ctx, phone, []string{"dana-phone", "dana-laptop"}, devices...)
		stack := &userFlStack{world: world, tee: tee, local: local, store: &userPlanHostedStore{world: world.World},
			member: setUpUserFlMember(t, ctx, world, tee, devices...)}
		if err := phone.Sidecar().SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		stack.laptop = newUserFlLaptop(t, ctx, executable, laptop, nil)
		stack.phone = newUserFlPhone(t, ctx, executable, phone)
		stack.installs = map[string]string{}
		for _, binary := range []string{userFlClaude, userFlCodex} {
			stack.installs[binary] = stack.laptop.install(t, ctx, binary)
		}
		stack.member.closeRuns(closing)
		run(t, ctx, stack)
	})
}

// A team whose Owner is Ana, with one tagged CI runner's tag.
type userFlTeam struct {
	*WorldTeam
	compute *teeComputeWorld
	ana     *userFlDevice
	anaCli  *userGatewayCli
	// What a case changes in a joining member's device, by its name, nil for nothing.
	configure func(name string, settings *sidecar.SidecarSettings)
}

// A Team with Ana as its Owner, each member's devices on the world's private models.
func newUserFlTeam(t testing.TB, ctx context.Context, world *teeComputeWorld, executable string) *userFlTeam {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "acme"
	settings.OwnerDeviceCount = 1
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = world.configureDirectDevice
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	ana := userFlDevicesOf(t, team.Owner.Devices()[0])[0]
	return &userFlTeam{WorldTeam: team, compute: world, ana: ana,
		anaCli: newUserModelPolicyCli(t, ctx, executable, ana.Sidecar(), userFlAclMethods()...)}
}

// Bob joins by Ana's invite and enrolls each device under its own name.
func (self *userFlTeam) join(t testing.TB, ctx context.Context, world *teeComputeWorld, name string, deviceNames ...string) []*userFlDevice {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.Invite(ctx, self.Owner, self.ana.t3, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := self.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.AdmitMember(ctx, self.ana.t3, member); err != nil {
		t.Fatal(err)
	}
	configure := func(name string, settings *sidecar.SidecarSettings) {
		world.configureDirectDevice(name, settings)
		if self.configure != nil {
			self.configure(name, settings)
		}
	}
	devices := []*sidecart3.T3Device{}
	for _, deviceName := range deviceNames {
		enrolled, err := self.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: deviceName, Count: 1, Root: member.Root, MemberId: member.MemberId,
			Settings: configure})
		if err != nil {
			t.Fatalf("enroll %s: %v", deviceName, err)
		}
		if err := self.AdmitMemberDevices(ctx, member, invite, enrolled); err != nil {
			t.Fatalf("admit %s: %v", deviceName, err)
		}
		devices = append(devices, enrolled...)
	}
	opened := userFlDevicesOf(t, devices...)
	nameUserFlDevices(t, ctx, self.ana, deviceNames, opened...)
	world.awaitApiProjection(ctx, devices[0])
	return opened
}

// Ana pushes the compute policy from her terminal, and each named device and
// the broker then hold it.
func (self *userFlTeam) push(t testing.TB, ctx context.Context, floor string, providers []string, devices ...*userFlDevice) {
	t.Helper()
	version := pushUserFlPolicy(t, ctx, self.anaCli, self.ana, floor, providers, devices...)
	self.compute.awaitCallerAt(ctx, sidecar.Id(self.NetworkId), version)
}

// Saves an Owner's compute policy from the terminal of one of the Owner's
// devices, over the one preview, waits until each named device holds it, and
// answers its position.
func pushUserFlPolicy(t testing.TB, ctx context.Context, cli *userGatewayCli, owner *userFlDevice, floor string, providers []string, devices ...*userFlDevice) uint64 {
	t.Helper()
	document := userFlPolicy(t, map[string]any{"assurance_floor": floor, "providers": providers},
		map[string]any{"tagOwners": map[string]any{"tag:ci": []string{"autogroup:admin"}}})
	path := filepath.Join(cli.home, "policy.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	ended := cli.converse(ctx, []userFlAnswer{{question: "sign and save this policy as the network's?", reply: "y"}}, "acl", "push", path)
	if ended.err != nil || !strings.Contains(ended.output, "the policy is saved") {
		t.Fatalf("ur acl push of a floor of %s and %v: %v\n%s", floor, providers, ended.err, ended.output)
	}
	version := owner.configVersion()
	for _, device := range devices {
		if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("%s follows the saved policy: %v", device.Name, err)
		}
	}
	return version
}

// ur's access policy commands as the daemon serves them (cli/cmd_acl.go),
// which is a main package this test cannot import. Both plan and save are the
// product's, over the same confirmed digest.
func userFlAclMethods() []*sidecar.DaemonMethod {
	type params struct {
		Source  string                `json:"source"`
		Members map[string]sidecar.Id `json:"members"`
		Digest  string                `json:"digest"`
	}
	open := func(call *sidecar.DaemonCall) (*params, error) {
		in := &params{}
		if err := json.Unmarshal(call.Params, in); err != nil {
			return nil, err
		}
		if call.Sidecar == nil {
			return nil, errors.New("no network's sidecar")
		}
		return in, nil
	}
	return []*sidecar.DaemonMethod{{
		Name: "acl.push.plan", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			in, err := open(call)
			if err != nil {
				return nil, err
			}
			plan, err := call.Sidecar.PlanAclPolicyWithSubjects(ctx, []byte(in.Source), &sidecar.AclWriterSubjects{Members: in.Members, Networks: []*sidecar.Sidecar{call.Sidecar}})
			if err != nil {
				return nil, err
			}
			return map[string]any{"digest": hex.EncodeToString(plan.Digest[:]), "preview_only": plan.PreviewOnly,
				"tests": map[string]any{"test_count": plan.Tests.TestCount, "check_count": plan.Tests.CheckCount}}, nil
		},
	}, {
		Name: "acl.push", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			in, err := open(call)
			if err != nil {
				return nil, err
			}
			digest, err := hex.DecodeString(in.Digest)
			if err != nil || len(digest) != sha256.Size {
				return nil, errors.New("no preview digest")
			}
			pin, err := call.Sidecar.SaveAclPolicyWithSubjects(ctx, []byte(in.Source), [sha256.Size]byte(digest), sidecar.SidecarActConfirmed,
				&sidecar.AclWriterSubjects{Members: in.Members, Networks: []*sidecar.Sidecar{call.Sidecar}})
			if err != nil {
				return nil, err
			}
			return map[string]uint64{"n": pin.GetVersion()}, nil
		},
	}}
}

// Every run card's origin, as the member's sealed record on this device tells
// it (§7.12). The run's task, prompt and result are never in it.
func (self *userFlMember) attachedOrigins(ctx context.Context, reader *sidecar.SidecarRecord) ([]*protocol.AttachedRun, error) {
	if err := reader.Reader().Sync(ctx, self.vaultId); err != nil {
		return nil, fmt.Errorf("read the member's record: %w", err)
	}
	if _, err := reader.Reader().FetchBodies(ctx, self.vaultId, nil); err != nil {
		return nil, fmt.Errorf("open the member's record: %w", err)
	}
	origins := []*protocol.AttachedRun{}
	for _, entry := range reader.Reader().Entries(self.vaultId) {
		if entry.Kind() != sidecar.RecordKindContext {
			continue
		}
		body := &protocol.ContextBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			return nil, fmt.Errorf("a context entry does not read: %w", err)
		}
		if body.GetRun() != nil {
			origins = append(origins, body.GetRun())
		}
	}
	return origins, nil
}

// Has the close count the runs the first device reads in the second's record:
// each task a session took, once, and none that was refused.
func (self *userFlMember) closeRuns(closing *caseClose) {
	closing.Effects().Read(userFlRunEffect, func(ctx context.Context) ([]string, error) {
		if err := flushCaseRecord(ctx, self.records[1]); err != nil {
			return nil, fmt.Errorf("upload the laptop's record: %w", err)
		}
		origins, err := self.attachedOrigins(ctx, self.records[0])
		runs := []string{}
		for _, origin := range origins {
			runs = append(runs, sidecar.AgentThreadId(origin.GetThreadId()).String())
		}
		return runs, err
	})
}

const userFlRunEffect = "task in a session"

// Checks that the phone reads exactly these runs from the laptop's signed
// record, each sent by the person on that phone and by no agent.
func (self *userFlMember) checkOrigins(t testing.TB, ctx context.Context, runs ...string) {
	t.Helper()
	phone := self.devices[0]
	if err := flushCaseRecord(ctx, self.records[1]); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	origins, err := self.attachedOrigins(ctx, self.records[0])
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, origin := range origins {
		threadId := sidecar.AgentThreadId(origin.GetThreadId())
		got = append(got, threadId.String())
		if !slices.Equal(origin.GetSidecarId(), phone.Sidecar().Identity().SidecarId.Bytes()) ||
			!slices.Equal(origin.GetMemberId(), phone.MemberId.Bytes()) || origin.GetAgent() != "" || origin.GetTainted() {
			t.Fatalf("the record gives run %s another origin than the person on %s", threadId, phone.Name)
		}
	}
	slices.Sort(got)
	if want := slices.Sorted(slices.Values(runs)); !slices.Equal(got, want) {
		t.Fatalf("the record holds the runs %v, want %v", got, want)
	}
}

// The shared close of a case whose tasks go to coding sessions (10.3).
func newUserFlRunClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.settings.Privacy.UnshownKindReasons[userFlRefusedKind] = "no session and no card shows a refused task, and the terminal it was typed at prints no argument back"
	closing.leaveOut("a session's vendor plan pays for its tasks; the case reads that the broker, Chutes and every seller were asked for nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case checks each run's signed origin in the member's sealed record, and that no refused run is there (checkOrigins)", sidecartest.CaseCheckRecord)
	return closing
}

// As newUserFlRunClose, of a case whose sessions call ur's tools.
func newUserFlToolClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case checks one charge at the listed price for each gateway call, and the balance less exactly those (checkUserFlTeeCalls)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case checks each session's tool calls and model calls in the member's sealed record, once each and in order (checkSessions)",
		sidecartest.CaseCheckRecord, sidecartest.CaseCheckOnce)
	return closing
}

const userFlRefusedKind = "a refused task"

// Gives the close what the session's transcript shows, which must say each of
// says.
func (self *userFlSession) show(t testing.TB, closing *caseClose, says ...string) {
	t.Helper()
	what := self.binary + " session " + self.sessionId
	closing.Screens().Showed("laptop", what, self.transcript(t))
	if 0 < len(says) {
		closing.Screens().Says("laptop", what, says...)
	}
}

// The member's models settings as the vault holds them, the file a chaos run
// reads through its outage.
func userFlModelsFile(t testing.TB, ctx context.Context, device *userFlDevice) (sidecar.Id, string) {
	t.Helper()
	config, err := device.Sidecar().MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := config.Read(ctx)
	if err != nil || saved == nil || saved.Source != sidecar.MemberHarnessConfigSourceFile {
		t.Fatalf("the vault holds no saved models settings: %v", err)
	}
	return saved.VaultId, sidecar.MemberHarnessConfigPath
}

// Every thread in the member's agent repos, as this device verifies them.
func userFlThreads(t testing.TB, ctx context.Context, device *userFlDevice) []*sidecar.AgentThreadRead {
	t.Helper()
	client, err := device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatalf("open %s's agents: %v", device.Name, err)
	}
	listed, err := client.List(ctx, &sidecar.AgentListArgs{IncludeRetired: true})
	if err != nil {
		t.Fatalf("list the member's agents: %v", err)
	}
	threads := []*sidecar.AgentThreadRead{}
	seen := map[string]bool{"": true}
	for _, agent := range listed.Agents {
		if seen[agent.AgentRepo] {
			continue
		}
		seen[agent.AgentRepo] = true
		repoId, err := sidecar.ParseId(agent.AgentRepo)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := client.Threads(ctx, repoId)
		if err != nil {
			t.Fatalf("list %s's threads: %v", agent.Name, err)
		}
		for _, id := range ids {
			thread, err := client.Thread(ctx, repoId, id)
			if err != nil {
				t.Fatalf("read a thread of %s: %v", agent.Name, err)
			}
			threads = append(threads, thread)
		}
	}
	return threads
}

// How many of the threads carry a task for a harness.
func userFlRunThreads(t testing.TB, ctx context.Context, device *userFlDevice) int {
	t.Helper()
	count := 0
	for _, thread := range userFlThreads(t, ctx, device) {
		if slices.ContainsFunc(thread.Messages, func(read *sidecar.AgentMessageRead) bool {
			return read.Message.Kind == sidecar.AgentMessageKindRun
		}) {
			count++
		}
	}
	return count
}

// The model picker as the phone's app shows it for a chat.
func (self *userFlPhone) picker(t testing.TB, showAll bool) *sidecar.InferPicker {
	t.Helper()
	raw, err := self.app.Models().Picker(string(sidecar.PickerChat), showAll)
	if err != nil {
		t.Fatalf("open the phone's model picker: %v", err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(raw), picker); err != nil {
		t.Fatalf("read the phone's model picker %s: %v", raw, err)
	}
	return picker
}

// The picker's rows under In your harnesses, each name to why it is grey.
func userFlHarnessRows(picker *sidecar.InferPicker) map[string]string {
	rows := map[string]string{}
	for _, row := range picker.Rows {
		if row.Group == userFlHarnessGroup || row.Worker != nil && row.Worker.Attached != nil {
			rows[row.Name] = row.Disabled
		}
	}
	return rows
}

// Turns TEE only on or off beside the phone's picker.
func (self *userFlPhone) teeOnly(t testing.TB, on bool) {
	t.Helper()
	change, err := json.Marshal(&sidecar.InferModelsChange{TeeOnly: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.app.Models().SetSettings(string(change)); err != nil {
		t.Fatalf("set TEE only to %t at the phone: %v", on, err)
	}
}

// Sends a task from the app with the offer's disclosure accepted, as the
// person does after reading it.
func (self *userFlPhone) start(t testing.TB, offer userFlOffer, task string) string {
	t.Helper()
	request := map[string]any{"offer": offer.Id, "task": task, "when_busy": "queue"}
	if !offer.Disclosure.Acknowledged {
		request["disclosure"] = map[string]any{"id": offer.Disclosure.Id, "version": offer.Disclosure.Version}
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.app.HarnessRuns().Start(string(raw))
	if err != nil {
		t.Fatalf("send a task from the app: %v", err)
	}
	var started struct {
		Run     string   `json:"run"`
		Matches []string `json:"matches"`
	}
	if err := json.Unmarshal([]byte(answer), &started); err != nil || started.Run == "" || len(started.Matches) != 0 {
		t.Fatalf("the app's task opened no run: %s (%v)", answer, err)
	}
	return started.Run
}

// The one offer of a session, or a failure.
func userFlOfferOf(t testing.TB, offers []userFlOffer, sessionId string) userFlOffer {
	t.Helper()
	for _, offer := range offers {
		if offer.Session == sessionId {
			return offer
		}
	}
	t.Fatalf("no offer of session %s", sessionId)
	return userFlOffer{}
}

// Says how a run's thread reads on a device, for a failure to explain itself.
func logUserFlRun(t testing.TB, ctx context.Context, device *userFlDevice, run string) {
	t.Helper()
	for _, thread := range userFlThreads(t, ctx, device) {
		if thread.Thread.String() != run {
			continue
		}
		for _, read := range thread.Messages {
			if step := read.Message.Run; step != nil {
				t.Logf("on %s run %s says %s %s: %s", device.Name, run, step.Op, step.Code, step.Reason)
			}
		}
	}
}

// Checks that a refused task's thread holds the request and one refusal that
// names the rule, with only the notes in between that a waiting task gets.
func checkUserFlRefusedThread(t testing.TB, ctx context.Context, device *userFlDevice, run, why string, between ...string) {
	t.Helper()
	for _, thread := range userFlThreads(t, ctx, device) {
		if thread.Thread.String() != run {
			continue
		}
		ops := []string{}
		for _, read := range thread.Messages {
			if read.Message.Run == nil {
				t.Fatalf("run %s holds a message that is no part of a run", run)
			}
			ops = append(ops, read.Message.Run.Op)
		}
		last := thread.Messages[len(thread.Messages)-1].Message.Run
		if want := append(append([]string{"request"}, between...), "refused"); !slices.Equal(ops, want) ||
			last.Code != "model_refused" || !strings.Contains(last.Reason, why) {
			t.Fatalf("the refused run holds %v ending in %s: %s, want %v naming %q", ops, last.Code, last.Reason, want, why)
		}
		return
	}
	t.Fatalf("no thread of run %s", run)
}

// Checks one command's refusal at the asking device: the reason and what to do
// about it on the screen, no disclosure and no task to confirm before it.
func checkUserFlRunRefused(t testing.TB, closing *caseClose, ended *userFlTerminal, why, next string) {
	t.Helper()
	what := "ur run refused: " + why
	closing.Screens().Showed("phone", what, ended.output)
	closing.Screens().SaysError("phone", what, why, next)
	var exit *exec.ExitError
	if !errors.As(ended.err, &exit) || !strings.Contains(ended.output, "model_refused") || !strings.Contains(ended.output, why) ||
		!strings.Contains(ended.output, next) || strings.Contains(ended.output, "[y/N]") {
		t.Fatalf("ur run did not refuse at once naming %q and %q: %v\n%s", why, next, ended.err, ended.output)
	}
}

// The arguments of "on opus 5.5 max, <task>" as the terminal takes them.
func userFlRunArgs(model, task string) []string {
	return []string{"run", "--model=" + model, "--effort=max", task}
}

// Sends a task from the phone's terminal while the session works, and follows
// it through the session's next two turns: the first turn's end hands the task
// over, and the second's returns the result to the phone.
func (self *userFlPhone) runInSession(t testing.TB, ctx context.Context, session *userFlSession, model, task string, answers ...userFlAnswer) userFlCard {
	t.Helper()
	known := map[string]bool{}
	for _, card := range self.cards(t) {
		known[card.Id] = true
	}
	session.prompt(t, "Look at the build output.")
	self.awaitBusy(t, ctx, session.sessionId)
	terminal := self.cli.converseAside(ctx, answers, userFlRunArgs(model, task)...)
	run := ""
	awaitUserHelp(t, ctx, "the phone's terminal opens a run", func() bool {
		select {
		case ended := <-terminal:
			t.Fatalf("ur run ended before the session took its task: %v\n%s", ended.err, ended.output)
		default:
		}
		for _, card := range self.cards(t) {
			if !known[card.Id] {
				run = card.Id
			}
		}
		return run != ""
	})
	card := self.followInSession(t, ctx, session, run, task)
	select {
	case ended := <-terminal:
		if ended.err != nil || !strings.Contains(ended.output, "run "+run) || !strings.Contains(ended.output, "finished") {
			t.Fatalf("ur run did not follow its task to the end: %v\n%s", ended.err, ended.output)
		}
	case <-ctx.Done():
		t.Fatalf("ur run did not end with its task: %v", ctx.Err())
	}
	return card
}

// Follows a waiting run through the busy session's next two turns.
func (self *userFlPhone) followInSession(t testing.TB, ctx context.Context, session *userFlSession, run, task string) userFlCard {
	t.Helper()
	self.awaitQueued(t, ctx, run)
	if handed := session.finish(t); !strings.Contains(handed, task) {
		logUserFlRun(t, ctx, session.laptop.device, run)
		t.Fatalf("the session's next turn is not the task: %q", handed)
	}
	self.await(t, ctx, run, "started")
	if again := session.finish(t); again != "" {
		t.Fatalf("the session was handed another task: %q", again)
	}
	card := self.await(t, ctx, run, "finished")
	if !strings.Contains(card.Result, "Recorded answer from the ") || strings.Count(session.transcript(t), task) != 1 {
		t.Fatalf("the task did not run once in the session: %+v", card)
	}
	return card
}

// Dana's own ur agent on her phone, its loop on the TEE model. It runs prompt
// to the end and returns each tool call's end by the call's id.
func (self *userFlStack) askAgent(t testing.TB, ctx context.Context, prompt string, turns ...*computetest.ScriptedTurn) map[string]*sidecar.HarnessEvent {
	t.Helper()
	if err := self.tee.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	running, router := self.phone.device.Sidecar(), self.member.infers[0].Router
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	tools, err := running.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: self.member.records[0].Writer(), Runs: runs, Version: sidecar.Version, Catalog: router.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	var stateLock sync.Mutex
	ends := map[string]*sidecar.HarnessEvent{}
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings: settings, Router: router, Journal: sources.Journal, Runs: runs, WorkspaceParent: t.TempDir(),
		Skill: sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{Client: running.AgentsClient, Tools: tools, Harness: "ur test"}),
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			var callId string
			if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &callId) {
				stateLock.Lock()
				defer stateLock.Unlock()
				ends[callId] = event
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-helper", Model: teeWorldModel, Tools: []string{sidecar.AgentToolWorkPlan, "harness_run", sidecar.AgentToolSend}})
	if err != nil {
		t.Fatalf("start Dana's agent on the TEE model: %v", err)
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	if remaining := self.tee.model.Remaining(); remaining != 0 {
		for callId, end := range ends {
			t.Logf("the agent's call %s ended with %s", callId, end.Field("result"))
		}
		for _, call := range self.tee.model.Calls() {
			last := call.Request.Messages[len(call.Request.Messages)-1]
			t.Logf("the model took turn %d (%v) after %s", call.Turn, call.Err, last.Text())
		}
		t.Fatalf("the agent's run ended %d turns early", remaining)
	}
	return ends
}

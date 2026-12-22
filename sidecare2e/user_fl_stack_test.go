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
	"net/http"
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

// Reports the store variant as not run. It is a Community network whose NAS is
// its store indexer (INTEGRATION.md 10.8, item 10), and no world here holds one
// beside a compute broker and a TEE model.
func skipUserFlStoreVariant(t *testing.T, name string) {
	t.Helper()
	if os.Getenv("SIDECAR_E2E_VARIANT") == "store" {
		t.Skipf("%s on store: not run, for want of the Community store-holder world (10.8, item 10) with a compute broker and a TEE model", name)
	}
}

// At the seed's checkpoint of a chaos run, stops EVS under one signed file,
// sees the retryable refusal that gives no byte, starts EVS again over the
// same stores and reads the same signed version back.
func (self *userFlQualification) at(t testing.TB, ctx context.Context, world *World, checkpoint string, device *sidecart3.T3Device, repoId sidecar.Id, path string) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	block := world.Block(WorldBlockEvs)
	if self.faults != 0 || block.RunCount() != 1 {
		t.Fatalf("%s expected EVS to have had no outage", self.name)
	}
	repo := device.Sidecar().EvsClient().Repo(repoId)
	read := func(version uint64) (*sidecar.EvsFileInfo, string, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body strings.Builder
		if version == 0 {
			file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
			return file, body.String(), err
		}
		file, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: version, Fresh: true}, &body)
		return file, body.String(), err
	}
	signed, before, err := read(0)
	if err != nil || signed == nil || signed.Version == 0 || before == "" {
		t.Fatalf("read the signed file %s: %v", checkpoint, err)
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop EVS: %v", err)
	}
	file, body, err := read(signed.Version)
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || body != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("a stopped EVS answered other than a retryable 503 with no byte %s: %v", checkpoint, err)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start EVS over the same stores: %v", err)
	}
	file, body, err = read(signed.Version)
	if err != nil || file == nil || file.PushId != signed.PushId || file.CommitVersion != signed.CommitVersion ||
		file.SignerSidecarId != signed.SignerSidecarId || body != before || block.RunCount() != 2 {
		t.Fatalf("EVS came back without the same signed file %s: %v", checkpoint, err)
	}
	self.faults++
	t.Logf("%s seed %s lost EVS once and read the same signed file back %s", self.name, self.seed, checkpoint)
}

// Marks that the case ran to its end.
func (self *userFlQualification) complete() {
	if self != nil {
		self.completed = true
	}
}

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

// A TEE model at Chutes: the enrolled router chooses it and checks the policy,
// and this path stands for the attested instance, answering from a script.
type userFlTeePath struct {
	model     *computetest.ScriptedModel
	stateLock sync.Mutex
	calls     []string
}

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
	if call.Name != userPolicyTee || provider == nil || len(provider.Profiles) != 1 || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
		return &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.Name, Message: "the recorded instance serves one model of one profile"}
	}
	self.stateLock.Lock()
	self.calls = append(self.calls, call.Name)
	self.stateLock.Unlock()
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

// How many calls the TEE model took.
func (self *userFlTeePath) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.calls)
}

// Lists the TEE model in the broker's signed catalog as one that calls tools,
// as every tier of a coding harness needs.
func publishUserFlTeeModel(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
	if _, err := computeservice.NewComputeProviderStore(db, world.settings.Providers).RecordGate(ctx, computeservice.ComputeProviderIdChutes,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "private fixture operator", Evidence: "scripted local provider"},
		world.clock.Now()); err != nil {
		t.Fatalf("record the private deployment's provider gate: %v", err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the broker's catalog: %v", err)
	}
	version := versions[0]
	version.Version += 1
	version.PublishedTime = world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	provider := world.policy.Policy.Provider("chutes")
	version.Answer.Models = append(version.Answer.Models, &protocol.InferCatalogModel{
		Provider: "chutes", Model: "testmodel", ProviderModelId: provider.ProviderModelId("testmodel"),
		Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(provider.Label),
		Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: 200_000, MaxOutput: 8192, Modalities: []string{"text"}, Tools: true,
		InputNanoUsdPerMillion: 1_000_000_000, OutputNanoUsdPerMillion: 1_000_000_000,
	})
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
}

// One member's devices and what the person set up on them.
type userFlMember struct {
	devices []*sidecart3.T3Device
	infers  []*sidecar.EnrolledDirectInferTest
	vaultId sidecar.Id
	records []*sidecar.SidecarRecord
}

// Gives the devices the member's vault and its keys, a record bound to it, the
// member's own agent and the verified policy. The first device creates what
// the rest then join.
func setUpUserFlMember(t testing.TB, ctx context.Context, world *directComputeWorld, texts []*sidecar.ComputePolicyDisclosure, tee sidecar.InferRemotePath, devices ...*sidecart3.T3Device) *userFlMember {
	t.Helper()
	member := &userFlMember{devices: devices}
	for _, device := range devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatalf("open %s's EVS client: %v", device.Name, err)
		}
	}
	first := devices[0]
	vault, err := first.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &first.MemberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create the member's vault: %v", err)
	}
	member.vaultId = vault.RepoId()
	awaitUserFlKeys(t, ctx, devices, member.vaultId)
	for _, device := range devices {
		member.records = append(member.records, bindUserFlRecord(t, device))
	}
	me, err := userBotAgentsClient(t, first).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("register the member's own agent: %v", err)
	}
	awaitUserFlKeys(t, ctx, devices, me.AgentsRepoId, me.InboxRepoId)
	member.infers = attachUserFlPolicy(t, ctx, world, texts, tee, devices...)
	return member
}

// Waits until each device holds each repo's key.
func awaitUserFlKeys(t testing.TB, ctx context.Context, devices []*sidecart3.T3Device, repoIds ...sidecar.Id) {
	t.Helper()
	for _, repoId := range repoIds {
		for _, device := range devices {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("wait for %s's key to %s: %v", device.Name, repoId, err)
			}
		}
	}
}

// Dana's phone and laptop. The phone is the device that founded her network.
type userFlStack struct {
	world  *directComputeWorld
	member *userFlMember
	phone  *userFlPhone
	laptop *userFlLaptop
	tee    *userFlTeePath
	local  *computetest.ScriptedModel
}

// Runs one case over Dana's two devices. The laptop has ur installed in Claude
// Code and in Codex, and no session open yet.
func runUserFlStack(t *testing.T, run func(testing.TB, context.Context, *userFlStack)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		publishUserFlTeeModel(t, ctx, world)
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
		phone, laptop := network.Owner(), laptops[0]
		stack := &userFlStack{world: world, tee: tee, local: local,
			member: setUpUserFlMember(t, ctx, world, texts, tee, phone, laptop)}
		if err := phone.Sidecar().SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		stack.laptop = newUserFlLaptop(t, ctx, executable, laptop, nil)
		stack.phone = newUserFlPhone(t, ctx, executable, phone)
		stack.laptop.install(t, ctx, userFlClaude)
		stack.laptop.install(t, ctx, userFlCodex)
		run(t, ctx, stack)
	})
}

// A team whose Owner is Ana, with one tagged CI runner's tag.
type userFlTeam struct {
	*WorldTeam
	ana    *sidecart3.T3Device
	anaCli *userGatewayCli
}

func newUserFlTeam(t testing.TB, ctx context.Context, world *directComputeWorld, executable string) *userFlTeam {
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
	ana := team.Owner.Devices()[0]
	return &userFlTeam{WorldTeam: team, ana: ana,
		anaCli: newUserModelPolicyCli(t, ctx, executable, ana.Sidecar(), userFlAclMethods()...)}
}

// Bob joins by Ana's invite and enrolls each device under its own name.
func (self *userFlTeam) join(t testing.TB, ctx context.Context, world *directComputeWorld, name string, deviceNames ...string) []*sidecart3.T3Device {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.Invite(ctx, self.Owner, self.ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := self.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.AdmitMember(ctx, self.ana, member); err != nil {
		t.Fatal(err)
	}
	devices := []*sidecart3.T3Device{}
	for _, deviceName := range deviceNames {
		enrolled, err := self.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: deviceName, Count: 1, Root: member.Root, MemberId: member.MemberId,
			Settings: world.configureDirectDevice})
		if err != nil {
			t.Fatalf("enroll %s: %v", deviceName, err)
		}
		if err := self.AdmitMemberDevices(ctx, member, invite, enrolled); err != nil {
			t.Fatalf("admit %s: %v", deviceName, err)
		}
		devices = append(devices, enrolled...)
	}
	world.awaitApiProjection(ctx, devices[0])
	return devices
}

// Ana pushes the compute policy from her terminal, over the one preview, and
// each named device then holds it.
func (self *userFlTeam) push(t testing.TB, ctx context.Context, floor string, providers []string, devices ...*sidecart3.T3Device) {
	t.Helper()
	document, err := json.Marshal(map[string]any{
		"tagOwners": map[string]any{"tag:ci": []string{"autogroup:admin"}},
		"compute":   map[string]any{"assurance_floor": floor, "providers": providers},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(self.anaCli.home, "acme-policy.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	ended := self.anaCli.converse(ctx, []userFlAnswer{{question: "sign and save this policy as the network's?", reply: "y"}}, "acl", "push", path)
	if ended.err != nil || !strings.Contains(ended.output, "the policy is saved") {
		t.Fatalf("ur acl push of a floor of %s and %v: %v\n%s", floor, providers, ended.err, ended.output)
	}
	version := self.ana.Follower().Client().Pin().GetVersion()
	for _, device := range devices {
		if _, err := device.Follower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("%s follows the saved policy: %v", device.Name, err)
		}
	}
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
func (self *userFlMember) attachedOrigins(t testing.TB, ctx context.Context, reader *sidecar.SidecarRecord) []*protocol.AttachedRun {
	t.Helper()
	if err := reader.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the member's record: %v", err)
	}
	if _, err := reader.Reader().FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("open the member's record: %v", err)
	}
	origins := []*protocol.AttachedRun{}
	for _, entry := range reader.Reader().Entries(self.vaultId) {
		if entry.Kind() != sidecar.RecordKindContext {
			continue
		}
		body := &protocol.ContextBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("a context entry does not read: %v", err)
		}
		if body.GetRun() != nil {
			origins = append(origins, body.GetRun())
		}
	}
	return origins
}

// Checks that the phone reads exactly these runs from the laptop's signed
// record, each sent by the person on that phone and by no agent.
func (self *userFlMember) checkOrigins(t testing.TB, ctx context.Context, runs ...string) {
	t.Helper()
	phone := self.devices[0]
	if err := self.records[1].Flush(ctx); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	got := []string{}
	for _, origin := range self.attachedOrigins(t, ctx, self.records[0]) {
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

// Scans the hosted stores, the wire the world captured and the services'
// presented credentials for the canaries this case planted.
func checkUserFlPrivacy(t testing.TB, world *World, capture *sidecartest.PrivacyCapture) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range capture.Scan() {
		t.Errorf("the case exposed %s in %s as %s", finding.Needle, finding.Class, finding.Form)
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, keys, rows, stores.Errors())
	}
}

// The member's models settings as the vault holds them, the file a chaos run
// reads through its outage.
func userFlModelsFile(t testing.TB, ctx context.Context, device *sidecart3.T3Device) (sidecar.Id, string) {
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
func userFlThreads(t testing.TB, ctx context.Context, device *sidecart3.T3Device) []*sidecar.AgentThreadRead {
	t.Helper()
	client := userBotAgentsClient(t, device)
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
func userFlRunThreads(t testing.TB, ctx context.Context, device *sidecart3.T3Device) int {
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

// Checks that a refused task's thread holds the request and one refusal that
// names the rule, with only the notes in between that a waiting task gets.
func checkUserFlRefusedThread(t testing.TB, ctx context.Context, device *sidecart3.T3Device, run, why string, between ...string) {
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
func checkUserFlRunRefused(t testing.TB, ended *userFlTerminal, why, next string) {
	t.Helper()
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
	self.await(t, ctx, run, "queued")
	if handed := session.finish(t); !strings.Contains(handed, task) {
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
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-helper", Model: userPolicyTee, Tools: []string{"harness_run", sidecar.AgentToolSend}})
	if err != nil {
		t.Fatalf("start Dana's agent on the TEE model: %v", err)
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if remaining := self.tee.model.Remaining(); remaining != 0 {
		t.Fatalf("the agent's run ended %d turns early", remaining)
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	return ends
}

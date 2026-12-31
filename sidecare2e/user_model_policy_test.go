//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-5 combines the team's signed ACL with Cleo's own models key. The TEE
// entry is a catalog fixture. All selection refusals and the local completion
// pass through the enrolled device's ordinary router.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPolicyLocal        = computetest.ScriptedModelDefaultName
	userPolicyTee          = "chutes-testmodel-off"
	userPolicyDirectAlias  = "engy-" + directFixtureModelPart
	userPolicyOtherDirect  = "engy-" + directFixtureOther + "-off"
	userPolicyFloorText    = "your network allows only models in a TEE"
	userPolicyProviderText = "its provider is not among the network's allowed providers"
	userPolicyTeeOnlyText  = "Not private is off in your model settings"
	userPolicyAllowText    = "no glob of allow matches it"
)

// Ana's confirmed network policy and Cleo's confirmed personal settings each
// narrow the catalog. An existing Harness takes the new rules at its next
// selection and a local answer still runs while every remote entry is refused.
func TestE2eUserModel5(t *testing.T) {
	qualification := readUserModel5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newUserModelClose(t, "MODEL-5", "the case reads that no remote call was authorized, signed or sent (requireUserPolicyUnsent)",
		"the case reads each saved rule and limit back on every device and terminal of the network (checkListed, assertUserModelSettings)")
	executable := buildUserGatewayUr(t)
	const localPrompt = "Check Cleo's local model while the remote catalog is restricted."
	const localAnswer = "Cleo's local answer stayed on the device."
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: userPolicyLocal, UserText: localPrompt}, Text: []string{localAnswer},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		publishUserPolicyTeeListing(t, ctx, world)
		team, ana, cleo := newUserModelPolicyTeam(t, ctx, world, userPolicyCi)
		installUserTeam4SocketKey(ctx, t, team, ana)
		world.ledger.allowNetwork(sidecar.Id(team.NetworkId))
		running := cleo.Sidecar()
		device := installUserModelPolicyRouter(t, ctx, world, cleo, local)
		installUserModelPolicyRouter(t, ctx, world, ana, local)
		record, err := running.Record()
		if err != nil {
			t.Fatal(err)
		}
		cli := newUserModelPolicyCli(t, ctx, executable, running, userCacheRunHarnessMethods(running)...)
		harness, agent := newUserDirectHarness(t, ctx, running, device.Router, record.Writer())
		defer harness.Close()
		surfaces := openUserPolicySurfaces(t, ctx, world, executable, team, ana, cleo, cli, device)
		defer surfaces.close()
		listed := userPolicyAvailable(t, ctx, cli, userPolicyLocal, directFixtureModel, userPolicyOtherDirect, userPolicyTee)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRunner(t, ctx, directFixtureModel, userPolicyOtherDirect, userPolicyTee)
		surfaces.checkReach(t, ctx, map[string]bool{"dial": false, "listen": false})

		// Ana raises the floor and narrows the providers from her own terminal.
		surfaces.push(t, ctx, sidecar.ComputeLabelAp, []string{"chutes"}, "dial")
		listed = userPolicyAvailable(t, ctx, cli, userPolicyLocal, userPolicyTee)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRunner(t, ctx, userPolicyTee)
		surfaces.checkAgentRefused(t, ctx, "Your team allows models in a TEE or on your device")
		assertUserPolicyUnavailable(t, listed, directFixtureModel, userPolicyFloorText)
		for _, name := range []struct {
			name      string
			reasoning string
		}{
			{name: directFixtureModel},
			{name: userPolicyDirectAlias},
			{name: userPolicyDirectAlias, reasoning: "off"},
		} {
			assertUserModelPolicyRefusal(t, ctx, cli, device.Router, name.name, name.reasoning, sidecar.ComputeModelRuleFloor, userPolicyFloorText)
			if name.reasoning == "" {
				surfaces.checkRefused(t, ctx, name.name, userPolicyFloorText)
			}
		}
		surfaces.checkNetworkRefused(t, ctx, directFixtureModel, sidecar.ComputeModelRuleFloor)

		// Cleo may narrow her own choices while Ana's floor remains above them.
		allow := []string{"local-*", directFixtureModel}
		// She turns TEE only on in the app and types the allow list in her terminal.
		if err := surfaces.app.Models().SetSettings(`{"tee_only":true}`); err != nil {
			t.Fatalf("Cleo's app did not save TEE only: %v", err)
		}
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--allow="+allow[0], "--allow="+allow[1])
		assertUserModelSettings(t, ctx, cli, true, allow)
		if qualification.at(userModel5AfterPersonalLimits) {
			qualification.checkRecovery(t, ctx, world, cleo, cli, true, allow)
		}
		listed = userPolicyAvailable(t, ctx, cli, userPolicyLocal)
		assertUserPolicyUnavailable(t, listed, directFixtureModel, userPolicyFloorText)
		assertUserPolicyUnavailable(t, listed, userPolicyTee, userPolicyAllowText)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRefused(t, ctx, userPolicyTee, userPolicyAllowText)
		surfaces.checkRunner(t, ctx, userPolicyTee)
		output, err := cli.command(ctx, cli.executable, "models").CombinedOutput()
		if err != nil || !bytes.Contains(output, []byte("no remote model:")) || !bytes.Contains(output, []byte(userPolicyLocal)) {
			t.Fatalf("Cleo's terminal did not explain the empty remote list: %q, %v", output, err)
		}
		closing.ran("cleo's laptop", "models", output)
		// Her limits are her own: Ana picks from what the network allows.
		userPolicyAvailable(t, ctx, surfaces.anaCli, userPolicyLocal, userPolicyTee)
		if err := agent.SetModel(directFixtureModel); !errors.Is(err, sidecar.ErrInferModelUnavailable) || !strings.Contains(err.Error(), userPolicyFloorText) {
			t.Fatalf("Cleo's existing Harness model selection: %v", err)
		}
		child, err := harness.Launch(ctx, agent.Id(), &sidecar.HarnessLaunchSpec{
			Name: "cleo-policy-child", Model: directFixtureModel, Instructions: "Answer a local fixture question.",
		})
		var refused *sidecar.HarnessLaunchError
		if child != nil || !errors.As(err, &refused) || refused.Code != sidecar.HarnessLaunchModelRefused {
			t.Fatalf("Cleo's ordinary child-agent launch: %v", err)
		}
		requireDirectInferError(t, refused.Err, sidecar.InferErrorModelRefused, string(sidecar.ComputeModelRuleFloor))
		output, err = runUserCliWithoutTty(cli.command(ctx, cli.executable, "infer", "--model="+userPolicyLocal, localPrompt))
		if err != nil || strings.TrimSpace(string(output)) != localAnswer || len(local.Calls()) != 1 {
			t.Fatalf("the local model under both restrictions: %q, %v", output, err)
		}
		closing.ran("cleo's laptop", "infer --model="+userPolicyLocal+" "+localPrompt, output)
		closing.plant(userModelAsked, localPrompt)
		closing.plant(userModelTold, localAnswer)

		// Lowering the floor alone keeps the provider restriction and Cleo's key.
		surfaces.push(t, ctx, sidecar.ComputeLabelNone, []string{"chutes"}, "dial")
		assertUserModelSettings(t, ctx, cli, true, allow)
		if qualification.at(userModel5AfterLowerFloor) {
			qualification.checkRecovery(t, ctx, world, cleo, cli, true, allow)
		}
		listed = userPolicyAvailable(t, ctx, cli, userPolicyLocal)
		assertUserPolicyUnavailable(t, listed, directFixtureModel, userPolicyProviderText)
		assertUserModelPolicyRefusal(t, ctx, cli, device.Router, directFixtureModel, "", sidecar.ComputeModelRuleProvider, userPolicyProviderText)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRefused(t, ctx, directFixtureModel, userPolicyProviderText)
		surfaces.checkRunner(t, ctx, userPolicyTee)
		surfaces.checkNetworkRefused(t, ctx, directFixtureModel, sidecar.ComputeModelRuleProvider)

		surfaces.push(t, ctx, sidecar.ComputeLabelNone, []string{"chutes", "engy"}, "dial", "listen")
		userPolicyAvailable(t, ctx, surfaces.anaCli, userPolicyLocal, directFixtureModel, userPolicyOtherDirect, userPolicyTee)
		assertUserModelSettings(t, ctx, cli, true, allow)
		listed = userPolicyAvailable(t, ctx, cli, userPolicyLocal)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRefused(t, ctx, directFixtureModel, userPolicyTeeOnlyText)
		surfaces.checkRunner(t, ctx, directFixtureModel, userPolicyOtherDirect, userPolicyTee)
		surfaces.checkAgentRefused(t, ctx, "Not private is off")
		assertUserPolicyUnavailable(t, listed, directFixtureModel, userPolicyTeeOnlyText)
		assertUserPolicyUnavailable(t, listed, userPolicyTee, userPolicyAllowText)
		assertUserModelPolicyRefusal(t, ctx, cli, device.Router, directFixtureModel, "", sidecar.ComputeModelRuleTeeOnly, userPolicyTeeOnlyText)

		// Relaxing only TEE-only leaves the earlier allow list intact.
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=off")
		assertUserModelSettings(t, ctx, cli, false, allow)
		surfaces.checkReach(t, ctx, map[string]bool{"dial": true, "listen": true})
		if qualification.at(userModel5AfterRelaxTeeOnly) {
			qualification.checkRecovery(t, ctx, world, cleo, cli, false, allow)
		}
		listed = userPolicyAvailable(t, ctx, cli, userPolicyLocal, directFixtureModel)
		assertUserPolicyUnavailable(t, listed, userPolicyOtherDirect, userPolicyAllowText)
		assertUserModelPolicyRefusal(t, ctx, cli, device.Router, userPolicyOtherDirect, "", sidecar.ComputeModelRuleAllow, userPolicyAllowText)
		surfaces.checkListed(t, ctx, listed)
		surfaces.checkRefused(t, ctx, userPolicyOtherDirect, userPolicyAllowText)
		if err := surfaces.appView.SetModel(surfaces.appAgent, directFixtureModel); err != nil {
			t.Fatalf("Cleo's app could not pick the model both rules allow: %v", err)
		}
		requireUserPolicyUnsent(t, world, 0)
		if qualification != nil {
			qualification.completed = true
		}
		output, err = runUserCliWithoutTty(cli.command(ctx, cli.executable, "infer", "--model="+userPolicyOtherDirect, localPrompt))
		if err == nil {
			t.Fatalf("a model outside Cleo's own list answered: %q", output)
		}
		closing.ran("cleo's laptop", "infer --model="+userPolicyOtherDirect+" "+localPrompt, output)
		requireUserPolicyUnsent(t, world, 0)
		closing.Screens().Says("cleo's laptop", userModelTerminalView, "no remote model:", localAnswer)
		closing.Screens().Says("cleo's laptop", userModelTerminalView, string(sidecar.InferErrorModelRefused), userPolicyAllowText)
		closing.finish(ctx, t)
	})
}

const (
	userModel5AfterPersonalLimits = "after Cleo enabled TEE-only and saved her allow list"
	userModel5AfterLowerFloor     = "after Ana lowered the network floor"
	userModel5AfterRelaxTeeOnly   = "after Cleo disabled TEE-only and kept her allow list"
)

type userModel5Qualification struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	completed  bool
}

func readUserModel5Qualification(t *testing.T) *userModel5Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MODEL-5 scheduling requires the default stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]string{userModel5AfterPersonalLimits, userModel5AfterLowerFloor, userModel5AfterRelaxTeeOnly}
	return &userModel5Qualification{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

func (run *userModel5Qualification) at(checkpoint string) bool {
	return run != nil && run.chaos && run.checkpoint == checkpoint
}

// Reopens the same signed models key from Cleo's vault and checks the ordinary CLI's settings view after recovery.
func (run *userModel5Qualification) checkRecovery(t testing.TB, ctx context.Context, world *directComputeWorld,
	cleo *sidecart3.T3Device, cli *userGatewayCli, teeOnly bool, allow []string) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	if run.faults != 0 || block.RunCount() != 1 {
		t.Fatal("MODEL-5 expected a private EVS block with no prior outages")
	}
	reader := cleo.Sidecar()
	identity, evs := reader.Identity(), reader.EvsClient()
	if identity == nil || evs == nil || !reader.Admitted() {
		t.Fatal("Cleo had no admitted EVS client")
	}
	config, err := reader.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := config.Read(ctx)
	if err != nil || saved == nil || saved.Source != sidecar.MemberHarnessConfigSourceFile || saved.VaultId == (sidecar.Id{}) ||
		saved.Version == 0 || saved.WriterSidecarId != identity.SidecarId {
		t.Fatalf("Cleo did not verify her own committed vault settings: %v", err)
	}
	if _, held := saved.Key("models"); !held {
		t.Fatal("the signed vault configuration did not contain the models key")
	}
	checkReader := func() {
		t.Helper()
		current := cleo.Sidecar().Identity()
		if cleo.Sidecar() != reader || current == nil || current.SidecarId != identity.SidecarId || !reader.Admitted() ||
			reader.EvsClient() != evs || !worldEvsAccess(cleo, saved.VaultId).Rights.Has(sidecar.AclEvsRead) {
			t.Fatal("the same admitted Cleo must retain access to her vault settings")
		}
	}
	checkReader()
	const path = sidecar.MemberHarnessConfigPath
	const configMaxBytes = 128 << 10
	repo := evs.Repo(saved.VaultId)
	var before bytes.Buffer
	openCtx, stopOpen := context.WithTimeout(ctx, 20*time.Second)
	signed, err := repo.ReadHead(openCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: configMaxBytes}, &before)
	stopOpen()
	if err != nil || signed == nil || signed.Path != path || signed.RefId == (sidecar.Id{}) || signed.PushId == (sidecar.Id{}) ||
		signed.CommitVersion == 0 || signed.Version != saved.Version || signed.SignerSidecarId != saved.WriterSidecarId ||
		!bytes.Equal(before.Bytes(), saved.Bytes()) {
		t.Fatalf("the fresh read did not verify Cleo's original signed model settings %s: %v", run.checkpoint, err)
	}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		checkReader()
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		file, err := repo.ReadVersion(readCtx, &sidecar.EvsReadArgs{
			RefId: &signed.RefId, Path: path, Version: signed.Version, Fresh: true, MaxByteCount: configMaxBytes,
		}, &body)
		return file, body.Bytes(), err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS service: %v", err)
	}
	file, wire, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(wire) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("Cleo did not see a retryable EVS 503 with zero settings bytes %s: %v", run.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("EVS did not stay stopped through Cleo's failed settings read")
	}
	t.Logf("MODEL-5 seed %s saw a retryable EVS 503 with zero settings bytes %s", run.seed, run.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS on the same stores: %v", err)
	}
	if block.RunCount() != 2 {
		t.Fatal("the private EVS block did not start exactly one replacement")
	}
	file, wire, err = read()
	if err != nil || file == nil || file.Path != path || file.RefId != signed.RefId || file.PushId != signed.PushId ||
		file.Version != signed.Version || file.CommitVersion != signed.CommitVersion || file.SignerSidecarId != signed.SignerSidecarId ||
		!bytes.Equal(wire, before.Bytes()) {
		t.Fatalf("Cleo did not recover the same signed model settings %s: %v", run.checkpoint, err)
	}
	assertUserModelSettings(t, ctx, cli, teeOnly, allow)
	run.faults++
	t.Logf("MODEL-5 seed %s recovered Cleo's signed model settings and verified the same CLI view %s", run.seed, run.checkpoint)
}

func (run *userModel5Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if run.chaos {
		wantFaults = 1
	}
	if !run.completed || run.faults != wantFaults {
		t.Fatalf("MODEL-5 completed=%t with %d verified settings outages, want %d", run.completed, run.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-5","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		run.seed, run.chaos, run.faults)
}

// Creates distinct, enrolled people and promotes Ana through the team's
// ordinary AdminSet before she writes the ACL document.
func newUserModelPolicyTeam(t testing.TB, ctx context.Context, world *directComputeWorld, tags ...string) (*WorldTeam, *sidecart3.T3Device, *sidecart3.T3Device) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "model-policy"
	settings.OwnerDeviceCount = 1
	settings.Tags = tags
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	enroll := func(name string) (*WorldTeamMember, *sidecart3.T3Device) {
		t.Helper()
		person, err := world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, owner, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
			Name: name, Count: 1, Root: member.Root, MemberId: member.MemberId,
			Settings: func(name string, settings *sidecar.SidecarSettings) {
				world.configureDevice(name, settings)
				settings.Attest.FetchBaseUrls = nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
			t.Fatal(err)
		}
		return member, devices[0]
	}
	ana, admin := enroll("ana-model-admin")
	if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{ana}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	_, cleo := enroll("cleo-model-member")
	world.awaitApiProjection(ctx, cleo)
	world.awaitCaller(ctx, cleo)
	evs, err := cleo.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &cleo.MemberId, Confirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, cleo, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	record, err := cleo.Sidecar().Record()
	if err == nil {
		err = record.BindMemberReplica(cleo.Follower().Client(), evs)
	}
	if err != nil {
		t.Fatal(err)
	}
	return team, admin, cleo
}

// Publishes the signed policy's TEE name as a catalog entry so the two
// restrictions can narrow different model kinds without running a TEE host.
func publishUserPolicyTeeListing(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture broker catalog: %v", err)
	}
	version := versions[0]
	version.Version += 1
	version.PublishedTime = world.clock.Now()
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	provider := world.policy.Policy.Provider("chutes")
	version.Answer.Models = append(version.Answer.Models, &protocol.InferCatalogModel{
		Provider: "chutes", Model: "testmodel", ProviderModelId: provider.ProviderModelId("testmodel"),
		Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(provider.Label),
		ServingCodeUnmeasured: provider.Label == sidecar.ComputeLabelAp,
		Efforts:               []string{"off"}, DefaultEffort: "off", ContextWindow: 8192, MaxOutput: 512, Modalities: []string{"text"},
		InputNanoUsdPerMillion: 1_000_000_000, OutputNanoUsdPerMillion: 1_000_000_000,
	})
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	// A broker answers a TEE row only by a policy it verified, and only while
	// the row's provider passes its production gate.
	verifier, err := world.fakePolicy.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(world.policy.Document, world.policy.Signature, world.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	world.edits = append(world.edits, func(_ *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, _ *computeservice.ComputeEngineTestDeps) {
		deps.Policy = func() *sidecar.ComputePolicy { return verified }
	})
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	world.engine.SetCatalogTeeEligibility(func(_ context.Context, policy *sidecar.ComputePolicy, pinned *sidecar.ComputePolicyProvider) time.Time {
		if pinned.Id != provider.Id {
			return time.Time{}
		}
		return policy.NotAfter()
	})
}

func installUserModelPolicyRouter(t testing.TB, ctx context.Context, world *directComputeWorld, cleo *sidecart3.T3Device, local *computetest.ScriptedModel) *sidecar.EnrolledDirectInferTest {
	t.Helper()
	policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: world.policy, Sources: []sidecar.ComputePolicySource{world.tickets},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	egress := &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}
	device, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: cleo.Sidecar(), Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: world.apiClient(),
		Egress: egress, ProviderRoots: world.provider.RootCAs(), Marks: directFixtureMarks{device: cleo.Sidecar()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := device.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	if err := cleo.Sidecar().SetInferLocalEngine(local); err != nil {
		t.Fatal(err)
	}
	return device
}

// Starts the regular model control methods on a private Unix socket, including
// the signed labels and policy reasons from the enrolled device's catalog.
func newUserModelPolicyCli(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, extra ...*sidecar.DaemonMethod) *userGatewayCli {
	t.Helper()
	cli, _ := newUserModelPolicyDaemon(t, ctx, executable, running, extra...)
	return cli
}

// The terminal with the daemon it talks to, for a case that adds another of the person's networks.
func newUserModelPolicyDaemon(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, extra ...*sidecar.DaemonMethod) (*userGatewayCli, *sidecar.Daemon) {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-model-policy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "model-policy"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	state := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Cleo's daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range append(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), extra...) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(directory, "config"),
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}, daemon
}

func saveUserModelPolicy(t testing.TB, ctx context.Context, team *WorldTeam, ana *sidecart3.T3Device, floor sidecar.ComputeLabel, providers ...string) {
	t.Helper()
	encoded, err := json.Marshal(providers)
	if err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf(`{"compute":{"assurance_floor":%q,"providers":%s}}`, floor, encoded)
	if _, err := team.SaveAclPolicy(ctx, ana, source); err != nil {
		t.Fatalf("Ana's confirmed model policy: %v", err)
	}
}

func userPolicyAvailable(t testing.TB, ctx context.Context, cli *userGatewayCli, want ...string) *sidecar.InferModelsListing {
	t.Helper()
	output, err := cli.command(ctx, cli.executable, "models", "--json").CombinedOutput()
	listing := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal(output, listing) != nil {
		t.Fatalf("the model catalog in a terminal: %q, %v", output, err)
	}
	available := []string{}
	for _, model := range listing.Entries {
		if !model.Signed {
			t.Fatalf("the catalog did not verify the name and label of %s", model.Name)
		}
		if model.Unavailable == "" {
			available = append(available, model.Name)
		}
	}
	slices.Sort(available)
	slices.Sort(want)
	if !slices.Equal(available, want) {
		t.Fatalf("available in the terminal: %v, want %v. Catalog: %s", available, want, output)
	}
	if len(want) == 1 && listing.RemoteUnavailable == "" {
		t.Fatalf("the catalog did not explain the empty remote list: %s", output)
	}
	return listing
}

func assertUserPolicyUnavailable(t testing.TB, listing *sidecar.InferModelsListing, name string, message string) {
	t.Helper()
	for _, entry := range listing.Entries {
		if entry.Name == name && strings.Contains(entry.Unavailable, message) {
			return
		}
	}
	t.Fatalf("the catalog did not give %q as its reason for disabling %s", message, name)
}

func assertUserModelSettings(t testing.TB, ctx context.Context, cli *userGatewayCli, teeOnly bool, allow []string) {
	t.Helper()
	output, err := cli.command(ctx, cli.executable, "models", "settings", "--json").CombinedOutput()
	var settings sidecar.InferModelsSettings
	if err != nil || json.Unmarshal(output, &settings) != nil || settings.Unreadable || settings.TeeOnly != teeOnly ||
		!slices.Equal(slices.Sorted(slices.Values(settings.Allow)), slices.Sorted(slices.Values(allow))) {
		t.Fatalf("Cleo's saved settings: %q, %v", output, err)
	}
}

func assertUserModelPolicyRefusal(t testing.TB, ctx context.Context, cli *userGatewayCli, router sidecar.InferRouter, name string, reasoning string, rule sidecar.ComputeModelRule, message string) {
	t.Helper()
	refusal := requireDirectInferError(t, router.Check(ctx, &sidecar.InferRequest{Model: name, Reasoning: reasoning}),
		sidecar.InferErrorModelRefused, string(rule))
	if !strings.Contains(refusal.Message, message) {
		t.Fatalf("the device's policy reason for %s: %v", name, refusal)
	}
	args := []string{"infer", "--model=" + name}
	if reasoning != "" {
		args = append(args, "--reasoning="+reasoning)
	}
	args = append(args, "Check whether Cleo can select the fixture model.")
	output, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, args...))
	if err == nil || !bytes.Contains(output, []byte("model_refused:")) || !bytes.Contains(output, []byte(message)) {
		t.Fatalf("Cleo's terminal selection of %s: %q, %v", name, output, err)
	}
}

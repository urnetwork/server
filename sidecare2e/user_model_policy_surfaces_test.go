//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-5's other surfaces. Ana saves the network's rule with `ur acl push` on
// her own terminal. Cleo's app, her editor's gateway, her agent and a tagged
// runner each read the rule in force from their own device, and the broker
// holds the network's part of it by itself.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPolicyCi     = "ci"
	userPolicySocket = "sock:model-notes"
)

// Ana's document: the tag her runners carry, what a member may reach, and the
// network's rule for remote models.
func userPolicyDocument(t testing.TB, floor sidecar.ComputeLabel, providers []string, reach ...string) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"tagOwners": map[string][]string{"tag:" + userPolicyCi: {"autogroup:admin"}},
		"grants":    []map[string]any{{"src": []string{"autogroup:member"}, "dst": []string{userPolicySocket}, "allow": reach}},
		"compute":   map[string]any{"assurance_floor": floor, "providers": providers},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// ur's policy commands as its daemon serves them (cli/cmd_acl.go), a main
// package no test can import. The plan and the save are the product's own.
func userPolicyAclMethods() []*sidecar.DaemonMethod {
	type aclParams struct {
		Source  string                `json:"source"`
		Members map[string]sidecar.Id `json:"members"`
		Digest  string                `json:"digest"`
	}
	read := func(call *sidecar.DaemonCall) (*aclParams, error) {
		params := &aclParams{}
		if err := json.Unmarshal(call.Params, params); err != nil {
			return nil, err
		}
		if call.Sidecar == nil {
			return nil, errors.New("no hosted network")
		}
		return params, nil
	}
	return []*sidecar.DaemonMethod{{
		Name: "acl.push.plan", Network: true,
		Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, err := read(call)
			if err != nil {
				return nil, err
			}
			plan, err := call.Sidecar.PlanAclPolicyWithSubjects(ctx, []byte(params.Source), &sidecar.AclWriterSubjects{Members: params.Members})
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"digest": hex.EncodeToString(plan.Digest[:]), "preview_only": plan.PreviewOnly,
				"tests": map[string]int{"test_count": plan.Tests.TestCount, "check_count": plan.Tests.CheckCount},
			}, nil
		},
	}, {
		Name: "acl.push", Network: true, Confirm: true,
		Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, err := read(call)
			if err != nil {
				return nil, err
			}
			digest, err := hex.DecodeString(params.Digest)
			if err != nil || len(digest) != sha256.Size {
				return nil, errors.New("no preview digest")
			}
			pin, err := call.Sidecar.SaveAclPolicyWithSubjects(ctx, []byte(params.Source), [sha256.Size]byte(digest),
				sidecar.SidecarActConfirmed, &sidecar.AclWriterSubjects{Members: params.Members})
			if err != nil {
				return nil, err
			}
			return map[string]uint64{"n": pin.GetVersion()}, nil
		},
	}}
}

// What a person in the team sees of the rule, by surface.
type userPolicySurfaces struct {
	world  *directComputeWorld
	team   *WorldTeam
	ana    *sidecart3.T3Device
	cleo   *sidecart3.T3Device
	anaCli *userGatewayCli
	device *sidecar.EnrolledDirectInferTest

	app      *sdk.Sidecar
	appView  *sdk.SidecarHarness
	appAgent string

	gateway *gatewaySessionRequest
	client  *http.Client

	agent *mcpclient.ClientSession

	runner       *userCiRunner
	runnerCli    *userGatewayCli
	runnerDevice *sidecar.EnrolledDirectInferTest

	closes []func()
}

// Opens Ana's terminal, and Cleo's app, gateway and agent beside the terminal
// she already has, then enrolls a tagged runner on the same network.
func openUserPolicySurfaces(t testing.TB, ctx context.Context, world *directComputeWorld, executable string, team *WorldTeam,
	ana *sidecart3.T3Device, cleo *sidecart3.T3Device, cli *userGatewayCli, device *sidecar.EnrolledDirectInferTest) *userPolicySurfaces {
	t.Helper()
	running := cleo.Sidecar()
	surfaces := &userPolicySurfaces{
		world: world, team: team, ana: ana, cleo: cleo, device: device,
		anaCli: newUserModelPolicyCli(t, ctx, executable, ana.Sidecar(), userPolicyAclMethods()...),
	}
	opened := false
	defer func() {
		if !opened {
			surfaces.close()
		}
	}()

	// The desktop app attaches to the daemon Cleo's terminal uses.
	native, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	native.SetHost(userModelTerminalWorkspace(t.TempDir()))
	t.Setenv("XDG_RUNTIME_DIR", userGatewayCliEnv(t, cli, "XDG_RUNTIME_DIR"))
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = cli.instance
	surfaces.app, err = sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	surfaces.closes = append(surfaces.closes, surfaces.app.Close)
	surfaces.appView, err = surfaces.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	awaitUserVaultReady(ctx, t, running)
	surfaces.appAgent, err = beginUserChat(ctx, t, surfaces.appView, fmt.Sprintf(`{"name":"cleo-app","model":%q}`, userPolicyLocal))
	if err != nil {
		t.Fatalf("Cleo's app did not open a chat on the local model: %v", err)
	}

	// Her editor reaches the same router through the gateway's own grant.
	hosts := &gatewaySessionNetwork{Sidecar: running, router: device.Router}
	processes := sidecartest.NewFakeProcessTable(world.clock)
	mcpSettings := mcp.NewMcpServerSettings(cleo.Settings, sidecar.Version)
	mcpSettings.Processes = processes
	ports := sidecar.DefaultGatewaySettings()
	ports.PortFirst, ports.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
		StateDirectory: t.TempDir(), Settings: ports, Clock: world.clock, Processes: processes,
	})
	surfaces.closes = append(surfaces.closes, gateway.Close)
	gateway.SetHosts(hosts)
	gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	surfaces.closes = append(surfaces.closes, fronts.Close)
	_, token := mintGatewaySession(t, ctx, gateway, processes, "cleo-editor")
	transport := &http.Transport{}
	surfaces.closes = append(surfaces.closes, transport.CloseIdleConnections)
	surfaces.client = &http.Client{Transport: transport}
	surfaces.gateway = &gatewaySessionRequest{
		url:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)),
		token: token.Token, session: "cleo-editor-session",
	}

	agent, closeAgent, err := openAgentsMcp(ctx, cleo, "cleo-notes-agent")
	if err != nil {
		t.Fatalf("connect Cleo's agent: %v", err)
	}
	surfaces.closes = append(surfaces.closes, closeAgent)
	surfaces.agent = agent

	runner, link, _, _, stop := enrollUserModelRunner(t, ctx, world, team, executable)
	surfaces.closes = append(surfaces.closes, stop)
	_, surfaces.runnerDevice = installUserModelRunnerPolicy(t, ctx, world, runner.core, &http.Client{Transport: link}, nil, world.clock)
	if err := runner.daemon.AddSidecar(runner.core.Identity().NetworkId, runner.core); err != nil {
		t.Fatal(err)
	}
	for _, method := range sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}) {
		if err := runner.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	surfaces.runner = runner
	surfaces.runnerCli = &userGatewayCli{executable: executable, home: runner.dir, instance: "ci", env: []string{
		"HOME=" + runner.dir, "XDG_RUNTIME_DIR=" + runner.dir, "XDG_CONFIG_HOME=" + runner.dir,
		"XDG_STATE_HOME=" + runner.dir, "UR_INSTANCE=ci", "TERM=dumb",
	}}
	opened = true
	return surfaces
}

// The runner hands its lease back while the world still serves it.
func (self *userPolicySurfaces) close() {
	for _, closeOne := range slices.Backward(self.closes) {
		closeOne()
	}
}

// What the command's environment has under name, empty without it.
func userGatewayCliEnv(t testing.TB, cli *userGatewayCli, name string) string {
	t.Helper()
	for _, entry := range cli.env {
		if value, found := strings.CutPrefix(entry, name+"="); found {
			return value
		}
	}
	t.Fatalf("the terminal's environment sets no %s", name)
	return ""
}

// Ana previews the document in her terminal, confirms it, and the team, the
// runner and the broker follow it.
func (self *userPolicySurfaces) push(t testing.TB, ctx context.Context, floor sidecar.ComputeLabel, providers []string, reach ...string) {
	t.Helper()
	before := self.ana.Follower().Client().Pin().GetVersion()
	path := filepath.Join(self.anaCli.home, "policy.json")
	if err := os.WriteFile(path, []byte(userPolicyDocument(t, floor, providers, reach...)), 0600); err != nil {
		t.Fatal(err)
	}
	self.anaCli.confirm(t, ctx, "sign and save this policy as the network's?", "acl", "push", path)
	config := self.ana.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	version := config.Pin().GetVersion()
	if version <= before {
		t.Fatalf("ur acl push left the network at version %d", version)
	}
	if err := self.team.Sync(ctx, version); err != nil {
		t.Fatal(err)
	}
	awaitUserModelRunnerPolicy(t, ctx, self.runner.core, version)
	self.world.awaitCaller(ctx, self.cleo)
}

// Every surface of Cleo's lists exactly want, and gives the same reason for
// each other model as her terminal's listing.
func (self *userPolicySurfaces) checkListed(t testing.TB, ctx context.Context, listing *sidecar.InferModelsListing) {
	t.Helper()
	catalog, err := self.app.Models().Catalog()
	shown := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal([]byte(catalog), shown) != nil {
		t.Fatalf("Cleo's app did not read its catalog: %v", err)
	}
	reasons := func(listing *sidecar.InferModelsListing) map[string]string {
		byName := map[string]string{}
		for _, entry := range listing.Entries {
			byName[entry.Name] = entry.Unavailable
		}
		return byName
	}
	want, got := reasons(listing), reasons(shown)
	if len(want) != len(got) || shown.RemoteUnavailable != listing.RemoteUnavailable {
		t.Fatalf("the app lists %v (%q), the terminal %v (%q)", got, shown.RemoteUnavailable, want, listing.RemoteUnavailable)
	}
	for name, reason := range want {
		if shownReason, listed := got[name]; !listed || shownReason != reason {
			t.Fatalf("the app gives %q for %s, the terminal %q", shownReason, name, reason)
		}
	}

	names := []string{}
	for _, entry := range listing.Entries {
		if entry.Unavailable == "" {
			names = append(names, entry.Names...)
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.gateway.url+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.gateway.token)
	reply, err := self.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(reply.Body)
	var models struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if err != nil || reply.StatusCode != http.StatusOK || json.Unmarshal(body, &models) != nil {
		t.Fatalf("Cleo's gateway did not list its models: HTTP %d %s, %v", reply.StatusCode, body, err)
	}
	offered := []string{}
	for _, model := range models.Data {
		offered = append(offered, model.Id)
	}
	slices.Sort(names)
	slices.Sort(offered)
	if !slices.Equal(names, offered) {
		t.Fatalf("the gateway offers %v, the terminal %v", offered, names)
	}
}

// Neither the app nor the editor can pick the model, and both say why.
func (self *userPolicySurfaces) checkRefused(t testing.TB, ctx context.Context, name string, message string) {
	t.Helper()
	if err := self.appView.SetModel(self.appAgent, name); err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("the app's pick of %s: %v, want %q", name, err, message)
	}
	request := *self.gateway
	request.url += "/v1/responses"
	request.key = sidecar.NewId().String()
	request.body = fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the editor's pick."}]}],"store":false,"stream":true}`, name)
	reply := request.send(ctx, self.client, nil)
	checkGatewayRefusal(t, reply, http.StatusForbidden, string(sidecar.InferErrorModelRefused))
	if !bytes.Contains(reply.body, []byte(message)) {
		t.Fatalf("the gateway refused %s without its reason: %s", name, reply.body)
	}
}

// The runner has no member's limits, so the network's rule alone decides.
func (self *userPolicySurfaces) checkRunner(t testing.TB, ctx context.Context, want ...string) {
	t.Helper()
	output, err := self.runnerCli.command(ctx, self.runnerCli.executable, "models", "--json").CombinedOutput()
	listing := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal(output, listing) != nil {
		t.Fatalf("the runner's model catalog: %q, %v", output, err)
	}
	remote := []string{}
	for _, entry := range listing.Entries {
		if entry.Kind != sidecar.InferCatalogKindLocal && entry.Unavailable == "" {
			remote = append(remote, entry.Name)
		}
	}
	slices.Sort(remote)
	slices.Sort(want)
	if !slices.Equal(remote, want) || len(want) == 0 && listing.RemoteUnavailable == "" {
		t.Fatalf("remote models on the runner: %v (%q), want %v", remote, listing.RemoteUnavailable, want)
	}
}

// Both the runner's own router and the broker name the same rule. The broker
// answers a request that never passed a router, as a changed device sends it.
func (self *userPolicySurfaces) checkNetworkRefused(t testing.TB, ctx context.Context, name string, rule sidecar.ComputeModelRule) {
	t.Helper()
	requireDirectInferError(t, self.runnerDevice.Router.Check(ctx, &sidecar.InferRequest{Model: name}), sidecar.InferErrorModelRefused, string(rule))
	catalog := &protocol.InferCatalogAnswer{}
	if err := self.device.Broker.Get(ctx, "/v1/catalog", catalog, 0); err != nil {
		t.Fatal(err)
	}
	body := sha256.Sum256([]byte("a request that passed no router"))
	err := self.device.Broker.Post(ctx, "/v1/infer/authorize", &protocol.InferAuthorizeRequest{
		CatalogVersion: catalog.GetVersion(), Model: name, RequestId: sidecar.NewId().Bytes(), BodySha256: body[:],
		MaxInputTokens: 1000, MaxOutputTokens: 500, Nonce: self.world.clock.Now().UnixNano(),
	}, &protocol.InferAuthorizeAnswer{}, 0)
	requireDirectBrokerError(t, err, computeservice.ComputeRefusalModelRefused, string(rule))
}

// Cleo's agent reads the document in force: a rule for models changes nothing
// else an agent may reach.
func (self *userPolicySurfaces) checkReach(t testing.TB, ctx context.Context, want map[string]bool) {
	t.Helper()
	for action, allowed := range want {
		reply, err := self.agent.CallTool(ctx, &mcpclient.CallToolParams{
			Name: "acl_check", Arguments: map[string]any{"action": action, "resource": userPolicySocket},
		})
		if err != nil || reply == nil || reply.IsError {
			t.Fatalf("acl_check %s: %+v, %v", action, reply, err)
		}
		encoded, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Data struct {
				Allowed bool   `json:"allowed"`
				GrantId string `json:"grant_id"`
				Reason  string `json:"reason"`
			} `json:"data"`
		}
		if err := json.Unmarshal(encoded, &answer); err != nil || answer.Data.Allowed != allowed ||
			(answer.Data.GrantId != "") != allowed || !allowed && answer.Data.Reason != "no_grant" {
			t.Fatalf("Cleo's agent asked whether it may %s %s: %s, want %t", action, userPolicySocket, encoded, allowed)
		}
	}
}

// Cleo's agent was started outside ur, so while a rule keeps it from the remote
// models its tools read nothing either, and it is told the rule and what to run.
func (self *userPolicySurfaces) checkAgentRefused(t testing.TB, ctx context.Context, rule string) {
	t.Helper()
	reply, err := self.agent.CallTool(ctx, &mcpclient.CallToolParams{
		Name: "acl_check", Arguments: map[string]any{"action": "dial", "resource": userPolicySocket},
	})
	if err == nil || !strings.Contains(err.Error(), string(sidecar.InferErrorModelRefused)+": "+rule) || !strings.Contains(err.Error(), "Start it with ur claude") {
		t.Fatalf("Cleo's agent under %q: %+v, %v", rule, reply, err)
	}
}

// Engy answered and was signed for count calls. A request the broker refused
// is neither.
func requireUserPolicyUnsent(t testing.TB, world *directComputeWorld, count int) {
	t.Helper()
	if calls, signed := len(world.provider.Calls()), world.signer.sign.Load(); calls != count || signed != int64(count) {
		t.Fatalf("Engy saw %d calls and the broker signed %d, want %d each", calls, signed, count)
	}
}

// Publishes the next version of the fixture's catalog and restarts the broker
// on it.
func publishUserPolicyCatalog(t testing.TB, ctx context.Context, world *directComputeWorld, edit func(answer *protocol.InferCatalogAnswer), devices ...*sidecart3.T3Device) uint64 {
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
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if edit != nil {
		edit(version.Answer)
	}
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	for _, device := range devices {
		world.awaitCaller(ctx, device)
	}
	return version.Version
}

// Engy leaves the catalog between two turns of one chat. The next turn is
// refused with the catalog as the reason, nothing is sent or held, every
// listing drops the name, and the same chat goes on with the local model.
func TestE2eUserModel5ProviderLeaves(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-5", "default")
	closing := newUserModelClose(t, "MODEL-5", "the case holds Cleo's balance to her one remote answer", userModelSaved)
	executable := buildUserGatewayUr(t)
	const firstPrompt = "Ask the remote model for Cleo's first answer."
	const secondPrompt = "Ask the same model again after its provider left."
	const localPrompt = "Go on with the local model."
	const localAnswer = "The local model went on with Cleo's chat."
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: userPolicyLocal, UserText: localPrompt}, Text: []string{localAnswer},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "cleo-provider-leaves", 1)[0]
		running := caller.device.Sidecar()
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		if err := running.SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		if err := caller.acknowledge(ctx); err != nil {
			t.Fatal(err)
		}
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		cli := newUserModelPolicyCli(t, ctx, executable, running)
		userPolicyAvailable(t, ctx, cli, userPolicyLocal, directFixtureModel, userPolicyOtherDirect)

		harness, agent := newUserDirectHarness(t, ctx, running, caller.Router, record.Writer())
		defer harness.Close()
		defer harness.UiBroker().AttachPerson(agent.Run().Id())()
		events := make(chan *sidecar.HarnessEvent, 256)
		defer agent.Subscribe(func(event *sidecar.HarnessEvent) { events <- event })()
		closing.hearAgent(t, "laptop", agent)
		closing.plant(userModelAsked, firstPrompt, secondPrompt, localPrompt)
		closing.plant(userModelTold, directFixtureAnswer, localAnswer)
		if err := agent.SetModel(directFixtureModel); err != nil {
			t.Fatal(err)
		}
		// in a chaos run the lb refuses the one remote call's authorization once
		charged := stock.Disturb(t, world.World, 0, 1, userRefusedAuthorization())
		world.provider.Script(directFixtureTurn())
		promptUserDirectHarness(t, ctx, agent, firstPrompt)
		awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
		checkUserDirectCharge(t, ctx, world, caller, world.keptDirectCall(caller, 1))
		charged()

		// The broker still takes the version before the newest, so a routine
		// version comes first and the one without Engy second.
		publishUserPolicyCatalog(t, ctx, world, nil, caller.device)
		publishUserPolicyCatalog(t, ctx, world, func(answer *protocol.InferCatalogAnswer) {
			answer.Models = slices.DeleteFunc(answer.Models, func(model *protocol.InferCatalogModel) bool {
				return model.GetProvider() == string(computeservice.ComputeProviderIdEngy)
			})
		}, caller.device)
		promptUserDirectHarness(t, ctx, agent, secondPrompt)
		refused := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
		if refused == nil || refused.Method != sidecar.HarnessUiSelect || !strings.Contains(refused.Title, string(sidecar.InferErrorModelRefused)) {
			t.Fatalf("the chat did not say that its model is gone: %+v", refused)
		}
		requireUserPolicyUnsent(t, world, 1)
		world.heldDirect(ctx, caller, 0)
		if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: refused.Id, Cancelled: true}); err != nil {
			t.Fatal(err)
		}
		awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)

		listing := userPolicyAvailable(t, ctx, cli, userPolicyLocal)
		for _, entry := range listing.Entries {
			if entry.Provider == string(computeservice.ComputeProviderIdEngy) {
				t.Fatalf("the listing still names %s", entry.Name)
			}
		}
		if err := agent.SetModel(directFixtureModel); !errors.Is(err, sidecar.ErrInferModelUnavailable) && !errors.Is(err, sidecar.ErrInferModelUnknown) {
			t.Fatalf("the chat picked a model the catalog no longer holds: %v", err)
		}
		if err := agent.SetModel(userPolicyLocal); err != nil {
			t.Fatal(err)
		}
		promptUserDirectHarness(t, ctx, agent, localPrompt)
		awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
		if len(local.Calls()) != 1 {
			t.Fatalf("the local model answered %d calls, want 1", len(local.Calls()))
		}
		requireUserPolicyUnsent(t, world, 1)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-directFixtureCharge || balance.HeldNanoUsd != 0 {
			t.Fatalf("the chat was not charged for its one remote answer alone: %+v, %v", balance, err)
		}
		requireUserModelRuns(ctx, t, running, agent.Run().Id())
		closing.Screens().Says("laptop", userModelChatView, directFixtureAnswer, localAnswer)
		closing.Screens().SaysError("laptop", userModelChatView, string(sidecar.InferErrorModelRefused), sidecar.HarnessFailureLocal)
		closing.finish(ctx, t)
		stock.Complete()
	})
}

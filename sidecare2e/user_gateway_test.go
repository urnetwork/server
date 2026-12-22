//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-1's local recorded path. Dana installs the Codex profile through ur,
// uses its credential command and recorded Responses wire, then uninstalls it.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
	"google.golang.org/protobuf/proto"
)

// Dana chooses a local model from a terminal, uses the installed profile, and reads
// the one free model call from a second device. The recorded client uses ur's token
// command outside a native harness process, exercising the supported unbound path.
func TestE2eUserGate1(t *testing.T) {
	stock := readUserGatewayStockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-gateway", 2, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's two devices", err, nil)
		}
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world, network)

		const prompt = "Summarize the fixture rehearsal notes."
		const answer = "The performers agreed on the second arrangement."
		const modelName = computetest.ScriptedModelDefaultName
		const inputTokens, outputTokens = 13, 9
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
			Match: &computetest.ScriptedMatch{Model: modelName, UserText: prompt},
			Text:  []string{answer},
			Usage: &sidecar.InferUsage{InputTokens: inputTokens, OutputTokens: outputTokens},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		router, err := model.Router(nil)
		if err != nil {
			t.Fatal(err)
		}
		cli := newUserGatewayCli(t, ctx, executable, network.Owner().Sidecar(), router)
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=codex", "--tier=model", modelName)
		cli.confirm(t, ctx, "write these changes", "install-harness", "codex")
		personalPath := filepath.Join(cli.home, ".codex", "config.toml")
		personal, err := os.ReadFile(personalPath)
		if err != nil || !bytes.Contains(personal, []byte(`model = "personal-fixture"`)) {
			t.Fatalf("the initial install lost Dana's personal model: %v", err)
		}

		cli.confirm(t, ctx, "write these changes", "install-harness", "codex", "--gateway")
		profilePath := filepath.Join(cli.home, ".codex", "ur.config.toml")
		profile := readUserGatewayProfile(t, profilePath)
		grant := cli.status(t, ctx)
		if !grant.Listener.Hold || !grant.Listener.Serving || len(grant.Grants.Grants) != 1 || len(grant.Grants.Unread) != 0 {
			t.Fatalf("the CLI did not report a serving Codex grant: %+v", grant)
		}
		view := grant.Grants.Grants[0]
		wantUrl := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(grant.Listener.Port)) + "/v1"
		if view.Grant == nil || view.Grant.Harness != "codex" || view.NetworkId != sidecar.Id(network.NetworkId) ||
			profile.baseUrl != wantUrl || profile.model != modelName || profile.wireApi != "responses" || profile.webSearch != "disabled" ||
			profile.command != executable || !slices.Equal(profile.args, []string{"gateway", "token", "--harness", "codex", "--network", view.NetworkId.String(), "--instance", cli.instance}) {
			t.Fatalf("the installed profile does not match Dana's local model and gateway grant: %+v, %+v", profile, view)
		}
		if installed, err := os.ReadFile(personalPath); err != nil || !bytes.Equal(installed, personal) {
			t.Fatalf("the separate gateway profile changed Dana's personal configuration: %v", err)
		}

		// Replay the Codex wire shape against the endpoint and credential the installer wrote.
		requestBody := fmt.Sprintf(`{"model":%q,"store":false,"stream":true,"include":["reasoning.encrypted_content"],`+
			`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],`+
			`"tools":[{"type":"function","name":"fixture_read","parameters":{"type":"object"}},{"type":"web_search","external_web_access":false}]}`, profile.model, prompt)
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		transcript := &conformance.Transcript{
			Manifest: &conformance.TranscriptManifest{Harness: conformance.HarnessCodex, Path: "/responses", SessionHeader: "Session-Id",
				Headers: map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream"}},
			Sessions: []*conformance.TranscriptSession{{Id: "dana-recorded-session", Requests: []*conformance.TranscriptRequest{{
				Name: "local turn", Body: json.RawMessage(requestBody),
				Expect: &conformance.TranscriptExpect{Status: http.StatusOK, Output: []string{"message"}},
			}}}},
		}
		report, err := conformance.Run(ctx, transcript, &conformance.Target{
			BaseUrl: profile.baseUrl,
			Client:  &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
			Token: func(ctx context.Context, _ *conformance.TranscriptSession) (string, error) {
				output, err := cli.command(ctx, profile.command, profile.args...).Output()
				if err != nil {
					return "", fmt.Errorf("the installed credential command: %w", err)
				}
				token := strings.TrimSpace(string(output))
				if !strings.HasPrefix(token, sidecar.GatewayTokenPrefix) || strings.ContainsAny(token, " \r\n\t") {
					return "", errors.New("the installed command did not return one local gateway token")
				}
				return token, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !report.Passed() || len(report.Requests) != 1 || report.Requests[0].ResponseId == "" {
			t.Fatalf("Dana's recorded Codex turn did not complete: %v", report.Failures())
		}
		calls := model.Calls()
		if len(calls) != 1 || model.Remaining() != 0 || calls[0].Err != nil {
			t.Fatalf("the local engine took %d calls with %d turns remaining", len(calls), model.Remaining())
		}
		request := calls[0].Request
		if len(request.Tools) != 1 || request.Tools[0].Name != "fixture_read" || request.RunId == nil || request.Binding == nil ||
			request.Binding.GrantId != view.Grant.GrantId || request.Binding.Handle != "" {
			t.Fatal("the gateway routed the wrong tools or grant to the local engine")
		}
		recorded := checkUserGatewayRecord(t, ctx, vaultId, writer, reader, *request.RunId, report.Requests[0].ResponseId, prompt, answer, inputTokens, outputTokens)
		if stock != nil {
			stock.checkRecordedEntry(t, ctx, world, network.Clients[1].Sidecar().EvsClient(), vaultId, recorded)
		}

		cli.confirm(t, ctx, "take the gateway's settings out", "uninstall-harness", "codex")
		if _, err := os.Stat(profilePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the gateway profile survived uninstall: %v", err)
		}
		if restored, err := os.ReadFile(personalPath); err != nil || !bytes.Equal(restored, personal) {
			t.Fatalf("uninstall left different personal Codex settings: %v", err)
		}
		removed := cli.status(t, ctx)
		if removed.Listener.Hold || removed.Listener.Serving || len(removed.Grants.Grants) != 0 || len(removed.Grants.Unread) != 0 {
			t.Fatalf("the CLI still reports a gateway grant after uninstall: %+v", removed)
		}
		if stock != nil {
			stock.completed = true
		}
	})
}

type userGatewayStockRun struct {
	seed      uint64
	chaos     bool
	cuts      int
	completed bool
}

func readUserGatewayStockRun(t testing.TB) *userGatewayStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "recorded" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("GATE-1 requires the recorded stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userGatewayStockRun{seed: seed, chaos: chaos == "1"}
}

func (self *userGatewayStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if !self.completed || self.cuts != wantCuts {
		t.Fatalf("GATE-1 completed=%t and verified %d EVS stops, want %d", self.completed, self.cuts, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"GATE-1","leg":"stack","variant":"recorded","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// Reads a record the second device verified after the recorded model turn completed.
func (self *userGatewayStockRun) checkRecordedEntry(t testing.TB, ctx context.Context, world *World,
	client *sidecar.EvsClient, vaultId sidecar.Id, recorded [3]*sidecar.RecordReadEntry) {
	t.Helper()
	if client == nil {
		t.Fatal("Dana's second device has no enrolled EVS client")
	}
	index := int(self.seed % uint64(len(recorded)))
	name := [3]string{"model call", "linked input", "linked output"}[index]
	entry := recorded[index]
	if entry == nil || entry.State != sidecar.RecordEntryLive || len(entry.Copies) == 0 {
		t.Fatalf("Dana's second device has no live %s record copy", name)
	}
	entryCopy := entry.Copies[0]
	if entryCopy == nil || entryCopy.Path == "" || entryCopy.StreamSidecarId == (sidecar.Id{}) {
		t.Fatalf("Dana's second device has no stream path for the %s record", name)
	}
	repo := client.Repo(vaultId)
	args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(entryCopy.StreamSidecarId), Path: entryCopy.Path, Fresh: true}
	var before bytes.Buffer
	baseline, err := repo.ReadHead(ctx, &args, &before)
	if err != nil || baseline == nil {
		t.Fatalf("read the original signed EVS file for the %s record: %v", name, err)
	}
	if baseline.Path != entryCopy.Path || baseline.Version == 0 || baseline.CommitVersion != entryCopy.Version ||
		baseline.RefId == (sidecar.Id{}) || baseline.PushId == (sidecar.Id{}) || baseline.SignerSidecarId != entryCopy.StreamSidecarId {
		t.Fatalf("the signed EVS file did not match the %s record's stream copy", name)
	}
	var verified bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &verified); err != nil {
		t.Fatalf("decode the verified %s record header: %v", name, err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(before.Bytes(), &stored); err != nil {
		t.Fatalf("decode the EVS file for the %s record: %v", name, err)
	}
	if len(verified.GetSignature()) == 0 || !proto.Equal(stored.GetHeader(), &verified) ||
		sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf {
		t.Fatalf("the original EVS file did not contain the verified %s record signature and leaf", name)
	}
	t.Logf("Dana's second device verified the signed %s record at EVS file version %d in commit %d", name, baseline.Version, baseline.CommitVersion)
	if !self.chaos {
		return
	}

	args.Version = baseline.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, &args, &body)
		return info, body.Bytes(), err
	}
	block := world.Block(WorldBlockEvs)
	if block == nil {
		t.Fatal("the gateway fixture has no hosted EVS block")
	}
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the gateway record's EVS block: %v", err)
	}
	info, body, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the fresh %s record read did not return a retryable EVS 503 with zero bytes: %v", name, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatal("the gateway record's EVS block did not stay stopped through the read")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start the gateway record's EVS block on its original stores: %v", err)
	}
	if block.RunCount() != run+1 {
		t.Fatal("the gateway record's EVS block did not start exactly once")
	}
	info, body, err = readVersion()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId ||
		info.Version != baseline.Version || info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId ||
		info.SignerSidecarId != baseline.SignerSidecarId || info.GitOid != baseline.GitOid || !bytes.Equal(body, before.Bytes()) {
		t.Fatalf("the fresh read after EVS restarted did not verify the original signed %s record: %v", name, err)
	}
	self.cuts++
	t.Logf("Dana's second device saw EVS 503 with zero bytes and then recovered the same signed %s record", name)
}

// Builds the real CLI with the same local workspace dependencies as the test.
func buildUserGatewayUr(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ur")
	env := append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = env
	moduleDirectory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar source: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, ".")
	cmd.Dir, cmd.Env = filepath.Join(strings.TrimSpace(string(moduleDirectory)), "cli"), env
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the workspace ur CLI: %v\n%s", err, data)
	}
	return path
}

// One terminal, temporary home and Unix daemon socket for the local recorded case.
type userGatewayCli struct {
	// The daemon behind the socket, for a case to register the methods its own commands call.
	daemon     *sidecar.Daemon
	executable string
	home       string
	instance   string
	env        []string
}

// Starts the real control socket, gateway and recorder on Dana's enrolled Sidecar.
// The source build has an empty local manifest, so only models.list takes its
// catalog from the scripted fixture router instead of the release manifest.
func newUserGatewayCli(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, router sidecar.InferRouter) *userGatewayCli {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-user-gateway-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "gateway-case"
	home := filepath.Join(directory, "home")
	stateRoot := filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	config := filepath.Join(directory, "config")
	unitDirectory := filepath.Join(config, "systemd", "user")
	for _, path := range []string{filepath.Join(home, ".codex"), unitDirectory, stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("# Dana's preferences\nmodel = \"personal-fixture\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fixture starts the daemon itself. An instance-local unit file keeps the
	// install using that daemon in the absence of a systemd user manager.
	if err := os.WriteFile(filepath.Join(unitDirectory, "ur@"+instance+".service"), []byte("# Fixture daemon runs in the test process.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: settings.LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-daemonDone; err != nil {
			t.Errorf("close Dana's daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: stateDirectory})
	t.Cleanup(gateway.Close)
	gateway.SetHosts(hosts)
	mcpServer := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(settings, sidecar.Version))
	gateway.SetRunBinder(mcpServer.Binder().GatewayRunBinder())
	gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	for _, method := range sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}) {
		if method.Name == sidecar.DaemonMethodModelsList {
			method.Handler = func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
				var args sidecar.DaemonModelsListParams
				if err := json.Unmarshal(call.Params, &args); err != nil {
					return nil, err
				}
				// a device that runs this router itself lists it under its own policy
				if own, err := running.InferRouter(); err == nil && own == router {
					return running.InferModels(ctx, &args.InferModelsFilter, nil)
				}
				catalog, err := router.Catalog(ctx)
				if err != nil {
					return nil, err
				}
				return sidecar.InferModelsListingOf(catalog, &args.InferModelsFilter, nil, nil), nil
			}
		}
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	for _, method := range slices.Concat(gateway.DaemonMethods(), gateway.RunnerDaemonMethods(), sidecar.DaemonComputeDisclosureMethods(nil)) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
}

// Runs one command in the isolated instance with the environment a profile child sees.
func (self *userGatewayCli) command(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env = self.home, self.env
	return cmd
}

// Sends Dana's response through the CLI's controlling terminal once it displays the expected prompt.
func (self *userGatewayCli) confirm(t testing.TB, ctx context.Context, prompt string, args ...string) {
	t.Helper()
	cmd := self.command(ctx, self.executable, args...)
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	var output bytes.Buffer
	var replied bool
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		output.Write(buffer[:n])
		if !replied && bytes.Contains(output.Bytes(), []byte(prompt)) {
			if _, err := terminal.WriteString("y\n"); err != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("answer ur %v: %v", args, err)
			}
			replied = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("read ur %v: %v", args, readErr)
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil || !replied {
		t.Fatalf("ur %v did not complete its terminal confirmation: %v\n%s", args, err, output.String())
	}
}

// The listener and grant view read through the CLI's documented JSON output.
type userGatewayStatus struct {
	Listener sidecar.GatewayServerStatus `json:"listener"`
	Grants   sidecar.GatewayGrantsReply  `json:"grants"`
}

func (self *userGatewayCli) status(t testing.TB, ctx context.Context) *userGatewayStatus {
	t.Helper()
	data, err := self.command(ctx, self.executable, "gateway", "status", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("ur gateway status: %v\n%s", err, data)
	}
	var status userGatewayStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatalf("read ur gateway status: %v\n%s", err, data)
	}
	return &status
}

// The fields the recorded harness consumes from the installed Codex profile.
type userGatewayProfile struct {
	model, baseUrl, wireApi, webSearch, command string
	args                                        []string
}

// Reads the generated profile's fixed fields, including its exact argv array.
func readUserGatewayProfile(t testing.TB, path string) *userGatewayProfile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, found := strings.Cut(line, " = "); found {
			values[key] = value
		}
	}
	read := func(key string) string {
		value, err := strconv.Unquote(values[key])
		if err != nil {
			t.Fatalf("read %s from the installed profile: %v", key, err)
		}
		return value
	}
	profile := &userGatewayProfile{
		model: read("model"), baseUrl: read("base_url"), wireApi: read("wire_api"), webSearch: read("web_search"), command: read("command"),
	}
	if err := json.Unmarshal([]byte(values["args"]), &profile.args); err != nil {
		t.Fatalf("read credential argv from the installed profile: %v", err)
	}
	return profile
}

// Reads the recorded input and output on Dana's second device, tied to one local model_call.
func checkUserGatewayRecord(t testing.TB, ctx context.Context, vaultId sidecar.Id, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	runId sidecar.Id, responseId, prompt, answer string, inputTokens, outputTokens uint64) [3]*sidecar.RecordReadEntry {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush Dana's gateway record: %v", err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync Dana's gateway record on the second device: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("open the recorded gateway bodies on the second device: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) != 1 {
		t.Fatalf("Dana's second device saw %d model calls, want one", len(entries))
	}
	modelEntry := entries[0]
	var modelCall protocol.ModelCallBody
	if err := proto.Unmarshal(modelEntry.Body, &modelCall); err != nil {
		t.Fatal(err)
	}
	callContext := modelCall.GetContext()
	if !bytes.Equal(modelEntry.Header.Header.GetRunId(), runId.Bytes()) || modelCall.GetRequestId() != responseId ||
		modelCall.GetModel() != computetest.ScriptedModelDefaultName || modelCall.GetRoute() != "local" || modelCall.GetReportedMicroUsd() != 0 ||
		modelCall.GetInputTokens() != inputTokens || modelCall.GetOutputTokens() != outputTokens || !callContext.GetExact() ||
		callContext.GetRenderer() != sidecar.GatewayRendererResponses || len(callContext.GetOutputNodeIds()) != 1 {
		t.Fatalf("Dana's second device received the wrong local model call: %v", &modelCall)
	}
	entries, _ = reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindSessionEntry)
	var inputEntry, outputEntry *sidecar.RecordReadEntry
	var input, output *protocol.SessionEntryBody
	for _, entry := range entries {
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		switch {
		case bytes.Equal(body.GetNodeId(), callContext.GetInputNodeId()):
			inputEntry, input = entry, body
		case bytes.Equal(body.GetNodeId(), callContext.GetOutputNodeIds()[0]):
			outputEntry, output = entry, body
		}
	}
	if input == nil || output == nil || !bytes.Equal(output.GetParentNodeId(), input.GetNodeId()) {
		t.Fatal("the recorded local model call did not link the prompt to its answer")
	}
	checkGatewayHistoryMessage(t, input.GetItem(), "user", prompt)
	checkGatewayHistoryMessage(t, output.GetItem(), "assistant", answer)
	return [3]*sidecar.RecordReadEntry{modelEntry, inputEntry, outputEntry}
}

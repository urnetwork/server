//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-2 replays positive, synthetic Claude Messages against a loopback
// gateway and checks the signed hosted record on a second enrolled device.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
	"google.golang.org/protobuf/proto"
)

// GATE-2's recorded exchange, beside the day in user_gateway_test.go, reuses the pinned Claude wire through a fixture
// Messages adapter. The stock listener, grants, and record writer use two
// enrolled devices and a locally scripted model. With chaos evs takes an entry
// of the session's record and its answer is lost.
func TestE2eUserGate2Transcript(t *testing.T) {
	stock := newUserVariantRun(t, "GATE-2", "recorded")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "GATE-2", nil)
	transcript := userGate2Transcript(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-claude-gateway", 2, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's two gateway devices", err, nil)
		}
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world, network)
		owner := network.Owner()
		stall := computetest.NewScriptedStall(1)
		turns := []*computetest.ScriptedTurn{}
		expected := map[string]*conformance.TranscriptModelTurn{}
		for _, session := range transcript.Sessions {
			for _, request := range session.Requests {
				if request.Model == nil {
					continue
				}
				turn := conformance.ScriptedTurnOf(request.Model)
				if request.Expect.Ping {
					turn.Stall = stall
				}
				turns = append(turns, turn)
				expected[request.Name] = request.Model
			}
		}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
		if err != nil {
			t.Fatal(err)
		}
		router, err := model.Router(nil)
		if err != nil {
			t.Fatal(err)
		}
		hosts := &gatewaySessionNetwork{Sidecar: owner.Sidecar(), router: router}
		processes := sidecartest.NewFakeProcessTable(sidecar.RealClock{})
		gatewaySettings := sidecar.DefaultGatewaySettings()
		gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 59000
		gatewaySettings.KeepaliveInterval = 50 * time.Millisecond
		gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
			StateDirectory: t.TempDir(), Settings: gatewaySettings, Processes: processes,
		})
		defer gateway.Close()
		gateway.SetHosts(hosts)
		mcpSettings := mcp.NewMcpServerSettings(owner.Settings, sidecar.Version)
		mcpSettings.Processes = processes
		gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
		fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{
			Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts}),
		})
		defer fronts.Close()
		defer stall.Release()
		grant, token := mintUserGate2Session(ctx, t, gateway, processes)
		port := strconv.Itoa(gateway.Status().Port)
		address := net.JoinHostPort("127.0.0.1", port)
		transport := &http.Transport{DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address {
				return nil, errors.New("the replay is confined to the loopback gateway")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		baseUrl := "http://" + address
		var textFlushed, pingFlushed atomic.Bool
		if fronts.MountMessagesConformanceFixture(func(frame []byte) {
			if bytes.HasPrefix(frame, []byte("event: content_block_delta\n")) {
				textFlushed.Store(true)
			}
			if textFlushed.Load() && bytes.HasPrefix(frame, []byte("event: ping\n")) {
				select {
				case <-stall.Reached():
					pingFlushed.Store(true)
					stall.Release()
				default:
				}
			}
		}) {
			t.Log("the replay uses the test Messages adapter and token-count estimate")
		}

		disturbed := stock.Disturb(t, world, 0, 1, userLostPush(1, vaultId))
		replayCtx, cancelReplay := context.WithTimeout(ctx, 30*time.Second)
		defer cancelReplay()
		report, err := conformance.Run(replayCtx, transcript, &conformance.Target{
			BaseUrl: baseUrl, Client: client,
			Token: func(context.Context, *conformance.TranscriptSession) (string, error) { return token.Token, nil },
		})
		if err != nil {
			t.Fatalf("replay the pinned Claude Messages fixture: %v", err)
		}
		if !report.Passed() || len(report.Requests) != 3 || !pingFlushed.Load() {
			t.Fatalf("the Claude replay did not complete both turns and count_tokens with a flushed keepalive: %v", report.Failures())
		}

		calls := model.Calls()
		if len(calls) != len(expected) || len(calls) != 2 || model.Remaining() != 0 {
			t.Fatal("the renderer did not dispatch exactly its two modeled turns")
		}
		var runId sidecar.Id
		for _, call := range calls {
			request := call.Request
			if call.Err != nil || request == nil || request.RunId == nil || request.AgentId == nil || *request.AgentId != grant.AgentId ||
				request.Binding == nil || request.Binding.Handle == "" || request.Binding.GrantId != grant.GrantId ||
				request.Model != computetest.ScriptedModelDefaultName || request.MaxOutput != 1024 ||
				len(request.Tools) != 1 || request.Tools[0] == nil || request.Tools[0].Name != "FixtureRead" {
				t.Fatal("a Claude turn lost its grant, agent, model, output limit or local tool")
			}
			if runId != (sidecar.Id{}) && runId != *request.RunId {
				t.Fatal("one Claude session split its modeled turns between runs")
			}
			runId = *request.RunId
			encoded, err := json.Marshal(request)
			if err != nil || bytes.Contains(encoded, []byte("fixture-attribution")) {
				t.Fatal("the gateway did not provide a readable model request without the attribution block")
			}
			if !slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool {
				return message.Role == sidecar.InferRoleSystem && message.Text() == "Use the fixture tool to read the result."
			}) {
				t.Fatal("the gateway dropped the ordinary system prompt")
			}
		}
		if !slices.ContainsFunc(calls[1].Request.Messages, func(message *sidecar.InferMessage) bool {
			return message != nil && message.Role == sidecar.InferRoleTool && message.ToolCallId == "toolu_fixture_read" &&
				strings.Contains(message.Text(), "synthetic observation")
		}) {
			t.Fatal("the next model turn did not receive the previous tool result")
		}
		if runId == (sidecar.Id{}) {
			t.Fatal("the recorded Claude turns have no bound run")
		}
		runs, err := owner.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		run, err := runs.Get(runId)
		if err != nil || run == nil || run.Harness != sidecartest.FakeHarnessClaudeCode ||
			!slices.Contains(run.SessionIds, transcript.Sessions[0].Id) {
			t.Fatal("the grant's run did not retain the modeled Claude session")
		}
		checkUserGate2Records(ctx, t, vaultId, writer, reader, owner.Sidecar().Identity().SidecarId, runId, grant.AgentId, expected, report)
		disturbed()
		stock.Complete()
		t.Log("Claude's pinned recorded wire reached the loopback gateway through the test Messages front. Dana's second device verified both signed local model records.")
		closing.leaveOut("both turns ran on the model scripted on the laptop, and no broker or balance stands in this world", sidecartest.CaseCheckMoney)
		closing.plantPayWords("Use the fixture tool to read the result.", "synthetic observation")
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(), files: []*caseRepoFile{closing.tierNote(ctx, t, network)},
			deviceNames: payDeviceNames(network.T3Network),
			statements:  []string{"sidecar_admit by laptop", "repo_create(vault) by laptop", "repo_create by laptop", "repo_grant by laptop"},
		})
		closing.finish(ctx, t)
	})
}

// Loads the reviewed successful two-turn session and its count_tokens call.
func userGate2Transcript(t *testing.T) *conformance.Transcript {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar's pinned Claude wire: %v", err)
	}
	path := filepath.Join(strings.TrimSpace(string(directory)), "sidecartest", "conformance", "testdata")
	transcripts, err := conformance.LoadTranscripts(path, conformance.HarnessClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	transcript := conformance.TranscriptOfRole(transcripts, conformance.TranscriptRoleCurrent)
	if transcript == nil || transcript.Manifest.Version != "2.1.330" {
		t.Fatal("the pinned 2.1.330 Claude wire fixture did not load")
	}
	for _, session := range transcript.Sessions {
		if session.File != "01-read-and-count.json" {
			continue
		}
		names := []string{"read-fixture", "summarize-fixture", "count-tokens"}
		if len(session.Requests) != len(names) {
			t.Fatal("the pinned Claude session has a different request count")
		}
		for i, request := range session.Requests {
			if request.Name != names[i] || request.Expect.Status != http.StatusOK || request.Model != nil && request.Model.FailCode != "" {
				t.Fatal("the pinned Claude session has a different successful wire sequence")
			}
		}
		replay := *transcript
		replay.Sessions = []*conformance.TranscriptSession{session}
		return &replay
	}
	t.Fatal("the pinned Claude tool and token-count session is missing")
	return nil
}

// Mints the gateway's actual grant and session token for a local fixture tree.
func mintUserGate2Session(ctx context.Context, t testing.TB, gateway *sidecar.GatewayServer, processes *sidecartest.FakeProcessTable) (*sidecar.GatewayGrant, *sidecar.GatewayTokenReply) {
	t.Helper()
	const agent = "claude-rehearsal"
	const harness = sidecartest.FakeHarnessClaudeCode
	hello := &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl}
	reply, err := gateway.MakeGrant(ctx, hello, &sidecar.GatewayGrantsParams{Harness: harness, Agent: agent})
	if err != nil || reply == nil || len(reply.Grants) != 1 || reply.Grants[0].Grant == nil || !gateway.Status().Serving {
		t.Fatalf("the stock Claude grant did not activate its private listener: %v", err)
	}
	grant := reply.Grants[0].Grant
	process := processes.Spawn(1, "claude")
	command := processes.Spawn(process.Identity.Pid, "ur")
	hello.PeerPid = int64(command.Identity.Pid)
	token, err := gateway.MintToken(ctx, hello, &sidecar.GatewayTokenParams{Harness: harness, Agent: agent})
	if err != nil || token == nil || !token.Bound || token.GrantId != grant.GrantId || grant.AgentId == (sidecar.Id{}) {
		t.Fatalf("the stock grant did not mint a token bound to the fixture Claude process and agent: %v", err)
	}
	return grant, token
}

// Verifies that the enrolled reader obtained two signed calls and exact usage.
func checkUserGate2Records(ctx context.Context, t testing.TB, vaultId sidecar.Id, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	writerId, runId, agentId sidecar.Id, expected map[string]*conformance.TranscriptModelTurn, report *conformance.Report) {
	t.Helper()
	byRequestId := map[string]*conformance.TranscriptModelTurn{}
	for _, request := range report.Requests {
		if turn := expected[request.Name]; turn != nil {
			if request.ResponseId == "" || byRequestId[request.ResponseId] != nil {
				t.Fatal("the recorded turns did not receive distinct response IDs")
			}
			byRequestId[request.ResponseId] = turn
		}
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush Dana's Claude gateway record to EVS: %v", err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync Dana's Claude record on the second device: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("verify the Claude record bodies on the second device: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) != len(byRequestId) || len(entries) != 2 {
		t.Fatalf("Dana's second device saw %d model calls, want two", len(entries))
	}
	for _, entry := range entries {
		body := &protocol.ModelCallBody{}
		if entry.Header == nil || entry.BodyInvalid || len(entry.SignedBytes) == 0 || entry.PushTimeMillis <= 0 || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatal("the second device did not open a gateway ModelCall record")
		}
		turn := byRequestId[body.GetRequestId()]
		header := entry.Header.Header
		if turn == nil || turn.Usage == nil || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) ||
			!bytes.Equal(header.GetRunId(), runId.Bytes()) || !bytes.Equal(header.GetAgentId(), agentId.Bytes()) ||
			body.GetModel() != computetest.ScriptedModelDefaultName || body.GetRoute() != "local" || body.GetReportedMicroUsd() != 0 ||
			body.GetInputTokens() != turn.Usage.InputTokens || body.GetOutputTokens() != turn.Usage.OutputTokens {
			t.Fatal("the signed records did not match the two response IDs, one agent run and the exact local usage")
		}
		delete(byRequestId, body.GetRequestId())
	}
}

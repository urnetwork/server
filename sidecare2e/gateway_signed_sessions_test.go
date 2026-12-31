//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// Two bound sessions with fixture process identities use the shipped gateway
// and run binder over loopback. An enrolled peer opens the real recorder's EVS entries.
// The local model is scripted. This is not a paid, native-harness or daemon run.
func TestE2eGatewaySignedSessionsAcrossRestart(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-gateway-kept", 2, nil)
		if err != nil {
			world.FailProgress(t, "enroll the gateway writer and reader", err, nil)
		}
		vaultID, writer, reader := gatewaySessionRecords(t, ctx, world, network)
		owner := network.Owner()
		const prompt = "Read the label on the fixture trail map."
		const modelName = computetest.ScriptedModelDefaultName
		const outputTokens = 7
		const operation = "read-private-trail-map"
		sessions := []gate3SignedSession{
			{id: "map-first", prefix: "First map: ", suffix: "orange trail.", inputTokens: 31},
			{id: "map-second", prefix: "Second map: ", suffix: "purple trail.", inputTokens: 43},
		}
		turns := make([]*computetest.ScriptedTurn, len(sessions))
		for i := range sessions {
			s := &sessions[i]
			s.stall = computetest.NewScriptedStall(1)
			turns[i] = &computetest.ScriptedTurn{
				Match: &computetest.ScriptedMatch{Model: modelName, UserText: prompt},
				Text:  []string{s.prefix, s.suffix},
				Usage: &sidecar.InferUsage{InputTokens: s.inputTokens, OutputTokens: outputTokens},
				Stall: s.stall,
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
		gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 58999
		gatewaySettings.PlannedRestartWait = 30 * time.Second
		stateDirectory := t.TempDir()
		newGateway := func() (*sidecar.GatewayServer, *sidecar.GatewayFronts) {
			server := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
				StateDirectory: stateDirectory, Settings: gatewaySettings, Processes: processes,
			})
			server.SetHosts(hosts)
			mcpSettings := mcp.NewMcpServerSettings(owner.Settings, sidecar.Version)
			mcpSettings.Processes = processes
			server.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
			fronts := server.MountFronts(&sidecar.GatewayFrontsArgs{
				Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts}),
			})
			return server, fronts
		}
		gateway, fronts := newGateway()
		var closeOnce sync.Once
		closeGateway := func() { closeOnce.Do(gateway.Close) }
		defer closeGateway()
		defer func() {
			for i := range sessions {
				sessions[i].stall.Release()
			}
		}()

		const harness, agent = "codex", "fixture-maps"
		grantReply, err := gateway.MakeGrant(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl},
			&sidecar.GatewayGrantsParams{Harness: harness, Agent: agent})
		status := gateway.Status()
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(status.Port))
		if err != nil || grantReply == nil || len(grantReply.Grants) != 1 || grantReply.Grants[0].Grant == nil ||
			status.Port < gatewaySettings.PortFirst || gatewaySettings.PortLast < status.Port || !gate3ServesLoopback(status, address) {
			t.Fatalf("make an ordinary grant on the private gateway: %v", err)
		}
		grant := grantReply.Grants[0].Grant
		for i := range sessions {
			s := &sessions[i]
			process := processes.Spawn(1, "codex")
			command := processes.Spawn(process.Identity.Pid, "ur")
			token, err := gateway.MintToken(ctx,
				&sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, PeerPid: int64(command.Identity.Pid)},
				&sidecar.GatewayTokenParams{Harness: harness, Agent: agent})
			if err != nil || token == nil || !token.Bound || token.GrantId != grant.GrantId {
				t.Fatalf("mint a bound credential for session %d: %v", i, err)
			}
			s.token, s.handle = token.Token, (&sidecar.GatewayRunHandle{Process: process.Identity}).Key()
		}
		if sessions[0].handle == sessions[1].handle || sessions[0].token == sessions[1].token {
			t.Fatal("the two authorized sessions must have distinct credentials and process handles")
		}

		requestCtx, stopRequests := context.WithTimeout(ctx, 20*time.Second)
		defer stopRequests()
		transport := &http.Transport{DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address {
				return nil, errors.New("the fixture only dials the private gateway")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		body := fmt.Sprintf(`{"model":%q,"store":false,"stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, modelName, prompt)
		post := func(ctx context.Context, s *gate3SignedSession) *http.Request {
			t.Helper()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/v1/responses", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Authorization", "Bearer "+s.token)
			req.Header.Set("Session-Id", s.id)
			req.Header.Set("Idempotency-Key", operation)
			return req
		}
		first, second := &sessions[0], &sessions[1]
		firstCtx, disconnect := context.WithCancel(requestCtx)
		defer disconnect()
		original := openGate3SignedPrefix(t, client, post(firstCtx, first))
		peer := openGate3SignedPrefix(t, client, post(requestCtx, second))
		for _, s := range sessions {
			select {
			case <-s.stall.Reached():
			case <-requestCtx.Done():
				t.Fatalf("both calls did not overlap: %v", requestCtx.Err())
			}
		}
		if original.id == peer.id || original.delta != first.prefix || peer.delta != second.prefix {
			t.Fatal("the overlapping calls did not have separate response identities and prefixes")
		}
		first.responseId, second.responseId = original.id, peer.id
		disconnect()
		original.body.Close()
		rejoined := openGate3SignedPrefix(t, client, post(requestCtx, first))
		if rejoined.id != original.id || rejoined.delta != original.delta {
			t.Fatal("the disconnected session did not rejoin its own held response")
		}

		closed := make(chan struct{})
		go func() {
			defer close(closed)
			closeGateway()
		}()
		awaitGate3Drain(t, requestCtx, fronts, closed)
		for _, pending := range []struct {
			session *gate3SignedSession
			prefix  *gate3SignedPrefix
		}{{second, peer}, {first, rejoined}} {
			pending.session.stall.Release()
			gotText, gotID, err := readGatewayConcurrentTurnBody(pending.prefix.stream)
			pending.prefix.body.Close()
			checkGate3SignedAnswer(t, pending.session, gotText, gotID, err)
		}
		select {
		case <-closed:
		case <-requestCtx.Done():
			t.Fatalf("the planned gateway stop did not finish: %v", requestCtx.Err())
		}
		transport.CloseIdleConnections()

		restarted, _ := newGateway()
		defer restarted.Close()
		if restored := restarted.Start(); restored.Port != status.Port || !gate3ServesLoopback(restored, address) {
			t.Fatal("the restarted gateway did not restore its planned loopback port")
		}
		for i := range sessions {
			s := &sessions[i]
			gotText, gotID, err := readGatewayConcurrentTurn(client, post(requestCtx, s))
			checkGate3SignedAnswer(t, s, gotText, gotID, err)
		}

		calls := model.Calls()
		if len(calls) != len(sessions) || model.Remaining() != 0 {
			t.Fatalf("the local engine received %d calls, want exactly two", len(calls))
		}
		for _, call := range calls {
			if call.Err != nil || call.Turn < 0 || call.Turn >= len(sessions) || call.Request == nil ||
				call.Request.RunId == nil || call.Request.Binding == nil ||
				call.Request.AgentId == nil || *call.Request.AgentId != grant.AgentId {
				t.Fatal("the local model did not receive one successfully bound call per session")
			}
			s := &sessions[call.Turn]
			if call.Request.Binding.Handle != s.handle || call.Request.Binding.GrantId != grant.GrantId ||
				s.runID != (sidecar.Id{}) || *call.Request.RunId == (sidecar.Id{}) {
				t.Fatal("a model call was assigned to the wrong session or was duplicated")
			}
			s.runID = *call.Request.RunId
		}
		if first.runID == second.runID {
			t.Fatal("the two authorized sessions did not retain distinct runs")
		}
		checkGate3SignedRuns(t, ctx, owner.Sidecar(), harness, sessions)
		for _, s := range sessions {
			if model.Saw([]byte(s.token)) || model.Saw([]byte(s.id)) {
				t.Fatal("the local engine received a fixture credential or session header as model content")
			}
		}
		if model.Saw([]byte(operation)) {
			t.Fatal("the local engine received the idempotency header as model content")
		}
		checkGate3SignedHistory(t, ctx, vaultID, writer, reader, owner.Sidecar().Identity().SidecarId,
			grant.AgentId, sessions, prompt, operation, outputTokens)
		t.Log("Two identical overlapping operations kept their own signed histories and replayed from their own responses after the planned gateway restart.")
	})
}

type gate3SignedSession struct {
	id, token, handle, prefix, suffix, responseId string
	inputTokens                                   uint64
	stall                                         *computetest.ScriptedStall
	runID                                         sidecar.Id
}

func gate3ServesLoopback(status sidecar.GatewayServerStatus, address string) bool {
	return slices.ContainsFunc(status.Addresses, func(at sidecar.GatewayAddressStatus) bool {
		return at.Address == address && at.Serving
	})
}

type gate3SignedPrefix struct {
	id, delta string
	body      io.ReadCloser
	stream    io.Reader
}

func openGate3SignedPrefix(t testing.TB, client *http.Client, request *http.Request) *gate3SignedPrefix {
	t.Helper()
	res, err := client.Do(request)
	if err != nil {
		t.Fatalf("open the bound fixture stream: %v", err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the bound fixture stream returned HTTP %d", res.StatusCode)
	}
	reader := bufio.NewReader(res.Body)
	var prefix bytes.Buffer
	var responseId string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read the bound fixture stream prefix: %v", err)
		}
		prefix.WriteString(line)
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type, Delta string
			Response    struct{ Id string }
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("decode a fixture stream event: %v", err)
		}
		switch event.Type {
		case "response.created":
			if responseId != "" || event.Response.Id == "" {
				t.Fatal("the bound fixture stream did not create exactly one response ID")
			}
			responseId = event.Response.Id
		case "response.output_text.delta":
			if responseId == "" || event.Delta == "" {
				t.Fatal("the bound fixture stream did not start with a response ID and a delta")
			}
			return &gate3SignedPrefix{id: responseId, delta: event.Delta, body: res.Body,
				stream: io.MultiReader(bytes.NewReader(prefix.Bytes()), reader)}
		case "response.completed", "response.failed":
			t.Fatalf("the bound fixture stream reached %s before its first delta", event.Type)
		}
	}
}

func awaitGate3Drain(t testing.TB, ctx context.Context, fronts *sidecar.GatewayFronts, closed <-chan struct{}) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if status := fronts.Status(); status.Draining {
			if status.Running != 2 {
				t.Fatalf("the planned restart saw %d running calls, want both", status.Running)
			}
			return
		}
		select {
		case <-tick.C:
		case <-closed:
			t.Fatal("the planned restart stopped before its in-flight calls finished")
		case <-ctx.Done():
			t.Fatalf("the gateway did not begin draining: %v", ctx.Err())
		}
	}
}

func checkGate3SignedAnswer(t testing.TB, s *gate3SignedSession, text, responseId string, err error) {
	t.Helper()
	if err != nil || responseId != s.responseId || text != s.prefix+s.suffix {
		t.Fatalf("session %s did not receive its original completed response: %v", s.id, err)
	}
}

func checkGate3SignedRuns(t testing.TB, ctx context.Context, owner *sidecar.Sidecar, harness string, sessions []gate3SignedSession) {
	t.Helper()
	runs, err := owner.Runs()
	if err != nil {
		t.Fatal(err)
	}
	files, err := runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		matches := 0
		for _, run := range files {
			for _, sessionID := range run.SessionIds {
				if sessionID != s.id || run.Harness != harness {
					continue
				}
				if process := (sidecar.ProcessIdentity{Pid: run.ProcessId, StartMillis: run.ProcessStartMillis}); run.RunId != s.runID ||
					process.String() != s.handle || len(run.SessionIds) != 1 {
					t.Fatal("a retry rebound or duplicated one of the original harness runs")
				}
				matches++
			}
		}
		if matches != 1 {
			t.Fatal("the run store did not retain one run for each original session")
		}
	}
}

func checkGate3SignedHistory(t testing.TB, ctx context.Context, vaultID sidecar.Id, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	writerID, agentID sidecar.Id, sessions []gate3SignedSession, prompt, operation string, outputTokens uint64) {
	t.Helper()
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatalf("flush the gateway histories to EVS: %v", err)
	}
	if err := reader.Sync(ctx, vaultID); err != nil {
		t.Fatalf("verify the gateway histories on an enrolled peer: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultID, nil); err != nil {
		t.Fatalf("read the signed gateway history bodies on the peer: %v", err)
	}
	valid := func(entry *sidecar.RecordReadEntry) bool {
		contains := func(value string) bool {
			return bytes.Contains(entry.Body, []byte(value)) || bytes.Contains(entry.SignedBytes, []byte(value))
		}
		for _, s := range sessions {
			if contains(s.token) || contains(s.id) {
				t.Fatal("the signed history contains a fixture credential or session header")
			}
		}
		if contains(operation) {
			t.Fatal("the signed history contains an idempotency header")
		}
		return entry.Header != nil && !entry.BodyInvalid && len(entry.SignedBytes) > 0 && entry.PushTimeMillis > 0 &&
			bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerID.Bytes()) &&
			bytes.Equal(entry.Header.Header.GetAgentId(), agentID.Bytes())
	}
	published, _ := reader.EntriesOfKinds(vaultID, 0, sidecar.RecordKindModelCall)
	history, _ := reader.EntriesOfKinds(vaultID, 0, sidecar.RecordKindSessionEntry)
	if len(published) != len(sessions) || len(history) != 2*len(sessions) {
		t.Fatalf("the peer saw %d model calls and %d history nodes, want two and four", len(published), len(history))
	}
	byResponse := make(map[string]*gate3SignedSession, len(sessions))
	for i := range sessions {
		byResponse[sessions[i].responseId] = &sessions[i]
	}
	type recordNode struct {
		*protocol.SessionEntryBody
		run []byte
	}
	nodes := make(map[string]recordNode, len(history))
	for _, entry := range history {
		body := &protocol.SessionEntryBody{}
		if !valid(entry) || proto.Unmarshal(entry.Body, body) != nil || len(body.GetNodeId()) != len(sidecar.Id{}) ||
			len(body.GetParentRunId()) != 0 {
			t.Fatal("the peer did not verify an isolated signed history node")
		}
		key := string(body.GetNodeId())
		if _, duplicate := nodes[key]; duplicate {
			t.Fatal("the two histories shared a node")
		}
		nodes[key] = recordNode{body, entry.Header.Header.GetRunId()}
	}
	var digest []byte
	for _, entry := range published {
		call := &protocol.ModelCallBody{}
		if !valid(entry) || proto.Unmarshal(entry.Body, call) != nil {
			t.Fatal("the peer did not verify a signed model call")
		}
		s := byResponse[call.GetRequestId()]
		c := call.GetContext()
		if s == nil || !bytes.Equal(entry.Header.Header.GetRunId(), s.runID.Bytes()) ||
			call.GetModel() != computetest.ScriptedModelDefaultName || call.GetRoute() != "local" || call.GetReportedMicroUsd() != 0 ||
			call.GetInputTokens() != s.inputTokens || call.GetOutputTokens() != outputTokens || !c.GetExact() ||
			c.GetRenderer() != sidecar.GatewayRendererResponses || len(c.GetRequestSha256()) != sha256.Size || len(c.GetOutputNodeIds()) != 1 {
			t.Fatal("a signed model call did not match one response and its exact local usage")
		}
		if digest == nil {
			digest = c.GetRequestSha256()
		} else if !bytes.Equal(digest, c.GetRequestSha256()) {
			t.Fatal("the signed histories did not describe the same request")
		}
		inputKey, outputKey := string(c.GetInputNodeId()), string(c.GetOutputNodeIds()[0])
		input, output := nodes[inputKey], nodes[outputKey]
		if input.SessionEntryBody == nil || output.SessionEntryBody == nil || inputKey == outputKey ||
			!bytes.Equal(input.run, s.runID.Bytes()) || !bytes.Equal(output.run, s.runID.Bytes()) ||
			len(input.GetParentNodeId()) != 0 || !bytes.Equal(output.GetParentNodeId(), input.GetNodeId()) {
			t.Fatal("the signed model call did not link to its own input and output nodes")
		}
		checkGatewayHistoryMessage(t, input.GetItem(), "user", prompt)
		checkGatewayHistoryMessage(t, output.GetItem(), "assistant", s.prefix+s.suffix)
		delete(byResponse, call.GetRequestId())
		delete(nodes, inputKey)
		delete(nodes, outputKey)
	}
}

// Sends one Responses request and reads its answer: the text and the response's Id.
func readGatewayConcurrentTurn(client *http.Client, request *http.Request) (string, string, error) {
	response, err := client.Do(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Responses returned HTTP %d", response.StatusCode)
	}
	return readGatewayConcurrentTurnBody(response.Body)
}

// Reads the stream to its end, and holds the text of its deltas to that of the finished response.
func readGatewayConcurrentTurnBody(body io.Reader) (string, string, error) {
	var answer strings.Builder
	var responseId, completedText string
	lines := bufio.NewScanner(body)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Id     string `json:"id"`
				Output []struct {
					Type    string `json:"type"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return "", "", fmt.Errorf("decode a local Responses frame: %w", err)
		}
		switch event.Type {
		case "response.output_text.delta":
			answer.WriteString(event.Delta)
		case "response.completed":
			if responseId != "" || len(event.Response.Output) != 1 ||
				event.Response.Output[0].Type != "message" || len(event.Response.Output[0].Content) != 1 ||
				event.Response.Output[0].Content[0].Type != "output_text" {
				return "", "", fmt.Errorf("the local Responses stream did not produce one completed text item")
			}
			responseId = event.Response.Id
			completedText = event.Response.Output[0].Content[0].Text
		}
	}
	if err := lines.Err(); err != nil {
		return "", "", err
	}
	if responseId == "" || completedText != answer.String() {
		return "", "", fmt.Errorf("the local Responses stream did not complete")
	}
	return answer.String(), responseId, nil
}

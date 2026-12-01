//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func TestE2eGatewayConcurrentSessions(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "gateway", 2, nil)
		if err != nil {
			world.FailProgress(t, "the gateway's enrolled devices", err, nil)
		}
		owner := network.Owner()
		clock := sidecartest.NewFakeClock(time.Now().Truncate(time.Millisecond))
		deviceSettings := *owner.Settings
		deviceSettings.Clock = clock
		owner.Settings = &deviceSettings
		if err := owner.Restart(ctx); err != nil {
			world.FailProgress(t, "restart the gateway's host device", err, nil)
		}
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world, network)
		running := owner.Sidecar()
		journal, err := running.SessionGatewayRecorder()
		if err != nil {
			t.Fatal(err)
		}
		recorder := &gatewaySessionRecorder{journal: journal}

		const responsesPrompt = "Check the response fixture"
		const chatPrompt = "Check the chat fixture"
		const responsesText = "The response fixture passed."
		const chatText = "The chat fixture passed."
		responsesStall, chatStall := computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			{Match: &computetest.ScriptedMatch{UserText: responsesPrompt}, Text: []string{responsesText}, Stall: responsesStall},
			{Match: &computetest.ScriptedMatch{UserText: chatPrompt}, Text: []string{chatText}, Stall: chatStall},
		}})
		if err != nil {
			t.Fatal(err)
		}
		router, err := newScriptedInferRouter(ctx, model)
		if err != nil {
			t.Fatal(err)
		}
		hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
		processes := sidecartest.NewFakeProcessTable(clock)
		mcpSettings := mcp.NewMcpServerSettings(owner.Settings, sidecar.Version)
		mcpSettings.Processes = processes
		binder := mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder()
		gatewaySettings := sidecar.DefaultGatewaySettings()
		gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 59000
		gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
			StateDirectory: t.TempDir(), Settings: gatewaySettings, Clock: clock, Processes: processes,
		})
		defer gateway.Close()
		defer responsesStall.Release()
		defer chatStall.Release()
		gateway.SetHosts(hosts)
		gateway.SetRunBinder(binder)
		fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{})
		// Cancel front work ahead of the server's drain if a failed assertion leaves a stream in flight.
		defer fronts.Close()
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}

		responsesGrant, responsesToken := mintGatewaySession(t, ctx, gateway, processes, "responses-agent")
		baseUrl := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port))
		responses := &gatewaySessionRequest{
			url: baseUrl + "/v1/responses", token: responsesToken.Token, session: "responses-session", key: "responses-turn",
			body: fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"store":false,"stream":true}`, computetest.ScriptedModelDefaultName, responsesPrompt),
		}
		// Before this fixture installs its recorder, the gateway refuses model work.
		checkGatewayRefusal(t, responses.send(ctx, client, nil), http.StatusServiceUnavailable, sidecar.GatewayErrorCodeRecordUnavailable)
		if len(model.Calls()) != 0 {
			t.Fatal("the gateway sent a call before it had a recorder")
		}
		fronts.SetRecorder(recorder)
		first := startGatewayStream(ctx, client, responses)
		first.await(t, ctx, responsesStall.Reached())

		// Issue an independent grant while the first response is in flight, then run Chat Completions alongside it.
		chatGrant, chatToken := mintGatewaySession(t, ctx, gateway, processes, "chat-agent")
		chat := &gatewaySessionRequest{
			url: baseUrl + "/v1/chat/completions", token: chatToken.Token, session: "chat-session", key: "chat-turn",
			body: fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true}`, computetest.ScriptedModelDefaultName, chatPrompt),
		}
		second := startGatewayStream(ctx, client, chat)
		second.await(t, ctx, chatStall.Reached())
		retry := startGatewayStream(ctx, client, chat)
		retry.await(t, ctx, nil)
		if _, err := gateway.RevokeGrant(ctx, responsesGrant); err != nil {
			t.Fatal(err)
		}
		checkGatewayRefusal(t, responses.send(ctx, client, nil), http.StatusUnauthorized, "invalid_api_key")
		responsesStall.Release()
		chatStall.Release()
		responseReply := first.finish(t, ctx)
		chatReply := second.finish(t, ctx)
		chatRetry := retry.finish(t, ctx)
		if responseReply.status != http.StatusOK || !bytes.Contains(responseReply.body, []byte("response.completed")) || !bytes.Contains(responseReply.body, []byte(responsesText)) || bytes.Contains(responseReply.body, []byte(chatText)) {
			t.Fatalf("Responses stream did not complete with its own model output: HTTP %d", responseReply.status)
		}
		if chatReply.status != http.StatusOK || !bytes.Contains(chatReply.body, []byte("data: [DONE]")) || !bytes.Contains(chatReply.body, []byte(chatText)) || bytes.Contains(chatReply.body, []byte(responsesText)) {
			t.Fatalf("Chat Completions stream did not complete with its own model output: HTTP %d", chatReply.status)
		}
		if chatRetry.status != http.StatusOK || !bytes.Equal(chatReply.body, chatRetry.body) {
			t.Fatalf("retry of Chat Completions was not a byte-for-byte replay: HTTP %d", chatRetry.status)
		}
		calls := model.Calls()
		if model.Remaining() != 0 || len(calls) != 2 {
			t.Fatalf("the model ran %d calls with %d turns remaining, want two calls", len(calls), model.Remaining())
		}
		checkGatewaySessionHistory(t, ctx, world, recorder, writer, reader, vaultId, calls, map[sidecar.Id]gatewaySessionContent{
			responsesGrant: {renderer: sidecar.GatewayRendererResponses, prompt: responsesPrompt, answer: responsesText},
			chatGrant:      {renderer: sidecar.GatewayRendererChatCompletions, prompt: chatPrompt, answer: chatText},
		})

		if got := time.UnixMilli(chatToken.ExpiresMillis).Sub(clock.Now()); got != time.Hour {
			t.Fatalf("the token lifetime is %s, want one hour", got)
		}
		store, err := running.GatewayGrants()
		if err != nil {
			t.Fatal(err)
		}
		tokenHash := sidecar.GatewayTokenSha256(chatToken.Token)
		clock.Advance(time.Hour - time.Millisecond)
		if grant, _, err := store.Authenticate(tokenHash); err != nil || grant.GrantId != chatGrant {
			t.Fatalf("the grant store refused the token before its deadline: %v", err)
		}
		clock.Advance(time.Millisecond)
		checkGatewayRefusal(t, chat.send(ctx, client, nil), http.StatusUnauthorized, "invalid_api_key")
		if _, _, err := store.Authenticate(tokenHash); !errors.Is(err, sidecar.ErrGatewayTokenExpired) {
			t.Fatalf("the grant store did not report token expiry: %v", err)
		}
		if got := len(model.Calls()); got != 2 {
			t.Fatalf("a revoked or expired token reached the model: %d calls", got)
		}
	})
}

type gatewaySessionNetwork struct {
	*sidecar.Sidecar
	router sidecar.InferRouter
}

func (self *gatewaySessionNetwork) InferRouter() (sidecar.InferRouter, error) {
	return self.router, nil
}

func (self *gatewaySessionNetwork) GatewayNetworks() []sidecar.GatewayHostedNetwork {
	return []sidecar.GatewayHostedNetwork{{NetworkId: self.Identity().NetworkId, Network: self}}
}

func (self *gatewaySessionNetwork) ResolveNetwork(_ *sidecar.DaemonHello, network string) (sidecar.Id, error) {
	networkId := self.Identity().NetworkId
	if network != "" && network != networkId.String() {
		return sidecar.Id{}, fmt.Errorf("the test gateway does not host network %q", network)
	}
	return networkId, nil
}

func mintGatewaySession(t testing.TB, ctx context.Context, gateway *sidecar.GatewayServer, processes *sidecartest.FakeProcessTable, agent string) (sidecar.Id, *sidecar.GatewayTokenReply) {
	t.Helper()
	control := &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl}
	reply, err := gateway.MakeGrant(ctx, control, &sidecar.GatewayGrantsParams{Harness: "codex", Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Grants) != 1 || !gateway.Status().Serving || gateway.Status().Port <= 50000 {
		t.Fatalf("the grant did not activate the private gateway: %+v", gateway.Status())
	}
	process := processes.Spawn(1, "codex")
	command := processes.Spawn(process.Identity.Pid, "ur")
	control.PeerPid = int64(command.Identity.Pid)
	token, err := gateway.MintToken(ctx, control, &sidecar.GatewayTokenParams{Harness: "codex", Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	grantId := reply.Grants[0].Grant.GrantId
	if !token.Bound || token.GrantId != grantId {
		t.Fatal("the minted token did not bind to its grant and harness process")
	}
	return grantId, token
}

type gatewaySessionRequest struct {
	url, token, session, key, body string
}

type gatewaySessionReply struct {
	status int
	body   []byte
	err    error
}

func (self *gatewaySessionRequest) send(ctx context.Context, client *http.Client, started chan<- struct{}) gatewaySessionReply {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.url, strings.NewReader(self.body))
	if err != nil {
		return gatewaySessionReply{err: err}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+self.token)
	request.Header.Set("Session-Id", self.session)
	request.Header.Set("Idempotency-Key", self.key)
	response, err := client.Do(request)
	if err != nil {
		return gatewaySessionReply{err: err}
	}
	defer response.Body.Close()
	if started != nil && response.StatusCode == http.StatusOK {
		close(started)
	}
	body, err := io.ReadAll(response.Body)
	return gatewaySessionReply{status: response.StatusCode, body: body, err: err}
}

type gatewaySessionStream struct {
	started chan struct{}
	done    chan gatewaySessionReply
}

func startGatewayStream(ctx context.Context, client *http.Client, request *gatewaySessionRequest) *gatewaySessionStream {
	stream := &gatewaySessionStream{started: make(chan struct{}), done: make(chan gatewaySessionReply, 1)}
	go func() { stream.done <- request.send(ctx, client, stream.started) }()
	return stream
}

func (self *gatewaySessionStream) await(t testing.TB, ctx context.Context, stalled <-chan struct{}) {
	t.Helper()
	for started := (<-chan struct{})(self.started); started != nil || stalled != nil; {
		select {
		case <-started:
			started = nil
		case <-stalled:
			stalled = nil
		case reply := <-self.done:
			t.Fatalf("stream ended before reaching its barrier: HTTP %d, %s, %v", reply.status, reply.body, reply.err)
		case <-ctx.Done():
			t.Fatalf("the stream did not reach its barrier: %v", ctx.Err())
		}
	}
}

func (self *gatewaySessionStream) finish(t testing.TB, ctx context.Context) gatewaySessionReply {
	t.Helper()
	select {
	case reply := <-self.done:
		if reply.err != nil {
			t.Fatal(reply.err)
		}
		return reply
	case <-ctx.Done():
		t.Fatalf("read the completed stream: %v", ctx.Err())
		return gatewaySessionReply{}
	}
}

func checkGatewayRefusal(t testing.TB, reply gatewaySessionReply, status int, code string) {
	t.Helper()
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	if reply.err != nil || json.Unmarshal(reply.body, &body) != nil || reply.status != status || body.Error.Code != code {
		t.Fatalf("gateway returned HTTP %d with error code %q (%v), want %d %s", reply.status, body.Error.Code, reply.err, status, code)
	}
}

package mcp

// The MCP enclave's control tools, the handoff and the plain front on
// mcp.bringyour.com, on fakes: a fake orchestrator with three provider kinds,
// fake Team plans and network kinds, fake disclosures, and a stand-in
// enclave endpoint (sidecar DESIGN-MCP.md AGENT-4, AGENT-7 step 3, AGENT-13,
// AGENT-16 step 3, AGENT-26). No database, provider, payment or production
// key is touched: tokens are minted under oauth's test signer.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
)

type fakeMcpEnclaveOrchestrator struct {
	lock      sync.Mutex
	providers []string
	statuses  map[server.Id]*McpEnclaveStatus
	creates   []*McpEnclaveCreateArgs
	address   string
	resource  string
	// the state a create leaves for a network with a person
	personState string
}

func newFakeMcpEnclaveOrchestrator(providers ...string) *fakeMcpEnclaveOrchestrator {
	return &fakeMcpEnclaveOrchestrator{
		providers:   providers,
		statuses:    map[server.Id]*McpEnclaveStatus{},
		address:     "https://mcp.netx.ur.network/mcp",
		resource:    "https://mcp.netx.ur.network",
		personState: McpEnclaveStateAwaitingApproval,
	}
}

func (self *fakeMcpEnclaveOrchestrator) Status(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if status, ok := self.statuses[networkId]; ok {
		copied := *status
		return &copied, nil
	}
	return &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
}

func (self *fakeMcpEnclaveOrchestrator) Create(ctx context.Context, args *McpEnclaveCreateArgs) (*McpEnclaveStatus, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if args.Provider == McpEnclaveProviderReference {
		return nil, fmt.Errorf("the reference provider never runs a user's MCP enclave")
	}
	self.creates = append(self.creates, args)
	state := self.personState
	if args.AgentOnly {
		state = McpEnclaveStateBirthPending
	}
	status := &McpEnclaveStatus{State: state, Provider: args.Provider, Address: self.address, Resource: self.resource}
	self.statuses[args.NetworkId] = status
	copied := *status
	return &copied, nil
}

func (self *fakeMcpEnclaveOrchestrator) Stop(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	status := &McpEnclaveStatus{State: McpEnclaveStateStopping}
	self.statuses[networkId] = status
	return status, nil
}

func (self *fakeMcpEnclaveOrchestrator) Providers(ctx context.Context) []string {
	return self.providers
}

func (self *fakeMcpEnclaveOrchestrator) setRunning(networkId server.Id, provider string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.statuses[networkId] = &McpEnclaveStatus{State: McpEnclaveStateRunning, Provider: provider, Address: self.address, Resource: self.resource}
}

type fakeTeamPlans struct {
	teams map[server.Id]bool
}

func (self *fakeTeamPlans) HasLiveTeamPlan(ctx context.Context, networkId server.Id) (bool, error) {
	return self.teams[networkId], nil
}

func (self *fakeTeamPlans) TeamOffer(ctx context.Context, networkId server.Id) (*TeamOffer, error) {
	return &TeamOffer{Sku: "team_1month", PriceUsd: "test-price", X402Path: "/x402/purchase"}, nil
}

type fakeAgentNetworks struct {
	agentOnly map[server.Id]bool
}

func (self *fakeAgentNetworks) AgentOnly(ctx context.Context, networkId server.Id) (bool, error) {
	return self.agentOnly[networkId], nil
}

type fakeDisclosures struct {
	lock            sync.Mutex
	acknowledgments []*DisclosureAcknowledgment
}

func (self *fakeDisclosures) Disclosure(ctx context.Context, id string) (*Disclosure, error) {
	if id != McpEnclaveCathedralDisclosure {
		return nil, fmt.Errorf("no disclosure")
	}
	return &Disclosure{Id: id, Version: 3, Text: "Cathedral as offered: the room has no attestation of its own. URnetwork's account key and Cathedral can run commands inside and read what the enclave holds."}, nil
}

func (self *fakeDisclosures) Acknowledged(ctx context.Context, networkId server.Id, id string) (*DisclosureAcknowledgment, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	for _, acknowledgment := range self.acknowledgments {
		if acknowledgment.NetworkId == networkId && acknowledgment.DisclosureId == id {
			return acknowledgment, nil
		}
	}
	return nil, nil
}

func (self *fakeDisclosures) RecordAcknowledgment(ctx context.Context, acknowledgment *DisclosureAcknowledgment) error {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.acknowledgments = append(self.acknowledgments, acknowledgment)
	return nil
}

func (self *fakeDisclosures) count() int {
	self.lock.Lock()
	defer self.lock.Unlock()
	return len(self.acknowledgments)
}

type enclaveTestStack struct {
	url          string
	orchestrator *fakeMcpEnclaveOrchestrator
	plans        *fakeTeamPlans
	networks     *fakeAgentNetworks
	disclosures  *fakeDisclosures
	deps         *McpEnclaveDependencies
}

// The default settings for a test without Redis, where nobody disconnects an
// application.
func testStandingApplicationSettings() *McpServerSettings {
	settings := DefaultMcpServerSettings()
	settings.CheckApplicationStands = func(ctx context.Context, claims *oauth.AccessTokenClaims) error {
		return nil
	}
	return settings
}

// The endpoint on fakes, its gates open as given, under oauth's test signer,
// with the catalog listed: the enclave tools are listed only where it is.
func newEnclaveTestStack(t *testing.T, gates McpEnclaveGates, providers ...string) *enclaveTestStack {
	t.Helper()
	// the sidecar branch's oauth seams in place of main's Testing_InstallSigner (server 35ed6e905)
	t.Cleanup(oauth.Testing_SetIssuer("https://auth.mcp.example"))
	t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetMcp)))
	t.Cleanup(Testing_SetMcpCatalogListed(true))
	stack := &enclaveTestStack{
		orchestrator: newFakeMcpEnclaveOrchestrator(providers...),
		plans:        &fakeTeamPlans{teams: map[server.Id]bool{}},
		networks:     &fakeAgentNetworks{agentOnly: map[server.Id]bool{}},
		disclosures:  &fakeDisclosures{},
	}
	stack.deps = &McpEnclaveDependencies{
		Orchestrator: stack.orchestrator,
		Plans:        stack.plans,
		Networks:     stack.networks,
		Disclosures:  stack.disclosures,
		Gates:        gates,
	}
	stack.start(t)
	return stack
}

func (self *enclaveTestStack) start(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	httpServer := httptest.NewServer(router.NewRouter(ctx, routesWith(testStandingApplicationSettings(), self.deps)))
	t.Cleanup(func() {
		httpServer.Close()
		cancel()
	})
	self.url = httpServer.URL
}

// A token for a new network, with scopes, under the test signer; no database.
func mintEnclaveTestToken(t *testing.T, audience string, scopes ...string) (string, server.Id) {
	t.Helper()
	networkId := server.NewId()
	token, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
		UserId:    server.NewId(),
		NetworkId: networkId,
		ClientId:  "urn_agent_key_test",
		Audience:  audience,
		Scopes:    scopes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return token, networkId
}

func callEnclaveTool(t *testing.T, session *mcpsdk.ClientSession, name string, args map[string]any) *EnclaveResult {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	out := &EnclaveResult{}
	if err := json.Unmarshal(encoded, out); err != nil || out.Answer == "" {
		texts := []string{}
		for _, content := range result.Content {
			if text, ok := content.(*mcpsdk.TextContent); ok {
				texts = append(texts, text.Text)
			}
		}
		t.Fatalf("%s: no enclave result: %v", name, texts)
	}
	return out
}

// With the gate closed, enclave_create answers not_available_yet naming M14,
// and ur answers needs_enclave naming enclave_create and the install
// (AGENT-16 step 3, AGENT-25 step 1).
func TestEnclaveToolsAnswerWhatTheyNeed(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{})
	token, _ := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	created := callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerNotAvailableYet || created.Milestone != "M14" {
		t.Fatalf("closed gate: %+v", created)
	}
	status := callEnclaveTool(t, session, "enclave_status", nil)
	if status.Answer != EnclaveAnswerOk || status.Enclave.State != McpEnclaveStateNone {
		t.Fatalf("status: %+v", status)
	}
	ur := callEnclaveTool(t, session, "ur", map[string]any{"command": "ur evs ls"})
	if ur.Answer != EnclaveAnswerNeedsEnclave || ur.Install != UrInstallLine || !strings.Contains(ur.NextStep, "enclave_create") {
		t.Fatalf("ur here: %+v", ur)
	}
	if len(stack.orchestrator.creates) != 0 {
		t.Fatal("a closed gate asked for an enclave")
	}
}

// AGENT-4: an MCP enclave needs a Team plan, a network has at most one, and
// a network with a person waits for its device's approval.
func TestEnclaveCreateNeedsATeamPlanAndIsOnePerNetwork(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true}, McpEnclaveProviderReference, McpEnclaveProviderOwnCloud)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	created := callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerTeamRequired || created.Team == nil || created.Team.Sku != "team_1month" {
		t.Fatalf("without a Team plan: %+v", created)
	}
	if len(stack.orchestrator.creates) != 0 {
		t.Fatal("no VM may be asked for without a Team plan")
	}

	stack.plans.teams[networkId] = true
	created = callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerOk || created.Enclave.State != McpEnclaveStateAwaitingApproval || created.Enclave.Provider != McpEnclaveProviderOwnCloud {
		t.Fatalf("with a Team plan: %+v", created)
	}
	if stack.orchestrator.creates[0].AgentOnly {
		t.Fatal("a network with a person was created as agent-only")
	}
	again := callEnclaveTool(t, session, "enclave_create", nil)
	if again.Answer != EnclaveAnswerAlreadyExists {
		t.Fatalf("a second enclave: %+v", again)
	}
	if len(stack.orchestrator.creates) != 1 {
		t.Fatal("a second enclave was asked for")
	}

	stopped := callEnclaveTool(t, session, "enclave_stop", nil)
	if stopped.Answer != EnclaveAnswerOk || stopped.Enclave.State != McpEnclaveStateStopping {
		t.Fatalf("stop: %+v", stopped)
	}
}

// AGENT-26: an agent-only network's enclave goes to Cathedral as offered,
// never the reference provider, and only after the agent acknowledged
// enclave:cathedral itself, its whole text returned first (Q-AG-20,
// Q-AG-22). Every answer says that URnetwork and Cathedral can run commands
// inside, and the birth completes at the enclave, never here.
func TestAgentOnlyEnclaveOnCathedralAfterItsDisclosure(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true}, McpEnclaveProviderReference, McpEnclaveProviderCathedral)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	stack.plans.teams[networkId] = true
	stack.networks.agentOnly[networkId] = true
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	created := callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerDisclosureRequired || created.Disclosure == nil || created.Disclosure.Id != McpEnclaveCathedralDisclosure || created.Disclosure.Text == "" {
		t.Fatalf("before the disclosure: %+v", created)
	}
	if !strings.Contains(created.Message, "URnetwork and Cathedral can run commands inside") {
		t.Fatalf("the notice is missing: %q", created.Message)
	}

	read := callEnclaveTool(t, session, "disclosure_ack", map[string]any{"disclosure": McpEnclaveCathedralDisclosure})
	if read.Answer != EnclaveAnswerDisclosureRequired || read.Disclosure.Text == "" || stack.disclosures.count() != 0 {
		t.Fatalf("reading: %+v, %d recorded", read, stack.disclosures.count())
	}
	wrong := callEnclaveTool(t, session, "disclosure_ack", map[string]any{"disclosure": McpEnclaveCathedralDisclosure, "version": read.Disclosure.Version, "text_sha256": strings.Repeat("0", 64)})
	if wrong.Answer != EnclaveAnswerDisclosureRequired || stack.disclosures.count() != 0 {
		t.Fatalf("a wrong digest: %+v", wrong)
	}
	acknowledged := callEnclaveTool(t, session, "disclosure_ack", map[string]any{"disclosure": McpEnclaveCathedralDisclosure, "version": read.Disclosure.Version, "text_sha256": read.Disclosure.TextSha256})
	if acknowledged.Answer != EnclaveAnswerOk || stack.disclosures.count() != 1 {
		t.Fatalf("acknowledging: %+v", acknowledged)
	}
	if recorded := stack.disclosures.acknowledgments[0]; recorded.ClientId != "urn_agent_key_test" || recorded.NetworkId != networkId {
		t.Fatalf("recorded as %+v", recorded)
	}
	other := callEnclaveTool(t, session, "disclosure_ack", map[string]any{"disclosure": "search:parallel"})
	if other.Answer != EnclaveAnswerNeedsEnclave {
		t.Fatalf("a disclosure the enclave takes: %+v", other)
	}

	created = callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerOk || created.Enclave.Provider != McpEnclaveProviderCathedral || !created.Enclave.NoAttestation || created.Enclave.ProviderNotice != McpEnclaveCathedralNotice {
		t.Fatalf("after the disclosure: %+v", created)
	}
	if created.Enclave.State != McpEnclaveStateBirthPending || !strings.Contains(created.NextStep, "never the plain front") {
		t.Fatalf("the birth is not left to the enclave: %+v", created)
	}
	createArgs := stack.orchestrator.creates[0]
	if !createArgs.AgentOnly || createArgs.Provider != McpEnclaveProviderCathedral || len(createArgs.Acknowledgments) != 1 {
		t.Fatalf("create args %+v", createArgs)
	}
	encoded, _ := json.Marshal(created)
	if strings.Contains(string(encoded), "recovery_code") {
		t.Fatal("mcp.bringyour.com carried a recovery code")
	}
	status := callEnclaveTool(t, session, "enclave_status", nil)
	if status.Enclave.ProviderNotice != McpEnclaveCathedralNotice {
		t.Fatalf("status: %+v", status)
	}
}

// The provider choice: an attested provider first, never the reference
// provider; an agent-only network has no own cloud.
func TestMcpEnclaveProviderChoice(t *testing.T) {
	cases := []struct {
		providers []string
		agentOnly bool
		want      string
	}{
		{[]string{McpEnclaveProviderReference}, false, ""},
		{[]string{McpEnclaveProviderReference}, true, ""},
		{[]string{McpEnclaveProviderOwnCloud, McpEnclaveProviderCathedral}, true, McpEnclaveProviderCathedral},
		{[]string{McpEnclaveProviderOwnCloud, McpEnclaveProviderCathedral}, false, McpEnclaveProviderOwnCloud},
		{[]string{McpEnclaveProviderCathedral, McpEnclaveProviderAttested}, true, McpEnclaveProviderAttested},
		{[]string{McpEnclaveProviderOwnCloud}, true, ""},
	}
	for _, c := range cases {
		if got := chooseMcpEnclaveProvider(c.providers, c.agentOnly); got != c.want {
			t.Fatalf("%v agent-only %v: %q, want %q", c.providers, c.agentOnly, got, c.want)
		}
	}
}

// In a network with a person, disclosure_ack is refused: the person
// acknowledges on their device.
func TestDisclosureAckIsOnlyForAgentOnlyNetworks(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true}, McpEnclaveProviderCathedral)
	token, _ := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()
	refused := callEnclaveTool(t, session, "disclosure_ack", map[string]any{"disclosure": McpEnclaveCathedralDisclosure})
	if refused.Answer != EnclaveAnswerRefused || stack.disclosures.count() != 0 {
		t.Fatalf("%+v", refused)
	}
}

// A token without mcp:enclave can read the status but not start an enclave.
func TestEnclaveCreateNeedsItsScope(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true}, McpEnclaveProviderOwnCloud)
	token, _ := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()
	result, err := session.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "enclave_create"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].(*mcpsdk.TextContent).Text, oauth.ScopeMcpEnclave) {
		t.Fatal("enclave_create ran without its scope")
	}
}

func postEnclaveTestJson(t *testing.T, url string, token string, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

const enclaveTestInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

// AGENT-13 step 1: while the enclave runs, a request at the root is answered
// 307 to the enclave's address, naming its protected resource metadata;
// before, the endpoint answers itself.
func TestHandoffWhileTheEnclaveRuns(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true})
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)

	response := postEnclaveTestJson(t, stack.url, token, enclaveTestInitialize)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("no enclave: status %d, want the endpoint's own answer", response.StatusCode)
	}

	stack.orchestrator.setRunning(networkId, McpEnclaveProviderAttested)
	response = postEnclaveTestJson(t, stack.url, token, enclaveTestInitialize)
	defer response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status %d, want 307", response.StatusCode)
	}
	if location := response.Header.Get("Location"); location != "https://mcp.netx.ur.network/mcp" {
		t.Fatalf("location %q", location)
	}
	if link := response.Header.Get("Link"); !strings.Contains(link, "https://mcp.netx.ur.network/.well-known/oauth-protected-resource") {
		t.Fatalf("link %q", link)
	}
	handoff := &EnclaveHandoff{}
	if err := json.NewDecoder(response.Body).Decode(handoff); err != nil || handoff.Resource != "https://mcp.netx.ur.network" {
		t.Fatalf("handoff %+v, %v", handoff, err)
	}

	// another network's token is not handed off to this enclave
	otherToken, _ := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	other := postEnclaveTestJson(t, stack.url, otherToken, enclaveTestInitialize)
	other.Body.Close()
	if other.StatusCode != http.StatusOK {
		t.Fatalf("another network: status %d", other.StatusCode)
	}
}

// A stand-in enclave endpoint: it takes only tokens bound to its own
// resource and records the front's header.
type enclaveTestEndpoint struct {
	server      *httptest.Server
	lock        sync.Mutex
	relays      int
	frontHeader []string
	answer      string
}

func startEnclaveTestEndpoint(t *testing.T, resource string, answer string) *enclaveTestEndpoint {
	endpoint := &enclaveTestEndpoint{answer: answer}
	endpoint.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, err := oauth.VerifyAccessToken(token, resource); err != nil {
			http.Error(w, "wrong audience", http.StatusUnauthorized)
			return
		}
		io.ReadAll(r.Body)
		endpoint.lock.Lock()
		endpoint.relays += 1
		endpoint.frontHeader = append(endpoint.frontHeader, r.Header.Get(PlainFrontHeader))
		endpoint.lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, endpoint.answer)
	}))
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

func readEnclaveTestRpcError(t *testing.T, response *http.Response) string {
	t.Helper()
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	answer := struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{}
	if err := json.Unmarshal(body, &answer); err != nil || answer.Error == nil || answer.Error.Code != plainFrontErrorCode {
		t.Fatalf("not the front's error: %s", body)
	}
	return answer.Error.Message
}

// AGENT-13 steps 2 and 3: closed, the plain front relays nothing and answers
// the handoff's instructions; open, it relays under a token for the
// enclave's audience, marked as fronted, refuses a birth and a recovery
// code, and drops an answer carrying one (AGENT-7 step 3).
func TestPlainFrontBehindItsGate(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveGates{Enclaves: true})
	endpoint := startEnclaveTestEndpoint(t, "https://mcp.netx.ur.network", `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
	stack.orchestrator.address = endpoint.server.URL + "/mcp"
	stack.deps.FrontClient = endpoint.server.Client()
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	stack.orchestrator.setRunning(networkId, McpEnclaveProviderAttested)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	message := readEnclaveTestRpcError(t, postEnclaveTestJson(t, stack.url+PlainFrontPath, token, list))
	if !strings.Contains(message, "not open") || endpoint.relays != 0 {
		t.Fatalf("closed gate: %q, %d relays", message, endpoint.relays)
	}

	stack.deps.Gates.PlainFront = true
	response := postEnclaveTestJson(t, stack.url+PlainFrontPath, token, list)
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"tools":[]`)) {
		t.Fatalf("relay: %d %s", response.StatusCode, body)
	}
	endpoint.lock.Lock()
	if endpoint.relays != 1 || endpoint.frontHeader[0] != "plain" {
		t.Fatalf("relays %d, header %v", endpoint.relays, endpoint.frontHeader)
	}
	endpoint.lock.Unlock()

	for _, refused := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"enclave_create","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"enclave_recover","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ur","arguments":{"command":"ur recover","recovery_code":"x"}}}`,
	} {
		message := readEnclaveTestRpcError(t, postEnclaveTestJson(t, stack.url+PlainFrontPath, token, refused))
		if !strings.Contains(message, "never carries a birth or a recovery code") {
			t.Fatalf("%s: %q", refused, message)
		}
	}
	endpoint.lock.Lock()
	if endpoint.relays != 1 {
		t.Fatalf("a refused call was relayed: %d", endpoint.relays)
	}
	endpoint.lock.Unlock()

	endpoint.answer = `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"recovery_code":"never-here"}}}`
	response = postEnclaveTestJson(t, stack.url+PlainFrontPath, token, list)
	body, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if bytes.Contains(body, []byte("never-here")) {
		t.Fatal("the plain front carried a recovery code")
	}
}

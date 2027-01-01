package mcp

// The MCP enclave's control tools, the handoff and the plain front on
// mcp.bringyour.com, on fakes: a fake orchestrator with three provider kinds,
// fake Team plans and network kinds, fake disclosures, and a stand-in
// enclave endpoint (sidecar DESIGN-MCP.md AGENT-4, AGENT-7 step 3, AGENT-13,
// AGENT-16 step 3, AGENT-26). No database, provider, payment or production
// key is touched: tokens are minted under oauth's test signer.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
		address:     "https://mcp.netx.ur.example/mcp",
		resource:    "https://mcp.netx.ur.example",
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
	places       *fakeAssistantPlaces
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
func newEnclaveTestStack(t *testing.T, providers ...string) *enclaveTestStack {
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
		places:       &fakeAssistantPlaces{addresses: map[server.Id]*model.AssistantAddresses{}},
	}
	stack.deps = &McpEnclaveDependencies{
		Orchestrator: stack.orchestrator,
		Plans:        stack.plans,
		Networks:     stack.networks,
		Disclosures:  stack.disclosures,
		Places:       stack.places,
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

// In a network with a person the enclave is theirs to start and to stop:
// the tools tell what they do and ask for nothing, on every plan that can
// have one; the status is what serves at the enclave's address.
func TestEnclaveOfANetworkWithAPersonIsTheirs(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveProviderReference, McpEnclaveProviderCathedral)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	status := callEnclaveTool(t, session, "enclave_status", nil)
	if status.Answer != EnclaveAnswerOk || status.Enclave.State != McpEnclaveStateNone || !strings.Contains(status.NextStep, "ur assistants on") {
		t.Fatalf("status: %+v", status)
	}
	// on every plan their own computer serves, so no plan is asked for
	for _, team := range []bool{false, true} {
		stack.plans.teams[networkId] = team
		created := callEnclaveTool(t, session, "enclave_create", nil)
		if created.Answer != EnclaveAnswerPerson || created.Enclave != nil || created.Team != nil ||
			!strings.Contains(created.Message, "every plan") || !strings.Contains(created.NextStep, "ur assistants on") {
			t.Fatalf("with a Team plan %t: %+v", team, created)
		}
	}

	stack.places.set(networkId, &model.AssistantAddresses{Enclave: "https://mcp.netx.ur.example/mcp"})
	status = callEnclaveTool(t, session, "enclave_status", nil)
	if status.Enclave.State != McpEnclaveStateRunning || status.Enclave.Address != "https://mcp.netx.ur.example/mcp" || status.Enclave.Resource != status.Enclave.Address {
		t.Fatalf("running: %+v", status)
	}
	if again := callEnclaveTool(t, session, "enclave_create", nil); again.Answer != EnclaveAnswerAlreadyExists {
		t.Fatalf("a second enclave: %+v", again)
	}
	if stopped := callEnclaveTool(t, session, "enclave_stop", nil); stopped.Answer != EnclaveAnswerPerson {
		t.Fatalf("stop: %+v", stopped)
	}
	if len(stack.orchestrator.creates) != 0 || len(stack.orchestrator.statuses) != 0 {
		t.Fatal("a tool started or stopped a person's enclave")
	}
}

// An agent-only network's enclave needs a Team plan, and a network has at
// most one, which its agent stops.
func TestAgentOnlyEnclaveNeedsATeamPlanAndIsOnePerNetwork(t *testing.T) {
	stack := newEnclaveTestStack(t, McpEnclaveProviderReference, McpEnclaveProviderAttested)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead, oauth.ScopeMcpEnclave)
	stack.networks.agentOnly[networkId] = true
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	created := callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerTeamRequired || created.Team == nil || created.Team.Sku != "team_1month" {
		t.Fatalf("without a Team plan: %+v", created)
	}
	if len(stack.orchestrator.creates) != 0 {
		t.Fatal("no VM may be asked for without a Team plan")
	}

	// a store's client is told where the plan is added, and no way of paying
	restoreListingSafe := oauth.Testing_SetListingSafeClients("urn_agent_key_test")
	defer restoreListingSafe()
	created = callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerTeamRequired || created.Team != nil || strings.Contains(created.NextStep, "x402") || !strings.Contains(created.NextStep, "https://ur.io") {
		t.Fatalf("a store's client without a Team plan: %+v", created)
	}
	restoreListingSafe()

	stack.plans.teams[networkId] = true
	created = callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerOk || created.Enclave.State != McpEnclaveStateBirthPending || created.Enclave.Provider != McpEnclaveProviderAttested {
		t.Fatalf("with a Team plan: %+v", created)
	}
	if !stack.orchestrator.creates[0].AgentOnly {
		t.Fatal("an agent-only network was created as one with a person")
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
	stack := newEnclaveTestStack(t, McpEnclaveProviderReference, McpEnclaveProviderCathedral)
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
	if other.Answer != EnclaveAnswerRefused || stack.disclosures.count() != 1 {
		t.Fatalf("a disclosure the enclave takes: %+v", other)
	}

	created = callEnclaveTool(t, session, "enclave_create", nil)
	if created.Answer != EnclaveAnswerOk || created.Enclave.Provider != McpEnclaveProviderCathedral || !created.Enclave.NoAttestation || created.Enclave.ProviderNotice != McpEnclaveCathedralNotice {
		t.Fatalf("after the disclosure: %+v", created)
	}
	if created.Enclave.State != McpEnclaveStateBirthPending || !strings.Contains(created.NextStep, "where TLS ends in the enclave") {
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
	stack := newEnclaveTestStack(t, McpEnclaveProviderCathedral)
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
	stack := newEnclaveTestStack(t, McpEnclaveProviderOwnCloud)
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

// While a network's private tools are served elsewhere, nothing here is
// redirected or relayed (owner decision 1596): the root answers itself, and
// there is no front.
func TestNothingIsRedirectedToTheEnclave(t *testing.T) {
	stack := newEnclaveTestStack(t)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	stack.orchestrator.setRunning(networkId, McpEnclaveProviderAttested)
	stack.places.set(networkId, &model.AssistantAddresses{Enclave: "https://mcp.netx.ur.example/mcp"})
	for _, path := range []string{"", "/front"} {
		response := postEnclaveTestJson(t, stack.url+path, token, enclaveTestInitialize)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || response.Header.Get("Location") != "" || response.Header.Get("Link") != "" {
			t.Fatalf("%q answers %d to %q", path, response.StatusCode, response.Header.Get("Location"))
		}
	}
}

type fakeAssistantPlaces struct {
	lock      sync.Mutex
	addresses map[server.Id]*model.AssistantAddresses
	err       error
	users     []server.Id
}

func (self *fakeAssistantPlaces) set(networkId server.Id, addresses *model.AssistantAddresses) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.addresses[networkId] = addresses
}

func (self *fakeAssistantPlaces) AssistantAddresses(ctx context.Context, networkId server.Id, userId server.Id) (*model.AssistantAddresses, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.users = append(self.users, userId)
	if self.err != nil {
		return nil, self.err
	}
	if addresses := self.addresses[networkId]; addresses != nil {
		return addresses, nil
	}
	return &model.AssistantAddresses{}, nil
}

// A private tool's answer: its text, and its result.
func callPrivateTool(t *testing.T, session *mcpsdk.ClientSession, name string) (string, *PrivateToolResult) {
	t.Helper()
	called, err := session.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: map[string]any{"path": "secret-argument"}})
	if err != nil || !called.IsError {
		t.Fatalf("%s: %+v, %v", name, called, err)
	}
	texts := []string{}
	for _, content := range called.Content {
		texts = append(texts, content.(*mcpsdk.TextContent).Text)
	}
	if strings.Contains(strings.Join(texts, " "), "secret-argument") {
		t.Fatalf("%s echoes its arguments", name)
	}
	result := &PrivateToolResult{}
	if len(texts) == 2 {
		if err := json.Unmarshal([]byte(texts[1]), result); err != nil {
			t.Fatal(err)
		}
	}
	return texts[0], result
}

// A private tool answers with the person's own addresses, in words that an
// assistant's model reads, and without one with what the person can do. It
// asks for the addresses of the user the token names.
func TestPrivateToolsAnswerWithThePersonsAddress(t *testing.T) {
	stack := newEnclaveTestStack(t)
	token, networkId := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()

	for _, name := range []string{"evs_read", "mail_send", "harness_run", "compute_balance", "ur"} {
		text, result := callPrivateTool(t, session, name)
		if result.Answer != PrivateToolAnswerOwnAddress || result.Tool != name || len(result.Addresses) != 0 || result.Install != UrInstallLine {
			t.Errorf("%s answers %+v", name, result)
		}
		if !strings.HasPrefix(text, name+" ") || !strings.Contains(text, "ur assistants on") {
			t.Errorf("%s says %q", name, text)
		}
	}
	computer, enclave := "https://assistant-abcdefgh23456723.netx.ur.example/mcp", "https://mcp.netx.ur.example/mcp"
	stack.places.set(networkId, &model.AssistantAddresses{Computers: []string{computer}, Enclave: enclave})
	text, result := callPrivateTool(t, session, "evs_read")
	if len(result.Addresses) != 2 || *result.Addresses[0] != (PrivateToolAddress{Kind: PrivateToolKindComputer, Address: computer}) ||
		*result.Addresses[1] != (PrivateToolAddress{Kind: PrivateToolKindEnclave, Address: enclave}) || result.Install != "" {
		t.Errorf("%+v", result)
	}
	if !strings.Contains(text, computer+" or "+enclave+".") || !strings.Contains(text, "approval") {
		t.Errorf("%q", text)
	}
	for _, userId := range stack.places.users {
		if userId == (server.Id{}) || userId != stack.places.users[0] {
			t.Errorf("asked for %s's computers", userId)
		}
	}

	stack.places.err = errAssistantPlacesUnread
	if text, result := callPrivateTool(t, session, "evs_read"); text != msgPrivateToolUnread || result.Answer != "" {
		t.Errorf("unread: %q %+v", text, result)
	}
}

// No tool pays: buy says where the person does, and buys nothing. A token without mcp:read is refused before any tool, and
// buy asks for that scope itself too.
func TestBuyPaysNothing(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	stack := newEnclaveTestStack(t)
	token, _ := mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpFetch)
	refused := mcpResponseWithAuth(t, stack.url, "Bearer "+token)
	refused.Body.Close()
	if refused.StatusCode != http.StatusForbidden || !strings.Contains(refused.Header.Get("WWW-Authenticate"), oauth.ScopeMcpRead) {
		t.Fatalf("without its scope: %d, %q", refused.StatusCode, refused.Header.Get("WWW-Authenticate"))
	}

	called, err := buyToolHandler(t.Context(), &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{
		Name: "buy", Arguments: json.RawMessage(`{"sku":"pro_1month","payment":"e30="}`),
	}})
	if err != nil || !called.IsError || !strings.Contains(called.Content[0].(*mcpsdk.TextContent).Text, oauth.ScopeMcpRead) {
		t.Fatalf("without its scope: %+v, %v", called, err)
	}

	token, _ = mintEnclaveTestToken(t, McpResource, oauth.ScopeMcpRead)
	session := connectTestClientWithToken(t, context.Background(), stack.url, token)
	defer session.Close()
	called, err = session.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "buy", Arguments: map[string]any{"sku": "pro_1month", "payment": "e30="}})
	if err != nil || !called.IsError || called.Content[0].(*mcpsdk.TextContent).Text != MsgBuyPerson {
		t.Fatalf("%+v, %v", called, err)
	}
}

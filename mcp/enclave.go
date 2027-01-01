package mcp

// The network's MCP enclave, seen from mcp.bringyour.com (sidecar
// DESIGN-MCP.md §51.7 to §51.10; CO-149, CO-150, CO-151, CO-161; D-AG-7,
// D-AG-8, D-AG-9, D-AG-11, D-AG-12).
//
// An assistant signs in here and uses the control-plane tools. Content never
// runs here: a private tool answers with the person's own addresses, their
// computers' and, while it runs, the enclave's https://mcp.<net>.<root>/mcp,
// TLS ending on the computer that serves (private_tools.go). No request is
// redirected or relayed there, and no token of this server opens it: the
// enclave issues its own after the person approved the assistant (owner
// decision 1596).
//
// An enclave is a device of the network that holds its keys, so in a network
// with a person only a device of theirs can start one, with their approval
// of its price. enclave_create says how. In an agent-only network, which has
// no such device, the agent's call starts it through the orchestrator.
//
// What this package does not own comes in through interfaces:
//   - the orchestrator that runs agent-only networks' enclaves
//     (computeservice's; computehost/mcp_enclave.go);
//   - Team plans and the network's agent_only flag, model's by default;
//   - disclosure texts and an agent's acknowledgments (the enclave's audit);
//   - where a person's private tools run, model's by default.

import (
	"context"
	"errors"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The states of a network's MCP enclave.
const (
	McpEnclaveStateNone = "none"
	// created, waiting for the person's device to approve and verify it
	// (kind 19, R-ENC-6); never in an agent-only network
	McpEnclaveStateAwaitingApproval = "awaiting_approval"
	McpEnclaveStateStarting         = "starting"
	McpEnclaveStateRunning          = "running"
	// an agent-only network's first incarnation, booted, waiting for the
	// agent's session at the enclave's own address to complete its birth
	McpEnclaveStateBirthPending = "birth_pending"
	McpEnclaveStateStopping     = "stopping"
	McpEnclaveStateStopped      = "stopped"
	// lost or suspended: an agent-only network's agent readmits the next
	// incarnation with its recovery code, at the enclave's address
	McpEnclaveStateLost = "lost"
)

// The provider kinds an MCP enclave runs on (Q-AG-7, Q-AG-22; R-ENC-10).
const (
	// a provider whose incarnations attest one by one, past its gate
	McpEnclaveProviderAttested = "attested"
	// Cathedral as offered: rooms in a shared SEV-SNP guest with no
	// attestation of their own; URnetwork and Cathedral can run commands
	// inside (CO-143, CO-161)
	McpEnclaveProviderCathedral = "cathedral"
	// the person's own Google Cloud or AWS account
	McpEnclaveProviderOwnCloud = "own_cloud"
	// the reference provider: development, CI and staging only, never a
	// user's MCP enclave (D-AG-8)
	McpEnclaveProviderReference = "reference"
)

// The disclosure a Cathedral MCP enclave is acknowledged under first.
const McpEnclaveCathedralDisclosure = "enclave:cathedral"

// What every surface says of an MCP enclave on Cathedral as offered (§51.7).
const McpEnclaveCathedralNotice = "Cathedral: URnetwork and Cathedral can run commands inside. The room has no attestation of its own, so split mode's promise doesn't hold there."

// A network's MCP enclave as the orchestrator reports it.
type McpEnclaveStatus struct {
	// The original caller may resume an admission awaiting credit.
	PendingBirth func(clientId string, apiKeyId *server.Id) bool `json:"-"`
	State        string
	Provider     string
	// https://mcp.<net>.<root>/mcp, "" before the enclave has its name
	Address string
	// https://mcp.<net>.<root>, the audience its tokens are bound to
	Resource string
	// the enclave endpoints' ECH config list in standard base64, "" while
	// G-ECH-enclave is closed (SNI passthrough, the name visible)
	EchConfigList string
}

// What enclave_create asks the orchestrator for.
type McpEnclaveCreateArgs struct {
	// From the verified access token, never a tool argument.
	ApiKeyId    *server.Id `json:"-"`
	ListingSafe bool       `json:"-"`
	NetworkId   server.Id
	// the agent key's OAuth client
	ClientId  string
	AgentOnly bool
	Provider  string
	// acknowledged disclosures carried into the birth's audit, for an
	// agent-only network whose record doesn't exist yet
	Acknowledgments []*DisclosureAcknowledgment
}

// The orchestrator that runs MCP enclaves (computeservice's, DESIGN-COMPUTE
// §11.6, §11.11). Implementations must be safe for concurrent use.
type McpEnclaveOrchestrator interface {
	Status(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error)
	Create(ctx context.Context, args *McpEnclaveCreateArgs) (*McpEnclaveStatus, error)
	Stop(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error)
	// the provider kinds past their gate for an MCP enclave, in preference
	// order; never the reference provider for a user
	Providers(ctx context.Context) []string
}

// A Team plan's x402 offer (§51.8; Q-AG-14: the Team month at UI-16's price).
type TeamOffer struct {
	Sku      string
	PriceUsd string
	// the x402 purchase path, chain-neutral
	X402Path string
}

// Team plans (track A, item 1). Implementations must be safe for concurrent
// use.
type TeamPlans interface {
	HasLiveTeamPlan(ctx context.Context, networkId server.Id) (bool, error)
	TeamOffer(ctx context.Context, networkId server.Id) (*TeamOffer, error)
}

// The network's kind (track A, item 2): agent_only until a person attaches.
type AgentNetworks interface {
	AgentOnly(ctx context.Context, networkId server.Id) (bool, error)
}

// One disclosure's text, as shown before any acknowledgment.
type Disclosure struct {
	Id      string
	Version int
	Text    string
}

// An agent's acknowledgment of a disclosure, after its whole text was
// returned (Q-AG-20).
type DisclosureAcknowledgment struct {
	NetworkId    server.Id
	ClientId     string
	DisclosureId string
	Version      int
	TextSha256   string
	CreateTime   string
}

// Disclosure texts and the acknowledgments of an agent-only network before
// its birth, carried into the birth's audit. Implementations must be safe
// for concurrent use.
type Disclosures interface {
	Disclosure(ctx context.Context, id string) (*Disclosure, error)
	Acknowledged(ctx context.Context, networkId server.Id, id string) (*DisclosureAcknowledgment, error)
	RecordAcknowledgment(ctx context.Context, acknowledgment *DisclosureAcknowledgment) error
}

// What the endpoint's agent parts are built from.
type McpEnclaveDependencies struct {
	Orchestrator McpEnclaveOrchestrator
	Plans        TeamPlans
	Networks     AgentNetworks
	Disclosures  Disclosures
	Places       AssistantPlaces
}

var errMcpEnclaveUnavailable = errors.New("no enclave can be started from here")

// What the service runs with: the plan, the network's kind and the addresses
// from the server's own stores, and no orchestrator, which only an agent-only
// network needs.
func DefaultMcpEnclaveDependencies() *McpEnclaveDependencies {
	return &McpEnclaveDependencies{
		Orchestrator: unavailableMcpEnclaveOrchestrator{},
		Plans:        modelTeamPlans{},
		Networks:     modelAgentNetworks{},
		Disclosures:  unavailableDisclosures{},
		Places:       modelAssistantPlaces{},
	}
}

type unavailableMcpEnclaveOrchestrator struct{}

func (unavailableMcpEnclaveOrchestrator) Status(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	return &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
}

func (unavailableMcpEnclaveOrchestrator) Create(ctx context.Context, args *McpEnclaveCreateArgs) (*McpEnclaveStatus, error) {
	return nil, errMcpEnclaveUnavailable
}

func (unavailableMcpEnclaveOrchestrator) Stop(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	return &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
}

func (unavailableMcpEnclaveOrchestrator) Providers(ctx context.Context) []string {
	return nil
}

type modelTeamPlans struct{}

func (modelTeamPlans) HasLiveTeamPlan(ctx context.Context, networkId server.Id) (live bool, returnErr error) {
	if r := server.HandleError(func() {
		live = model.NetworkTierOf(ctx, networkId) == model.NetworkTierTeam
	}); r != nil {
		return false, errMcpEnclaveUnavailable
	}
	return live, ctx.Err()
}

// None here: a person buys the plan in an app or on ur.io.
func (modelTeamPlans) TeamOffer(ctx context.Context, networkId server.Id) (*TeamOffer, error) {
	return nil, nil
}

type modelAgentNetworks struct{}

func (modelAgentNetworks) AgentOnly(ctx context.Context, networkId server.Id) (agentOnly bool, returnErr error) {
	if r := server.HandleError(func() {
		agentOnly = model.IsAgentOnlyNetwork(ctx, networkId)
	}); r != nil {
		return false, errMcpEnclaveUnavailable
	}
	return agentOnly, ctx.Err()
}

type unavailableDisclosures struct{}

func (unavailableDisclosures) Disclosure(ctx context.Context, id string) (*Disclosure, error) {
	return nil, errMcpEnclaveUnavailable
}

func (unavailableDisclosures) Acknowledged(ctx context.Context, networkId server.Id, id string) (*DisclosureAcknowledgment, error) {
	return nil, nil
}

func (unavailableDisclosures) RecordAcknowledgment(ctx context.Context, acknowledgment *DisclosureAcknowledgment) error {
	return errMcpEnclaveUnavailable
}

// The provider for a network's MCP enclave: an attested provider past its
// gate first; for an agent-only network, which has no cloud account of a
// person's, Cathedral as offered next (CO-161); for a network with a
// person, their own cloud next, then Cathedral. Never the reference
// provider (D-AG-8). "" when none is offered.
func chooseMcpEnclaveProvider(providers []string, agentOnly bool) string {
	preference := []string{McpEnclaveProviderAttested, McpEnclaveProviderOwnCloud, McpEnclaveProviderCathedral}
	if agentOnly {
		preference = []string{McpEnclaveProviderAttested, McpEnclaveProviderCathedral}
	}
	for _, kind := range preference {
		for _, provider := range providers {
			if provider == kind {
				return kind
			}
		}
	}
	return ""
}

// Whether a status is a live enclave, one the network can't create a second
// of (a network has at most one).
func mcpEnclaveLive(status *McpEnclaveStatus) bool {
	if status == nil {
		return false
	}
	switch status.State {
	case McpEnclaveStateNone, McpEnclaveStateStopped, "":
		return false
	default:
		return true
	}
}

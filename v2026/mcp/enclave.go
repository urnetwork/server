package mcp

// The network's MCP enclave, seen from mcp.bringyour.com (sidecar
// DESIGN-MCP.md §51.7 to §51.10; CO-149, CO-150, CO-151, CO-161; D-AG-7,
// D-AG-8, D-AG-9, D-AG-11, D-AG-12).
//
// mcp.bringyour.com is the canonical address. An agent signs in here, uses
// the control-plane tools, and creates, checks or stops its network's one
// MCP enclave with enclave_create, enclave_status and enclave_stop. Content
// never runs here: the enclave serves the whole catalog at its own address,
// https://mcp.<net>.<root>/mcp, TLS ending inside it.
//
// While the network's enclave runs, a request to the MCP root here is
// answered 307 to the enclave's address, with the enclave's protected
// resource metadata named (enclave_handoff.go). A client that can't follow
// may use the plain front at /front, which ends TLS here and relays each
// message to the enclave, reading it in memory and keeping none; it is
// behind G-MCP-front, closed until counsel reviews its disclosure.
//
// What this package does not own comes in through interfaces, each with a
// default that answers what it needs rather than pretending:
//   - the orchestrator that runs MCP enclaves (computeservice, M14);
//   - Team plans and their x402 offer (track A: Team billing, item 1);
//   - the network's agent_only flag (track A: agent sign-up, item 2);
//   - disclosure texts and acknowledgments (the enclave's audit).

import (
	"context"
	"errors"
	"net/http"

	"github.com/urnetwork/server/v2026"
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
	State    string
	Provider string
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
	NetworkId server.Id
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

// The feature gates of the endpoint's agent parts (config/<env>/sidecar.yml,
// §51.14; G-MCP-front, §19.2).
type McpEnclaveGates struct {
	// the MCP enclave feature; closed, enclave_create answers
	// not_available_yet naming M14
	Enclaves bool
	// G-MCP-front: counsel's review of the plain front's disclosure, with
	// the no-logs switch. Closed, /front answers the handoff's instructions
	// and relays nothing
	PlainFront bool
}

// What the endpoint's agent parts are built from.
type McpEnclaveDependencies struct {
	Orchestrator McpEnclaveOrchestrator
	Plans        TeamPlans
	Networks     AgentNetworks
	Disclosures  Disclosures
	Gates        McpEnclaveGates
	// the plain front's client to enclave endpoints; nil, a default client
	FrontClient *http.Client
}

var errMcpEnclaveNotAvailable = errors.New("the MCP enclave is not available yet")

// The defaults: every gate closed and no orchestrator, so enclave_create
// answers not_available_yet (M14), enclave_status answers that there is no
// enclave, no request is handed off, and the plain front relays nothing.
func DefaultMcpEnclaveDependencies() *McpEnclaveDependencies {
	return &McpEnclaveDependencies{
		Orchestrator: unavailableMcpEnclaveOrchestrator{},
		Plans:        unavailableTeamPlans{},
		Networks:     unavailableAgentNetworks{},
		Disclosures:  unavailableDisclosures{},
	}
}

type unavailableMcpEnclaveOrchestrator struct{}

func (unavailableMcpEnclaveOrchestrator) Status(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	return &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
}

func (unavailableMcpEnclaveOrchestrator) Create(ctx context.Context, args *McpEnclaveCreateArgs) (*McpEnclaveStatus, error) {
	return nil, errMcpEnclaveNotAvailable
}

func (unavailableMcpEnclaveOrchestrator) Stop(ctx context.Context, networkId server.Id) (*McpEnclaveStatus, error) {
	return &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
}

func (unavailableMcpEnclaveOrchestrator) Providers(ctx context.Context) []string {
	return nil
}

type unavailableTeamPlans struct{}

func (unavailableTeamPlans) HasLiveTeamPlan(ctx context.Context, networkId server.Id) (bool, error) {
	return false, errMcpEnclaveNotAvailable
}

func (unavailableTeamPlans) TeamOffer(ctx context.Context, networkId server.Id) (*TeamOffer, error) {
	return nil, errMcpEnclaveNotAvailable
}

type unavailableAgentNetworks struct{}

func (unavailableAgentNetworks) AgentOnly(ctx context.Context, networkId server.Id) (bool, error) {
	return false, errMcpEnclaveNotAvailable
}

type unavailableDisclosures struct{}

func (unavailableDisclosures) Disclosure(ctx context.Context, id string) (*Disclosure, error) {
	return nil, errMcpEnclaveNotAvailable
}

func (unavailableDisclosures) Acknowledged(ctx context.Context, networkId server.Id, id string) (*DisclosureAcknowledgment, error) {
	return nil, nil
}

func (unavailableDisclosures) RecordAcknowledgment(ctx context.Context, acknowledgment *DisclosureAcknowledgment) error {
	return errMcpEnclaveNotAvailable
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

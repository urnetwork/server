package computehost

// The hosted MCP's enclave tools on the compute block's MCP enclave broker (sidecar DESIGN-MCP.md §51.6, §51.7, §51.9;
// AGENTS-HANDOFF.md item 11): mcp.McpEnclaveOrchestrator over computeservice.McpEnclaveBroker, where server/mcp's
// enclave_create, enclave_status and enclave_stop meet the second pass's orchestrator.
//
//	status     the broker's row and current incarnation, as server/mcp's states: none, starting (requested to joining,
//	           and a wake), running, stopping, stopped and lost (failed); the address https://mcp.<label>.<root>/mcp and
//	           its resource, the network's own label, with the enclave key set's ECH config list while G-ECH-enclave
//	           is open
//	create     in an agent-only network the agent's birth (§51.6): the block's image, smallest shape, price and broker
//	           url, and a per-VM token drawn here; in a network with a person, awaiting_approval, since B, kind 19 and
//	           the evidence check are the person's device's, through compute/v1/enclaves
//	stop       the current incarnation
//	providers  Cathedral as offered alone (the owner, 2026-12-19: "launch with cathedral"), never the reference
//	           provider
//
// The broker lives in the compute block, which builds it where EnclaveInstallationArgs.Mcp says what the networks'
// accounts answer (computeservice.ComputeEngine.McpEnclaves). No shipped block gives that yet: no row says that a
// network is agent-only, so every birth would be refused, and the mcp block has no route to the compute block for these
// calls. Until both exist server/mcp keeps its closed default, and this adapter runs where the broker does. Safe for
// concurrent use.

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/mcp"
	"github.com/urnetwork/server/model"
)

// A network's label in the user root, which its mcp.<label>.<root> names.
type McpEnclaveLabels func(ctx context.Context, networkId server.Id) (string, error)

// What a birth launches with: the block's image and its policy-pinned payload root, the smallest shape at its price,
// and the broker's url, the VM token aside.
type McpEnclaveBirthSource func(ctx context.Context, networkId server.Id) (*computeservice.McpEnclaveBirth, error)

// What NewMcpEnclaveOrchestrator builds on.
type McpEnclaveOrchestratorArgs struct {
	Broker *computeservice.McpEnclaveBroker
	// The user root, ur.network.
	Root   string
	Labels McpEnclaveLabels
	Births McpEnclaveBirthSource
	// The enclave key set's ECH config list in standard base64 (dns.yml's mcp_enclave), "" while G-ECH-enclave is
	// closed.
	EchConfigList string
}

// See the file header.
type McpEnclaveOrchestrator struct {
	args McpEnclaveOrchestratorArgs
}

func NewMcpEnclaveOrchestrator(args *McpEnclaveOrchestratorArgs) (*McpEnclaveOrchestrator, error) {
	if args == nil || args.Broker == nil || args.Root == "" || args.Labels == nil || args.Births == nil {
		return nil, errors.New("mcp enclave orchestrator: a broker, a root, labels and births")
	}
	return &McpEnclaveOrchestrator{args: *args}, nil
}

// The per-VM token's bytes, as hex.
const mcpEnclaveVmTokenByteCount = 32

// Bind the broker's idempotent claim to the key that will bear its usage.
func mcpBirthKey(apiKeyId *server.Id) string {
	if apiKeyId == nil {
		return "enclave_create"
	}
	return "enclave_create/" + apiKeyId.String()
}

// server/mcp's state for the broker's.
func mcpEnclaveStateOf(status *computeservice.McpEnclaveStatus) string {
	if status == nil || status.Record == nil {
		if status != nil && status.Row != nil && status.Row.IdleStopped {
			return mcp.McpEnclaveStateStopped
		}
		return mcp.McpEnclaveStateNone
	}
	switch status.Record.State {
	case protocol.EnclaveState_ENCLAVE_STATE_RUNNING:
		return mcp.McpEnclaveStateRunning
	case protocol.EnclaveState_ENCLAVE_STATE_STOPPING, protocol.EnclaveState_ENCLAVE_STATE_DELETING:
		return mcp.McpEnclaveStateStopping
	case protocol.EnclaveState_ENCLAVE_STATE_STOPPED, protocol.EnclaveState_ENCLAVE_STATE_DELETED:
		return mcp.McpEnclaveStateStopped
	case protocol.EnclaveState_ENCLAVE_STATE_FAILED:
		return mcp.McpEnclaveStateLost
	}
	return mcp.McpEnclaveStateStarting
}

// The answer for a network's broker status, with its address.
func (self *McpEnclaveOrchestrator) answer(ctx context.Context, networkId server.Id, status *computeservice.McpEnclaveStatus) (*mcp.McpEnclaveStatus, error) {
	label, err := self.args.Labels(ctx, networkId)
	if err != nil {
		return nil, err
	}
	// the audience of the tokens the enclave issues is the address itself
	address := "https://mcp." + label + "." + strings.TrimSuffix(self.args.Root, ".") + sidecar.AssistantMcpPath
	return &mcp.McpEnclaveStatus{
		PendingBirth: func(clientId string, apiKeyId *server.Id) bool {
			return status.PendingBirth(clientId, mcpBirthKey(apiKeyId))
		},
		State:         mcpEnclaveStateOf(status),
		Provider:      mcp.McpEnclaveProviderCathedral,
		Address:       address,
		Resource:      address,
		EchConfigList: self.args.EchConfigList,
	}, nil
}

func (self *McpEnclaveOrchestrator) Status(ctx context.Context, networkId server.Id) (*mcp.McpEnclaveStatus, error) {
	status, err := self.args.Broker.Status(ctx, networkId)
	if errors.Is(err, computeservice.ErrMcpEnclaveNotFound) {
		return &mcp.McpEnclaveStatus{State: mcp.McpEnclaveStateNone}, nil
	}
	if err != nil {
		return nil, err
	}
	return self.answer(ctx, networkId, status)
}

func (self *McpEnclaveOrchestrator) Create(ctx context.Context, args *mcp.McpEnclaveCreateArgs) (*mcp.McpEnclaveStatus, error) {
	if args == nil || args.ClientId == "" {
		return nil, computeservice.ErrMcpEnclaveInvalid
	}
	if args.Provider != mcp.McpEnclaveProviderCathedral {
		return nil, computeservice.ErrMcpEnclaveProvider
	}
	if !args.AgentOnly {
		// the person's device makes B, approves kind 19 and checks the evidence
		return &mcp.McpEnclaveStatus{State: mcp.McpEnclaveStateAwaitingApproval, Provider: mcp.McpEnclaveProviderCathedral}, nil
	}
	birth, err := self.args.Births(ctx, args.NetworkId)
	if err != nil {
		return nil, err
	}
	token := make([]byte, mcpEnclaveVmTokenByteCount)
	if _, err := cryptorand.Read(token); err != nil {
		return nil, err
	}
	birth.VmToken = []byte(hex.EncodeToString(token))
	clear(token)
	birth.ClientId = args.ClientId
	// one birth per agent client and network: a retried enclave_create is the same birth
	birth.IdempotencyKey = mcpBirthKey(args.ApiKeyId)
	if args.ApiKeyId != nil {
		ctx = model.WithAgentEnclaveOwner(ctx, args.NetworkId, *args.ApiKeyId, args.ListingSafe)
	}
	status, err := self.args.Broker.Create(ctx, &computeservice.McpEnclaveCreateArgs{
		NetworkId: sidecar.Id(args.NetworkId), Provider: computeservice.ComputeProviderIdCathedral, Birth: birth,
	})
	clear(birth.VmToken)
	if err != nil && !errors.Is(err, computeservice.ErrMcpEnclaveExists) {
		return nil, err
	}
	return self.answer(ctx, args.NetworkId, status)
}

func (self *McpEnclaveOrchestrator) Stop(ctx context.Context, networkId server.Id) (*mcp.McpEnclaveStatus, error) {
	status, err := self.args.Broker.Stop(ctx, networkId)
	if err != nil {
		return nil, err
	}
	return self.answer(ctx, networkId, status)
}

func (self *McpEnclaveOrchestrator) Providers(ctx context.Context) []string {
	return []string{mcp.McpEnclaveProviderCathedral}
}

var _ mcp.McpEnclaveOrchestrator = (*McpEnclaveOrchestrator)(nil)

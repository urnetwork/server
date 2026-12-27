package mcp

// The MCP enclave's control-plane tools on mcp.bringyour.com, by the
// catalog's names (sidecar DESIGN-MCP.md §51.4, §51.6 to §51.8):
// enclave_create, enclave_status and enclave_stop; disclosure_ack for an
// agent-only network's enclave:<provider> disclosure, the one it must
// acknowledge before its enclave exists (Q-AG-20, Q-AG-22); and ur, which
// runs only in the enclave and answers needs_enclave here (§51.7).
//
// Each answers what it needs rather than failing silently: not_available_yet
// with its milestone while a gate is closed, team_required with the Team
// SKU and its x402 price (§51.8), disclosure_required with the disclosure's
// whole text, needs_enclave naming enclave_create and the one-line ur
// install. No tool here sees content: the recovery code of an agent-only
// network's birth is made in the enclave and returned there, over a session
// that ends in it, never through this server (§51.6).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/oauth"
)

// The answers of the enclave tools, in EnclaveResult.Answer.
const (
	EnclaveAnswerOk                 = "ok"
	EnclaveAnswerNeedsEnclave       = "needs_enclave"
	EnclaveAnswerTeamRequired       = "team_required"
	EnclaveAnswerDisclosureRequired = "disclosure_required"
	EnclaveAnswerNotAvailableYet    = "not_available_yet"
	EnclaveAnswerAlreadyExists      = "already_exists"
	EnclaveAnswerRefused            = "refused"
)

// The one-line install the needs_enclave answer names.
const UrInstallLine = "curl -fsSL https://ur.io/app/install.sh | sh"

// The enclave tools' one output shape.
type EnclaveResult struct {
	Answer   string `json:"answer"`
	Message  string `json:"message"`
	NextStep string `json:"next_step,omitempty"`
	// the network's MCP enclave, when there is one
	Enclave *EnclaveStatusOut `json:"enclave,omitempty"`
	// the Team plan an MCP enclave needs, with its x402 price
	Team *TeamOfferOut `json:"team,omitempty"`
	// a disclosure to read whole before acknowledging it
	Disclosure *DisclosureOut `json:"disclosure,omitempty"`
	// the milestone a closed gate waits on
	Milestone string `json:"milestone,omitempty"`
	// the one-line ur install, for the local catalog and the stdio bridge
	Install string `json:"install,omitempty"`
}

type EnclaveStatusOut struct {
	State    string `json:"state"`
	Provider string `json:"provider,omitempty"`
	Address  string `json:"address,omitempty"`
	Resource string `json:"resource,omitempty"`
	// standard base64; absent while enclave endpoints are reached by SNI
	// passthrough, the name visible on the path
	EchConfigList string `json:"ech_config_list,omitempty"`
	// set for Cathedral as offered (§51.7)
	ProviderNotice string `json:"provider_notice,omitempty"`
	NoAttestation  bool   `json:"no_attestation,omitempty"`
}

type TeamOfferOut struct {
	Sku      string `json:"sku"`
	PriceUsd string `json:"price_usd,omitempty"`
	X402Path string `json:"x402_path,omitempty"`
}

type DisclosureOut struct {
	Id         string `json:"id"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
	TextSha256 string `json:"text_sha256"`
}

type EnclaveCreateArgs struct{}

type EnclaveStatusArgs struct{}

type EnclaveStopArgs struct{}

type DisclosureAckArgs struct {
	Disclosure string `json:"disclosure" jsonschema:"The disclosure to acknowledge, such as enclave:cathedral."`
	Version    int    `json:"version,omitempty" jsonschema:"The version the first call returned with the disclosure's whole text. Omit it to read the text first."`
	TextSha256 string `json:"text_sha256,omitempty" jsonschema:"The text_sha256 the first call returned: the SHA-256 of the whole text, in hex."`
}

type UrArgs struct {
	Command string `json:"command" jsonschema:"One ur command, such as 'ur evs ls'. Runs only in the network's MCP enclave."`
}

func newEnclaveResult(result *EnclaveResult) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, nil, err
	}
	callResult := &mcpsdk.CallToolResult{
		IsError: result.Answer != EnclaveAnswerOk,
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: result.Message},
			&mcpsdk.TextContent{Text: string(encoded)},
		},
	}
	// the sdk drops an error result's structured content unless it is set
	// (withStructuredOutput)
	callResult.StructuredContent = result
	return callResult, result, nil
}

func enclaveStatusOut(status *McpEnclaveStatus) *EnclaveStatusOut {
	if status == nil {
		return nil
	}
	out := &EnclaveStatusOut{
		State:         status.State,
		Provider:      status.Provider,
		Address:       status.Address,
		Resource:      status.Resource,
		EchConfigList: status.EchConfigList,
	}
	if status.Provider == McpEnclaveProviderCathedral {
		out.ProviderNotice = McpEnclaveCathedralNotice
		out.NoAttestation = true
	}
	return out
}

// The token's network and client.
func enclaveCaller(ctx context.Context) (server.Id, string, error) {
	tokenInfo := auth.TokenInfoFromContext(ctx)
	if tokenInfo == nil {
		return server.Id{}, "", fmt.Errorf("no access token")
	}
	networkId, _ := tokenInfo.Extra["network_id"].(server.Id)
	if networkId == (server.Id{}) {
		return server.Id{}, "", fmt.Errorf("the token carries no network")
	}
	clientId, _ := tokenInfo.Extra["client_id"].(string)
	return networkId, clientId, nil
}

// The answer of a content tool asked here before, or instead of, the
// network's MCP enclave (§51.4): it names enclave_create and the one-line ur
// install. Any catalog tool that needs the network's keys answers this on
// mcp.bringyour.com.
func NeedsEnclaveResult(tool string, status *McpEnclaveStatus) *EnclaveResult {
	result := &EnclaveResult{
		Answer:  EnclaveAnswerNeedsEnclave,
		Message: fmt.Sprintf("%s runs only in the network's MCP enclave, which holds the network's keys; mcp.bringyour.com never sees content.", tool),
		Install: UrInstallLine,
	}
	if mcpEnclaveLive(status) && status.Address != "" {
		result.Enclave = enclaveStatusOut(status)
		result.NextStep = fmt.Sprintf("Call %s at the enclave's own address, %s, over a session that ends there: `ur mcp --enclave <network>` under any harness, a client with ECH, or one that follows the handoff.", tool, status.Address)
	} else {
		result.NextStep = "Call enclave_create here to start the network's MCP enclave (it needs a Team plan), then call this tool at the enclave's address; or install ur and run the whole catalog locally with `ur mcp`."
	}
	return result
}

// Registers the enclave tools.
func registerEnclaveTools(mcpServer *mcpsdk.Server, deps *McpEnclaveDependencies) {
	tools := &enclaveTools{deps: deps}
	mcpsdk.AddTool(mcpServer, &mcpsdk.Tool{
		Name:        "enclave_status",
		Title:       "MCP enclave status",
		Description: "The state of the network's MCP enclave: its address, https://mcp.<net>.<root>/mcp, its provider and, once enclave endpoints have ECH, its ECH config list. On Cathedral as offered it says that URnetwork and Cathedral can run commands inside and that the room has no attestation of its own.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:          "MCP enclave status",
			ReadOnlyHint:   true,
			IdempotentHint: true,
			OpenWorldHint:  boolPtr(false),
		},
	}, tools.status)
	mcpsdk.AddTool(mcpServer, &mcpsdk.Tool{
		Name:        "enclave_create",
		Title:       "Start the network's MCP enclave",
		Description: "Starts the network's MCP enclave, which serves the whole catalog at its own address with the network's keys made inside it. It needs a Team plan (team_required names the SKU and its x402 price), and on Cathedral as offered the enclave:cathedral disclosure acknowledged first. A network has at most one. For an agent-only network the enclave is the network's first device: complete its birth by calling enclave_create again at the enclave's own address, over a session that ends there, where the recovery code is returned once. Requires the mcp:enclave scope.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Start the network's MCP enclave",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(false),
		},
	}, tools.create)
	mcpsdk.AddTool(mcpServer, &mcpsdk.Tool{
		Name:        "enclave_stop",
		Title:       "Stop the network's MCP enclave",
		Description: "Stops the network's MCP enclave. What it keeps in EVS stays. Requires the mcp:enclave scope.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Stop the network's MCP enclave",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, tools.stop)
	mcpsdk.AddTool(mcpServer, &mcpsdk.Tool{
		Name:        "disclosure_ack",
		Title:       "Acknowledge a disclosure",
		Description: "In an agent-only network only, the agent acknowledges a disclosure itself. Call it first with the disclosure's id alone: the result carries its whole text, version and text_sha256, and records nothing. Read it, then call again with the version and text_sha256 to acknowledge it. Here it takes an enclave:<provider> disclosure, the one an enclave needs before it exists; others are acknowledged at the enclave. Requires the mcp:enclave scope.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Acknowledge a disclosure",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, tools.disclosureAck)
	mcpsdk.AddTool(mcpServer, &mcpsdk.Tool{
		Name:        "ur",
		Title:       "Run a ur command in the MCP enclave",
		Description: "Runs one ur command in the network's MCP enclave and returns its output, untrusted. It is ur, never a shell, at the tier of the tool the command maps to. Served only at the enclave's own address: here it answers needs_enclave.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Run a ur command in the MCP enclave",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(true),
		},
	}, tools.ur)
}

type enclaveTools struct {
	deps *McpEnclaveDependencies
}

func (self *enclaveTools) status(ctx context.Context, req *mcpsdk.CallToolRequest, args EnclaveStatusArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpRead) {
		return insufficientScopeResult(oauth.ScopeMcpRead), nil, nil
	}
	networkId, _, err := enclaveCaller(ctx)
	if err != nil {
		return nil, nil, err
	}
	status, err := self.deps.Orchestrator.Status(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]status error = %s\n", err)
		return nil, nil, fmt.Errorf("The enclave's status is unavailable. Please try again later.")
	}
	if !mcpEnclaveLive(status) {
		return newEnclaveResult(&EnclaveResult{
			Answer:   EnclaveAnswerOk,
			Message:  "The network has no running MCP enclave.",
			NextStep: "Call enclave_create to start one; it needs a Team plan.",
			Enclave:  enclaveStatusOut(status),
		})
	}
	message := fmt.Sprintf("The network's MCP enclave is %s.", status.State)
	if status.State == McpEnclaveStateBirthPending {
		message += " Complete its birth at its own address: call enclave_create there over a session that ends in the enclave."
	}
	if status.EchConfigList == "" {
		message += " Its endpoint is reached by SNI passthrough for now, the network's name visible on the path."
	}
	return newEnclaveResult(&EnclaveResult{
		Answer:  EnclaveAnswerOk,
		Message: message,
		Enclave: enclaveStatusOut(status),
	})
}

func (self *enclaveTools) create(ctx context.Context, req *mcpsdk.CallToolRequest, args EnclaveCreateArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpEnclave) {
		return insufficientScopeResult(oauth.ScopeMcpEnclave), nil, nil
	}
	networkId, clientId, err := enclaveCaller(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !self.deps.Gates.Enclaves {
		return newEnclaveResult(&EnclaveResult{
			Answer:    EnclaveAnswerNotAvailableYet,
			Message:   "The MCP enclave is not available yet.",
			Milestone: "M14",
			Install:   UrInstallLine,
			NextStep:  "Meanwhile the whole catalog runs locally: install ur and run `ur mcp` under your harness.",
		})
	}
	hasTeam, err := self.deps.Plans.HasLiveTeamPlan(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]team plan error = %s\n", err)
		return newEnclaveResult(&EnclaveResult{
			Answer:    EnclaveAnswerNotAvailableYet,
			Message:   "Team plans can't be checked yet, so no MCP enclave can start.",
			Milestone: "M4",
		})
	}
	if !hasTeam {
		result := &EnclaveResult{
			Answer:   EnclaveAnswerTeamRequired,
			Message:  "An MCP enclave runs only on a network with a Team plan.",
			NextStep: "Buy a Team month, by x402 or in the app, then call enclave_create again.",
		}
		if offer, err := self.deps.Plans.TeamOffer(ctx, networkId); err == nil && offer != nil {
			result.Team = &TeamOfferOut{Sku: offer.Sku, PriceUsd: offer.PriceUsd, X402Path: offer.X402Path}
		}
		return newEnclaveResult(result)
	}
	status, err := self.deps.Orchestrator.Status(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]status error = %s\n", err)
		return nil, nil, fmt.Errorf("The enclave's status is unavailable. Please try again later.")
	}
	if mcpEnclaveLive(status) {
		return newEnclaveResult(&EnclaveResult{
			Answer:  EnclaveAnswerAlreadyExists,
			Message: "The network already has its MCP enclave: a network has at most one.",
			Enclave: enclaveStatusOut(status),
		})
	}
	agentOnly, err := self.deps.Networks.AgentOnly(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]network kind error = %s\n", err)
		return newEnclaveResult(&EnclaveResult{
			Answer:    EnclaveAnswerNotAvailableYet,
			Message:   "The network's kind can't be read yet, so no MCP enclave can start.",
			Milestone: "M4",
		})
	}
	provider := chooseMcpEnclaveProvider(self.deps.Orchestrator.Providers(ctx), agentOnly)
	if provider == "" {
		return newEnclaveResult(&EnclaveResult{
			Answer:    EnclaveAnswerNotAvailableYet,
			Message:   "No enclave provider is offered for MCP enclaves yet.",
			Milestone: "M14",
		})
	}
	createArgs := &McpEnclaveCreateArgs{
		NetworkId: networkId,
		ClientId:  clientId,
		AgentOnly: agentOnly,
		Provider:  provider,
	}
	if provider == McpEnclaveProviderCathedral {
		acknowledgment, err := self.deps.Disclosures.Acknowledged(ctx, networkId, McpEnclaveCathedralDisclosure)
		if err != nil {
			glog.Infof("[mcp][enclave]disclosure error = %s\n", err)
			return nil, nil, fmt.Errorf("The disclosure state is unavailable. Please try again later.")
		}
		if acknowledgment == nil {
			result := &EnclaveResult{
				Answer:  EnclaveAnswerDisclosureRequired,
				Message: fmt.Sprintf("The MCP enclave would run on Cathedral as offered. %s Acknowledge the %s disclosure first.", McpEnclaveCathedralNotice, McpEnclaveCathedralDisclosure),
			}
			if disclosure, err := self.deps.Disclosures.Disclosure(ctx, McpEnclaveCathedralDisclosure); err == nil && disclosure != nil {
				result.Disclosure = disclosureOut(disclosure)
			}
			if agentOnly {
				result.NextStep = "Read the disclosure's whole text, then call disclosure_ack with its id, version and text_sha256, then enclave_create again."
			} else {
				result.NextStep = "Acknowledge it on one of your devices, then call enclave_create again."
			}
			return newEnclaveResult(result)
		}
		createArgs.Acknowledgments = append(createArgs.Acknowledgments, acknowledgment)
	}
	created, err := self.deps.Orchestrator.Create(ctx, createArgs)
	if err != nil {
		glog.Infof("[mcp][enclave]create error = %s\n", err)
		return newEnclaveResult(&EnclaveResult{
			Answer:    EnclaveAnswerNotAvailableYet,
			Message:   "The MCP enclave could not be started.",
			Milestone: "M14",
		})
	}
	result := &EnclaveResult{
		Answer:  EnclaveAnswerOk,
		Enclave: enclaveStatusOut(created),
	}
	switch {
	case agentOnly:
		result.Message = "The network's MCP enclave is starting. It is the network's first device: it makes Genesis, the network's keys and the recovery code inside itself."
		result.NextStep = fmt.Sprintf("Connect to %s over a session that ends in the enclave (`ur mcp --enclave <network>`, a client with ECH, or one that follows the handoff; never the plain front) and call enclave_create there to complete the birth. The recovery code is returned there once; without it a lost network can't be recovered.", created.Address)
	case created.State == McpEnclaveStateAwaitingApproval:
		result.Message = "The network's MCP enclave waits for one of your devices to approve it and verify its evidence."
		result.NextStep = "Approve it on a device of yours; call enclave_status to follow it."
	default:
		result.Message = fmt.Sprintf("The network's MCP enclave is %s.", created.State)
	}
	if provider == McpEnclaveProviderCathedral {
		result.Message += " " + McpEnclaveCathedralNotice
	}
	return newEnclaveResult(result)
}

func (self *enclaveTools) stop(ctx context.Context, req *mcpsdk.CallToolRequest, args EnclaveStopArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpEnclave) {
		return insufficientScopeResult(oauth.ScopeMcpEnclave), nil, nil
	}
	networkId, _, err := enclaveCaller(ctx)
	if err != nil {
		return nil, nil, err
	}
	status, err := self.deps.Orchestrator.Stop(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]stop error = %s\n", err)
		return nil, nil, fmt.Errorf("The enclave could not be stopped. Please try again later.")
	}
	return newEnclaveResult(&EnclaveResult{
		Answer:  EnclaveAnswerOk,
		Message: "The network's MCP enclave is stopping; what it keeps in EVS stays.",
		Enclave: enclaveStatusOut(status),
	})
}

func disclosureOut(disclosure *Disclosure) *DisclosureOut {
	digest := sha256.Sum256([]byte(disclosure.Text))
	return &DisclosureOut{
		Id:         disclosure.Id,
		Version:    disclosure.Version,
		Text:       disclosure.Text,
		TextSha256: hex.EncodeToString(digest[:]),
	}
}

// disclosure_ack, here for an agent-only network's enclave:<provider>
// disclosure (Q-AG-20, CO-162): nothing is acknowledged by default or as a
// side effect. A call without the version and the text's digest returns the
// whole text and records nothing; a call with them, matching the current
// text, records the agent's acknowledgment.
func (self *enclaveTools) disclosureAck(ctx context.Context, req *mcpsdk.CallToolRequest, args DisclosureAckArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpEnclave) {
		return insufficientScopeResult(oauth.ScopeMcpEnclave), nil, nil
	}
	networkId, clientId, err := enclaveCaller(ctx)
	if err != nil {
		return nil, nil, err
	}
	agentOnly, err := self.deps.Networks.AgentOnly(ctx, networkId)
	if err != nil || !agentOnly {
		return newEnclaveResult(&EnclaveResult{
			Answer:   EnclaveAnswerRefused,
			Message:  "disclosure_ack is only for an agent-only network, whose agent is its account. In a network with a person, the person acknowledges disclosures on their own device.",
			NextStep: "Ask the network's person to acknowledge it on their device.",
		})
	}
	if len(args.Disclosure) < len("enclave:") || args.Disclosure[:len("enclave:")] != "enclave:" {
		return newEnclaveResult(&EnclaveResult{
			Answer:   EnclaveAnswerNeedsEnclave,
			Message:  "Here only an enclave:<provider> disclosure is acknowledged, the one an enclave needs before it exists. Acknowledge every other one at the network's MCP enclave.",
			Install:  UrInstallLine,
			NextStep: "Call disclosure_ack at the enclave's own address.",
		})
	}
	disclosure, err := self.deps.Disclosures.Disclosure(ctx, args.Disclosure)
	if err != nil || disclosure == nil {
		return newEnclaveResult(&EnclaveResult{
			Answer:  EnclaveAnswerRefused,
			Message: fmt.Sprintf("There is no disclosure %q.", args.Disclosure),
		})
	}
	out := disclosureOut(disclosure)
	if args.Version == 0 && args.TextSha256 == "" {
		return newEnclaveResult(&EnclaveResult{
			Answer:     EnclaveAnswerDisclosureRequired,
			Message:    "Here is the disclosure's whole text. Nothing is acknowledged yet.",
			Disclosure: out,
			NextStep:   "Read it, then call disclosure_ack again with this version and text_sha256 to acknowledge it.",
		})
	}
	if args.Version != disclosure.Version || args.TextSha256 != out.TextSha256 {
		return newEnclaveResult(&EnclaveResult{
			Answer:     EnclaveAnswerDisclosureRequired,
			Message:    "The version or text_sha256 is not the disclosure's current text, so nothing was acknowledged. Here is its whole text.",
			Disclosure: out,
			NextStep:   "Read it, then call disclosure_ack again with this version and text_sha256.",
		})
	}
	acknowledgment := &DisclosureAcknowledgment{
		NetworkId:    networkId,
		ClientId:     clientId,
		DisclosureId: disclosure.Id,
		Version:      disclosure.Version,
		TextSha256:   out.TextSha256,
		CreateTime:   server.NowUtc().Format(time.RFC3339),
	}
	if err := self.deps.Disclosures.RecordAcknowledgment(ctx, acknowledgment); err != nil {
		glog.Infof("[mcp][enclave]acknowledgment error = %s\n", err)
		return nil, nil, fmt.Errorf("The acknowledgment could not be recorded. Please try again later.")
	}
	return newEnclaveResult(&EnclaveResult{
		Answer:   EnclaveAnswerOk,
		Message:  fmt.Sprintf("%s version %d is acknowledged as the agent's. It goes into the network's audit at its birth, and a person who attaches later acknowledges it again.", disclosure.Id, disclosure.Version),
		NextStep: "Call enclave_create.",
	})
}

// ur runs only in the enclave (§51.7; AGENT-16 step 3).
func (self *enclaveTools) ur(ctx context.Context, req *mcpsdk.CallToolRequest, args UrArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	var status *McpEnclaveStatus
	if networkId, _, err := enclaveCaller(ctx); err == nil {
		status, _ = self.deps.Orchestrator.Status(ctx, networkId)
	}
	return newEnclaveResult(NeedsEnclaveResult("ur", status))
}

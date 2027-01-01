package mcp

// The MCP enclave's control-plane tools on mcp.bringyour.com, by the
// catalog's names (sidecar DESIGN-MCP.md §51.4, §51.6 to §51.8):
// enclave_create, enclave_status and enclave_stop; and disclosure_ack for an
// agent-only network's enclave:<provider> disclosure, the one it must
// acknowledge before its enclave exists (Q-AG-20, Q-AG-22).
//
// In a network with a person their own computer or cloud computer serves the
// private tools, and they turn that on and off themselves, so enclave_create and enclave_stop tell
// what the person does and change nothing. In an agent-only
// network, whose agent is its account, they ask the orchestrator.
//
// Each answers what it needs rather than failing silently: team_required
// (§51.8), disclosure_required with the disclosure's whole text, unavailable
// where nothing can start one now. No tool here sees content: the recovery
// code of an agent-only network's birth is made in the enclave and returned
// there, over a session that ends in it, never through this server (§51.6).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
)

// The answers of the enclave tools, in EnclaveResult.Answer.
const (
	EnclaveAnswerOk = "ok"
	// the person does it, on a device of theirs
	EnclaveAnswerPerson             = "person_needed"
	EnclaveAnswerTeamRequired       = "team_required"
	EnclaveAnswerDisclosureRequired = "disclosure_required"
	EnclaveAnswerUnavailable        = "unavailable"
	EnclaveAnswerAlreadyExists      = "already_exists"
	EnclaveAnswerRefused            = "refused"
)

// The one-line install of ur.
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
}

type EnclaveStatusOut struct {
	State    string `json:"state"`
	Provider string `json:"provider,omitempty"`
	Address  string `json:"address,omitempty"`
	Resource string `json:"resource,omitempty"`
	// standard base64; absent, a connection there names the network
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

// Registers the enclave tools, a listing-safe client's with no Team offer (listing_safe.go).
func registerEnclaveTools(mcpServer *mcpsdk.Server, deps *McpEnclaveDependencies, listingSafe bool) {
	tools := &enclaveTools{deps: deps}
	shown := func(tool *mcpsdk.Tool) *mcpsdk.Tool {
		if listingSafe {
			listingSafeEnclaveTool(tool)
		}
		return tool
	}
	mcpsdk.AddTool(mcpServer, shown(&mcpsdk.Tool{
		Name:        "enclave_status",
		Title:       "MCP enclave status",
		Description: "The state of an agent-only network's MCP enclave, the cloud computer that serves its private tools, and its address while it runs. In a network with a person their own computer serves them, and this tells how it is turned on.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:          "MCP enclave status",
			ReadOnlyHint:   true,
			IdempotentHint: true,
			OpenWorldHint:  boolPtr(false),
		},
	}), tools.status)
	mcpsdk.AddTool(mcpServer, shown(&mcpsdk.Tool{
		Name:        "enclave_create",
		Title:       "Start the network's MCP enclave",
		Description: "Starts an agent-only network's MCP enclave, the cloud computer that serves its private tools. In a network with a person their own computer serves them, so this answers what to tell them. It needs a Team plan and, on Cathedral, the enclave:cathedral disclosure acknowledged first; then complete its birth by calling enclave_create again at the enclave's own address, over a session that ends there, where the recovery code is returned once. A network has at most one. Requires the mcp:enclave scope.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Start the network's MCP enclave",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(false),
		},
	}), tools.create)
	mcpsdk.AddTool(mcpServer, shown(&mcpsdk.Tool{
		Name:        "enclave_stop",
		Title:       "Stop the network's MCP enclave",
		Description: "Stops an agent-only network's MCP enclave. What it keeps in EVS stays. In a network with a person this answers what to tell them. Requires the mcp:enclave scope.",
		Annotations: &mcpsdk.ToolAnnotations{
			Title:           "Stop the network's MCP enclave",
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}), tools.stop)
	mcpsdk.AddTool(mcpServer, shown(&mcpsdk.Tool{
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
	}), tools.disclosureAck)
}

type enclaveTools struct {
	deps *McpEnclaveDependencies
}

// The caller's network, whether it is agent-only, and its enclave: the
// orchestrator's in an agent-only network, and in one with a person what
// serves at the enclave's address now.
func (self *enclaveTools) current(ctx context.Context, networkId server.Id) (agentOnly bool, status *McpEnclaveStatus, err error) {
	agentOnly, err = self.deps.Networks.AgentOnly(ctx, networkId)
	if err != nil {
		return false, nil, err
	}
	if agentOnly {
		status, err = self.deps.Orchestrator.Status(ctx, networkId)
		return agentOnly, status, err
	}
	addresses, err := self.deps.Places.AssistantAddresses(ctx, networkId, server.Id{})
	if err != nil {
		return false, nil, err
	}
	if addresses.Enclave == "" {
		return false, &McpEnclaveStatus{State: McpEnclaveStateNone}, nil
	}
	return false, &McpEnclaveStatus{
		State:    McpEnclaveStateRunning,
		Address:  addresses.Enclave,
		Resource: addresses.Enclave,
	}, nil
}

const (
	msgEnclaveUnread = "The enclave's state couldn't be read. Please try again."
	msgEnclavePerson = "The person's own computer or cloud computer serves this network's private tools, on every plan and at no extra price, " +
		"and only they turn that on or off."
	msgEnclavePersonStart = "Tell them: in URnetwork on a computer that stays on, under Settings, Assistants, or there with `ur assistants on`. " +
		"For a cloud computer of theirs they do it in URnetwork on any of their devices. " +
		"Then call one of the private tools for its address."
	msgEnclavePersonStop = "Tell them: in URnetwork on that computer, under Settings, Assistants, or there with `ur assistants off`. " +
		"For a cloud computer they do it in URnetwork on any of their devices."
)

func (self *enclaveTools) status(ctx context.Context, req *mcpsdk.CallToolRequest, args EnclaveStatusArgs) (*mcpsdk.CallToolResult, *EnclaveResult, error) {
	if !tokenHasScope(ctx, oauth.ScopeMcpRead) {
		return insufficientScopeResult(oauth.ScopeMcpRead), nil, nil
	}
	networkId, _, err := enclaveCaller(ctx)
	if err != nil {
		return nil, nil, err
	}
	agentOnly, status, err := self.current(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]status error = %s\n", err)
		return nil, nil, errors.New(msgEnclaveUnread)
	}
	if !mcpEnclaveLive(status) {
		result := &EnclaveResult{
			Answer:   EnclaveAnswerOk,
			Message:  "No MCP enclave of this network serves now.",
			NextStep: msgEnclavePersonStart,
			Enclave:  enclaveStatusOut(status),
		}
		if agentOnly {
			result.NextStep = "Call enclave_create to start one; it needs a Team plan."
		}
		return newEnclaveResult(result)
	}
	message := fmt.Sprintf("The network's MCP enclave is %s.", status.State)
	if status.State == McpEnclaveStateBirthPending {
		message += " Complete its birth at its own address: call enclave_create there over a session that ends in the enclave."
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
	agentOnly, status, err := self.current(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]status error = %s\n", err)
		return nil, nil, errors.New(msgEnclaveUnread)
	}
	apiKeyId, _ := auth.TokenInfoFromContext(ctx).Extra["api_key_id"].(*server.Id)
	if mcpEnclaveLive(status) && (!agentOnly || status.PendingBirth == nil || !status.PendingBirth(clientId, apiKeyId)) {
		return newEnclaveResult(&EnclaveResult{
			Answer:  EnclaveAnswerAlreadyExists,
			Message: "The network already has its MCP enclave: a network has at most one.",
			Enclave: enclaveStatusOut(status),
		})
	}
	if !agentOnly {
		return newEnclaveResult(&EnclaveResult{
			Answer:   EnclaveAnswerPerson,
			Message:  msgEnclavePerson,
			NextStep: msgEnclavePersonStart,
		})
	}
	hasTeam, err := self.deps.Plans.HasLiveTeamPlan(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]team plan error = %s\n", err)
		return nil, nil, errors.New("The network's plan couldn't be read. Please try again.")
	}
	if !hasTeam {
		result := &EnclaveResult{
			Answer:   EnclaveAnswerTeamRequired,
			Message:  "An MCP enclave runs only on a network with a Team plan.",
			NextStep: "Buy a Team month by x402, then call enclave_create again.",
		}
		if listingSafeContext(ctx) {
			result.NextStep = "Ask the network's owner to add a Team plan for it at https://ur.io, then call enclave_create again."
		} else if offer, err := self.deps.Plans.TeamOffer(ctx, networkId); err == nil && offer != nil {
			result.Team = &TeamOfferOut{Sku: offer.Sku, PriceUsd: offer.PriceUsd, X402Path: offer.X402Path}
		}
		return newEnclaveResult(result)
	}
	provider := chooseMcpEnclaveProvider(self.deps.Orchestrator.Providers(ctx), true)
	if provider == "" {
		return newEnclaveResult(&EnclaveResult{
			Answer:  EnclaveAnswerUnavailable,
			Message: "No provider runs MCP enclaves for this network now.",
		})
	}
	createArgs := &McpEnclaveCreateArgs{
		ApiKeyId:    apiKeyId,
		ListingSafe: listingSafeContext(ctx),
		NetworkId:   networkId,
		ClientId:    clientId,
		AgentOnly:   true,
		Provider:    provider,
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
			result.NextStep = "Read the disclosure's whole text, then call disclosure_ack with its id, version and text_sha256, then enclave_create again."
			return newEnclaveResult(result)
		}
		createArgs.Acknowledgments = append(createArgs.Acknowledgments, acknowledgment)
	}
	created, err := self.deps.Orchestrator.Create(ctx, createArgs)
	if err != nil {
		glog.Infof("[mcp][enclave]create error = %s\n", err)
		return newEnclaveResult(&EnclaveResult{
			Answer:  EnclaveAnswerUnavailable,
			Message: "The MCP enclave could not be started. Please try again.",
		})
	}
	result := &EnclaveResult{
		Answer:   EnclaveAnswerOk,
		Message:  "The network's MCP enclave is starting. It is the network's first device: it makes Genesis, the network's keys and the recovery code inside itself.",
		NextStep: fmt.Sprintf("Connect to %s, where TLS ends in the enclave, and call enclave_create there to complete the birth. The recovery code is returned there once; without it a lost network can't be recovered.", created.Address),
		Enclave:  enclaveStatusOut(created),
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
	agentOnly, err := self.deps.Networks.AgentOnly(ctx, networkId)
	if err != nil {
		glog.Infof("[mcp][enclave]network kind error = %s\n", err)
		return nil, nil, errors.New(msgEnclaveUnread)
	}
	if !agentOnly {
		return newEnclaveResult(&EnclaveResult{
			Answer:   EnclaveAnswerPerson,
			Message:  msgEnclavePerson,
			NextStep: msgEnclavePersonStop,
		})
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
			Answer:   EnclaveAnswerRefused,
			Message:  "Here only an enclave:<provider> disclosure is acknowledged, the one an enclave needs before it exists. Acknowledge every other one at the network's MCP enclave.",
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

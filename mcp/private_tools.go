package mcp

// The private tools, asked here (sidecar DESIGN-MCP.md §51.4, §51.9; owner
// decisions 1596 and 1597).
//
// A tool that needs a network's keys never runs on this server, which could
// read what it carries. It runs on a computer of the person's own that they
// let serve their assistants, or in their network's MCP enclave, each at an
// address where TLS ends on that computer. So here such a tool answers with
// those addresses, and with what the person can do where there is none.
//
// Nothing is redirected and no token of this server opens such an address:
// the computer that serves issues its own, once the person approved the
// assistant on a device of theirs. This server neither relays a call nor
// signs one.
//
// The answer is a tool's result and not a JSON-RPC error, since an assistant
// shows its model the first and often drops the second. It names the tool
// and the addresses, and never the call's arguments.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// The answer of a private tool, in PrivateToolResult.Answer.
const PrivateToolAnswerOwnAddress = "own_address"

// Where a private tool runs, in PrivateToolAddress.Kind.
const (
	PrivateToolKindComputer = "computer"
	PrivateToolKindEnclave  = "enclave"
)

type PrivateToolAddress struct {
	Kind    string `json:"kind"`
	Address string `json:"address"`
}

type PrivateToolResult struct {
	Answer string `json:"answer"`
	Tool   string `json:"tool"`
	// Empty while nothing of the person's serves.
	Addresses []*PrivateToolAddress `json:"addresses"`
	Install   string                `json:"install,omitempty"`
}

// Where a person's private tools answer now. Implementations must be safe
// for concurrent use.
type AssistantPlaces interface {
	AssistantAddresses(ctx context.Context, networkId server.Id, userId server.Id) (*model.AssistantAddresses, error)
}

var errAssistantPlacesUnread = errors.New("the addresses didn't read")

type modelAssistantPlaces struct{}

func (modelAssistantPlaces) AssistantAddresses(ctx context.Context, networkId server.Id, userId server.Id) (addresses *model.AssistantAddresses, returnErr error) {
	if r := server.HandleError(func() {
		addresses, returnErr = model.GetAssistantAddresses(ctx, networkId, userId)
	}); r != nil {
		return nil, errAssistantPlacesUnread
	}
	return
}

const (
	msgPrivateToolSignIn = "This tool needs the network the person signed in with, and this sign-in names none. Connect again."
	msgPrivateToolUnread = "Where this person's private tools run couldn't be read. Please try again."

	msgPrivateToolWhy = " works with this person's private data, which this server can't read, so it doesn't run here."
	// The addresses follow.
	msgPrivateToolAt  = " It runs at their own address: "
	msgPrivateToolHow = ". Ask them to add that address to this app as another connector (MCP server). " +
		"It then asks for their approval on one of their own devices, where they choose what you may do and until when. " +
		"Your access here doesn't open it."
	msgPrivateToolNone = " None of their computers serves assistants now. Tell them that they can let one: " +
		"in URnetwork on a computer that stays on, under Settings, Assistants, or there with `ur assistants on`. " +
		"For a cloud computer of theirs they do it in URnetwork on any of their devices. " +
		"If they already did, that computer is off, asleep or offline. " +
		"Once it serves, call this tool again for its address."
)

// The answer for tool, from where the caller's tools run now.
func privateToolResult(ctx context.Context, places AssistantPlaces, tool string) *mcpsdk.CallToolResult {
	if !tokenHasScope(ctx, oauth.ScopeMcpRead) {
		return insufficientScopeResult(oauth.ScopeMcpRead)
	}
	networkId, _, err := enclaveCaller(ctx)
	if err != nil {
		return privateToolError(msgPrivateToolSignIn)
	}
	userId, err := server.ParseId(auth.TokenInfoFromContext(ctx).UserID)
	if err != nil {
		return privateToolError(msgPrivateToolSignIn)
	}
	addresses, err := places.AssistantAddresses(ctx, networkId, userId)
	if err != nil || addresses == nil {
		glog.Infof("[mcp][private]addresses error = %v\n", err)
		return privateToolError(msgPrivateToolUnread)
	}
	result := &PrivateToolResult{Answer: PrivateToolAnswerOwnAddress, Tool: tool, Addresses: []*PrivateToolAddress{}}
	texts := []string{}
	for _, address := range addresses.Computers {
		result.Addresses = append(result.Addresses, &PrivateToolAddress{Kind: PrivateToolKindComputer, Address: address})
		texts = append(texts, address)
	}
	if addresses.Enclave != "" {
		result.Addresses = append(result.Addresses, &PrivateToolAddress{Kind: PrivateToolKindEnclave, Address: addresses.Enclave})
		texts = append(texts, addresses.Enclave)
	}
	message := tool + msgPrivateToolWhy
	if 0 < len(texts) {
		message += msgPrivateToolAt + strings.Join(texts, " or ") + msgPrivateToolHow
	} else {
		message += msgPrivateToolNone
		result.Install = UrInstallLine
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return privateToolError(msgPrivateToolUnread)
	}
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: message}, &mcpsdk.TextContent{Text: string(encoded)}},
	}
}

func privateToolError(message string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: message}}}
}

// Lists the catalog's private row as tool, answering as above.
func addPrivateTool(mcpServer *mcpsdk.Server, places AssistantPlaces, tool *mcpsdk.Tool) {
	name := tool.Name
	mcpServer.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return privateToolResult(ctx, places, name), nil
	})
}

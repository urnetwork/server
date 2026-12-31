package mcp

// proxy_create and proxy_release, two of the catalog's control-plane tools
// (sidecar DESIGN-MCP.md §51.4: "an agent's proxy (proxy_create,
// proxy_release: an HTTPS or SOCKS5 proxy at a chosen location)").
//
// proxy_create provisions a proxy client for the token's network through
// `model.AuthNetworkClient`, the path /network/auth-client and fetch use, so
// the plan's client limit and the Pro features behave the same: SOCKS5 is
// issued only where the plan includes it. Unlike fetch, the proxy is the
// caller's: the result carries its URLs with the credential in them, as
// ur.io's hosted proxies page documents them, and the caller uses it from
// wherever it runs. It is not locked to the caller's address (an option the
// network's Owner turns on, never this tool). Its device spec keeps it apart
// from fetch's proxies, which fetch reuses and this tool never hands out.
//
// proxy_release removes a proxy proxy_create made for the same network, in a team
// for the same person.
//
// Both need the mcp:fetch scope, which already names opening a billed egress
// client for the network. The network is the token's: a `network` argument
// naming another is refused.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// The device spec of the proxies proxy_create makes, which is how
// proxy_release knows them; apart from fetch's (fetchProxyDeviceSpec).
const agentProxyDeviceSpec = "mcp-proxy"

const (
	MsgProxyCreateError  = "Unable to create a proxy. Please try again later."
	MsgProxyReleaseError = "Unable to release the proxy. Please try again later."
	MsgProxyNotFound     = "No proxy with that proxy_id was made by proxy_create for this network."
	MsgOtherNetwork      = "This server acts only on the network your token was issued for; omit network or name that one."
)

// proxy_create's arguments (the catalog's input schema).
type ProxyCreateArgs struct {
	Location string `json:"location,omitempty"`
	Network  string `json:"network,omitempty"`
}

// proxy_create's result.
type ProxyCreateResult struct {
	ProxyId  string `json:"proxy_id"`
	Location string `json:"location"`
	// the proxy's credential is in each url
	HttpsProxyUrl  string `json:"https_proxy_url"`
	Socks5ProxyUrl string `json:"socks5_proxy_url,omitempty"`
	// the credential alone, for clients that take it apart from the url
	AuthToken string `json:"auth_token"`
	NextStep  string `json:"next_step"`
}

// proxy_create's structured output when a plan rule a client tells apart
// refused the create.
type ProxyCreateRefusal struct {
	// as auth-client's error.reason names it (model.ReasonProxyProRequired)
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	NextStep string `json:"next_step"`
}

// proxy_release's arguments (the catalog's input schema).
type ProxyReleaseArgs struct {
	ProxyId string `json:"proxy_id"`
	Network string `json:"network,omitempty"`
}

// proxy_release's result.
type ProxyReleaseResult struct {
	ProxyId  string `json:"proxy_id"`
	Released bool   `json:"released"`
}

// Decodes a call's arguments into args, refusing a key args doesn't name, as
// the catalog's input schema does.
func decodeToolArguments(req *mcpsdk.CallToolRequest, args any) error {
	raw := json.RawMessage("{}")
	if req != nil && req.Params != nil && 0 < len(req.Params.Arguments) {
		raw = req.Params.Arguments
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(args); err != nil {
		return errors.New("the arguments do not fit the tool's input schema")
	}
	return nil
}

// A tool result with structured output mirrored as text, as providerLocations
// does for hosts that only surface text.
func structuredToolResult(text string, out any) (*mcpsdk.CallToolResult, error) {
	outJson, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: text},
			&mcpsdk.TextContent{Text: string(outJson)},
		},
		StructuredContent: json.RawMessage(outJson),
	}, nil
}

// Refuses a network argument that names a network other than the token's,
// by id or by name. Nil when it is omitted or names the token's.
func refuseOtherNetwork(clientSession *session.ClientSession, network string) *mcpsdk.CallToolResult {
	if network == "" {
		return nil
	}
	if networkId, err := server.ParseId(network); err == nil && networkId == clientSession.ByJwt.NetworkId {
		return nil
	}
	if tokenNetwork := model.GetNetwork(clientSession); tokenNetwork != nil && tokenNetwork.NetworkName == network {
		return nil
	}
	return fetchErrorResult(MsgOtherNetwork)
}

// The SOCKS5 url with the credential in it, as ur.io's hosted proxies page
// gives it: socks5h://<token>:x@<host>:<port>. Empty where none was issued.
func socks5ProxyUrlWithCredential(socksProxyUrl string, authToken string) string {
	if socksProxyUrl == "" {
		return ""
	}
	parsed, err := url.Parse(socksProxyUrl)
	if err != nil {
		return ""
	}
	parsed.User = url.UserPassword(authToken, "x")
	return parsed.String()
}

func proxyCreateTool(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	args := &ProxyCreateArgs{}
	if err := decodeToolArguments(req, args); err != nil {
		return fetchErrorResult(err.Error()), nil
	}
	if !tokenHasScope(ctx, oauth.ScopeMcpFetch) {
		return insufficientScopeResult(oauth.ScopeMcpFetch), nil
	}
	clientSession, err := clientSessionFromToken(ctx, req)
	if err != nil {
		return nil, err
	}
	defer clientSession.Cancel()
	if refused := refuseOtherNetwork(clientSession, args.Network); refused != nil {
		return refused, nil
	}

	connectLocation, locationName, err := resolveLocation(clientSession, args.Location)
	if err != nil {
		// resolveLocation's errors name the query's problem, never internals
		return fetchErrorResult(err.Error()), nil
	}

	if err := nameTokenMembership(clientSession); err != nil {
		return fetchErrorResult(err.Error()), nil
	}

	authClientResult, err := model.AuthNetworkClient(
		&model.AuthNetworkClientArgs{
			Description: "mcp proxy_create",
			DeviceSpec:  agentProxyDeviceSpec,
			ProxyConfig: &model.ProxyConfig{
				InitialDeviceState: &model.ExtendedProxyDeviceState{
					ProxyDeviceState: model.ProxyDeviceState{
						Location: connectLocation,
					},
				},
			},
		},
		clientSession,
	)
	if err != nil {
		glog.Infof("[mcp]proxy_create error = %s\n", err)
		return fetchErrorResult(MsgProxyCreateError), nil
	}
	if authClientResult.Error != nil {
		// the plan's client limit and the like, which the caller can act on
		return proxyCreateRefusedResult(authClientResult.Error, listingSafeContext(ctx)), nil
	}
	if authClientResult.ProxyConfigResult == nil {
		return fetchErrorResult(MsgProxyCreateError), nil
	}
	proxyClient := authClientResult.ProxyConfigResult.ProxyClient
	out := &ProxyCreateResult{
		ProxyId:        proxyClient.ProxyId.String(),
		Location:       locationName,
		HttpsProxyUrl:  proxyClient.HttpsProxyUrl,
		Socks5ProxyUrl: socks5ProxyUrlWithCredential(proxyClient.SocksProxyUrl, proxyClient.AuthToken),
		AuthToken:      proxyClient.AuthToken,
		NextStep: "Use https_proxy_url, or socks5_proxy_url where the plan issued one, as the proxy for your requests. " +
			"Anyone holding these urls or auth_token can use the proxy, so keep them out of logs and shared text. " +
			"Call proxy_release with proxy_id when you are done.",
	}
	if endStep := hostedProxyEndStep(authClientResult.Plan, listingSafeContext(ctx)); endStep != "" {
		out.NextStep += " " + endStep
	}
	return structuredToolResult(fmt.Sprintf("Created a proxy at %s", locationName), out)
}

// The answer to a refused create: the refusal's words for an agent, and for a
// network whose plan has no hosted proxies the reason and how it gets them.
func proxyCreateRefusedResult(refusal *model.AuthNetworkClientError, listingSafe bool) *mcpsdk.CallToolResult {
	if refusal.Reason != model.ReasonProxyProRequired {
		return fetchErrorResult(refusal.AgentMessage())
	}
	message, nextStep := proRequiredAnswer(listingSafe)
	result := fetchErrorResult(message)
	out := &ProxyCreateRefusal{
		Reason:   refusal.Reason,
		Message:  message,
		NextStep: nextStep,
	}
	result.Content = append(result.Content, &mcpsdk.TextContent{Text: out.NextStep})
	result.StructuredContent = out
	return result
}

func proxyReleaseTool(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	args := &ProxyReleaseArgs{}
	if err := decodeToolArguments(req, args); err != nil || args.ProxyId == "" {
		return fetchErrorResult("the arguments do not fit the tool's input schema"), nil
	}
	if !tokenHasScope(ctx, oauth.ScopeMcpFetch) {
		return insufficientScopeResult(oauth.ScopeMcpFetch), nil
	}
	clientSession, err := clientSessionFromToken(ctx, req)
	if err != nil {
		return nil, err
	}
	defer clientSession.Cancel()
	if refused := refuseOtherNetwork(clientSession, args.Network); refused != nil {
		return refused, nil
	}

	proxyId, err := server.ParseId(args.ProxyId)
	if err != nil {
		return fetchErrorResult(MsgProxyNotFound), nil
	}
	proxyDeviceConfig := model.GetProxyDeviceConfig(clientSession.Ctx, proxyId)
	if proxyDeviceConfig == nil {
		return fetchErrorResult(MsgProxyNotFound), nil
	}
	networkClient := model.GetNetworkClient(clientSession.Ctx, proxyDeviceConfig.ClientId)
	// another network's proxy, or one this tool didn't make, answers as one
	// that does not exist
	if networkClient == nil || networkClient.NetworkId != clientSession.ByJwt.NetworkId || networkClient.DeviceSpec != agentProxyDeviceSpec {
		return fetchErrorResult(MsgProxyNotFound), nil
	}
	// so does another person's in a team: ending what isn't one's own takes a
	// statement that a device signed (controller/network_member_act_controller.go),
	// which no agent's token stands for
	if !model.OwnNetworkClients(clientSession, []server.Id{proxyDeviceConfig.ClientId}) {
		return fetchErrorResult(MsgProxyNotFound), nil
	}
	removeResult, err := model.RemoveNetworkClient(
		&model.RemoveNetworkClientArgs{ClientId: proxyDeviceConfig.ClientId},
		clientSession,
	)
	if err != nil || removeResult == nil || removeResult.Error != nil {
		glog.Infof("[mcp]proxy_release error = %v\n", err)
		return fetchErrorResult(MsgProxyReleaseError), nil
	}
	out := &ProxyReleaseResult{ProxyId: proxyId.String(), Released: true}
	return structuredToolResult("Released the proxy", out)
}

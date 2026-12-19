package mcp

// The handoff and the plain front (sidecar DESIGN-MCP.md §51.9; CO-151,
// Q-AG-10; D-AG-11, D-AG-12).
//
// The handoff. While the network's MCP enclave runs, an MCP request to
// mcp.bringyour.com's root is answered 307 to the enclave's address,
// https://mcp.<net>.<root>/mcp. The answer names the enclave's protected
// resource metadata, so a client gets a token bound to the enclave's own
// audience (RFC 8707) and reconnects there by SNI passthrough, TLS ending in
// the enclave, the network's name visible on the path. The token presented
// here is for mcp.bringyour.com's audience, which the enclave refuses.
//
// The plain front, at /front. For a client that neither speaks ECH nor
// follows the handoff, the front ends TLS here and relays each MCP message to
// the enclave over its own session to the enclave's address, under a token
// it mints for the enclave's audience with the caller's identity and
// scopes. It reads every command and result in memory and keeps none: no
// body, name, id or address is logged, only one line per relay with its
// status and time. It refuses a birth and never carries a recovery code
// (§51.6): enclave_create, enclave_recover and any call naming a
// recovery_code are refused before relaying, and a result carrying one is
// replaced with a refusal. Its relayed requests carry X-UR-Mcp-Front: plain,
// which the enclave reads to refuse the same. Behind G-MCP-front: until
// counsel reviews the disclosure, /front relays nothing and answers with the
// handoff's instructions.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
)

// The plain front's path.
const PlainFrontPath = "/front"

// The header the plain front sets on every relayed request, so the enclave
// knows the session is read by the front and refuses a birth and a recovery
// code on it. A client that sets it itself only loses those.
const PlainFrontHeader = "X-UR-Mcp-Front"

// The protected resource metadata path, at the enclave's address too.
const enclaveResourceMetadataPath = "/.well-known/oauth-protected-resource"

// The tools the plain front never relays: a birth and a recovery (§51.6).
var plainFrontRefusedTools = []string{"enclave_create", "enclave_recover"}

// The longest a plain front relay waits for the enclave.
const plainFrontRelayTimeout = 25 * time.Second

// The JSON-RPC error code of the front's own answers.
const plainFrontErrorCode = -32001

// Answers an MCP request at the root with the handoff while the network's
// MCP enclave runs. Every other request goes on to next.
func withEnclaveHandoff(deps *McpEnclaveDependencies, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := runningEnclaveStatus(r.Context(), deps)
		if status == nil || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		writeEnclaveHandoff(w, status)
	})
}

// The network's enclave status when it runs and has its address, else nil.
func runningEnclaveStatus(ctx context.Context, deps *McpEnclaveDependencies) *McpEnclaveStatus {
	networkId, _, err := enclaveCaller(ctx)
	if err != nil {
		return nil
	}
	status, err := deps.Orchestrator.Status(ctx, networkId)
	if err != nil || status == nil || status.State != McpEnclaveStateRunning || status.Address == "" || status.Resource == "" {
		return nil
	}
	return status
}

// What a 307 handoff's body says, for a client that reads it.
type EnclaveHandoff struct {
	Handoff          string `json:"handoff"`
	Address          string `json:"address"`
	Resource         string `json:"resource"`
	ResourceMetadata string `json:"resource_metadata"`
	EchConfigList    string `json:"ech_config_list,omitempty"`
	ProviderNotice   string `json:"provider_notice,omitempty"`
	Message          string `json:"message"`
}

func enclaveHandoffOf(status *McpEnclaveStatus) *EnclaveHandoff {
	handoff := &EnclaveHandoff{
		Handoff:          "enclave",
		Address:          status.Address,
		Resource:         status.Resource,
		ResourceMetadata: status.Resource + enclaveResourceMetadataPath,
		EchConfigList:    status.EchConfigList,
		Message:          "This network's MCP enclave serves the whole catalog at its own address, TLS ending inside it. Reconnect there with a token for its resource. A client that can't follow a redirect can run `ur mcp --enclave <network>` under any harness, which also checks the enclave's attestation.",
	}
	if status.Provider == McpEnclaveProviderCathedral {
		handoff.ProviderNotice = McpEnclaveCathedralNotice
	}
	return handoff
}

func writeEnclaveHandoff(w http.ResponseWriter, status *McpEnclaveStatus) {
	handoff := enclaveHandoffOf(status)
	header := w.Header()
	header.Set("Location", status.Address)
	header.Set("Link", fmt.Sprintf("<%s>; rel=\"oauth-protected-resource\"", handoff.ResourceMetadata))
	header.Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", handoff.ResourceMetadata))
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusTemporaryRedirect)
	json.NewEncoder(w).Encode(handoff)
}

// The JSON-RPC messages of a request body: one, or a batch.
type plainFrontMessage struct {
	JsonRpc string          `json:"jsonrpc"`
	Id      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func parsePlainFrontMessages(body []byte) ([]*plainFrontMessage, bool) {
	trimmed := bytes.TrimSpace(body)
	if 0 < len(trimmed) && trimmed[0] == '[' {
		messages := []*plainFrontMessage{}
		if err := json.Unmarshal(trimmed, &messages); err != nil {
			return nil, false
		}
		return messages, true
	}
	message := &plainFrontMessage{}
	if err := json.Unmarshal(trimmed, message); err != nil {
		return nil, false
	}
	return []*plainFrontMessage{message}, true
}

// Whether a message is a birth or carries a recovery code.
func plainFrontRefuses(message *plainFrontMessage) bool {
	if message.Method != "tools/call" {
		return containsJsonKey(message.Params, "recovery_code")
	}
	params := struct {
		Name string `json:"name"`
	}{}
	json.Unmarshal(message.Params, &params)
	return slices.Contains(plainFrontRefusedTools, params.Name) || containsJsonKey(message.Params, "recovery_code")
}

// Whether a JSON value holds key at any depth.
func containsJsonKey(raw []byte, key string) bool {
	if len(raw) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	var walk func(v any) bool
	walk = func(v any) bool {
		switch typed := v.(type) {
		case map[string]any:
			for k, child := range typed {
				if k == key || walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range typed {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(value)
}

// A JSON-RPC error answer of the front's own, to each message of the request
// that has an id.
func writePlainFrontError(w http.ResponseWriter, messages []*plainFrontMessage, message string, data any) {
	type rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data,omitempty"`
	}
	type rpcResponse struct {
		JsonRpc string          `json:"jsonrpc"`
		Id      json.RawMessage `json:"id"`
		Error   *rpcError       `json:"error"`
	}
	responses := []*rpcResponse{}
	for _, m := range messages {
		if len(m.Id) == 0 {
			continue
		}
		responses = append(responses, &rpcResponse{JsonRpc: "2.0", Id: m.Id, Error: &rpcError{Code: plainFrontErrorCode, Message: message, Data: data}})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	switch len(responses) {
	case 0:
		w.WriteHeader(http.StatusAccepted)
	case 1:
		json.NewEncoder(w).Encode(responses[0])
	default:
		json.NewEncoder(w).Encode(responses)
	}
}

// The plain front, behind the access token check.
func newPlainFrontHandler(settings *McpServerSettings, deps *McpEnclaveDependencies) http.Handler {
	defaultClient := &http.Client{Timeout: plainFrontRelayTimeout}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := deps.FrontClient
		if client == nil {
			client = defaultClient
		}
		startTime := time.Now()
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "request body unreadable", http.StatusBadRequest)
			return
		}
		messages, ok := parsePlainFrontMessages(body)
		if !ok {
			http.Error(w, "not a JSON-RPC message", http.StatusBadRequest)
			return
		}
		status := runningEnclaveStatus(r.Context(), deps)
		if !deps.Gates.PlainFront {
			var data any
			if status != nil {
				data = enclaveHandoffOf(status)
			}
			writePlainFrontError(w, messages, "The plain front is not open. Use a client that follows the handoff from https://mcp.bringyour.com, a client with ECH, or `ur mcp --enclave <network>` under any harness.", data)
			return
		}
		if status == nil {
			writePlainFrontError(w, messages, "The network has no running MCP enclave to relay to. Call enclave_status or enclave_create at https://mcp.bringyour.com.", nil)
			return
		}
		for _, message := range messages {
			if plainFrontRefuses(message) {
				writePlainFrontError(w, messages, "The plain front reads every message, so it never carries a birth or a recovery code. Use a session that ends in the enclave: `ur mcp --enclave <network>`, a client with ECH, or one that follows the handoff.", enclaveHandoffOf(status))
				return
			}
		}
		tokenInfo := auth.TokenInfoFromContext(r.Context())
		token, err := mintEnclaveRelayToken(tokenInfo, status.Resource)
		if err != nil {
			glog.Infof("[mcp][front]relay token error\n")
			http.Error(w, "the relay could not sign in at the enclave", http.StatusBadGateway)
			return
		}
		relayCtx, cancel := context.WithTimeout(r.Context(), plainFrontRelayTimeout)
		defer cancel()
		relayRequest, err := http.NewRequestWithContext(relayCtx, http.MethodPost, status.Address, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "the relay could not reach the enclave", http.StatusBadGateway)
			return
		}
		relayRequest.Header.Set("Authorization", "Bearer "+token)
		relayRequest.Header.Set("Content-Type", "application/json")
		relayRequest.Header.Set("Accept", "application/json, text/event-stream")
		relayRequest.Header.Set(PlainFrontHeader, "plain")
		for _, name := range []string{"Mcp-Protocol-Version", "Mcp-Session-Id"} {
			if value := r.Header.Get(name); value != "" {
				relayRequest.Header.Set(name, value)
			}
		}
		response, err := client.Do(relayRequest)
		if err != nil {
			glog.Infof("[mcp][front]relay failed after %v\n", time.Since(startTime))
			http.Error(w, "the relay could not reach the enclave", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		responseBody, err := io.ReadAll(io.LimitReader(response.Body, settings.RequestBodyMaxByteCount+1))
		if err != nil || settings.RequestBodyMaxByteCount < int64(len(responseBody)) {
			http.Error(w, "the enclave's answer was too large to relay", http.StatusBadGateway)
			return
		}
		if containsRecoveryCode(responseBody) {
			glog.Infof("[mcp][front]a result with a recovery code was refused\n")
			writePlainFrontError(w, messages, "The enclave's answer carried a recovery code, which the plain front never carries. Use a session that ends in the enclave.", enclaveHandoffOf(status))
			return
		}
		for _, name := range []string{"Content-Type", "Mcp-Session-Id"} {
			if value := response.Header.Get(name); value != "" {
				w.Header().Set(name, value)
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(response.StatusCode)
		w.Write(responseBody)
		// Wording A's service log: no body, name, id or address
		glog.Infof("[mcp][front]relayed %d in %v\n", response.StatusCode, time.Since(startTime))
	})
}

// Whether an answer, JSON or a stream of JSON events, holds a recovery_code
// key anywhere.
func containsRecoveryCode(body []byte) bool {
	if containsJsonKey(body, "recovery_code") {
		return true
	}
	for _, line := range strings.Split(string(body), "\n") {
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok && containsJsonKey([]byte(strings.TrimSpace(data)), "recovery_code") {
			return true
		}
	}
	return false
}

// A short-lived token for the enclave's audience with the caller's identity
// and scopes, for the front's own session to the enclave.
func mintEnclaveRelayToken(tokenInfo *auth.TokenInfo, resource string) (string, error) {
	if tokenInfo == nil {
		return "", fmt.Errorf("no access token")
	}
	userId, err := server.ParseId(tokenInfo.UserID)
	if err != nil {
		return "", err
	}
	networkId, _ := tokenInfo.Extra["network_id"].(server.Id)
	clientId, _ := tokenInfo.Extra["client_id"].(string)
	principal, _ := tokenInfo.Extra["principal"].(string)
	roles, _ := tokenInfo.Extra["roles"].([]string)
	token, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
		UserId:    userId,
		NetworkId: networkId,
		ClientId:  clientId,
		Audience:  resource,
		Scopes:    tokenInfo.Scopes,
		Principal: principal,
		Roles:     roles,
	})
	return token, err
}

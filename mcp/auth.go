package mcp

// The mcp server as an oauth 2.1 resource server (IDP.md §10).
//
// Every request carries an access token minted by our authorization server for
// THIS resource. The token is verified for signature, issuer, expiry, and
// audience; a token minted for anything else is refused, which is what rfc 8707
// audience binding is for. It is then checked against the end of its
// application, which a person can disconnect at any time (oauth's
// application.go): one issued before the end is refused, and while the mark of
// the end can't be read every token is refused for now, with a 503.
//
// This is a hard cut: network ByJwts and `urn_` api keys are no longer accepted
// here. The mcp spec is explicit that a server must only accept tokens issued
// by its own authorization server and must not accept or transit any others,
// and a platform-wide ByJwt is exactly such an "other" token.
//
// Scopes gate tools: `mcp:read` for lookups, `mcp:fetch` for the egress tool
// that provisions billed clients. An insufficient scope is a 403 with a
// challenge naming what is missing, so a client can step up. `mcp:fetch` is
// taken only while the server's scope settings leave it live: once the Bot
// launch retires it (oauth's mcp_scopes.go), a token's `mcp:fetch` is read as
// absent and the protected resource metadata leaves it out, as the fetch tool
// is no longer listed.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// The canonical resource identifier of this server, and the audience every
// access token must carry. Overridable for tests, which serve on an ephemeral
// port.
var McpResource = "https://mcp.bringyour.com"

const protectedResourceMetadataPath = "/.well-known/oauth-protected-resource"

func ProtectedResourceMetadataUrl() string {
	return McpResource + protectedResourceMetadataPath
}

// Verifies an access token minted for this resource.
//
// The audience is passed explicitly, so a token for another resource cannot
// satisfy this check. The scopes come back on the TokenInfo for the per-tool
// gate below, without those the server's scope settings retire, so no tool
// sees a retired scope a token still carries.
//
// A refusal is the bare auth.ErrInvalidToken. The sdk writes the error's text
// as the 401 body, and the verifier's reason, which can quote the token's own
// header, is for this log and never for the caller.
func verifyAccessToken(ctx context.Context, tokenStr string, req *http.Request, settings *McpServerSettings) (*auth.TokenInfo, error) {
	refuse := func(reason error) (*auth.TokenInfo, error) {
		if glog.V(1) {
			glog.Infof("[mcp]token rejected = %s\n", reason)
		}
		// the sdk maps this to a 401 with the resource metadata challenge
		return nil, auth.ErrInvalidToken
	}

	claims, err := oauth.VerifyAccessToken(tokenStr, McpResource)
	if err != nil {
		return refuse(err)
	}

	// a person can disconnect the application while its token still lives
	unread := false
	if err := settings.CheckApplicationStands(ctx, claims); errors.Is(err, oauth.ErrApplicationUnread) {
		glog.Infof("[mcp]token refused for now = %s\n", err)
		unread = true
	} else if err != nil {
		return refuse(err)
	}

	expiry, err := claims.GetExpirationTime()
	if err != nil || expiry == nil {
		return refuse(fmt.Errorf("no expiry"))
	}

	// a token minted for an agent key ends with the key: its revoke or expiry
	// reaches here within ApiKeyUsableCacheTtl (sidecar DESIGN-MCP.md §51.5)
	if claims.ApiKeyId != nil && !model.ApiKeyUsable(ctx, *claims.ApiKeyId) {
		return refuse(fmt.Errorf("the agent key %s is revoked or expired", *claims.ApiKeyId))
	}

	return &auth.TokenInfo{
		Scopes:     settings.Scopes.LiveScopes(oauth.ParseScope(claims.Scope)),
		Expiration: expiry.Time,
		// prevents session hijacking in the sdk's stateful paths; harmless
		// under stateless, and correct if that ever changes
		UserID: claims.Subject,
		Extra: map[string]any{
			"network_id": claims.NetworkId,
			"principal":  claims.Principal,
			"roles":      claims.Roles,
			"client_id":  claims.ClientId,
			unreadExtra:  unread,
			"api_key_id": claims.ApiKeyId,
		},
	}, nil
}

// Set on a token whose application's end could not be read. The sdk answers a
// verifier's own failure with 500, and a 401 would send the application back to
// the person for a token that may be good, so requireAccessToken answers 503.
const unreadExtra = "application_unread"

func refuseUnreadApplication(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tokenInfo := auth.TokenInfoFromContext(r.Context()); tokenInfo != nil {
			if unread, _ := tokenInfo.Extra[unreadExtra].(bool); unread {
				w.Header().Set("Retry-After", "5")
				http.Error(w, "Please try again.", http.StatusServiceUnavailable)
				return
			}
		}
		handler.ServeHTTP(w, r)
	})
}

// Wraps a handler so every mcp request must present a valid access token.
// `mcp:read` is the floor: it is the least any tool needs, so a token without
// it cannot do anything here and is better refused at the door with a
// challenge that tells the client what to ask for.
func requireAccessToken(handler http.Handler, settings *McpServerSettings) http.Handler {
	return auth.RequireBearerToken(
		func(ctx context.Context, tokenStr string, req *http.Request) (*auth.TokenInfo, error) {
			return verifyAccessToken(ctx, tokenStr, req, settings)
		},
		&auth.RequireBearerTokenOptions{
			ResourceMetadataURL: ProtectedResourceMetadataUrl(),
			Scopes:              []string{oauth.ScopeMcpRead},
			ClockSkew:           settings.AccessTokenClockSkew,
		},
	)(refuseUnreadApplication(handler))
}

// Serves the rfc 9728 document that points clients at our authorization
// server. This is what turns a 401 into a discoverable login. Its scopes are
// those the server takes, under its own scope settings.
//
// The document is public, so any origin may read it, with exactly one
// Access-Control-Allow-Origin: the load balancer answers for the origins on
// its allowlist, and this handler answers "*" for every other origin
// (controller.PublicDocumentCors). The sdk's handler
// (auth.ProtectedResourceMetadataHandler) sends "*" to every origin, which
// beside the load balancer's made two values, and a browser refuses an answer
// with two; so the document is served here, as the sdk serves it otherwise.
func protectedResourceMetadataHandler(settings *McpServerSettings) http.Handler {
	metadata := oauth.McpProtectedResourceMetadata(McpResource)
	document := &oauthex.ProtectedResourceMetadata{
		Resource:               metadata.Resource,
		AuthorizationServers:   metadata.AuthorizationServers,
		ScopesSupported:        settings.Scopes.LiveScopes(metadata.ScopesSupported),
		BearerMethodsSupported: metadata.BearerMethodsSupported,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if controller.PublicDocumentCors(w, r) {
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}

		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(document); err != nil {
				http.Error(w, "Failed to encode metadata", http.StatusInternalServerError)
			}
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// Builds the client session for a tool call from the verified access token.
//
// The model layer reads `session.ClientSession.ByJwt` throughout
// (`AuthNetworkClient` needs the network, `FindProviderLocations` needs the
// session), so the token's claims are turned into an in-memory ByJwt. It is
// never signed and never leaves the process: it is a carrier for the identity
// the token already proved, not a credential.
func clientSessionFromToken(ctx context.Context, req *mcpsdk.CallToolRequest) (*session.ClientSession, error) {
	tokenInfo := auth.TokenInfoFromContext(ctx)
	if tokenInfo == nil {
		return nil, fmt.Errorf("no access token")
	}

	userId, err := server.ParseId(tokenInfo.UserID)
	if err != nil {
		return nil, fmt.Errorf("the token subject is not a user id")
	}

	networkId, _ := tokenInfo.Extra["network_id"].(server.Id)
	if networkId == (server.Id{}) {
		return nil, fmt.Errorf("the token carries no network")
	}

	clientSession := session.NewLocalClientSession(ctx, clientAddress(req), nil)

	principal, _ := tokenInfo.Extra["principal"].(string)
	roles, _ := tokenInfo.Extra["roles"].([]string)

	byJwt := session.NewByJwt(
		networkId,
		userId,
		// the network name is not in the token; the model layer that needs it
		// looks it up, and nothing authorizes on it
		"",
		// a guest network can never authorize (IDP.md §2), so a token always
		// represents a full network
		false,
		false,
	)
	byJwt.Principal = principal
	byJwt.Roles = roles
	clientSession.ByJwt = byJwt
	clientSession.UnsignedIdentity = true
	// an agent key's token: the key's caps hold what the call opens and buys
	if apiKeyId, _ := tokenInfo.Extra["api_key_id"].(*server.Id); apiKeyId != nil {
		clientSession.ApiKeyId = apiKeyId
	}

	return clientSession, nil
}

// client-facing error of nameTokenMembership
const MsgNoNetworkAccess = "This account has no access to the network now."

// Names the membership that the token's person has in a team, as a sign-in's
// credential does: every check of a member's credential reads it, and refuses
// one that names none. To call before a client is opened for the session. An
// error for a person who has no access to the network now.
func nameTokenMembership(clientSession *session.ClientSession) error {
	signIn := model.ResolveNetworkSignIn(clientSession.Ctx, clientSession.ByJwt.UserId, clientSession.ByJwt.NetworkId, server.NowUtc())
	if signIn == nil {
		return errors.New(MsgNoNetworkAccess)
	}
	clientSession.ByJwt.MemberId = signIn.MemberId
	return nil
}

// Reports whether the verified token carries a scope.
func tokenHasScope(ctx context.Context, scope string) bool {
	tokenInfo := auth.TokenInfoFromContext(ctx)
	if tokenInfo == nil {
		return false
	}
	return oauth.HasScope(tokenInfo.Scopes, scope)
}

// Stable, non-secret identity binding for caller-threaded state. The digest
// keeps raw subject/client identifiers out of AEAD additional-data traces.
func tokenStateBinding(ctx context.Context) (string, error) {
	tokenInfo := auth.TokenInfoFromContext(ctx)
	if tokenInfo == nil || tokenInfo.UserID == "" {
		return "", fmt.Errorf("no access token identity")
	}
	networkId, _ := tokenInfo.Extra["network_id"].(server.Id)
	clientId, _ := tokenInfo.Extra["client_id"].(string)
	if networkId == (server.Id{}) || clientId == "" || McpResource == "" {
		return "", fmt.Errorf("access token identity is incomplete")
	}
	return identityStateBinding(tokenInfo.UserID, networkId, clientId, McpResource), nil
}

func identityStateBinding(userId string, networkId server.Id, clientId string, resource string) string {
	binding := fmt.Sprintf("v1\x00%s\x00%s\x00%s\x00%s", userId, networkId, clientId, resource)
	digest := sha256.Sum256([]byte(binding))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// The tool result for a token that authenticated but lacks the scope this tool
// needs. A tool call cannot carry an http status, so the challenge is stated in
// the result text instead: the client is told exactly which scope to request,
// which is what the step-up flow needs.
func insufficientScopeResult(scope string) *mcpsdk.CallToolResult {
	return fetchErrorResult(fmt.Sprintf(
		"This tool requires the %q scope. Re-authorize requesting %q in addition to any scopes already granted.",
		scope,
		scope,
	))
}

func clientAddress(req *mcpsdk.CallToolRequest) string {
	var header http.Header
	if req.Extra != nil {
		header = req.Extra.Header
	}
	if header == nil {
		header = http.Header{}
	}

	// The fleet-standard resolver accepts only X-UR-Forwarded-For. The truthful
	// peer is X-UR-Remote-Addr, which middleware sets from the connection and
	// which stands in for RemoteAddr because tool handlers see only headers.
	httpReq := &http.Request{
		RemoteAddr: header.Get("X-UR-Remote-Addr"),
		Header:     header,
	}
	if resolved, err := session.ResolveClientAddressFromRequest(httpReq); err == nil {
		return resolved
	}
	// no (or unparseable) captured peer — some SDK paths carry no headers
	if remoteAddr := header.Get("X-UR-Remote-Addr"); remoteAddr != "" {
		return remoteAddr
	}
	return "127.0.0.1:0"
}

package mcp

// mcp server assembly, shared by main and tests.
//
// The transport is stateless streamable http:
//   - no session creation, retention, or Mcp-Session-Id validation; every
//     request is self-contained, so any request can go to any replica behind
//     the lb and deploy rotation cannot strand a session
//   - GET and DELETE return 405; responses are plain application/json
//   - protocol 2026-07-28 requests work with no handshake; older clients
//     negotiate down through per-request temporary sessions
//
// The public endpoint is the root of mcp.bringyour.com (see docs/mcp), so the
// mcp handler stays mounted as a catch-all; /status is the warp health check.
//
// One McpServerSettings value configures a server's parts together (settings.go):
// the tools it lists, its instructions, the scopes it reads from a token and the
// scopes its protected resource metadata names all follow the same scope
// settings, so fetch and mcp:fetch are offered, or retired, as one.

import (
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

const McpVersion = "0.0.1"

// Protocol guidance returned to clients at discover/initialize. The threading
// rules are repeated at three levels -- here, in each tool description, and in
// the next_step of every result -- because a caller that has to infer them
// gets them wrong, and the cost of restating them is a few hundred tokens.
const McpInstructions = `URnetwork lets you fetch pages from places across the network's provider footprint.

fetch runs on URnetwork's server, not on your machine. The server loads each page through an exit in the place you choose, so it reads your request, the page and its cookies; the cookies carry the site session, logins included, from call to call. For a page URnetwork shouldn't read, use a proxy from the API with an https:// URL instead. The fetch tool will be removed when URnetwork's Bot launches; providerLocations stays.

Authentication: this server is an OAuth 2.1 protected resource. An unauthenticated request is answered with 401 and a WWW-Authenticate challenge naming the protected resource metadata, which points at the authorization server. Complete the authorization code flow with PKCE and send the resulting access token as an Authorization: Bearer header on every request. Scopes: mcp:read for providerLocations, mcp:fetch for fetch. A tool that needs a scope you were not granted says so; re-authorize requesting that scope in addition to the ones you already hold.

This server keeps no session state between calls. Anything that must persist is returned in the tool result and passed back on the next call. Every result includes a next_step describing exactly what to carry forward. The values are:

1. signed_proxy_id -- the egress that served the request. Pass it back on follow-on calls to keep using the same location instead of opening a new egress client each time. Also keep passing the same location, so the egress can be re-established if it has expired. Reuse guarantees the same location, not the same exit IP.

2. cookies -- the site session (logins, consent). Pass it back unchanged; it is opaque and must not be edited.

3. continuation -- present when a page referenced more resources than fit in one call. Call the same tool again passing continuation to collect the remainder. This is also how a long-running load finishes: each call returns what it completed, and the continuation resumes it.

4. payment_required -- present when the network is out of data and a payment can settle it: a data pack. Sign the payment described in that object and repeat the identical call with the additional argument payment set to the signed payment. The purchase settles inline and the call proceeds. Do not start a separate purchase flow.

Discard these values when you move to an unrelated task; they expire on their own.`

// The guidance once fetch is retired at the Bot launch (oauth.McpScopeSettings;
// Q-OB-23, QD-1498): providerLocations alone, and where fetch went.
const McpInstructionsWithoutFetch = `URnetwork lets you look up where its VPN providers are: providerLocations lists the countries with providers, or searches locations by name.

The fetch tool, which ran on URnetwork's server, was removed when URnetwork's Bot launched; providerLocations stays.

Authentication: this server is an OAuth 2.1 protected resource. An unauthenticated request is answered with 401 and a WWW-Authenticate challenge naming the protected resource metadata, which points at the authorization server. Complete the authorization code flow with PKCE and send the resulting access token as an Authorization: Bearer header on every request. Scope: mcp:read for providerLocations.

This server keeps no session state between calls.`

// Added to McpInstructions where the whole catalog is listed (catalog.go).
const McpCatalogInstructions = `

This server lists all of URnetwork's tools, by the same names as the local ur mcp. providerLocations, proxy_create, proxy_release and usage run here. A tool that works with the person's private data (storage, mail, the record, search, the harness and the rest) doesn't, since this server can't read that data: it answers own_address, with the address of the person's own computer where it runs. Give them that address and ask them to add it to their app as another connector; it asks for their approval on one of their devices. Where the answer has no address, it says what they can do.`

// The instructions a listing-safe client is served (listing_safe.go), or
// every other client's, matching the tools the settings leave live, with
// McpCatalogInstructions added where the catalog is listed.
func mcpInstructionsFor(settings *McpServerSettings, listingSafe bool) string {
	instructions := McpInstructions
	if listingSafe {
		instructions = mcpListingSafeInstructions()
	}
	if !settings.fetchLive() {
		// it names no payment, so it serves a listing-safe client too
		instructions = McpInstructionsWithoutFetch
	}
	if McpCatalogListed() {
		instructions += McpCatalogInstructions
	}
	return instructions
}

// Creates the mcp server with middleware and tools registered, the enclave
// tools (where the catalog is listed) on the defaults: every agent gate
// closed.
func newMcpServer(settings *McpServerSettings) *mcpsdk.Server {
	return newMcpServerFor(settings, false)
}

// The server a listing-safe client is served (listing_safe.go), or every
// other client's, on the default enclave dependencies.
func newMcpServerFor(settings *McpServerSettings, listingSafe bool) *mcpsdk.Server {
	return newMcpServerWith(settings, DefaultMcpEnclaveDependencies(), listingSafe)
}

// Creates the mcp server with middleware and tools registered, the enclave
// tools on deps: the server a listing-safe client is served
// (listing_safe.go), or every other client's.
func newMcpServerWith(settings *McpServerSettings, deps *McpEnclaveDependencies, listingSafe bool) *mcpsdk.Server {
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "urnetwork-mcp",
		Version: McpVersion,
	}, &mcpsdk.ServerOptions{
		Instructions: mcpInstructionsFor(settings, listingSafe),
	})

	// recovery must be first (outermost), see middleware.go
	mcpServer.AddReceivingMiddleware(
		createRecoveryMiddleware(),
		createMetricsMiddleware(),
		createLoggingMiddleware(),
	)

	registerTools(mcpServer, settings, deps.Places, listingSafe)
	// the enclave's tools are listed only where the catalog is, in place of
	// their rows' own answers (enclave_create, enclave_status, enclave_stop
	// and disclosure_ack)
	if McpCatalogListed() {
		registerEnclaveTools(mcpServer, deps, listingSafe)
	}

	return mcpServer
}

// The handler that serves everyone mcpServer.
func newMcpHandlerFunc(mcpServer *mcpsdk.Server, settings *McpServerSettings) http.HandlerFunc {
	return newMcpHandlerFuncFor(mcpServer, nil, settings)
}

// Wraps the mcp server in a stateless streamable http handler.
// Each request is served the server its client is served: the listing-safe
// server to a store's OAuth client on the allowlist, the other to everyone
// else (listing_safe.go). The access token is verified before the server is
// chosen, so the choice reads the token's client. A nil listing-safe server
// serves everyone the other.
func newMcpHandlerFuncFor(mcpServer *mcpsdk.Server, listingSafeServer *mcpsdk.Server, settings *McpServerSettings) http.HandlerFunc {
	mcpHandler := mcpsdk.NewStreamableHTTPHandler(
		func(req *http.Request) *mcpsdk.Server {
			if listingSafeServer != nil && listingSafeContext(req.Context()) {
				return listingSafeServer
			}
			return mcpServer
		},
		&mcpsdk.StreamableHTTPOptions{
			Stateless: true,
			// plain json responses; nothing here streams mid-request
			JSONResponse: true,
			// cancel handler work (db calls) when the client goes away
			PropagateRequestCancellation: true,
			// this is a public server behind the tls-terminating lb, not a
			// local server, so dns rebinding protection does not apply. With
			// the protection on, any deployment that proxies to the service
			// over loopback would 403.
			DisableLocalhostProtection: true,
		},
	)

	// every mcp request must present an access token minted for this resource
	// (IDP.md §10). The middleware emits the 401 and the WWW-Authenticate
	// challenge that points a client at the authorization server.
	authorizedHandler := requireAccessToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		if info != nil {
			networkId, _ := info.Extra["network_id"].(server.Id)
			key, _ := info.Extra["api_key_id"].(*server.Id)
			if key != nil && networkId != (server.Id{}) {
				work := &controller.X402ComputeWork{NetworkId: networkId, ApiKeyId: key, ListingSafe: listingSafeContext(r.Context()), Resource: "/mcp"}
				work.Handler(mcpHandler).ServeHTTP(w, r)
				return
			}
		}
		mcpHandler.ServeHTTP(w, r)
	}), settings)

	return func(w http.ResponseWriter, r *http.Request) {
		if settings.RequestBodyMaxByteCount < r.ContentLength {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, settings.RequestBodyMaxByteCount)

		// tool handlers only see headers (`req.Extra.Header`). Thread the
		// connection remote address through as a header for the client
		// address fallback in auth.go. Set unconditionally so a caller
		// cannot spoof it.
		r.Header.Set("X-UR-Remote-Addr", r.RemoteAddr)
		authorizedHandler.ServeHTTP(w, r)
	}
}

// The service's http routes: the warp health check plus the mcp endpoint,
// which is mounted as a catch-all because the published endpoint is the root
// of the mcp host (see docs/mcp). The server runs under the defaults, the
// process's mcp scope settings among them.
func Routes() []*router.Route {
	return routesWithSettings(DefaultMcpServerSettings())
}

// The service's routes on the given enclave dependencies, under the default
// settings.
func RoutesWith(deps *McpEnclaveDependencies) []*router.Route {
	return routesWith(DefaultMcpServerSettings(), deps)
}

// The routes of a server under settings, the enclave tools on the defaults.
func routesWithSettings(settings *McpServerSettings) []*router.Route {
	return routesWith(settings, DefaultMcpEnclaveDependencies())
}

// The routes of a server under settings, the enclave tools on deps.
func routesWith(settings *McpServerSettings, deps *McpEnclaveDependencies) []*router.Route {
	mcpHandlerFunc := newMcpHandlerFuncFor(newMcpServerWith(settings, deps, false), newMcpServerWith(settings, deps, true), settings)
	metadataHandler := protectedResourceMetadataHandler(settings)

	return []*router.Route{
		router.NewRoute("GET", "/status", router.WarpStatus),
		// rfc 9728: unauthenticated by definition -- it is what a client reads
		// after the 401 to discover where to log in, so it must precede the
		// authenticated catch-all
		router.NewRoute("GET", "/\\.well-known/oauth-protected-resource", metadataHandler.ServeHTTP),
		router.NewRoute("OPTIONS", "/\\.well-known/oauth-protected-resource", metadataHandler.ServeHTTP),
		router.NewRoute("*", ".*", mcpHandlerFunc),
	}
}

// The http server settings the service runs with. With stateless json
// responses the write timeout is also the ceiling on a tool call, which the
// fetch tool budgets itself against.
func HttpServerOptions() server.HttpServerOptions {
	return server.HttpServerOptions{
		ReadTimeout:           15 * time.Second,
		WriteTimeout:          30 * time.Second,
		IdleTimeout:           5 * time.Minute,
		ShutdownTimeout:       60 * time.Second,
		KeepaliveDrainTimeout: 10 * time.Second,
	}
}

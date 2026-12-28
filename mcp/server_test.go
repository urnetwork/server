// Runs mcp handlers behind explicitly owned in-process test servers.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	urSession "github.com/urnetwork/server/session"
)

// Allows isolated lifecycle tests to supply a handler and an exact deadline
// without evaluating authentication configuration or touching shared fixtures.
type mcpTestServerOptions struct {
	createHandler func(context.Context) http.Handler
	closeContext  func() (context.Context, context.CancelFunc)
	listen        func() (net.Listener, error)
}

// Starts the production mcp assembly on an ephemeral listener acquired before
// route setup can panic or Goexit. Returns its url and retryable cleanup.
func startTestServer(t testing.TB, options ...mcpTestServerOptions) (string, func()) {
	var settings mcpTestServerOptions
	if 0 < len(options) {
		settings = options[0]
	}
	ctx, cancelRoutes := context.WithCancel(context.Background())
	var listener net.Listener
	var owner *server.TestHttpServer
	complete := false
	defer func() {
		if !complete {
			cancelRoutes()
			if listener != nil {
				if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					t.Errorf("partial mcp listener cleanup: %v", err)
				}
			}
		}
	}()
	var err error
	if settings.listen != nil {
		listener, err = settings.listen()
	} else {
		listener, err = net.Listen("tcp", "localhost:0")
	}
	if err != nil {
		t.Fatalf("listen on mcp test port: %v", err)
	}
	var handler http.Handler
	if settings.createHandler != nil {
		handler = settings.createHandler(ctx)
	} else {
		handler = router.NewRouter(ctx, Routes())
	}
	owner = server.NewTestHttpServer(ctx, listener, &http.Server{Handler: handler})
	cleanup := func() {
		var shutdownCtx context.Context
		var cancel context.CancelFunc
		if settings.closeContext != nil {
			shutdownCtx, cancel = settings.closeContext()
		} else {
			shutdownCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		}
		defer cancel()
		defer cancelRoutes()
		if err := owner.CloseAndWait(shutdownCtx); err != nil {
			t.Errorf("mcp test server did not join: %v", err)
		}
	}
	complete = true
	return fmt.Sprintf("http://%s", listener.Addr().String()), cleanup
}

func TestMcpRequestBodyLimit(t *testing.T) {
	settings := DefaultMcpServerSettings()
	request := httptest.NewRequest(
		http.MethodPost,
		"/",
		strings.NewReader(strings.Repeat("x", int(settings.RequestBodyMaxByteCount)+1)),
	)
	recorder := httptest.NewRecorder()

	newMcpHandlerFunc(newMcpServer(settings), settings).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusRequestEntityTooLarge)
	}
}

// A network and an access token for it, carrying the given scopes.
//
// The token is minted by the real authorization server code with this
// resource's audience, so the tests exercise the same verification path
// production does rather than a stub.
func mintTestAccessToken(t testing.TB, ctx context.Context, scopes []string) (string, server.Id, server.Id) {
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("mcptest-%s", networkId)
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)

	accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
		UserId:    userId,
		NetworkId: networkId,
		ClientId:  "https://claude.ai/mcp",
		Audience:  McpResource,
		Scopes:    scopes,
	})
	if err != nil {
		t.Fatalf("Failed to mint an access token: %v", err)
	}

	return accessToken, networkId, userId
}

// Connects an mcp client bearing an access token with the given scopes.
func connectAuthedTestClient(
	t testing.TB,
	ctx context.Context,
	serverUrl string,
	scopes []string,
) *mcpsdk.ClientSession {
	accessToken, _, _ := mintTestAccessToken(t, ctx, scopes)
	return connectTestClientWithToken(t, ctx, serverUrl, accessToken)
}

func connectTestClientWithToken(
	t testing.TB,
	ctx context.Context,
	serverUrl string,
	accessToken string,
) *mcpsdk.ClientSession {
	header := http.Header{}
	header.Set("Authorization", fmt.Sprintf("Bearer %s", accessToken))

	client := mcpsdk.NewClient(&mcpsdk.Implementation{
		Name:    "test-client",
		Version: "1.0.0",
	}, nil)

	clientSession, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint: serverUrl,
		HTTPClient: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &headerRoundTripper{
				header: header,
				base:   http.DefaultTransport,
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Failed to connect: %v", err)
	}

	return clientSession
}

// Adds fixed headers to every outgoing request.
type headerRoundTripper struct {
	header http.Header
	base   http.RoundTripper
}

func (self *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// per the RoundTripper contract, do not mutate the original request
	req = req.Clone(req.Context())
	for name, values := range self.header {
		req.Header.Del(name)
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	return self.base.RoundTrip(req)
}

func TestProvidersList(t *testing.T) {
	// The providers connect from 0.0.0.x, which no ip override covers, so
	// their lookups read the GeoLite2 database, which a config home may not
	// have: the repository's synthetic empty one stands in, and knows no
	// address.
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		ctx := context.Background()
		clientSession := connectAuthedTestClient(t, ctx, serverURL, []string{oauth.ScopeMcpRead})
		defer clientSession.Close()

		// ensure providerLocations is an available tool
		toolsResult, err := clientSession.ListTools(ctx, nil)
		connect.AssertEqual(t, err, nil)

		found := false
		for _, tool := range toolsResult.Tools {
			if tool.Name == "providerLocations" {
				found = true
				break
			}
		}
		connect.AssertEqual(t, found, true)

		/**
		 * No provider locations found
		 */

		model.UpdateClientLocations(ctx, 30*time.Minute)

		result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "providerLocations",
			// passing empty should fetch a list of available countries
			Arguments: map[string]any{
				"query": "",
			},
		})
		connect.AssertEqual(t, err, nil)
		// summary text plus the mirrored structured json
		connect.AssertEqual(t, len(result.Content), 2)

		textContent, ok := result.Content[0].(*mcpsdk.TextContent)
		connect.AssertEqual(t, ok, true)

		connect.AssertEqual(t, strings.Contains(textContent.Text, MsgNoProviderLocations), true)

		/**
		 * Setup location group
		 */

		country := &model.Location{
			LocationType: model.LocationTypeCountry,
			Country:      "United States",
			CountryCode:  "us",
		}
		model.CreateLocation(ctx, country)

		city := &model.Location{
			LocationType: model.LocationTypeCity,
			City:         "Palo Alto",
			Region:       "California",
			Country:      "United States",
			CountryCode:  "us",
		}
		model.CreateLocation(ctx, city)

		connect.AssertEqual(t, city.CountryLocationId, country.LocationId)

		createLocationGroup := &model.LocationGroup{
			Name:     model.StrongPrivacyLaws,
			Promoted: true,
			MemberLocationIds: []server.Id{
				city.CityLocationId,
				city.RegionLocationId,
				city.CountryLocationId,
			},
		}

		model.CreateLocationGroup(ctx, createLocationGroup)

		/**
		 * Setup providers
		 */
		clientSessions := map[server.Id]*urSession.ClientSession{}
		n := 16

		for i := range n {
			networkId := server.NewId()

			userId := server.NewId()
			guestMode := false
			isPro := false

			clientSession := urSession.Testing_CreateClientSession(
				ctx,
				urSession.NewByJwt(
					networkId,
					userId,
					fmt.Sprintf("network%d", i),
					guestMode,
					isPro,
				),
			)

			clientId := server.NewId()

			clientSessions[clientId] = clientSession

			model.Testing_CreateDevice(
				ctx,
				networkId,
				server.NewId(),
				clientId,
				"",
				"",
			)

			handlerId := model.CreateNetworkClientHandler(ctx)
			connectionId, _, _, _, err := model.ConnectNetworkClient(
				ctx,
				clientId,
				// use a unique ip per connection
				fmt.Sprintf("0.0.0.%d:0", i),
				handlerId,
			)
			connect.AssertEqual(t, err, nil)

			secretKeys := map[model.ProvideMode][]byte{
				model.ProvideModePublic: make([]byte, 32),
			}

			model.SetProvide(ctx, clientId, secretKeys)

			model.SetConnectionLocation(ctx, connectionId, city.LocationId, &model.ConnectionLocationScores{})

			// A provider is only advertised on current evidence that it still
			// carries traffic, and that it egresses from the country it claims.
			// Both are measured, so a fixture that skips them describes a
			// provider nothing has ever probed: UpdateClientScores fails it
			// closed and the location it sits in never meets the bar, which
			// leaves the search with nothing to return. Measured now, because
			// each record is only read inside its own freshness window.
			model.SetProviderEgressHealth(ctx, &model.ProviderEgressHealth{
				ClientId:   clientId,
				OKCount:    131,
				Total:      131,
				MeasuredAt: server.NowUtc(),
			})
			model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  city.LocationId,
				CountryCode: "us",
				Verdict:     "verified",
				ObservedAt:  server.NowUtc(),
			})
			// Every location list lists only modern supply (FP2-MODERN.md),
			// so the probe measured each provider modern just now: a sealed
			// post-quantum session that advertised resizable windows.
			server.Raise(model.RecordProviderModernEvidence(ctx, clientId, model.ProviderModernEvidence{
				E2eNegotiated:             true,
				KeyExchange:               "X25519MLKEM768",
				PostQuantum:               true,
				WindowAdvertised:          true,
				MaxReceiveWindowByteCount: 4 * 1024 * 1024,
				ObservedAt:                server.NowUtc(),
			}))

			// Insert speed and latency test records directly to satisfy reliability requirements
			// UpdateClientScores penalizes clients without these tests, causing them to be excluded.
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
                    INSERT INTO network_client_speed (connection_id, bytes_per_second)
                    VALUES ($1, $2)
                    `,
					connectionId,
					int64(100*1024*1024), // 100 MB/s
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`
                    INSERT INTO network_client_latency (connection_id, latency_ms)
                    VALUES ($1, $2)
                    `,
					connectionId,
					20, // 20ms
				))
			})

			clientAddressHash, _, err := clientSession.ClientAddressHashPort()
			connect.AssertEqual(t, err, nil)
			stats := &model.ClientReliabilityStats{
				ConnectionEstablishedCount: 1,
				ProvideEnabledCount:        1,
				ReceiveMessageCount:        1,
				ReceiveByteCount:           1024,
				SendMessageCount:           1,
				SendByteCount:              1024,
			}
			model.AddClientReliabilityStatsRange(
				ctx,
				networkId,
				clientId,
				clientAddressHash,
				server.NowUtc().Add(-13*time.Hour),
				server.NowUtc(),
				stats,
			)
		}

		model.UpdateClientReliabilityScores(ctx, server.NowUtc(), true)
		model.UpdateClientScores(ctx, 5*time.Second, 1)
		model.UpdateClientLocations(ctx, 30*time.Minute)

		// call providerLocations tool. The query argument is optional now,
		// so omit it to fetch the available countries
		result, err = clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "providerLocations",
			Arguments: map[string]any{},
		})
		connect.AssertEqual(t, err, nil)

		connect.AssertEqual(t, len(result.Content), 2)

		textContent, ok = result.Content[0].(*mcpsdk.TextContent)
		connect.AssertEqual(t, ok, true)

		expectedCount := 1
		expectedMsg := fmt.Sprintf(MsgFoundProviderLocations, expectedCount)
		connect.AssertEqual(t, strings.Contains(textContent.Text, expectedMsg), true)

		// the second content block mirrors the structured output as json
		jsonContent, ok := result.Content[1].(*mcpsdk.TextContent)
		connect.AssertEqual(t, ok, true)

		out := &ProviderLocationsResult{}
		err = json.Unmarshal([]byte(jsonContent.Text), out)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(out.Locations), expectedCount)
		connect.AssertEqual(t, out.Locations[0].Name, "United States")

		// the structured content is also set
		connect.AssertEqual(t, result.StructuredContent != nil, true)
	})
}

func TestStatelessTransport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		ctx := context.Background()

		// stateless mode does not offer the standalone sse stream. The request
		// is authorized first, so this asserts the transport behavior rather
		// than tripping the 401 that an anonymous GET now gets
		accessToken, _, _ := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead})
		request, err := http.NewRequest(http.MethodGet, serverURL, nil)
		connect.AssertEqual(t, err, nil)
		request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", accessToken))
		response, err := http.DefaultClient.Do(request)
		connect.AssertEqual(t, err, nil)
		response.Body.Close()
		connect.AssertEqual(t, response.StatusCode, http.StatusMethodNotAllowed)

		// independent clients can call without any shared server state
		for range 2 {
			clientSession := connectAuthedTestClient(t, ctx, serverURL, []string{oauth.ScopeMcpRead})

			toolsResult, err := clientSession.ListTools(ctx, nil)
			connect.AssertEqual(t, err, nil)

			// every tool is listed to every client, with the annotations the
			// connectors directory requires
			toolNames := map[string]bool{}
			for _, tool := range toolsResult.Tools {
				toolNames[tool.Name] = true
				connect.AssertEqual(t, tool.Annotations != nil, true)
				connect.AssertEqual(t, tool.Annotations.Title != "", true)
			}
			connect.AssertEqual(t, toolNames["providerLocations"], true)
			connect.AssertEqual(t, toolNames["fetch"], true)

			clientSession.Close()
		}
	})
}

// The resource server refuses anything that is not one of its own access
// tokens. This is the cut-over guarantee: a platform ByJwt or an api key is
// exactly the "other token" the mcp spec says must not be accepted here.
func TestRejectsNonOauthCredentials(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()
		networkName := fmt.Sprintf("mcpcut-%s", networkId)
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		byJwt := urSession.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign()

		refused := []string{
			// a full platform credential, which used to work here
			byJwt,
			// an api key
			"urn_invalid",
			"not-a-token",
		}

		for _, credential := range refused {
			status := mcpStatusWithAuth(t, serverURL, fmt.Sprintf("Bearer %s", credential))
			connect.AssertEqual(t, status, http.StatusUnauthorized)
		}

		// no credential at all is refused the same way, and the challenge tells
		// the client where to authorize
		response := mcpResponseWithAuth(t, serverURL, "")
		defer response.Body.Close()
		connect.AssertEqual(t, response.StatusCode, http.StatusUnauthorized)
		challenge := response.Header.Get("WWW-Authenticate")
		connect.AssertEqual(t, strings.Contains(challenge, "resource_metadata="), true)
		connect.AssertEqual(t, strings.Contains(challenge, ProtectedResourceMetadataUrl()), true)
	})
}

// A token minted for a different resource must not work here, which is the
// rfc 8707 audience binding.
func TestRejectsTokenForAnotherResource(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("mcpaud-%s", networkId), userId)

		otherToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
			UserId:    userId,
			NetworkId: networkId,
			ClientId:  "https://claude.ai/mcp",
			Audience:  "https://other.bringyour.com",
			Scopes:    []string{oauth.ScopeMcpRead},
		})
		connect.AssertEqual(t, err, nil)

		status := mcpStatusWithAuth(t, serverURL, fmt.Sprintf("Bearer %s", otherToken))
		connect.AssertEqual(t, status, http.StatusUnauthorized)
	})
}

// The protected resource metadata is what a client reads after the 401, so it
// must be reachable without a token.
func TestProtectedResourceMetadataIsPublic(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		response, err := http.Get(serverURL + "/.well-known/oauth-protected-resource")
		connect.AssertEqual(t, err, nil)
		defer response.Body.Close()
		connect.AssertEqual(t, response.StatusCode, http.StatusOK)

		metadata := &oauth.ProtectedResourceMetadata{}
		connect.AssertEqual(t, json.NewDecoder(response.Body).Decode(metadata), nil)
		connect.AssertEqual(t, metadata.Resource, McpResource)
		connect.AssertEqual(t, metadata.AuthorizationServers[0], oauth.Issuer())
		// offline_access is never a resource requirement, per the mcp spec
		connect.AssertEqual(t, oauth.HasScope(metadata.ScopesSupported, oauth.ScopeOfflineAccess), false)
	})
}

// A token that authenticated but lacks a tool's scope gets a tool error naming
// the scope to request, rather than a blanket failure.
func TestToolScopeIsEnforced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverURL, cleanup := startTestServer(t)
		defer cleanup()

		ctx := context.Background()
		// read scope only: enough for the transport, not enough for fetch
		clientSession := connectAuthedTestClient(t, ctx, serverURL, []string{oauth.ScopeMcpRead})
		defer clientSession.Close()

		result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "fetch",
			Arguments: map[string]any{
				"url": "https://example.com/",
			},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.IsError, true)

		text := ""
		for _, content := range result.Content {
			if textContent, ok := content.(*mcpsdk.TextContent); ok {
				text += textContent.Text
			}
		}
		connect.AssertEqual(t, strings.Contains(text, oauth.ScopeMcpFetch), true)
	})
}

// Issues a bare mcp request with the given Authorization header and returns the
// status, for the cases where the failure is at the transport rather than in a
// tool result.
func mcpStatusWithAuth(t testing.TB, serverUrl string, authorization string) int {
	response := mcpResponseWithAuth(t, serverUrl, authorization)
	defer response.Body.Close()
	return response.StatusCode
}

func mcpResponseWithAuth(t testing.TB, serverUrl string, authorization string) *http.Response {
	request, err := http.NewRequest(
		http.MethodPost,
		serverUrl,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
	)
	if err != nil {
		t.Fatalf("Failed to build a request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("Failed to send a request: %v", err)
	}
	return response
}

// Starts the routes of a server under settings, as startTestServer starts
// Routes'.
func startTestServerWithSettings(t testing.TB, settings *McpServerSettings) (string, func()) {
	return startTestServer(t, mcpTestServerOptions{
		createHandler: func(ctx context.Context) http.Handler {
			return router.NewRouter(ctx, routesWithSettings(settings))
		},
	})
}

// Installs an issuer and a fresh mcp signer key in place of auth.yml's, so a
// test mints and verifies its own tokens wherever it runs. Returns what puts
// both back.
func installMcpTestIssuer(t testing.TB) func() {
	popIssuer := oauth.Testing_SetIssuer("https://auth.mcp.example")
	popSignerKeys := oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetMcp))
	return func() {
		popSignerKeys()
		popIssuer()
	}
}

// The defaults with fetch live, as before the Bot launch, or retired, as the
// launch sets them (oauth.McpScopeSettings; Q-OB-23, QD-1498).
func fetchTestSettings(fetchEnabled bool) *McpServerSettings {
	settings := DefaultMcpServerSettings()
	settings.Scopes = &oauth.McpScopeSettings{FetchEnabled: fetchEnabled}
	return settings
}

// The names of the tools the server lists, as a set.
func listedToolSet(t testing.TB, clientSession *mcpsdk.ClientSession) map[string]bool {
	toolNames := map[string]bool{}
	for _, name := range listedToolNames(t, clientSession) {
		toolNames[name] = true
	}
	return toolNames
}

// Fetch is on until the Bot launch, and a server follows the scope settings
// its process installed, the issuer's, so the two never disagree.
func TestMcpServerSettingsFollowTheProcessScopeSettings(t *testing.T) {
	settings := DefaultMcpServerSettings()
	connect.AssertEqual(t, settings.Scopes.FetchEnabled, true)
	connect.AssertEqual(t, settings.fetchLive(), true)

	restore := oauth.SetMcpScopeSettings(&oauth.McpScopeSettings{FetchEnabled: false})
	defer restore()
	retired := DefaultMcpServerSettings()
	connect.AssertEqual(t, retired.fetchLive(), false)
	// a copy: the server's settings do not move with a later install
	restore()
	connect.AssertEqual(t, retired.fetchLive(), false)
	connect.AssertEqual(t, DefaultMcpServerSettings().fetchLive(), true)
}

// With the setting on and the catalog's gate off, the server lists fetch beside
// providerLocations alone and gives the fetch instructions, as before the Bot
// launch; a token's mcp:fetch is taken, and the metadata names it. The
// enclave's tools are listed with the catalog (TestCatalogGateOnListsEveryRow).
func TestLiveFetchToolAndScopeAreUnchanged(t *testing.T) {
	defer Testing_SetMcpCatalogListed(false)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		settings := fetchTestSettings(true)
		serverUrl, cleanup := startTestServerWithSettings(t, settings)
		defer cleanup()

		ctx := context.Background()
		accessToken, _, _ := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		clientSession := connectTestClientWithToken(t, ctx, serverUrl, accessToken)
		defer clientSession.Close()

		connect.AssertEqual(t, listedToolSet(t, clientSession), map[string]bool{
			"providerLocations": true,
			"fetch":             true,
		})
		connect.AssertEqual(t, clientSession.InitializeResult().Instructions, McpInstructions)

		tokenInfo, err := verifyAccessToken(ctx, accessToken, nil, settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, tokenInfo.Scopes, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})

		connect.AssertEqual(t, protectedResourceMetadataScopes(t, settings), []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		// with the catalog listed it names the enclave's scope too, which the
		// tools listed then need (sidecar DESIGN-MCP.md §51.4)
		defer Testing_SetMcpCatalogListed(true)()
		connect.AssertEqual(t, protectedResourceMetadataScopes(t, settings), []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch, oauth.ScopeMcpEnclave})
	})
}

// With fetch retired, tools/list lacks fetch, even for a token that carries
// mcp:fetch, and keeps providerLocations; the instructions say fetch went.
func TestRetiredFetchIsNotListed(t *testing.T) {
	defer Testing_SetMcpCatalogListed(false)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverUrl, cleanup := startTestServerWithSettings(t, fetchTestSettings(false))
		defer cleanup()

		ctx := context.Background()
		clientSession := connectAuthedTestClient(t, ctx, serverUrl, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		defer clientSession.Close()

		connect.AssertEqual(t, listedToolSet(t, clientSession), map[string]bool{
			"providerLocations": true,
		})
		instructions := clientSession.InitializeResult().Instructions
		connect.AssertEqual(t, instructions, McpInstructionsWithoutFetch)
		connect.AssertEqual(t, strings.Contains(instructions, oauth.ScopeMcpFetch), false)
		connect.AssertEqual(t, strings.Contains(instructions, "signed_proxy_id"), false)
	})
}

// With fetch retired, a token that carries mcp:fetch is read without it, and
// the protected resource metadata no longer names it. What it still names is
// what the listed tools need: the enclave's scope with the catalog alone.
func TestRetiredFetchScopeIsReadAsAbsent(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		settings := fetchTestSettings(false)
		ctx := context.Background()
		accessToken, _, _ := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})

		tokenInfo, err := verifyAccessToken(ctx, accessToken, nil, settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, tokenInfo.Scopes, []string{oauth.ScopeMcpRead})
		connect.AssertEqual(t, oauth.HasScope(tokenInfo.Scopes, oauth.ScopeMcpFetch), false)

		connect.AssertEqual(t, protectedResourceMetadataScopes(t, settings), []string{oauth.ScopeMcpRead, oauth.ScopeMcpEnclave})

		defer Testing_SetMcpCatalogListed(false)()
		connect.AssertEqual(t, protectedResourceMetadataScopes(t, settings), []string{oauth.ScopeMcpRead})
	})
}

// With fetch retired, a call to fetch is refused as the sdk refuses any tool it
// does not have, before a handler runs, even for a token that carries
// mcp:fetch.
func TestRetiredFetchCallIsAnUnknownTool(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverUrl, cleanup := startTestServerWithSettings(t, fetchTestSettings(false))
		defer cleanup()

		ctx := context.Background()
		clientSession := connectAuthedTestClient(t, ctx, serverUrl, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		defer clientSession.Close()

		result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "fetch",
			Arguments: map[string]any{
				"url": "https://example.com/",
			},
		})
		connect.AssertEqual(t, result == nil, true)
		wireErr := &jsonrpc.Error{}
		connect.AssertEqual(t, errors.As(err, &wireErr), true)
		connect.AssertEqual(t, wireErr.Code, int64(jsonrpc.CodeInvalidParams))
		connect.AssertEqual(t, wireErr.Message, `unknown tool "fetch"`)

		// any other name the server lacks is answered the same way
		_, err = clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "noSuchTool",
			Arguments: map[string]any{},
		})
		unknownErr := &jsonrpc.Error{}
		connect.AssertEqual(t, errors.As(err, &unknownErr), true)
		connect.AssertEqual(t, unknownErr.Code, wireErr.Code)
		connect.AssertEqual(t, unknownErr.Message, `unknown tool "noSuchTool"`)
	})
}

// With fetch retired, providerLocations still answers a token with mcp:read.
func TestRetiredFetchKeepsProviderLocations(t *testing.T) {
	// as TestProvidersList: lookups read the repository's synthetic GeoLite2
	// database, which a config home may not have
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer installMcpTestIssuer(t)()
		serverUrl, cleanup := startTestServerWithSettings(t, fetchTestSettings(false))
		defer cleanup()

		ctx := context.Background()
		clientSession := connectAuthedTestClient(t, ctx, serverUrl, []string{oauth.ScopeMcpRead})
		defer clientSession.Close()

		model.UpdateClientLocations(ctx, 30*time.Minute)

		result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "providerLocations",
			Arguments: map[string]any{
				"query": "",
			},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.IsError, false)
		// summary text plus the mirrored structured json
		connect.AssertEqual(t, len(result.Content), 2)
		textContent, ok := result.Content[0].(*mcpsdk.TextContent)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, textContent.Text, MsgNoProviderLocations)
		connect.AssertEqual(t, result.StructuredContent != nil, true)
	})
}

// The scopes the protected resource metadata names under settings.
func protectedResourceMetadataScopes(t testing.TB, settings *McpServerSettings) []string {
	recorder := httptest.NewRecorder()
	protectedResourceMetadataHandler(settings).ServeHTTP(
		recorder,
		httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil),
	)
	connect.AssertEqual(t, recorder.Code, http.StatusOK)
	metadata := &oauth.ProtectedResourceMetadata{}
	connect.AssertEqual(t, json.Unmarshal(recorder.Body.Bytes(), metadata), nil)
	connect.AssertEqual(t, metadata.Resource, McpResource)
	return metadata.ScopesSupported
}

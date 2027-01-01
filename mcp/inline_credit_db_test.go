// The hosted transport must answer payment refusals at the HTTP boundary,
// even though the enclave tool normally returns a JSON-RPC result.
package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// Reach the same stopped-chain decision as the orchestrator before launch.
type pausedMcpLaunch struct {
	*fakeMcpEnclaveOrchestrator
}

// A paused launch makes no provider call.
func (self *pausedMcpLaunch) Create(ctx context.Context, args *McpEnclaveCreateArgs) (*McpEnclaveStatus, error) {
	_, err := sidecarcontroller.ComputeCreditForWork(ctx, &sidecarcontroller.ComputeCreditNeed{NetworkId: args.NetworkId, Paused: true})
	if err != nil {
		return nil, err
	}
	return self.fakeMcpEnclaveOrchestrator.Create(ctx, args)
}

// The listing-safe response has neither price nor payment terms.
func TestHostedInlineCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		restore, err := oauth.Testing_InstallSigner()
		server.Raise(err)
		defer restore()
		defer Testing_SetMcpCatalogListed(true)()
		defer oauth.Testing_SetListingSafeClients("curated")()
		network, user := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, network, "hostedcredit", user)
		key, _, err := model.CreateAgentKeyForNetwork(ctx, network, "launch", nil)
		server.Raise(err)
		launch := &pausedMcpLaunch{fakeMcpEnclaveOrchestrator: newFakeMcpEnclaveOrchestrator(McpEnclaveProviderCathedral)}
		deps := &McpEnclaveDependencies{
			Orchestrator: launch, Plans: &fakeTeamPlans{teams: map[server.Id]bool{network: true}},
			Networks:    &fakeAgentNetworks{agentOnly: map[server.Id]bool{network: true}},
			Disclosures: &fakeDisclosures{acknowledgments: []*DisclosureAcknowledgment{{NetworkId: network, DisclosureId: McpEnclaveCathedralDisclosure}}},
			Places:      &fakeAssistantPlaces{addresses: map[server.Id]*model.AssistantAddresses{}},
		}
		settings := testStandingApplicationSettings()
		handler := newMcpHandlerFuncFor(newMcpServerWith(settings, deps, false), newMcpServerWith(settings, deps, true), settings)
		for client, reason := range map[string]string{"regular": controller.X402ComputeReasonPaused, "curated": "plan_or_balance_short"} {
			launch.statuses[network] = &McpEnclaveStatus{
				State: McpEnclaveStateStarting,
				PendingBirth: func(identity string, id *server.Id) bool {
					return identity == client && id != nil && *id == key
				},
			}
			access, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
				NetworkId: network, UserId: user, ClientId: client, Audience: McpResource, ApiKeyId: &key,
				Scopes: []string{oauth.ScopeMcpRead, oauth.ScopeMcpEnclave},
			})
			server.Raise(err)
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"enclave_create","arguments":{}}}`
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			r.Header.Set("Authorization", "Bearer "+access)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusPaymentRequired || !strings.Contains(w.Body.String(), reason) || strings.Contains(w.Body.String(), "jsonrpc") || w.Header().Get(controller.X402V2PaymentRequiredHeader) != "" {
				tb.Fatalf("expected %s without terms, got %d", reason, w.Code)
			}
		}
		if len(launch.creates) != 0 {
			tb.Fatal("attempted to launch while paused")
		}
	})
}

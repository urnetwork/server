// The compute host joins the hosted mcp routes to the credit ledger.
// This test keeps the ledger dependency out of the hosted mcp package.
package computehost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/mcp"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
)

// A Team network with one pending birth. A retry from the original
// client and key reaches admission again before any launch can start.
type pausedMcpLaunch struct {
	mcp.McpEnclaveOrchestrator
	mcp.TeamPlans
	mcp.Disclosures
	networkId server.Id
	clientId  string
	apiKeyId  server.Id
	attempts  atomic.Int32
	launched  atomic.Bool
}

// The test network has no person to approve the launch.
func (self *pausedMcpLaunch) AgentOnly(ctx context.Context, networkId server.Id) (bool, error) {
	return networkId == self.networkId, nil
}

// The network already has the required plan.
func (self *pausedMcpLaunch) HasLiveTeamPlan(ctx context.Context, networkId server.Id) (bool, error) {
	return networkId == self.networkId, nil
}

// Only the original caller can resume the pending birth.
func (self *pausedMcpLaunch) Status(ctx context.Context, networkId server.Id) (*mcp.McpEnclaveStatus, error) {
	return &mcp.McpEnclaveStatus{
		State: mcp.McpEnclaveStateStarting,
		PendingBirth: func(clientId string, apiKeyId *server.Id) bool {
			return networkId == self.networkId && clientId == self.clientId && apiKeyId != nil && *apiKeyId == self.apiKeyId
		},
	}, nil
}

// The network has accepted the sole provider's disclosure.
func (self *pausedMcpLaunch) Acknowledged(ctx context.Context, networkId server.Id, id string) (*mcp.DisclosureAcknowledgment, error) {
	if networkId != self.networkId || id != mcp.McpEnclaveCathedralDisclosure {
		return nil, nil
	}
	return &mcp.DisclosureAcknowledgment{NetworkId: networkId, DisclosureId: id}, nil
}

// Use the same provider choice as a hosted birth.
func (self *pausedMcpLaunch) Providers(ctx context.Context) []string {
	return []string{mcp.McpEnclaveProviderCathedral}
}

// A resumed request still has to clear the credit check before launch.
func (self *pausedMcpLaunch) Create(ctx context.Context, args *mcp.McpEnclaveCreateArgs) (*mcp.McpEnclaveStatus, error) {
	self.attempts.Add(1)
	_, err := sidecarcontroller.ComputeCreditForWork(ctx, &sidecarcontroller.ComputeCreditNeed{NetworkId: args.NetworkId, Paused: true})
	if err != nil {
		return nil, err
	}
	self.launched.Store(true)
	return &mcp.McpEnclaveStatus{State: mcp.McpEnclaveStateStarting}, nil
}

// The listing-safe response has neither price nor payment terms.
func TestHostedInlineCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		restore, err := oauth.Testing_InstallSigner()
		server.Raise(err)
		defer restore()
		defer mcp.Testing_SetMcpCatalogListed(true)()
		defer oauth.Testing_SetListingSafeClients("curated")()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "hostedcredit", userId)
		apiKeyId, _, err := model.CreateAgentKeyForNetwork(ctx, networkId, "launch", nil)
		server.Raise(err)
		for _, clientId := range []string{"regular", "curated"} {
			deps := mcp.DefaultMcpEnclaveDependencies()
			launch := &pausedMcpLaunch{
				McpEnclaveOrchestrator: deps.Orchestrator,
				TeamPlans:              deps.Plans,
				Disclosures:            deps.Disclosures,
				networkId:              networkId,
				clientId:               clientId,
				apiKeyId:               apiKeyId,
			}
			deps.Orchestrator = launch
			deps.Plans = launch
			deps.Networks = launch
			deps.Disclosures = launch
			handler := router.NewRouter(ctx, mcp.RoutesWith(deps))
			access, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
				NetworkId: networkId, UserId: userId, ClientId: clientId, Audience: mcp.McpResource, ApiKeyId: &apiKeyId,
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

			if w.Code != http.StatusPaymentRequired || w.Header().Get(controller.X402V2PaymentRequiredHeader) != "" {
				tb.Fatalf("%s expected 402 without terms, got %d", clientId, w.Code)
			}
			if attempts := launch.attempts.Load(); attempts != 1 || launch.launched.Load() {
				tb.Fatalf("%s expected one stopped admission, got %d attempts and launched=%t", clientId, attempts, launch.launched.Load())
			}
			var refusal struct {
				Error   string
				Reason  string
				Accepts json.RawMessage
			}
			// Only a single refusal can be sent, with no protocol envelope or trailing result.
			if !json.Valid(w.Body.Bytes()) {
				tb.Fatalf("%s expected a single json response", clientId)
			}
			decoder := json.NewDecoder(w.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&refusal); err != nil {
				tb.Fatalf("%s malformed refusal: %v", clientId, err)
			}
			if clientId == "curated" {
				if refusal.Reason != "plan_or_balance_short" || refusal.Error != oauth.ListingSafeShortText || refusal.Accepts != nil {
					tb.Fatal("expected the listing-safe refusal with no payment fields")
				}
			} else if refusal.Reason != controller.X402ComputeReasonPaused || refusal.Error == "" || string(refusal.Accepts) != "[]" {
				tb.Fatal("expected paused credit with an empty offer list")
			}
		}
	})
}

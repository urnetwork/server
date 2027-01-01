//go:build sidecar_pending

// Real enclave HTTP admission, the month reservation and the ledger. Only
// the identity assertion, work and external settlement are local stand-ins.
package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcpenclave"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// A verified test identity. The endpoint checks its audience and network.
type x402TestEnclaveIdentity struct{ claims *mcpenclave.TokenClaims }

// No caller-supplied key or network is accepted by the tool.
func (self *x402TestEnclaveIdentity) Verify(ctx context.Context, token string) (*mcpenclave.TokenClaims, error) {
	return self.claims, nil
}

// A paid retry commits one reserve and a single credit lot. The same
// request with enough credit must not ask the facilitator a second time.
func TestX402AgentInlineCredit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		setPlayTestProcessEnv(tb)
		env := operator.GlobalEnv()
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		facilitator := newX402AgentTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(oauth.Testing_SetListingSafeClients("curated"))
		network, user := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, network, "inlinecredit", user)
		testComputeSpendableSale.open(network)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, "inlinecredit", false, false))
		newKey := func(name string, limit float64) string {
			key, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: name, Agent: &model.AgentKeyPolicyArgs{PaymentCapUsd: &limit}}, owner)
			if err != nil || key == nil || key.Error != nil {
				tb.Fatal("missing key")
			}
			return key.Id.String()
		}
		base, low := newKey("base", 10), newKey("low", 5)
		settings := sidecarmodel.DefaultComputeLedgerSettings()
		settings.MonthReserveTime = time.Hour
		need := &sidecarcontroller.ComputeEnclaveReserveRequest{
			NetworkId: network, EnclaveId: server.NewId(), PricePerHourNanoUsd: model.UsdToNanoCents(5.01),
			Source: sidecarmodel.ComputeReserveSourcePerson, At: server.NowUtc(),
		}
		performed := 0
		tool := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			answer, err := sidecarcontroller.ComputeEnclaveReserveMonth(env, r.Context(), settings, need)
			if err != nil || answer.Unfunded {
				http.Error(w, "unfunded", http.StatusForbidden)
				return
			}
			if answer.Made {
				performed++
			}
			w.WriteHeader(http.StatusOK)
		})
		const resource = "https://enclave.example"
		claims := &mcpenclave.TokenClaims{NetworkId: network.String(), ClientId: "normal", ApiKeyId: base, Audience: []string{resource}, Expiry: server.NowUtc().Add(time.Hour)}
		handler := mcpenclave.NewEndpoint(&mcpenclave.EndpointConfig{
			NetworkId: network.String(), Resource: resource, Verifier: &x402TestEnclaveIdentity{claims: claims},
			Mcp: tool, InlineCredit: X402EnclaveCredit, Now: server.NowUtc,
		})
		call := func(payment string) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, mcpenclave.McpPath, nil)
			r.Header.Set("Authorization", "Bearer fixture")
			if payment != "" {
				r.Header.Set(X402V1PaymentHeader, payment)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		plain := func(reason string) {
			tb.Helper()
			w := call("")
			if w.Code != http.StatusPaymentRequired || w.Header().Get(X402V2PaymentRequiredHeader) != "" || !strings.Contains(w.Body.String(), reason) {
				tb.Fatalf("expected refusal %s with no offer, got %d", reason, w.Code)
			}
		}
		claims.ClientId = "curated"
		plain("plan_or_balance_short")
		claims.ClientId = "normal"
		claims.ApiKeyId = low
		plain(X402ComputeReasonPaymentCap)
		claims.ApiKeyId = base
		pause := func(revision int) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
                    UPDATE compute_chain_stop SET revision=$1,
                        set_time=CASE WHEN $1::bigint>0 THEN now() END,
                        incident_id=CASE WHEN $1::bigint>0 THEN 'fixture' ELSE '' END,
                        recorded_by=CASE WHEN $1::bigint>0 THEN 'fixture' ELSE '' END,
                        reason=CASE WHEN $1::bigint>0 THEN 'fixture' ELSE '' END
                    WHERE singleton
                `, revision))
			})
		}
		pause(1)
		plain(X402ComputeReasonPaused)
		pause(0)
		quote := call("")
		if quote.Code != http.StatusPaymentRequired || quote.Header().Get(X402V2PaymentRequiredHeader) == "" || !strings.Contains(quote.Body.String(), "10000000") {
			tb.Fatalf("two-step offer missing, status %d", quote.Code)
		}
		connect.AssertEqual(tb, performed, 0)
		connect.AssertEqual(tb, facilitator.calls.Load(), int64(0))
		payment := x402AgentTestPayment(tb, "10000000")
		w := call(payment)
		if w.Code != http.StatusOK || w.Header().Get(X402V1PaymentResponseHeader) == "" {
			tb.Fatalf("paid retry returned %d without a receipt", w.Code)
		}
		connect.AssertEqual(tb, call(payment).Code, http.StatusOK)
		connect.AssertEqual(tb, call("").Code, http.StatusOK)
		connect.AssertEqual(tb, performed, 1)
		connect.AssertEqual(tb, facilitator.calls.Load(), int64(2))
		server.Db(ctx, func(conn server.PgConn) {
			var lots int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM compute_lot WHERE market=$1 AND network_id=$2`, int16(sidecarmodel.ComputeMarketX402), network).Scan(&lots))
			connect.AssertEqual(tb, lots, 1)
		})
	})
}

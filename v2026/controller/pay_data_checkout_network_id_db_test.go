package controller

// POST /pay/data/checkout buys data for a network by its name, without signing
// in, so anyone may call it with any network's name. Its answer must not carry
// the id of the network the name resolves to, which is not the caller's to
// learn; the checkout itself still carries the network to the webhook. Through
// the handler's own wrapper (api/handlers.PayDataCheckout), against the
// database and a fake Stripe API, with synthetic names, ids and addresses. The
// USDC twin, through the API router, is
// api/pay_data_network_id_route_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// An anonymous card checkout for another network's name is started, and its
// answer carries the checkout url but no network id.
func TestPayDataCheckoutAnswersNoNetworkId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		stripeApi := newStripePixCheckoutTestApi(t)
		cryptoTestResetLimiters()
		ctx := context.Background()

		networkId := server.NewId()
		networkName := fmt.Sprintf("cardnet%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
		model.Testing_CreateNetwork(ctx, networkId, networkName, server.NewId())

		body, err := json.Marshal(map[string]any{
			"item_id":      StripeItemData1Tib,
			"provider":     PayDataProviderStripe,
			"network_name": networkName,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/pay/data/checkout", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.9:4000"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.WrapWithInputNoAuth(PayDataCheckout, w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /pay/data/checkout = %d: %s", w.Code, w.Body.String())
		}

		var checkout map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &checkout); err != nil {
			t.Fatalf("%s: %s", err, w.Body.String())
		}
		// the checkout was started for the network the name resolves to
		if checkout["error"] != nil || checkout["url"] == nil || checkout["url"] == "" {
			t.Fatalf("checkout = %s", w.Body.String())
		}
		form, made := stripeApi.last()
		if made != 1 || form.Get("client_reference_id") != networkId.String() {
			t.Fatalf("the checkout does not carry the named network (%d sessions): %v", made, form)
		}
		if _, ok := checkout["network_id"]; ok {
			t.Fatalf("an anonymous checkout for a network name carries network_id: %s", w.Body.String())
		}
		if strings.Contains(strings.ToLower(w.Body.String()), strings.ToLower(networkId.String())) {
			t.Fatalf("an anonymous checkout for a network name carries the network's id: %s", w.Body.String())
		}
	})
}

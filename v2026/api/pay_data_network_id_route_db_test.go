package api

// POST /pay/data/solana-intent buys data for a network by its name, without
// signing in, so anyone may call it with any network's name. The answer may
// repeat the name as stored, which the caller gave, but must not carry the
// network's id, which is not the caller's to learn. Through the router the API
// serves, against the database, with synthetic names, ids and addresses. The
// card checkout's twin is controller/pay_data_checkout_network_id_db_test.go,
// which needs the controller's Stripe seams.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// An anonymous USDC quote for another network's name is made, and its answer
// names the network but carries no network id.
func TestPayDataSolanaIntentAnswersNoNetworkId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// the packs as pro.yml sells them, so the quote needs no pro.yml
		every := []string{model.DataRailCard, model.DataRailCrypto, model.DataRailX402, model.DataRailGamma}
		t.Cleanup(model.Testing_SetDataCodeSkus(
			model.ProDataCodeSku{Sku: "data_1tib", Data: model.Tib, PriceUsd: 3, Rails: every},
		))

		networkId := server.NewId()
		networkName := fmt.Sprintf("solintent%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
		model.Testing_CreateNetwork(ctx, networkId, networkName, server.NewId())

		// a Solana Pay reference, 32 random bytes in base58, as every client
		// makes one
		referenceKey := server.NewId()
		referenceKeyTail := server.NewId()
		reference := base58.Encode(append(referenceKey[:], referenceKeyTail[:]...))
		body, err := json.Marshal(map[string]any{
			"item_id":      "data_1tib",
			"network_name": strings.ToUpper(networkName),
			"reference":    reference,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/pay/data/solana-intent", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.8:4000"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.NewRouter(ctx, Routes()).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /pay/data/solana-intent = %d: %s", w.Code, w.Body.String())
		}

		var quote map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &quote); err != nil {
			t.Fatalf("%s: %s", err, w.Body.String())
		}
		// the quote was made, for the network the name resolves to
		if quote["error"] != nil || quote["reference"] != reference || quote["network_name"] != networkName {
			t.Fatalf("quote = %s", w.Body.String())
		}
		if intent := model.GetSolanaPaymentIntent(ctx, reference); intent == nil || intent.NetworkId != networkId {
			t.Fatalf("the intent was not made for the named network: %+v", intent)
		}
		if _, ok := quote["network_id"]; ok {
			t.Fatalf("an anonymous quote for a network name carries network_id: %s", w.Body.String())
		}
		if strings.Contains(strings.ToLower(w.Body.String()), strings.ToLower(networkId.String())) {
			t.Fatalf("an anonymous quote for a network name carries the network's id: %s", w.Body.String())
		}
	})
}

package api

// POST /pay/data/solana-status answers anyone who holds a payment reference,
// and a data pack's reference is on the chain for anyone to read: a Solana Pay
// wallet attaches it to the transfer, and a buyer paying by hand sends it as
// the memo. So the answer must not name the network the pack is for, or it
// links the payer's wallet to that network. Through the router the API serves,
// against the database, with synthetic names, ids and addresses.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// An anonymous status read of another network's open data pack intent answers
// its state, and names neither the network nor its id.
func TestPayDataSolanaStatusNamesNoNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		networkId := server.NewId()
		networkName := fmt.Sprintf("solstatus%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
		model.Testing_CreateNetwork(ctx, networkId, networkName, server.NewId())

		// the reference the payer's wallet put on the chain: a Solana Pay
		// reference, 32 random bytes in base58, as every client makes one
		referenceKey := server.NewId()
		referenceKeyTail := server.NewId()
		reference := base58.Encode(append(referenceKey[:], referenceKeyTail[:]...))
		if err := model.CreateSolanaPaymentIntentForNetwork(ctx, reference, networkId, 3.000202, "data_1tib", server.NowUtc().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}

		body, err := json.Marshal(map[string]any{"reference": reference})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/pay/data/solana-status", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.7:4000"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.NewRouter(ctx, Routes()).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /pay/data/solana-status = %d: %s", w.Code, w.Body.String())
		}

		var status map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
			t.Fatalf("%s: %s", err, w.Body.String())
		}
		// the page still reads the state of its payment
		if status["status"] != "pending" || status["item_id"] != "data_1tib" {
			t.Fatalf("status = %s", w.Body.String())
		}
		for _, field := range []string{"network_name", "network_id"} {
			if _, ok := status[field]; ok {
				t.Fatalf("an anonymous status read of an on-chain reference carries %s: %s", field, w.Body.String())
			}
		}
		answer := strings.ToLower(w.Body.String())
		for _, value := range []string{networkName, networkId.String()} {
			if strings.Contains(answer, strings.ToLower(value)) {
				t.Fatalf("an anonymous status read of an on-chain reference names the network (%s): %s", value, w.Body.String())
			}
		}
	})
}

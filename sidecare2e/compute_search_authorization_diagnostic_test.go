//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_ledger_diagnostics && sidecar_search_payment_diagnostics

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// CTEST-M13-06's public broker authorization boundary. The unpaid offer comes
// from the search world's gateway. The test then sends the authorization request
// itself, with an enrolled device's token and DPoP proof, through the world's
// proxy to the normal compute host, whose signer signs it. It ends before a
// payment is submitted.
func TestE2eSearchAuthorizationThroughComputeHost(t *testing.T) {
	runComputeSearchCase(t, 10*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		searcher := world.addSearchers(ctx, "search-authorizer", 1)[0]

		offer := searchAuthorizationOffer(ctx, t, world.parallel)
		amount, err := strconv.ParseUint(offer.Amount, 10, 64)
		if err != nil || amount == 0 {
			t.Fatalf("read fixture offer amount: %v", err)
		}
		asset, err := sidecar.ParseWebSearchAddress(offer.Asset)
		if err != nil || asset != world.line.Asset || offer.Network != world.line.Network {
			t.Fatalf("the offer does not name the policy's chain and asset: %v", err)
		}
		payee, err := sidecar.ParseWebSearchAddress(offer.PayTo)
		if err != nil {
			t.Fatal(err)
		}
		nonce := sha256.Sum256([]byte(t.Name() + " fixture nonce"))
		settings := sidecar.DefaultWebSearchSettings()
		sealed, answerKey, err := sidecar.WebSearchSealPayee(world.line.SignerKey, &protocol.SearchPayee{
			PayTo: payee[:], Nonce: nonce[:],
		}, &sidecar.WebSearchSealBinding{Amount: amount, Asset: asset, Network: offer.Network}, settings)
		if err != nil {
			t.Fatal(err)
		}

		deviceClient := searcher.device.Sidecar()
		requestId := sidecar.NewId()
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ComputeSearchAuthorizeRequest{
			CatalogVersion: 1, RequestId: requestId.Bytes(), Attempt: 1, SealedPayee: sealed,
			Amount: amount, Asset: asset[:], Network: offer.Network,
		})
		if err != nil {
			t.Fatal(err)
		}
		target := world.origin + "/v1/search/authorize"
		post := func(token, proof string) (int, []byte) {
			t.Helper()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/x-protobuf")
			if token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("DPoP", proof)
			}
			response, err := world.apiClient().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			const cap = 64 << 10
			answer, err := io.ReadAll(io.LimitReader(response.Body, cap+1))
			if err != nil || cap < len(answer) {
				t.Fatalf("read compute response: %d bytes, %v", len(answer), err)
			}
			return response.StatusCode, answer
		}
		if status, _ := post("", ""); status != http.StatusUnauthorized {
			t.Fatalf("unauthenticated search authorization status %d, want 401", status)
		}
		searcher.requireBalance(ctx, "after the unauthenticated request", 0, 0)
		token, err := deviceClient.ServiceToken(ctx, world.origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		prove, err := deviceClient.DpopSigner()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(token))
		proof, err := prove(http.MethodPost, target, base64.RawURLEncoding.EncodeToString(digest[:]))
		if err != nil {
			t.Fatal(err)
		}

		status, answer := post(token, proof)
		if status != http.StatusOK {
			var refusal struct{ Code, Reason string }
			if err := json.Unmarshal(answer, &refusal); err != nil {
				t.Fatalf("enrolled search authorization returned HTTP %d and no typed refusal", status)
			}
			t.Fatalf("enrolled search authorization returned HTTP %d, code=%q reason=%q, want a sealed authorization",
				status, refusal.Code, refusal.Reason)
		}
		reply := &protocol.ComputeSearchAuthorizeResponse{}
		if err := proto.Unmarshal(answer, reply); err != nil || len(reply.GetSealedAuthorization()) == 0 {
			t.Fatalf("read the broker's sealed authorization: %v", err)
		}
		authorization, err := sidecar.WebSearchOpenAuthorization(answerKey, reply.GetSealedAuthorization())
		if err != nil {
			t.Fatalf("open the broker's authorization: %v", err)
		}
		if authorization.GetValue() != amount || !bytes.Equal(authorization.GetTo(), payee[:]) ||
			!bytes.Equal(authorization.GetFrom(), world.line.Payer[:]) || !bytes.Equal(authorization.GetNonce(), nonce[:]) {
			t.Fatal("the opened authorization did not match the offered payment")
		}
		minuteS, ok := sidecar.WebSearchWindowMinute(settings, authorization.GetValidAfterS(), authorization.GetValidBeforeS())
		minute, now := time.Unix(minuteS, 0), world.clock.Now()
		if !ok || minute.Before(now.Add(-settings.WindowSkew)) || now.Add(settings.WindowSkew).Before(minute) ||
			!now.Before(time.Unix(authorization.GetValidBeforeS(), 0)) {
			t.Fatal("the opened authorization is outside the current window")
		}
		transfer, err := sidecar.WebSearchTransferDigest(&sidecar.WebSearchEip712Domain{
			Name: world.line.AssetName, Version: world.line.AssetVersion,
			ChainId: world.line.ChainId, VerifyingContract: asset,
		}, authorization)
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := sidecar.WebSearchRecoverSigner(transfer, authorization.GetSignature())
		if err != nil || recovered != world.line.Payer {
			t.Fatalf("the opened authorization did not recover to the policy's payer: %v", err)
		}
		// The network's price is held for it, and the gateway was paid nothing.
		searcher.requireBalance(ctx, "authorized and not paid", 0, searchFixturePrice)
		if settlements := world.parallel.Settlements(); len(settlements) != 0 {
			t.Fatalf("the gateway settled %d payments nobody submitted", len(settlements))
		}
	})
}

// Asks the gateway for one search without a payment and reads its offer.
func searchAuthorizationOffer(ctx context.Context, t testing.TB, parallel *computetest.FakeParallel) *computetest.FakeParallelOffer {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"objective":      "Locate the public observatory",
		"search_queries": []string{"synthetic observatory"},
		"mode":           "fast",
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parallel.SearchUrl(), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := parallel.HttpClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	offer, err := computetest.FakeParallelReadChallenge(response.Header.Get("PAYMENT-REQUIRED"))
	requests := parallel.Requests()
	if response.StatusCode != http.StatusPaymentRequired || err != nil || offer == nil ||
		len(requests) != 1 || requests[0].Offer == nil || requests[0].Offer.PayTo != offer.PayTo || requests[0].Payment != nil {
		t.Fatalf("the fixture did not produce one unpaid offer: status=%d requests=%d challenge=%v", response.StatusCode, len(requests), err)
	}
	return offer
}

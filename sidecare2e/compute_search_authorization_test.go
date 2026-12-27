//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The search authorization route on the wire, called without the shipped client: whom the broker signs a payment for
// and whom it refuses.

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
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// CTEST-M13-06's public authorization route on the wire, without the shipped client: the offer is the one the gateway's
// 402 names, the request crosses the public origin with the device's own token and proof, and what the broker answers
// opens for that device alone to a signature by the policy's payer over exactly the offered payment. No token and an
// altered one are refused before the signer hears of them. The broker takes the exchange's token as its proof, and reads
// none per request yet (QD-1239). Nothing is submitted.
func TestE2eSearchAuthorizationThroughComputeHost(t *testing.T) {
	runComputeSearchCase(t, 4*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		searcher := world.addSearchers(ctx, "search-authorizer", 1)[0]
		offer := searchAuthorizationOffer(ctx, t, world.parallel)
		amount, err := strconv.ParseUint(offer.Amount, 10, 64)
		if err != nil || amount != searchFixtureAmount {
			t.Fatalf("the gateway asked for %q, want %d: %v", offer.Amount, searchFixtureAmount, err)
		}
		asset, err := sidecar.ParseWebSearchAddress(offer.Asset)
		if err != nil || asset != world.line.Asset || offer.Network != world.line.Network {
			t.Fatalf("the gateway's offer names another chain or asset than the policy: %+v, %v", offer, err)
		}
		payee, err := sidecar.ParseWebSearchAddress(offer.PayTo)
		if err != nil {
			t.Fatal(err)
		}
		nonce := searchFixtureBytes(t.Name() + " nonce")
		settings := sidecar.DefaultWebSearchSettings()
		sealed, answerKey, err := sidecar.WebSearchSealPayee(world.line.SignerKey, &protocol.SearchPayee{PayTo: payee[:], Nonce: nonce},
			&sidecar.WebSearchSealBinding{Engine: sidecar.WebSearchEngineParallel, Amount: amount, Asset: asset, Network: offer.Network}, settings)
		if err != nil {
			t.Fatal(err)
		}
		requestId := sidecar.NewId()
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ComputeSearchAuthorizeRequest{
			CatalogVersion: 1, RequestId: requestId.Bytes(), Attempt: 1, AgentId: searcher.agentId.Bytes(), SealedPayee: sealed,
			Amount: amount, Asset: asset[:], Network: offer.Network, Engine: sidecar.WebSearchEngineParallel,
		})
		if err != nil {
			t.Fatal(err)
		}

		core := searcher.device.Sidecar()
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
			const answerMaxByteCount = 64 * 1024
			answer, err := io.ReadAll(io.LimitReader(response.Body, answerMaxByteCount+1))
			if err != nil || answerMaxByteCount < len(answer) {
				t.Fatalf("read the broker's answer: %d bytes, %v", len(answer), err)
			}
			return response.StatusCode, answer
		}
		token, err := core.ServiceToken(ctx, world.origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		prove, err := core.DpopSigner()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(token))
		proof, err := prove(http.MethodPost, target, base64.RawURLEncoding.EncodeToString(digest[:]))
		if err != nil {
			t.Fatal(err)
		}
		signed := strings.LastIndexByte(token, '.') + 1
		altered := token[:signed] + strings.Repeat("A", len(token)-signed)
		if status, _ := post("", ""); status != http.StatusUnauthorized {
			t.Fatalf("a request with no token was answered %d", status)
		}
		if status, _ := post(altered, proof); status != http.StatusUnauthorized {
			t.Fatalf("a token with another signature was answered %d", status)
		}
		status, answer := post(token, proof)
		if status != http.StatusOK {
			t.Fatalf("the enrolled device's request was answered %d: %.300q", status, answer)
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
			!bytes.Equal(authorization.GetFrom(), world.line.Payer[:]) || !bytes.Equal(authorization.GetNonce(), nonce) {
			t.Fatal("the opened authorization is of another payment than the gateway offered")
		}
		now := world.clock.Now()
		minuteS, ok := sidecar.WebSearchWindowMinute(settings, authorization.GetValidAfterS(), authorization.GetValidBeforeS())
		if minute := time.Unix(minuteS, 0); !ok || minute.Before(now.Add(-settings.WindowSkew)) || now.Add(settings.WindowSkew).Before(minute) ||
			!now.Before(time.Unix(authorization.GetValidBeforeS(), 0)) {
			t.Fatalf("the opened authorization stands from %d to %d at %d", authorization.GetValidAfterS(), authorization.GetValidBeforeS(), now.Unix())
		}
		transfer, err := sidecar.WebSearchTransferDigest(&sidecar.WebSearchEip712Domain{
			Name: world.line.AssetName, Version: world.line.AssetVersion, ChainId: world.line.ChainId, VerifyingContract: asset,
		}, authorization)
		if err != nil {
			t.Fatal(err)
		}
		if recovered, err := sidecar.WebSearchRecoverSigner(transfer, authorization.GetSignature()); err != nil || recovered != world.line.Payer {
			t.Fatalf("the authorization is not signed by the policy's payer: %v", err)
		}
		// one admission, held and not spent
		searcher.requireBalance(ctx, "after one authorization", 0, searchFixturePrice)
	})
}

// The unpaid gateway's price for one search, from its own 402 answer.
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

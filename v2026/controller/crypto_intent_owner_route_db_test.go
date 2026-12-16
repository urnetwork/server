package controller_test

// A crypto invoice's refund code is the bearer proof that claims its
// payment's refund, and its status token reads it. POST /pay/data/crypto-intent
// takes no credential, yet for a named network it handed out the network's
// open invoice for the same coin and pack to anyone who named the network:
// with a new status token, its address and amount, and its refund code. A
// network's name is no credential, so a second caller naming it now gets an
// invoice of its own, and the first invoice, its token and its refund code
// stay with the caller that started it, who reads it again by its status
// token. POST /pay/crypto/intent hands the open invoice out again to the
// network's credential, which may serve many people (an Embed network's app
// users): it now comes without its refund code, which only the creator's
// token reads. Served through the api's real route table (api.Routes()), as
// a client calls it. Needs the test database and pro.yml.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type cryptoOwnerTestInvoice struct {
	IntentId     string          `json:"intent_id"`
	StatusToken  string          `json:"status_token"`
	RefundCode   string          `json:"refund_code"`
	Delivery     string          `json:"delivery"`
	Address      string          `json:"address"`
	AmountAtomic string          `json:"amount_atomic"`
	Memo         string          `json:"memo"`
	Error        *moneyTestError `json:"error"`
}

type cryptoOwnerTestStatus struct {
	IntentId   string `json:"intent_id"`
	Status     string `json:"status"`
	RefundCode string `json:"refund_code"`
}

// Serves an anonymous POST from remoteAddr through the real router.
func cryptoOwnerTestPost(ctx context.Context, f *moneyRouteFixture, remoteAddr string, path string, body any) *httptest.ResponseRecorder {
	return cryptoOwnerTestPostAs(ctx, f, remoteAddr, "", path, body)
}

// The same with a bearer token when token is not "".
func cryptoOwnerTestPostAs(ctx context.Context, f *moneyRouteFixture, remoteAddr string, token string, path string, body any) *httptest.ResponseRecorder {
	bodyBytes, err := json.Marshal(body)
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bodyBytes)).WithContext(ctx)
	r.RemoteAddr = remoteAddr
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	controller.MoneyIdempotencyTestResetLimiters()
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

func TestDataCryptoIntentForANamedNetworkIsNeverAnotherCallersInvoice(t *testing.T) {
	controller.MoneyIdempotencyTestSkipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		controller.CryptoIntentOwnerTestUseCrypto(t, ctx)
		const buyerAddr = "198.51.100.21:4000"
		const otherAddr = "203.0.113.77:4000"

		for _, asset := range []string{model.CryptoAssetXmr, model.CryptoAssetUsdcSolana} {
			body := map[string]any{
				"asset":             asset,
				"item_id":           controller.StripeItemData1Tib,
				"network_name":      f.networkName,
				"shows_refund_code": true,
			}
			buyer := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" buyer", cryptoOwnerTestPost(ctx, f, buyerAddr, "/pay/data/crypto-intent", body))
			if buyer.Error != nil || buyer.Delivery != model.CryptoDeliveryNetwork || buyer.RefundCode == "" {
				t.Fatalf("%s: the buyer's invoice was %+v", asset, buyer)
			}

			// another caller names the same network, coin and pack
			other := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" other caller", cryptoOwnerTestPost(ctx, f, otherAddr, "/pay/data/crypto-intent", body))
			if other.Error != nil || other.Delivery != model.CryptoDeliveryNetwork {
				t.Fatalf("%s: the other caller's invoice was %+v", asset, other)
			}
			if other.IntentId == buyer.IntentId {
				t.Errorf("%s: a caller naming the network was handed the buyer's invoice %s", asset, buyer.IntentId)
			}
			if other.RefundCode == buyer.RefundCode {
				t.Errorf("%s: a caller naming the network was handed the buyer's refund code", asset)
			}
			// where to pay and how much: a pool coin's address is the
			// invoice's own, a USDC invoice's amount and memo are
			if other.Address == buyer.Address && other.AmountAtomic == buyer.AmountAtomic && other.Memo == buyer.Memo {
				t.Errorf("%s: a caller naming the network was handed the buyer's payment target (%s, %s, %q)", asset, buyer.Address, buyer.AmountAtomic, buyer.Memo)
			}
			if extra := moneyTestCount(t, ctx, `SELECT COALESCE(cardinality(extra_status_token_hashes), 0) FROM crypto_payment_intent WHERE intent_id = $1`, server.RequireParseId(buyer.IntentId)); extra != 0 {
				t.Errorf("%s: the buyer's invoice holds %d status tokens of other callers", asset, extra)
			}

			// the other caller's token does not read the buyer's invoice
			otherRead := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" other status", cryptoOwnerTestPost(ctx, f, otherAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    buyer.IntentId,
				"status_token": other.StatusToken,
			}))
			if otherRead.Status != controller.CryptoPaymentStatusUnknown || otherRead.RefundCode != "" {
				t.Errorf("%s: the other caller's token read the buyer's invoice: %+v", asset, otherRead)
			}

			// the buyer still reads its own invoice, and its refund code, by
			// its status token
			own := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" buyer status", cryptoOwnerTestPost(ctx, f, buyerAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    buyer.IntentId,
				"status_token": buyer.StatusToken,
			}))
			if own.IntentId != buyer.IntentId || own.Status != controller.CryptoPaymentStatusPending || own.RefundCode != buyer.RefundCode {
				t.Errorf("%s: the buyer's own token read %+v, want its pending invoice %s with its refund code", asset, own, buyer.IntentId)
			}
		}
	})
}

func TestCryptoIntentHandedOutAgainNeverCarriesItsRefundCode(t *testing.T) {
	controller.MoneyIdempotencyTestSkipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		controller.CryptoIntentOwnerTestUseCrypto(t, ctx)
		// two people's apps on one network: two devices, two client tokens
		clientToken := func(name string) string {
			deviceId, clientId := server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, f.networkId, deviceId, clientId, name, "test")
			return session.NewByJwt(f.networkId, f.userId, f.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
		}
		creatorToken := clientToken("synthetic creator")
		secondToken := clientToken("synthetic second")
		const creatorAddr = "198.51.100.31:4000"
		const secondAddr = "203.0.113.31:4000"

		for _, asset := range []string{model.CryptoAssetXmr, model.CryptoAssetUsdcSolana} {
			body := map[string]any{
				"asset":             asset,
				"item_id":           controller.StripeItemData1Tib,
				"shows_refund_code": true,
			}
			creator := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" creator", cryptoOwnerTestPostAs(ctx, f, creatorAddr, creatorToken, "/pay/crypto/intent", body))
			if creator.Error != nil || creator.RefundCode == "" {
				t.Fatalf("%s: the creator's invoice was %+v", asset, creator)
			}

			// the network's open invoice for the coin and pack, handed out again
			second := moneyTestAnswer[map[string]any](t, asset+" second client", cryptoOwnerTestPostAs(ctx, f, secondAddr, secondToken, "/pay/crypto/intent", body))
			secondBytes, err := json.Marshal(second)
			server.Raise(err)
			if bytes.Contains(secondBytes, []byte(creator.RefundCode)) {
				t.Errorf("%s: the invoice handed out again carried its refund code: %s", asset, secondBytes)
			}
			secondInvoice := &cryptoOwnerTestInvoice{}
			server.Raise(json.Unmarshal(secondBytes, secondInvoice))
			if secondInvoice.Error != nil || secondInvoice.IntentId != creator.IntentId || secondInvoice.StatusToken == creator.StatusToken {
				t.Fatalf("%s: the second client was answered %s, want invoice %s with a token of its own", asset, secondBytes, creator.IntentId)
			}

			// the second token reads the invoice, never its refund code
			secondRead := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" second status", cryptoOwnerTestPost(ctx, f, secondAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    creator.IntentId,
				"status_token": secondInvoice.StatusToken,
			}))
			if secondRead.IntentId != creator.IntentId || secondRead.RefundCode != "" {
				t.Errorf("%s: the second token's status read %+v, want invoice %s without its refund code", asset, secondRead, creator.IntentId)
			}
			secondRequote := cryptoOwnerTestPost(ctx, f, secondAddr, "/pay/crypto/requote", map[string]any{
				"intent_id":    creator.IntentId,
				"status_token": secondInvoice.StatusToken,
			})
			if bytes.Contains(secondRequote.Body.Bytes(), []byte(creator.RefundCode)) {
				t.Errorf("%s: the second token's requote carried the refund code: %s", asset, secondRequote.Body.String())
			}

			// the creator's token still reads it
			own := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" creator status", cryptoOwnerTestPost(ctx, f, creatorAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    creator.IntentId,
				"status_token": creator.StatusToken,
			}))
			if own.IntentId != creator.IntentId || own.RefundCode != creator.RefundCode {
				t.Errorf("%s: the creator's token read %+v, want invoice %s with its refund code", asset, own, creator.IntentId)
			}
		}
	})
}

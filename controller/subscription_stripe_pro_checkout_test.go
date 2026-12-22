package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A web checkout that is paid and whose webhook has not arrived is credited
// before the network may start another subscription, and refuses it. One whose
// payment Stripe is still taking refuses it too. One that nobody paid, that
// expired, that is another network's or that Stripe or Redis cannot tell about
// refuses nothing. Before, none of them was looked at: a person who still saw
// Free after paying could pay again and was billed twice.
func TestStripeProCheckoutPaidAndNotCreditedRefusesAnother(t *testing.T) {
	for _, c := range []struct {
		name    string
		set     func(env *stripeVerifyTestEnv, networkId server.Id)
		refusal string
		credits int
	}{
		{"open", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "open", "")
		}, "", 0},
		{"paid", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "complete", "in_last")
			env.setInvoice("in_last", networkId, "paid", 400, "")
		}, stripeAlreadySubscribedMessage, 1},
		{"finished, its payment still being taken", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "complete", "in_last")
			env.setInvoice("in_last", networkId, "open", 400, "")
		}, stripePaymentProcessingMessage, 0},
		{"expired", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "expired", "")
		}, "", 0},
		{"another network's", func(env *stripeVerifyTestEnv, networkId server.Id) {
			otherNetworkId := server.NewId()
			env.setProCheckout("cs_test_last", otherNetworkId, "complete", "in_last")
			env.setInvoice("in_last", otherNetworkId, "paid", 400, "")
		}, "", 0},
		{"unknown to Stripe", func(env *stripeVerifyTestEnv, networkId server.Id) {}, "", 0},
		{"Stripe is down", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.failStatus = http.StatusServiceUnavailable
		}, "", 0},
	} {
		func() {
			env := newStripeVerifyTestEnv(t)
			installStripeCardHoldTestHolder(t, newStripeCardHoldTestStore(stripeVerifyTestNow), nil, nil)
			networkId := server.NewId()
			clientSession := stripeVerifyTestSession(networkId)
			connect.AssertEqual(t, stripeProCheckoutRefusal(clientSession), "")

			stripeRecordProCheckout(context.Background(), networkId, "cs_test_last")
			c.set(env, networkId)
			if refusal := stripeProCheckoutRefusal(clientSession); refusal != c.refusal {
				t.Fatalf("%s: refused with %q, want %q", c.name, refusal, c.refusal)
			}
			if len(env.credited) != c.credits {
				t.Fatalf("%s: credited %d times, want %d", c.name, len(env.credited), c.credits)
			}
			// its own budget is for clients' reports
			connect.AssertEqual(t, env.rateLimitCalls, 0)
			if c.credits == 0 {
				return
			}
			// credited: the renewal it recorded refuses while it runs, and once
			// that ended the network may buy again
			connect.AssertEqual(t, stripeProCheckoutRefusal(clientSession), "")
			connect.AssertEqual(t, len(env.credited), c.credits)
		}()
	}
}

// Every Pro checkout of the last two days is asked about, not only the newest: a
// person who opened several tabs may have paid in any. Past the limit the rest
// are left out, a checkout is forgotten once it can no longer be paid, and a
// Redis that does not answer refuses nothing.
func TestStripeProCheckoutFindsThePaidOneAmongSeveral(t *testing.T) {
	env := newStripeVerifyTestEnv(t)
	store := newStripeCardHoldTestStore(stripeVerifyTestNow)
	installStripeCardHoldTestHolder(t, store, nil, nil)
	ctx := context.Background()
	networkId := server.NewId()
	clientSession := stripeVerifyTestSession(networkId)

	env.setProCheckout("cs_test_paid", networkId, "complete", "in_paid")
	env.setInvoice("in_paid", networkId, "paid", 400, "")
	stripeRecordProCheckout(ctx, networkId, "cs_test_paid")
	for i := range 3 {
		checkoutSessionId := fmt.Sprintf("cs_test_open_%d", i)
		env.setProCheckout(checkoutSessionId, networkId, "open", "")
		stripeRecordProCheckout(ctx, networkId, checkoutSessionId)
	}
	connect.AssertEqual(t, stripeProCheckoutRefusal(clientSession), stripeAlreadySubscribedMessage)

	// another network's checkouts are its own
	connect.AssertEqual(t, stripeProCheckoutRefusal(stripeVerifyTestSession(server.NewId())), "")

	manyNetworkId := server.NewId()
	for i := range 2 * stripeProCheckoutLimit {
		stripeRecordProCheckout(ctx, manyNetworkId, fmt.Sprintf("cs_test_many_%d", i))
	}
	env.requests = nil
	connect.AssertEqual(t, stripeProCheckoutRefusal(stripeVerifyTestSession(manyNetworkId)), "")
	connect.AssertEqual(t, len(env.requests), stripeProCheckoutLimit)

	store.failWith(errors.New("synthetic redis failure"))
	stripeRecordProCheckout(ctx, networkId, "cs_test_unrecorded")
	connect.AssertEqual(t, stripeProCheckoutRefusal(clientSession), "")
	store.failWith(nil)

	store.advance(stripeCardHolds.settings.OriginRetention)
	env.requests = nil
	connect.AssertEqual(t, stripeProCheckoutRefusal(clientSession), "")
	connect.AssertEqual(t, len(env.requests), 0)
}

// On both ways to buy by card: once a network's web checkout is finished, a
// second checkout and the payment sheet are refused before Stripe is asked for
// anything new. While the first is only open they are not.
func TestStripePurchasesWaitForTheLastProCheckout(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestHasAuthMethod(t, true)
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		clientSession := newStripeCardHoldTestNetwork(t, ctx, "procheckoutwait", "198.51.100.170:40001")
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, clientSession.ByJwt.NetworkId, winbackStripeTestCustomerId), nil)

		first := gammaCardTestCheckout(t, clientSession)
		if first.Error != nil {
			t.Fatalf("the first checkout was refused: %+v", first.Error)
		}
		second := gammaCardTestCheckout(t, clientSession)
		if second.Error != nil {
			t.Fatalf("a checkout beside an open one was refused: %+v", second.Error)
		}
		connect.AssertEqual(t, len(stripeEnv.checkoutForms), 2)

		stripeEnv.setCheckoutStatus(first.SessionId, "complete")
		refused := gammaCardTestCheckout(t, clientSession)
		if refused.Error == nil || refused.Error.Code != PurchaseErrorCodeAlreadySubscribed || refused.Error.Message != stripePaymentProcessingMessage {
			t.Fatalf("a checkout beside a finished one: %+v", refused.Error)
		}
		sheet := gammaCardTestSheet(t, clientSession)
		if sheet.Error == nil || sheet.Error.Code != PurchaseErrorCodeAlreadySubscribed || sheet.Error.Message != stripePaymentProcessingMessage {
			t.Fatalf("a payment sheet beside a finished checkout: %+v", sheet.Error)
		}
		connect.AssertEqual(t, len(stripeEnv.checkoutForms), 2)
		connect.AssertEqual(t, len(stripeEnv.subscriptionForms), 0)

		members, err := stripeCardHolds.store.origin(ctx, stripeCardOriginProCheckoutsKey(clientSession.ByJwt.NetworkId))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(members), 2)

		stripeEnv.setCheckoutStatus(first.SessionId, "expired")
		connect.AssertEqual(t, gammaCardTestCheckout(t, clientSession).Error == nil, true)
	})
}

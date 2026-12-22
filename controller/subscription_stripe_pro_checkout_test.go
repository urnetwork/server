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

// A web checkout that is paid and whose webhook has not arrived is credited before
// the network starts another subscription, once. One that nobody paid, whose
// payment Stripe is still taking, that expired, that is another network's or that
// Stripe cannot tell about credits nothing. Before, none of them was looked at: a
// person who still saw Free after paying bought a second plan.
func TestStripeProCheckoutPaidIsCreditedBeforeAnother(t *testing.T) {
	for _, c := range []struct {
		name    string
		set     func(env *stripeVerifyTestEnv, networkId server.Id)
		credits int
	}{
		{"open", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "open", "")
		}, 0},
		{"paid", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "complete", "in_last")
			env.setInvoice("in_last", networkId, "paid", 400, "")
		}, 1},
		{"finished, its payment still being taken", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "complete", "in_last")
			env.setInvoice("in_last", networkId, "open", 400, "")
		}, 0},
		{"expired", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.setProCheckout("cs_test_last", networkId, "expired", "")
		}, 0},
		{"another network's", func(env *stripeVerifyTestEnv, networkId server.Id) {
			otherNetworkId := server.NewId()
			env.setProCheckout("cs_test_last", otherNetworkId, "complete", "in_last")
			env.setInvoice("in_last", otherNetworkId, "paid", 400, "")
		}, 0},
		{"unknown to Stripe", func(env *stripeVerifyTestEnv, networkId server.Id) {}, 0},
		{"Stripe is down", func(env *stripeVerifyTestEnv, networkId server.Id) {
			env.failStatus = http.StatusServiceUnavailable
		}, 0},
	} {
		func() {
			env := newStripeVerifyTestEnv(t)
			installStripeCardHoldTestHolder(t, newStripeCardHoldTestStore(stripeVerifyTestNow), nil, nil)
			networkId := server.NewId()
			clientSession := stripeVerifyTestSession(networkId)
			stripeCreditPaidProCheckouts(clientSession)

			stripeRecordProCheckout(context.Background(), networkId, "cs_test_last")
			c.set(env, networkId)
			for range 2 {
				stripeCreditPaidProCheckouts(clientSession)
				if len(env.credited) != c.credits {
					t.Fatalf("%s: credited %d times, want %d", c.name, len(env.credited), c.credits)
				}
			}
			// its own budget is for clients' reports
			connect.AssertEqual(t, env.rateLimitCalls, 0)
		}()
	}
}

// Every Pro checkout of the last two days is asked about, not only the newest: a
// person who opened several tabs may have paid in any. Past the limit the rest
// are left out, a checkout is forgotten once it can no longer be paid, and a
// Redis that does not answer stops nothing.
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
	stripeCreditPaidProCheckouts(clientSession)
	connect.AssertEqual(t, len(env.credited), 1)

	// another network's checkouts are its own
	env.requests = nil
	stripeCreditPaidProCheckouts(stripeVerifyTestSession(server.NewId()))
	connect.AssertEqual(t, len(env.requests), 0)

	manyNetworkId := server.NewId()
	for i := range 2 * stripeProCheckoutLimit {
		stripeRecordProCheckout(ctx, manyNetworkId, fmt.Sprintf("cs_test_many_%d", i))
	}
	env.requests = nil
	stripeCreditPaidProCheckouts(stripeVerifyTestSession(manyNetworkId))
	connect.AssertEqual(t, len(env.requests), stripeProCheckoutLimit)

	store.failWith(errors.New("synthetic redis failure"))
	stripeRecordProCheckout(ctx, networkId, "cs_test_unrecorded")
	env.requests = nil
	stripeCreditPaidProCheckouts(clientSession)
	connect.AssertEqual(t, len(env.requests), 0)
	store.failWith(nil)

	store.advance(stripeCardHolds.settings.OriginRetention)
	env.requests = nil
	stripeCreditPaidProCheckouts(clientSession)
	connect.AssertEqual(t, len(env.requests), 0)
}

// On both ways to buy by card, a purchase is taken while the payment of the last web
// checkout is still being taken, as beside one that is only open. Before, it was
// refused until Stripe was done with the first.
func TestStripePurchaseIsTakenWhileTheLastPaymentIs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestHasAuthMethod(t, true)
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		clientSession := newStripeCardHoldTestNetwork(t, ctx, "procheckouttaken", "198.51.100.170:40001")
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, clientSession.ByJwt.NetworkId, winbackStripeTestCustomerId), nil)

		first := gammaCardTestCheckout(t, clientSession)
		if first.Error != nil {
			t.Fatalf("the first checkout was refused: %+v", first.Error)
		}
		for i, status := range []string{"open", "complete"} {
			stripeEnv.setCheckoutStatus(first.SessionId, status)
			checkout := gammaCardTestCheckout(t, clientSession)
			if checkout.Error != nil || checkout.SessionId == first.SessionId {
				t.Fatalf("a checkout beside one that is %s: %+v", status, checkout)
			}
			sheet := gammaCardTestSheet(t, clientSession)
			if sheet.Error != nil {
				t.Fatalf("a payment sheet beside a checkout that is %s: %+v", status, sheet.Error)
			}
			connect.AssertEqual(t, len(stripeEnv.checkoutForms), 2+i)
			connect.AssertEqual(t, len(stripeEnv.subscriptionForms), 1+i)
		}

		members, err := stripeCardHolds.store.origin(ctx, stripeCardOriginProCheckoutsKey(clientSession.ByJwt.NetworkId))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(members), 3)
	})
}

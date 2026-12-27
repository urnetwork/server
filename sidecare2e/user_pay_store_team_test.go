//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The three-seat Team an app store sells, and the seats its owner adds at ur.io
// (DESIGN.md 20.9, "Seats on GitHub's model"; owner decisions 911, 922). The App Store is
// computetest's, whose signed answers api verifies at its public routes; the
// card processor is a private server that holds the seats' own subscription.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPay6TeamProduct       = "team.seats3.monthly"
	userPay6SeatsSession      = "cs_fixture_team_seats"
	userPay6SeatsSubscription = "sub_fixture_team_seats"
	userPay6SeatsInvoice      = "in_fixture_team_seats_first"
)

// The store's purchase waits until the network is a Team, then covers three
// seats once. The web sells the first three no second time, and two further
// seats on Stripe's page; the seats are the sum, the next one is bought by a
// quote, and Stripe's keep the team when the store's money goes back.
func checkUserPay6StoreTeam(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	const name = "ana-store"
	ana, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	networkId, root := server.Id(ana.PersonalNetworkId), ana.PersonalRoot
	store := openUserPay6FakeAppStore(t, name)
	purchase, err := store.Subscribe(&computetest.FakeApplePurchase{
		ProductId: userPay6TeamProduct, SubscriptionGroupId: "fixture-team", AppAccountToken: networkId.String(),
		Payer: "Ana fixture buyer", Price: 10 * userPay6MonthlyCents,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := store.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	report := func(want string) {
		t.Helper()
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root,
			&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
		answer := &controller.VerifyStorePurchaseResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, answer) != nil || answer.Status != want {
			t.Fatalf("Ana's app reports the store's team: HTTP %d, status %q, want %q (%v)", status, answer.Status, want, err)
		}
	}
	report(controller.VerifyPurchaseStatusPending)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierFree)
	_, root = makeUserPay6Team(ctx, world, ana)
	report(controller.VerifyPurchaseStatusCredited)
	report(controller.VerifyPurchaseStatusAlreadyCredited)
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.Notifications().Last("SUBSCRIBED/INITIAL_BUY"))
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	read := requireUserPay6SeatCounts(ctx, t, world.World, root, userPay6IncludedSeats, userPay6IncludedSeats, 1, 0)
	if renewals := countUserPay6TeamRenewals(ctx, networkId); renewals != 1 || !slices.Equal(userPay6TeamMarkets(read), []string{string(model.SubscriptionMarketApple)}) {
		t.Fatalf("the store's month is on file %d times, and the seats are billed by %v", renewals, userPay6TeamMarkets(read))
	}
	// the store sells no fourth seat, so nothing is there to change until the web's checkout
	if status, answer := callUserPay6Seats[controller.TeamSeatsQuoteResult](ctx, t, world.World, root, http.MethodPost, "/network/team-seats-quote",
		&controller.TeamSeatsQuoteArgs{Seats: 5}); status != http.StatusOK || answer.Error == nil || answer.Error.Code != controller.TeamSeatsErrorCodeCheckoutRequired {
		t.Fatalf("a quote for the store's team answered HTTP %d, %+v", status, answer)
	}

	forms := make(chan url.Values, 1)
	stripeStart := server.NowUtc().Truncate(time.Second)
	stripeEnd := stripeStart.AddDate(0, 1, 0)
	private := startUserPay6SeatsStripe(world, networkId, forms, stripeStart, stripeEnd)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()
	checkout := func(seats int64) *controller.TeamCheckoutResult {
		t.Helper()
		status, page := callUserPay6Seats[controller.TeamCheckoutResult](ctx, t, world.World, root, http.MethodPost, "/network/team-checkout", &controller.TeamCheckoutArgs{Seats: seats})
		if status != http.StatusOK {
			t.Fatalf("the checkout of %d seats answered HTTP %d", seats, status)
		}
		return page
	}
	// the web sells nothing while the credit line's gate is closed, as it ships
	if refused := checkout(5); refused.Error == nil || refused.Error.Code != controller.PurchaseErrorCodeCheckoutUnavailable {
		t.Fatalf("the seats' checkout behind the closed gate answered %+v", refused)
	}
	defer model.Testing_SetEscrowDrawOrder(true)()
	if refused := checkout(userPay6IncludedSeats); refused.Error == nil || refused.Error.Code != controller.TeamCheckoutErrorCodeSeatsTooFew ||
		refused.Error.MinSeats != userPay6IncludedSeats+1 {
		t.Fatalf("a second first three seats for the store's team answered %+v", refused.Error)
	}
	if page := checkout(5); page.Error != nil || page.SessionId != userPay6SeatsSession {
		t.Fatalf("the seats' checkout answered %+v", page.Error)
	}
	form := <-forms
	if form.Get("line_items[0][price]") != userPay6SeatPrice || form.Get("line_items[0][quantity]") != "2" || form.Has("line_items[1][price]") ||
		form.Get("subscription_data[metadata][network_id]") != networkId.String() || form.Get("subscription_data[metadata][team]") != "1" {
		t.Fatal("Stripe's page does not sell two further seats alone, for Ana's team")
	}
	requireUserPay6SeatCounts(ctx, t, world.World, root, userPay6IncludedSeats, userPay6IncludedSeats, 1, 0)
	for range 2 {
		deliverUserPay6Invoice(ctx, world, "evt_"+userPay6SeatsInvoice, controller.StripeEventInvoiceObject{
			Id: userPay6SeatsInvoice, Total: 2 * userPay6MonthlyCents, Customer: form.Get("customer"), Currency: "usd", BillingReason: "subscription_create",
		}, stripeStart)
	}
	read = requireUserPay6SeatCounts(ctx, t, world.World, root, 5, 5, 1, 0)
	if markets := userPay6TeamMarkets(read); !slices.Equal(markets, []string{string(model.SubscriptionMarketApple), string(model.SubscriptionMarketStripe)}) {
		t.Fatalf("the five seats are billed by %v", markets)
	}
	if refused := checkout(6); refused.Error == nil || refused.Error.Code != controller.PurchaseErrorCodeAlreadySubscribed {
		t.Fatalf("a second checkout of seats answered %+v", refused.Error)
	}
	// the next seat is bought by a quote, on the seats' own subscription
	quote := quoteUserPay6Seats(ctx, t, world.World, root, 6)
	if cents := userPay6SeatCents(1, stripeEnd.Sub(time.Unix(quote.ProrationTime, 0)), stripeEnd.Sub(stripeStart)); quote.AmountNow != cents ||
		quote.FromSeats != 5 || quote.FromNextSeats != 5 || !quote.RenewTime.Equal(stripeEnd) {
		t.Fatalf("the sixth seat's quote is %+v, want %d cents after five seats, to %s", quote, cents, stripeEnd)
	}
	t.Log("PAY-6 the store's three seats and the two bought on the web are five")

	if err := store.Refund(purchase.TransactionId); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.Notifications().Last("REFUND"))
	read = requireUserPay6SeatCounts(ctx, t, world.World, root, 2, 2, 1, 0)
	if markets := userPay6TeamMarkets(read); !slices.Equal(markets, []string{string(model.SubscriptionMarketStripe)}) {
		t.Fatalf("after the store's refund the seats are billed by %v", markets)
	}
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	report(controller.VerifyPurchaseStatusAlreadyCredited)
	requireUserPay6SeatCounts(ctx, t, world.World, root, 2, 2, 1, 0)
	t.Log("PAY-6 the store's refund takes its three seats, and the seats on Stripe keep the team")
}

// The markets that bill the Team's seats, by name.
func userPay6TeamMarkets(read *controller.NetworkTeamBillingResult) []string {
	markets := []string{}
	for _, subscription := range read.Subscriptions {
		markets = append(markets, subscription.Market)
	}
	slices.Sort(markets)
	return markets
}

// The App Store's periods of the network's team.
func countUserPay6TeamRenewals(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1 AND subscription_type = $2 AND market = $3`,
			networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketApple).Scan(&count))
	})
	return
}

// Stripe as the seats' checkout, its invoice, their subscription and the next
// seat's price need it. One checkout opens; its form goes to checkout.
func startUserPay6SeatsStripe(world *computeLedgerStripeFixture, networkId server.Id, checkout chan<- url.Values, start time.Time, end time.Time) *httptest.Server {
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(world.route.fake)
	proxy.Transport = world.route.local
	mux.Handle("POST /v1/customers", proxy)
	for _, route := range []string{"GET /v1/checkout/sessions", "GET /v1/subscriptions", "GET /v1/subscriptions/search"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			writeUserPay6Stripe(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}, "has_more": false})
		})
	}
	serveUserPay6Prices(mux)
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		select {
		case checkout <- r.PostForm:
		default:
			writeUserPay6Stripe(w, http.StatusConflict, map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
			return
		}
		// a session carries the metadata it was opened with, by which api knows a Team's
		metadata := map[string]string{}
		for _, name := range []string{"team", "team_term", "team_seats"} {
			if field := "metadata[" + name + "]"; r.PostForm.Has(field) {
				metadata[name] = r.PostForm.Get(field)
			}
		}
		writeUserPay6Stripe(w, http.StatusOK, map[string]any{
			"id": userPay6SeatsSession, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + userPay6SeatsSession, "metadata": metadata,
		})
	})
	subscription := map[string]any{
		"id": userPay6SeatsSubscription, "object": "subscription", "status": "active", "customer": "cus_fixture_team_seats",
		"metadata": map[string]string{"network_id": networkId.String(), "team": "1"},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{
			"id": userPay6SeatItem, "object": "subscription_item", "price": map[string]any{"id": userPay6SeatPrice, "object": "price"}, "quantity": 2,
			"current_period_start": start.Unix(), "current_period_end": end.Unix(),
		}}},
	}
	mux.HandleFunc("GET /v1/subscriptions/"+userPay6SeatsSubscription, func(w http.ResponseWriter, _ *http.Request) {
		writeUserPay6Stripe(w, http.StatusOK, subscription)
	})
	mux.HandleFunc("POST /v1/invoices/create_preview", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		detail := func(name string) string { return r.PostForm.Get("subscription_details" + name) }
		unix, err := strconv.ParseInt(detail("[proration_date]"), 10, 64)
		if err != nil || r.PostForm.Get("subscription") != userPay6SeatsSubscription || detail("[items][0][id]") != userPay6SeatItem ||
			detail("[items][0][quantity]") != "3" || detail("[proration_behavior]") != "always_invoice" {
			writeUserPay6Stripe(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
			return
		}
		cents := userPay6SeatCents(1, end.Sub(time.Unix(unix, 0)), end.Sub(start))
		writeUserPay6Stripe(w, http.StatusOK, map[string]any{"object": "invoice", "currency": "usd", "total": cents, "amount_due": cents})
	})
	mux.HandleFunc("GET /v1/invoices/"+userPay6SeatsInvoice, func(w http.ResponseWriter, _ *http.Request) {
		writeUserPay6Stripe(w, http.StatusOK, map[string]any{
			"id": userPay6SeatsInvoice, "object": "invoice", "status": "paid", "billing_reason": "subscription_create", "paid": true, "currency": "usd",
			"amount_paid": 2 * userPay6MonthlyCents, "total": 2 * userPay6MonthlyCents, "created": start.Unix(),
			"customer": map[string]any{"id": "cus_fixture_team_seats", "object": "customer"}, "subscription": subscription,
			"lines": map[string]any{"object": "list", "data": []any{map[string]any{
				"id": "il_fixture_team_seats", "type": "subscription", "subscription": userPay6SeatsSubscription, "amount": 2 * userPay6MonthlyCents,
				"currency": "usd", "quantity": 2, "price": map[string]string{"id": userPay6SeatPrice},
				"period": map[string]int64{"start": start.Unix(), "end": end.Unix()},
			}}},
		})
	})
	return httptest.NewServer(mux)
}

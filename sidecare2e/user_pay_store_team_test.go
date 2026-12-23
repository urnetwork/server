//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The three-seat Team an app store sells, and the seats its owner adds at ur.io
// (DESIGN.md 20.9, "Seats as built"; owner decisions 911, 922). The App Store is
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
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPay6TeamProduct       = "team_monthly_fixture"
	userPay6SeatsSession      = "cs_fixture_team_seats"
	userPay6SeatsSubscription = "sub_fixture_team_seats"
	userPay6SeatsInvoice      = "in_fixture_team_seats_first"
)

// The store's purchase waits until the network is a Team, then covers three
// seats once. The web sells no second base, and two further seats on Stripe's
// page; the seats are the sum, and Stripe's keep the team when the store's money
// goes back.
func checkUserPay6StoreTeam(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	defer model.Testing_SetTeamStoreProducts(userPay6TeamProduct, "", 0)()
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
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-create", root, &model.CreateNetworkTeamArgs{})
	created := &model.CreateNetworkTeamResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, created) != nil || created.Error != nil ||
		created.NetworkId == nil || *created.NetworkId != networkId || created.MemberId == nil {
		t.Fatalf("Ana makes her network a team: HTTP %d %s (%v)", status, body, err)
	}
	root = worldTeamCredential(networkId, created.NetworkName, ana.UserId, *created.MemberId)
	report(controller.VerifyPurchaseStatusCredited)
	report(controller.VerifyPurchaseStatusAlreadyCredited)
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.Notifications().Last("SUBSCRIBED/INITIAL_BUY"))
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	read := requireUserPay6SeatCounts(ctx, t, world.World, root, userPay6IncludedSeats, userPay6IncludedSeats, 1, 0)
	if renewals := countUserPay6TeamRenewals(ctx, networkId); renewals != 1 || !read.Sold || !read.Checkout || !read.MayApprove {
		t.Fatalf("the store's month is on file %d times, and the seats read %+v", renewals, read)
	}

	forms := make(chan url.Values, 1)
	stripeStart := server.NowUtc().Truncate(time.Second)
	stripeEnd := stripeStart.AddDate(0, 1, 0)
	private := startUserPay6SeatsStripe(world, networkId, forms, stripeStart, stripeEnd)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()
	// a base is on sale only while the credit line's gate is open; the store's team and the seats need no line, so the
	// rest of the step runs with the gate as it ships, closed
	closeGate := model.Testing_SetEscrowDrawOrder(true)
	status, refused := callUserPay6Seats[controller.TeamCheckoutResult](ctx, t, world.World, root, http.MethodPost, "/network/team-checkout", &controller.TeamCheckoutArgs{})
	closeGate()
	if status != http.StatusOK || refused.Error == nil || refused.Error.Code != controller.PurchaseErrorCodeAlreadySubscribed {
		t.Fatalf("a second base for the store's team answered HTTP %d, %+v", status, refused.Error)
	}
	status, page := callUserPay6Seats[controller.TeamCheckoutResult](ctx, t, world.World, root, http.MethodPost, "/network/team-seat-checkout",
		&controller.CheckoutTeamSeatsArgs{Seats: 2})
	if status != http.StatusOK || page.Error != nil || page.SessionId != userPay6SeatsSession {
		t.Fatalf("the seats' checkout answered HTTP %d, %+v", status, page.Error)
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
	if read := requireUserPay6SeatCounts(ctx, t, world.World, root, 5, 5, 1, 0); read.Checkout || !read.Sold {
		t.Fatalf("the next seat is not bought by a quote: %+v", read)
	}
	t.Log("PAY-6 the store's three seats and the two bought on the web are five")

	if err := store.Refund(purchase.TransactionId); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.Notifications().Last("REFUND"))
	requireUserPay6SeatCounts(ctx, t, world.World, root, 2, 2, 1, 0)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	report(controller.VerifyPurchaseStatusAlreadyCredited)
	requireUserPay6SeatCounts(ctx, t, world.World, root, 2, 2, 1, 0)
	t.Log("PAY-6 the store's refund takes its three seats, and the seats on Stripe keep the team")
}

// The App Store's periods of the network's team.
func countUserPay6TeamRenewals(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1 AND subscription_type = $2 AND market = $3`,
			networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketApple).Scan(&count))
	})
	return
}

// Stripe as the seats' checkout, its invoice and their subscription need it. One
// checkout opens; its form goes to checkout.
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
		for _, name := range []string{"network_id", "team", "team_seats_only", "team_seats"} {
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
		"metadata": map[string]string{"network_id": networkId.String(), "team": "1", "team_seats_only": "1"},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{
			"id": userPay6SeatItem, "object": "subscription_item", "price": map[string]any{"id": userPay6SeatPrice, "object": "price"}, "quantity": 2,
			"current_period_start": start.Unix(), "current_period_end": end.Unix(),
		}}},
	}
	mux.HandleFunc("GET /v1/subscriptions/"+userPay6SeatsSubscription, func(w http.ResponseWriter, _ *http.Request) {
		writeUserPay6Stripe(w, http.StatusOK, subscription)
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

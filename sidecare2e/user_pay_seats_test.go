//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The seats a Team buys past its first three (DESIGN.md 20.9, "Seats on
// GitHub's model" and "Seat rows"): the processor's side of them, which
// FakeStripe's one-time Checkout does not serve, and what api answers each
// person who reads, quotes, buys or removes them. PAY-6 and DEC-3 share both.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

const (
	userPay6BaseItem = "si_fixture_team_seats"
	userPay6SeatItem = "si_fixture_team_seat"
)

// One charge of the store: seats that go from one quantity to another, paid
// from at to the end of the period.
type userPay6SeatCharge struct {
	invoiceId string
	from      int64
	to        int64
	cents     int64
	at        time.Time
}

// One paid Team subscription as the processor holds it: its further seats, the
// charges it made of them and each one's invoice.
type userPay6SeatStore struct {
	networkId    server.Id
	subscription *model.TeamSubscription
	private      *httptest.Server

	stateLock sync.Mutex
	seatCount int64
	charges   []*userPay6SeatCharge
	// each idempotency key's form: the same request again changes nothing
	keyForms map[string]string
}

// Opens the processor's side of the network's live subscription and points
// api's Stripe calls at it until close.
func openUserPay6SeatStore(ctx context.Context, t testing.TB, networkId server.Id) (store *userPay6SeatStore, close func()) {
	t.Helper()
	subscription := model.GetLiveTeamSubscription(ctx, networkId)
	if subscription == nil {
		t.Fatal("a Team that buys seats has no live subscription")
	}
	store = &userPay6SeatStore{networkId: networkId, subscription: subscription, keyForms: map[string]string{}}
	mux := http.NewServeMux()
	serveUserPay6Prices(mux)
	mux.HandleFunc("GET /v1/subscriptions/"+subscription.SubscriptionId, func(w http.ResponseWriter, _ *http.Request) {
		writeUserPay6Stripe(w, http.StatusOK, store.render())
	})
	mux.HandleFunc("POST /v1/invoices/create_preview", store.preview)
	mux.HandleFunc("POST /v1/subscriptions/"+subscription.SubscriptionId, store.update)
	mux.HandleFunc("GET /v1/invoices/{invoiceId}", store.invoice)
	store.private = httptest.NewServer(mux)
	restore := installUserPay6Stripe(t, store.private)
	return store, func() {
		restore()
		store.private.Close()
	}
}

// Answers as Stripe's API does.
func writeUserPay6Stripe(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

// The two prices a Team is sold at, licensed by the month: its first three
// seats together, and a further seat.
func serveUserPay6Prices(mux *http.ServeMux) {
	for _, priceId := range []string{userPay6BasePrice, userPay6SeatPrice} {
		mux.HandleFunc("GET /v1/prices/"+priceId, func(w http.ResponseWriter, _ *http.Request) {
			writeUserPay6Stripe(w, http.StatusOK, map[string]any{
				"id": priceId, "object": "price", "active": true, "currency": "usd", "billing_scheme": "per_unit",
				"unit_amount_decimal": strconv.Itoa(userPay6MonthlyCents),
				"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
			})
		})
	}
}

// The subscription as api reads it.
func (self *userPay6SeatStore) render() map[string]any {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.renderWithLock()
}

// render for a caller that holds stateLock.
func (self *userPay6SeatStore) renderWithLock() map[string]any {
	item := func(itemId string, priceId string, quantity int64) map[string]any {
		return map[string]any{
			"id": itemId, "object": "subscription_item", "price": map[string]any{"id": priceId, "object": "price"}, "quantity": quantity,
			"current_period_start": self.subscription.StartTime.Unix(), "current_period_end": self.subscription.AnchorTime.Unix(),
		}
	}
	items := []any{item(userPay6BaseItem, userPay6BasePrice, 1)}
	if 0 < self.seatCount {
		items = append(items, item(userPay6SeatItem, userPay6SeatPrice, self.seatCount))
	}
	return map[string]any{
		"id": self.subscription.SubscriptionId, "object": "subscription", "status": "active", "customer": self.subscription.CustomerId,
		"cancel_at_period_end": false,
		"metadata":             map[string]string{"network_id": self.networkId.String(), "team": "1"},
		"items":                map[string]any{"object": "list", "data": items},
	}
}

// What a form's change of the quantity charges now, prorated to the second as
// Stripe prorates it. name formats a field's name in the form. The caller holds
// stateLock.
func (self *userPay6SeatStore) changeWithLock(form url.Values, name string) (charge *userPay6SeatCharge, ok bool) {
	field := func(inner string, rest string) string { return form.Get(fmt.Sprintf(name, inner) + rest) }
	quantity, err := strconv.ParseInt(field("items", "[0][quantity]"), 10, 64)
	if field("items", "[0][deleted]") == "true" {
		// the last further seat goes with its item: Stripe keeps none of quantity 0
		quantity, err = 0, nil
	} else if quantity == 0 {
		return nil, false
	}
	if err != nil || quantity < 0 || form.Has(fmt.Sprintf(name, "items")+"[1][quantity]") {
		return nil, false
	}
	// the first further seat adds the item, each later change names it
	if itemId, priceId := field("items", "[0][id]"), field("items", "[0][price]"); (self.seatCount == 0) != (itemId == "") ||
		itemId != "" && itemId != userPay6SeatItem || itemId == "" && priceId != userPay6SeatPrice {
		return nil, false
	}
	charge = &userPay6SeatCharge{from: self.seatCount, to: quantity}
	switch field("proration_behavior", "") {
	case "none":
		return charge, true
	case "always_invoice":
	default:
		// Stripe's own default would put the change on the next invoice
		return nil, false
	}
	unix, err := strconv.ParseInt(field("proration_date", ""), 10, 64)
	charge.at = time.Unix(unix, 0).UTC()
	start, end := self.subscription.StartTime, self.subscription.AnchorTime
	if err != nil || charge.at.Before(start) || !charge.at.Before(end) {
		return nil, false
	}
	charge.cents = userPay6SeatCents(quantity-self.seatCount, end.Sub(charge.at), end.Sub(end.AddDate(0, -1, 0)))
	return charge, true
}

// What count seats cost for a part of a month, in cents.
func userPay6SeatCents(count int64, part time.Duration, month time.Duration) int64 {
	return int64(math.Round(float64(count*userPay6MonthlyCents) * part.Seconds() / month.Seconds()))
}

// Answers Stripe's preview of a change of the seats.
func (self *userPay6SeatStore) preview(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	charge, ok := self.changeWithLock(r.PostForm, "subscription_details[%s]")
	if !ok || r.PostForm.Get("subscription") != self.subscription.SubscriptionId {
		writeUserPay6Stripe(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
		return
	}
	writeUserPay6Stripe(w, http.StatusOK, map[string]any{"object": "invoice", "currency": "usd", "total": charge.cents, "amount_due": charge.cents})
}

// Stripe's change of a subscription's seats. A key asked again answers as it did the first time.
func (self *userPay6SeatStore) update(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refuse := func(kind string) {
		writeUserPay6Stripe(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": kind}})
	}
	key := r.Header.Get("Idempotency-Key")
	if form, ok := self.keyForms[key]; ok || key == "" {
		if !ok || form != r.PostForm.Encode() {
			refuse("idempotency_error")
			return
		}
		writeUserPay6Stripe(w, http.StatusOK, self.renderWithLock())
		return
	}
	charge, ok := self.changeWithLock(r.PostForm, "%s")
	// a charge that does not go through must leave the quantity as it was
	if !ok || 0 < charge.cents && r.PostForm.Get("payment_behavior") != "error_if_incomplete" {
		refuse("invalid_request_error")
		return
	}
	self.keyForms[key] = r.PostForm.Encode()
	self.seatCount = charge.to
	if 0 < charge.cents {
		charge.invoiceId = fmt.Sprintf("in_fixture_team_seats_%d", len(self.charges)+1)
		self.charges = append(self.charges, charge)
	}
	writeUserPay6Stripe(w, http.StatusOK, self.renderWithLock())
}

// The paid invoice of one charge: what the earlier quantity had left of the
// period, and what the new one costs for the rest of it.
func (self *userPay6SeatStore) invoice(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	index := slices.IndexFunc(self.charges, func(charge *userPay6SeatCharge) bool { return charge.invoiceId == r.PathValue("invoiceId") })
	if index < 0 {
		writeUserPay6Stripe(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error"}})
		return
	}
	charge := self.charges[index]
	unit := charge.cents / (charge.to - charge.from)
	line := func(suffix string, quantity int64, cents int64) map[string]any {
		return map[string]any{
			"id": "il_" + charge.invoiceId + suffix, "type": "subscription", "subscription": self.subscription.SubscriptionId,
			"amount": cents, "currency": "usd", "quantity": quantity, "proration": true, "price": map[string]string{"id": userPay6SeatPrice},
			"period": map[string]int64{"start": charge.at.Unix(), "end": self.subscription.AnchorTime.Unix()},
		}
	}
	lines := []map[string]any{}
	if 0 < charge.from {
		lines = append(lines, line("_unused", charge.from, -charge.from*unit))
	}
	lines = append(lines, line("_rest", charge.to, charge.cents+charge.from*unit))
	writeUserPay6Stripe(w, http.StatusOK, map[string]any{
		"id": charge.invoiceId, "object": "invoice", "status": "paid", "billing_reason": "subscription_update", "paid": true, "currency": "usd",
		"amount_paid": charge.cents, "total": charge.cents, "created": charge.at.Unix(),
		"customer": map[string]any{"id": self.subscription.CustomerId, "object": "customer"}, "subscription": self.renderWithLock(),
		"lines": map[string]any{"object": "list", "data": lines},
	})
}

// The charges so far.
func (self *userPay6SeatStore) charged() []*userPay6SeatCharge {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.charges)
}

// The further seats the processor renews.
func (self *userPay6SeatStore) seats() int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.seatCount
}

// Posts Stripe's word of a changed subscription and the invoice.paid of the
// charge to the public webhook, twice each. The invoice is on file for the
// network and buys the Team no period: its one renewal stays its first invoice's.
// What it brought, less the fees' 30 %, is on file once, as further seats' from
// the change to the period's end.
func (self *userPay6SeatStore) deliver(ctx context.Context, world *computeLedgerStripeFixture, charge *userPay6SeatCharge) {
	t := world.t
	t.Helper()
	for range 2 {
		deliverUserPay6Event(ctx, world, "evt_updated_"+charge.invoiceId, "customer.subscription.updated", self.render(), charge.at)
		deliverUserPay6Invoice(ctx, world, "evt_"+charge.invoiceId, controller.StripeEventInvoiceObject{
			Id: charge.invoiceId, Total: int(charge.cents), Customer: self.subscription.CustomerId, Currency: "usd", BillingReason: "subscription_update",
		}, charge.at)
	}
	if paidNetwork, ok := model.GetStripeInvoiceNetworkId(ctx, charge.invoiceId); !ok || paidNetwork != self.networkId {
		t.Fatalf("the seats' invoice of %d cents is on file for %s (%t), want %s", charge.cents, paidNetwork, ok, self.networkId)
	}
	var renewals, periods int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(*) FILTER (WHERE transaction_id = $3) FROM subscription_renewal
			WHERE network_id = $1 AND market = $2 AND subscription_type = $4`,
			self.networkId, model.SubscriptionMarketStripe, charge.invoiceId, model.SubscriptionTypeTeam).Scan(&renewals, &periods))
	})
	if renewals != 1 || periods != 0 {
		t.Fatalf("the seats' invoice of %d cents left the Team %d renewals, %d of them its own, want the first invoice's alone", charge.cents, renewals, periods)
	}
	var count int
	var start, end time.Time
	var netRevenue model.NanoCents
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(MIN(start_time), 'epoch'), COALESCE(MAX(end_time), 'epoch'), COALESCE(SUM(net_revenue_nano_cents), 0)::bigint
			FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4`,
			self.networkId, model.SubscriptionTypeTeamSeat, model.SubscriptionMarketStripe, charge.invoiceId).Scan(&count, &start, &end, &netRevenue))
	})
	if want := model.NanoCents(charge.cents) * 7_000_000; count != 1 || !start.Truncate(time.Second).Equal(charge.at) ||
		!end.Equal(self.subscription.AnchorTime) || netRevenue != want {
		t.Fatalf("the seats' invoice of %d cents is on file as %d payments from %s to %s that brought %d, want one from %s to %s that brought %d",
			charge.cents, count, start, end, netRevenue, charge.at, self.subscription.AnchorTime, want)
	}
}

// Each charge gave its seats their share of the month's data once, from the
// change to the end of the period and its grace, whatever Stripe delivered
// since.
func (self *userPay6SeatStore) requireSeatGrants(ctx context.Context, t testing.TB) {
	t.Helper()
	type seatGrant struct {
		seats      int64
		byteCount  model.ByteCount
		start, end time.Time
	}
	grants := []seatGrant{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT seat_grant.seat_count, balance.start_balance_byte_count, balance.start_time, balance.end_time
			FROM team_seat_grant seat_grant
			INNER JOIN transfer_balance balance ON balance.balance_id = seat_grant.balance_id
			WHERE seat_grant.network_id = $1 AND seat_grant.market = $2 AND seat_grant.subscription_ref = $3 AND balance.start_time <> $4
			ORDER BY balance.start_time`,
			self.networkId, model.SubscriptionMarketStripe, self.subscription.SubscriptionId, self.subscription.StartTime)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				grant := seatGrant{}
				server.Raise(rows.Scan(&grant.seats, &grant.byteCount, &grant.start, &grant.end))
				grants = append(grants, grant)
			}
		})
	})
	charges := self.charged()
	if len(grants) != len(charges) {
		t.Fatalf("%d charges of further seats left %d grants of data", len(charges), len(grants))
	}
	for i, grant := range grants {
		seats, end := charges[i].to-charges[i].from, self.subscription.AnchorTime
		if want := userPay6SeatData(seats, grant.start, end); grant.seats != seats || grant.byteCount != want || grant.start.Before(charges[i].at) ||
			!grant.end.Equal(end.Add(model.ProGrantGrace)) {
			t.Fatalf("the charge of %d seats at %s left %+v, want %d bytes to %s", seats, charges[i].at, grant, want, end)
		}
	}
}

// Pro's data for each of seats over a part of a month, as the seats share it.
func userPay6SeatData(seats int64, start time.Time, end time.Time) model.ByteCount {
	month := start.AddDate(0, 1, 0)
	if month.Day() != start.Day() {
		// the next month is shorter: its last day
		month = month.AddDate(0, 0, -month.Day())
	}
	pool := model.Pro().Pro.Data * model.ByteCount(seats)
	return model.ByteCount(math.Ceil(float64(pool) * float64(end.Sub(start)) / float64(month.Sub(start))))
}

// The answer of a seat route to the person whose credential root is.
func callUserPay6Seats[R any](ctx context.Context, t testing.TB, world *World, root string, method string, path string, args any) (status int, result *R) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, method, path, root, args)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	result = new(R)
	if status == http.StatusOK {
		if err := json.Unmarshal(body, result); err != nil {
			t.Fatalf("%s %s answered %s: %v", method, path, body, err)
		}
	}
	return status, result
}

// What api asks for the Team to have that many seats in all.
func quoteUserPay6Seats(ctx context.Context, t testing.TB, world *World, root string, seats int64) *controller.TeamSeatsQuote {
	t.Helper()
	status, answer := callUserPay6Seats[controller.TeamSeatsQuoteResult](ctx, t, world, root, http.MethodPost, "/network/team-seats-quote",
		&controller.TeamSeatsQuoteArgs{Seats: seats})
	if status != http.StatusOK || answer.Error != nil || answer.Quote == nil {
		t.Fatalf("the quote of %d seats answered HTTP %d, %+v", seats, status, answer.Error)
	}
	return answer.Quote
}

// The change a quote describes, in the quote's own words.
func userPay6SeatsArgs(quote *controller.TeamSeatsQuote) *controller.TeamSeatsArgs {
	return &controller.TeamSeatsArgs{
		Seats: quote.Seats, FromSeats: quote.FromSeats, FromNextSeats: quote.FromNextSeats,
		AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: quote.ProrationTime,
	}
}

// Makes the change of the seats that quote describes.
func changeUserPay6Seats(ctx context.Context, t testing.TB, world *World, root string, quote *controller.TeamSeatsQuote) *controller.TeamSeatsResult {
	t.Helper()
	status, changed := callUserPay6Seats[controller.TeamSeatsResult](ctx, t, world, root, http.MethodPost, "/network/team-seats", userPay6SeatsArgs(quote))
	if status != http.StatusOK {
		t.Fatalf("the change to %d seats answered HTTP %d", quote.Seats, status)
	}
	return changed
}

// The Team's seats as api answers them to root's person: those paid now, those
// of the next period, those held and the joins that wait.
func requireUserPay6SeatCounts(ctx context.Context, t testing.TB, world *World, root string, paid int64, next int64, used int64, waiting int64) *controller.NetworkTeamBillingResult {
	t.Helper()
	status, read := callUserPay6Seats[controller.NetworkTeamBillingResult](ctx, t, world, root, http.MethodGet, "/network/team-billing", nil)
	if status != http.StatusOK || !read.Team || read.Seats == nil || read.Seats.Fixed {
		t.Fatalf("the Team's seats answered HTTP %d, %+v", status, read.Seats)
	}
	if read.Seats.Paid != paid || read.Seats.Next != next || read.Seats.Used != used || read.Seats.Waiting != waiting {
		t.Fatalf("the Team has %d seats paid, %d of the next period, %d held and %d joins waiting, want %d, %d, %d and %d",
			read.Seats.Paid, read.Seats.Next, read.Seats.Used, read.Seats.Waiting, paid, next, used, waiting)
	}
	return read
}

// A person whose join waits for a seat reaches nothing of the team: neither
// its members nor a device of their own in it.
func requireUserPay6Waiting(ctx context.Context, t testing.TB, world *World, team *WorldTeam, member *WorldTeamMember) {
	t.Helper()
	status, _, err := world.T3().Api().Call(ctx, http.MethodGet, "/network/members", member.Root, nil)
	if err != nil || status == http.StatusOK || status >= http.StatusInternalServerError {
		t.Fatalf("%s waits for a seat, and the Team's members answered HTTP %d (%v)", member.Name, status, err)
	}
	if devices, err := team.EnrollMemberDevices(ctx, member, 1, member.Name+"-early"); err == nil {
		t.Fatalf("%s waits for a seat and enrolled %s", member.Name, devices[0].Name)
	}
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(member.MemberId)); !waits {
		t.Fatalf("%s's join does not wait in its row", member.Name)
	}
}

// Whether the member's join waits, and since when.
func userPay6WaitingRow(ctx context.Context, t testing.TB, memberId server.Id) (since time.Time, waits bool) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT seat_wait_time FROM network_member WHERE member_id = $1 AND pending AND seat_wait_time IS NOT NULL`, memberId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				server.Raise(rows.Scan(&since))
				waits = true
			}
		})
	})
	return
}

// The words a person who meets the limit reads (DESIGN.md 20.7's Sentences),
// which the refused call's own error carries.
func requireUserPay6Sentence(t testing.TB, err error, refusal *sidecar.QuotaRefusal, want string) {
	t.Helper()
	if got := sidecar.LimitSentence(refusal); got != want || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the limit reads %q in %v, want %q", got, err, want)
	}
}

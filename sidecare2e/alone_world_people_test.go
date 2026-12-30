//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_people_test.go -- more than one device and more than one person in the server of the journeys
// (alone_world_test.go): what taskworker does beside api, the company that takes a Team's payment, and days that pass.
//
// Nothing here approves, lets in or changes a role. A recovery counts because its 72 hours are over and taskworker looks at
// it then, and a Team has its plan because somebody who bought it in an app has paid, which our server hears from the company.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Lets days pass for this process, nil in a build without the tag sidecar_alone_days (alone_world_days_test.go).
var alonePassDays func(days int)

// The prices of a Team that this server sells.
const (
	aloneTeamSeatsPrice = "price_alone_team_seats"
	aloneTeamSeatPrice  = "price_alone_team_seat"
	aloneTeamCents      = 1000
)

type alonePeople struct {
	stateLock sync.Mutex
	// days that have passed since the server started
	days  int
	world *World
	// the last payment page of a Team that somebody opened for each network
	plans map[server.Id]*aloneTeamPlan
	// what the company signs its messages with
	secret string
	// where the company of a Team's payment stands
	companyUrl string
}

// In every id that the company gives a Team's plan.
const aloneTeamMark = "_aloneteam_"

// A Team's plan at the company, from its payment page on.
type aloneTeamPlan struct {
	id         string
	customerId string
	metadata   map[string]string
	// the seats beside the first ones, which are bought together
	seats      int
	start, end time.Time
	status     string
}

func newAlonePeople(t testing.TB, world *World) *alonePeople {
	t.Helper()
	people := &alonePeople{world: world, plans: map[server.Id]*aloneTeamPlan{}, secret: "whsec_alone"}
	t.Cleanup(installSite1DeviceGrant(t))
	// what a Team costs at the release, by the month (owner decision 911), and what each seat adds to
	t.Cleanup(model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: aloneTeamCents / 100, SeatUsd: aloneTeamCents / 100, IncludedSeats: 3,
		SeatQuotas: []string{"data", "storage", "smtp_connections_per_day", "dns_entries", "tls_endpoints"}}))
	t.Cleanup(worldInstallTeamLimits(DefaultWorldTeamSidecarLimits()))
	t.Cleanup(worldInstallTeamData(DefaultWorldTeamSettings().GrantDataByteCount))
	people.sellTeams(t)
	userVariantCleanup(t, aloneRunTasks(world.T3().Context()))
	return people
}

// taskworker's part for the log: the roles that its entries give, and the look at a recovery once its window is over. Composed
// as taskworker.go composes them.
func aloneRunTasks(ctx context.Context) func() {
	settings := task.DefaultTaskWorkerSettings()
	settings.ClaimRegisteredTargetsOnly = true
	workerCtx, stopWorker := context.WithCancel(ctx)
	worker := task.NewTaskWorker(workerCtx, settings)
	worker.AddTargets(
		task.NewTaskTargetWithPost(model.ApplyConfigLogEffectsTask, model.ApplyConfigLogEffectsTaskPost),
		task.NewTaskTargetWithPost(model.AppendConfigLogActivationTask, model.AppendConfigLogActivationTaskPost),
	)
	var lifetime sync.WaitGroup
	lifetime.Go(func() {
		for workerCtx.Err() == nil {
			if server.HandleError(worker.Run) == nil {
				return
			}
			select {
			case <-workerCtx.Done():
				return
			case <-time.After(settings.RetryTimeoutAfterError):
			}
		}
	})
	return func() {
		stopWorker()
		worker.Drain()
		worker.Close()
		lifetime.Wait()
	}
}

// The company that takes the payments, as far as a Team's payment page needs it: api asks it for the prices, a customer and
// the page, and gets each. It charges nobody.
func (self *alonePeople) sellTeams(t testing.TB) {
	t.Helper()
	t.Cleanup(server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: sk_test_alone\nwebhook:\n  signing_secret: whsec_alone\n")))
	t.Cleanup(server.Config.PushSimpleResource("stripe.yml", fmt.Appendf(nil, `checkout:
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
team_prices:
  seats_month: %s
  seat_month: %s
`, aloneTeamSeatsPrice, aloneTeamSeatPrice)))
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	for _, route := range []string{"GET /v1/checkout/sessions", "GET /v1/subscriptions", "GET /v1/subscriptions/search", "GET /v1/customers"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"object": "list", "data": []any{}, "has_more": false})
		})
	}
	mux.HandleFunc("GET /v1/prices/{id}", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{
			"id": r.PathValue("id"), "object": "price", "active": true, "currency": "usd", "billing_scheme": "per_unit",
			"unit_amount": aloneTeamCents, "unit_amount_decimal": strconv.Itoa(aloneTeamCents),
			"recurring": map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
		})
	})
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"id": "cus_" + server.NewId().String(), "object": "customer"})
	})
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		networkId, err := server.ParseId(r.PostForm.Get("client_reference_id"))
		if err != nil || r.PostForm.Get("mode") != "subscription" || r.PostForm.Get("line_items[0][price]") != aloneTeamSeatsPrice {
			http.Error(w, "not a Team's payment page", http.StatusBadRequest)
			return
		}
		seats, _ := strconv.Atoi(r.PostForm.Get("line_items[1][quantity]"))
		start := server.NowUtc().Truncate(time.Second)
		plan := &aloneTeamPlan{id: "sub" + aloneTeamMark + server.NewId().String(), customerId: r.PostForm.Get("customer"),
			metadata: aloneMetadata(r.PostForm, "subscription_data["), seats: seats, start: start, end: start.AddDate(0, 1, 0), status: "incomplete"}
		// the first period is a short one, up to the hour that the months begin at
		if anchor, err := strconv.ParseInt(r.PostForm.Get("subscription_data[billing_cycle_anchor]"), 10, 64); err == nil {
			plan.end = time.Unix(anchor, 0).UTC()
		}
		self.stateLock.Lock()
		self.plans[networkId] = plan
		self.stateLock.Unlock()
		id := "cs" + aloneTeamMark + server.NewId().String()
		write(w, map[string]any{
			"id": id, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + id, "metadata": map[string]string{"team": "1"}, "client_reference_id": networkId.String(),
		})
	})
	of := func(id string) *aloneTeamPlan {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, plan := range self.plans {
			if plan.id == id || plan.invoiceId() == id {
				return plan
			}
		}
		return nil
	}
	mux.HandleFunc("GET /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		plan := of(r.PathValue("id"))
		if plan == nil {
			http.NotFound(w, r)
			return
		}
		write(w, plan.subscription(r.URL.Query()))
	})
	mux.HandleFunc("GET /v1/invoices/{id}", func(w http.ResponseWriter, r *http.Request) {
		plan := of(r.PathValue("id"))
		if plan == nil || plan.status == "incomplete" {
			http.NotFound(w, r)
			return
		}
		write(w, plan.invoice())
	})
	company := httptest.NewServer(mux)
	t.Cleanup(company.Close)
	self.companyUrl = company.URL
	previous := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(company.URL), HTTPClient: company.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
	restore, err := controller.Testing_UseLoopbackStripeOrigin(company.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
}

func (self *aloneTeamPlan) invoiceId() string {
	return "in" + strings.TrimPrefix(self.id, "sub")
}

// As a request with form asks for it. Once it is paid it names the Owner's card, from which our server knows the Team's country
// (stripeSetBilledRegion): without one the Team counts as one of the EEA, where its agents get no model.
func (self *aloneTeamPlan) subscription(form url.Values) map[string]any {
	item := func(id string, priceId string, quantity int) any {
		return map[string]any{"id": id + self.id, "object": "subscription_item", "quantity": quantity, "current_period_start": self.start.Unix(),
			"current_period_end": self.end.Unix(), "price": map[string]any{"id": priceId, "object": "price", "unit_amount": aloneTeamCents, "currency": "usd"}}
	}
	items := []any{item("si_first_", aloneTeamSeatsPrice, 1)}
	if 0 < self.seats {
		items = append(items, item("si_further_", aloneTeamSeatPrice, self.seats))
	}
	shown := map[string]any{"id": self.id, "object": "subscription", "status": self.status, "customer": self.customerId, "metadata": self.metadata,
		"current_period_start": self.start.Unix(), "current_period_end": self.end.Unix(), "latest_invoice": self.invoiceId(), "items": aloneList(items),
		"default_payment_method": nil}
	if self.status != "incomplete" {
		shown["default_payment_method"] = "pm_" + self.id
		if aloneExpands(form, "default_payment_method") {
			shown["default_payment_method"] = map[string]any{"id": "pm_" + self.id, "object": "payment_method", "type": "card",
				"card": map[string]any{"brand": "visa", "last4": "4242", "country": "US"}}
		}
	}
	return shown
}

// The first invoice, for the short first period at its share of a month's price.
func (self *aloneTeamPlan) invoice() map[string]any {
	share := func(cents int) int {
		return max(1, int(time.Duration(cents)*self.end.Sub(self.start)/self.end.AddDate(0, 1, 0).Sub(self.end)))
	}
	line := func(id string, priceId string, quantity int) any {
		return map[string]any{"id": id + self.id, "object": "line_item", "type": "subscription", "subscription": self.id, "amount": share(aloneTeamCents * quantity),
			"quantity": quantity, "currency": "usd", "price": map[string]any{"id": priceId}, "period": map[string]int64{"start": self.start.Unix(), "end": self.end.Unix()}}
	}
	cents, lines := share(aloneTeamCents), []any{line("il_first_", aloneTeamSeatsPrice, 1)}
	if 0 < self.seats {
		cents, lines = cents+share(aloneTeamCents*self.seats), append(lines, line("il_further_", aloneTeamSeatPrice, self.seats))
	}
	return map[string]any{"id": self.invoiceId(), "object": "invoice", "status": "paid", "paid": true, "billing_reason": "subscription_create", "currency": "usd",
		"amount_paid": cents, "total": cents, "created": self.start.Unix(), "customer": map[string]any{"id": self.customerId, "object": "customer"},
		"subscription": self.subscription(nil), "lines": aloneList(lines)}
}

// The payment on the page that a Team's Owner opened has arrived: the company tells our server of it, signed, as it tells of
// any other, and our server makes the plan of it.
func (self *alonePeople) paid(ctx context.Context, networkId server.Id) error {
	self.stateLock.Lock()
	plan, secret := self.plans[networkId], self.secret
	if plan == nil || plan.status != "incomplete" {
		self.stateLock.Unlock()
		return errors.New("nobody opened the payment page for this Team")
	}
	plan.status = "active"
	self.stateLock.Unlock()
	invoice := plan.invoice()
	invoice["customer"], invoice["subscription"] = plan.customerId, plan.id
	body, err := json.Marshal(map[string]any{"id": "evt" + aloneTeamMark + server.NewId().String(), "object": "event", "type": "invoice.paid",
		"created": plan.start.Unix(), "data": map[string]any{"object": invoice}})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.world.apiOrigin()+"/pay/stripe", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Stripe-Signature", computetest.FakeStripeSignature(server.NowUtc(), body, secret))
	response, err := self.world.apiClient().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		return fmt.Errorf("our server doesn't take the word that the Team is paid: %d: %s", response.StatusCode, said)
	}
	if tier := model.NetworkTierOf(ctx, networkId); tier != model.NetworkTierTeam {
		return fmt.Errorf("network %s is %s after its Team was paid", networkId, tier)
	}
	return nil
}

// The control's part about other people and devices.
func (self *alonePeople) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/pay-team", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return "", self.paid(ctx, networkId)
	})
	// answers how many days have passed in all
	of("/pass", func(_ context.Context, value func(name string) string) (string, error) {
		days, err := strconv.Atoi(value("days"))
		if err != nil || days < 0 {
			return "", fmt.Errorf("%q days can't pass", value("days"))
		}
		if days != 0 && alonePassDays == nil {
			return "", errors.New("this server was built without the tag sidecar_alone_days")
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if days != 0 {
			alonePassDays(days)
			self.days += days
		}
		return strconv.Itoa(self.days), nil
	})
}

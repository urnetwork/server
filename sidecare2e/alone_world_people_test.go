//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_people_test.go -- more than one device and more than one person in the server of the journeys
// (alone_world_test.go): what taskworker does beside api, the company that takes a Team's payment, and days that pass.
//
// Nothing here approves, lets in or changes a role. A recovery counts because its 72 hours are over and taskworker looks at
// it then, and a Team has its plan because somebody who bought it in an app has paid.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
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
	days int
	// the networks for which somebody opened the payment page of a Team
	bought map[server.Id]bool
	// where the company of a Team's payment stands
	companyUrl string
}

func newAlonePeople(t testing.TB, world *World) *alonePeople {
	t.Helper()
	people := &alonePeople{bought: map[server.Id]bool{}}
	t.Cleanup(installSite1DeviceGrant(t))
	// what a Team costs at the release, by the month (owner decision 911), and what each seat adds to
	t.Cleanup(model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: aloneTeamCents / 100, SeatUsd: aloneTeamCents / 100, IncludedSeats: 3,
		SeatQuotas: []string{"data", "storage", "smtp_connections_per_day", "dns_entries", "tls_endpoints"}}))
	t.Cleanup(worldInstallTeamLimits(DefaultWorldTeamSidecarLimits()))
	t.Cleanup(worldInstallTeamData(DefaultWorldTeamSettings().GrantDataByteCount))
	people.sellTeams(t)
	t.Cleanup(aloneRunTasks(world.T3().Context()))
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
		self.stateLock.Lock()
		self.bought[networkId] = true
		self.stateLock.Unlock()
		id := "cs_" + server.NewId().String()
		write(w, map[string]any{
			"id": id, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + id, "metadata": map[string]string{"team": "1"}, "client_reference_id": networkId.String(),
		})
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

// The payment of a Team that its Owner opened the payment page for has arrived.
func (self *alonePeople) paid(ctx context.Context, networkId server.Id) error {
	self.stateLock.Lock()
	bought := self.bought[networkId]
	delete(self.bought, networkId)
	self.stateLock.Unlock()
	if !bought {
		return errors.New("nobody opened the payment page for this Team")
	}
	return worldGrantTeamTier(ctx, networkId, DefaultWorldTeamSettings().GrantPeriod)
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

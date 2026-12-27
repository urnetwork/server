//go:build sidecar_pending

package controller

// At most one page to pay is open for a Team's first plan, whichever member or device asks (team_checkout_one_page.go;
// owner decision 1601), and the turn that one request has at a time (payment_page_lock.go). Against a fake Stripe.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Whether two requests of a network's were ever between their look at its pages and their answer at once. Each look is
// held for a moment, so that two that are not kept apart meet.
func (self *teamStripeTestEnv) watchCheckoutTurns() *atomic.Bool {
	overlapped := &atomic.Bool{}
	within := &atomic.Int32{}
	self.afterCheckoutList = func() {
		if within.Add(1) != 1 {
			overlapped.Store(true)
		}
		time.Sleep(100 * time.Millisecond)
		within.Add(-1)
	}
	return overlapped
}

// Fails unless the network's open pages are want.
func requireOpenTeamCheckouts(t testing.TB, env *teamStripeTestEnv, networkId server.Id, want ...string) {
	t.Helper()
	env.stateLock.Lock()
	defer env.stateLock.Unlock()
	open := []string{}
	for _, checkoutSession := range env.checkouts {
		if checkoutSession["client_reference_id"] == networkId.String() && checkoutSession["status"] == "open" {
			open = append(open, checkoutSession["id"].(string))
		}
	}
	if !slices.Equal(open, want) {
		t.Fatalf("the open pages are %v, want %v", open, want)
	}
}

// Changes the page as Stripe holds it.
func (self *teamStripeTestEnv) setCheckout(t testing.TB, sessionId string, values map[string]any) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, checkoutSession := range self.checkouts {
		if checkoutSession["id"] == sessionId {
			for key, value := range values {
				checkoutSession[key] = value
			}
			return
		}
	}
	t.Fatalf("no page %s", sessionId)
}

func (self *teamStripeTestEnv) setOnCheckoutExpire(onCheckoutExpire func(checkoutSession map[string]any) int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.onCheckoutExpire = onCheckoutExpire
}

func requireTeamPage(t testing.TB, step string, args *TeamCheckoutArgs, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := TeamCheckout(args, clientSession)
	if err != nil || result == nil || result.Error != nil || result.SessionId == "" {
		t.Fatalf("%s: %+v %v, want a page to pay", step, result, err)
	}
	return result.SessionId
}

func requireTeamPageRefused(t testing.TB, step string, args *TeamCheckoutArgs, clientSession *session.ClientSession, code string) {
	t.Helper()
	result, err := TeamCheckout(args, clientSession)
	if err != nil || result == nil || result.Error == nil || result.Error.Code != code || result.SessionId != "" {
		t.Fatalf("%s: %+v %v, want the refusal %s", step, result, err, code)
	}
}

// Another member is given the page that is open where it sells what they ask for, also one that Stripe made for another
// customer. Any other term, seats or kind of page closes it first, and one page is open at every step.
func TestTeamCheckoutIsOnePageForEveryMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, first := newTeamStripeTestNetwork(t, ctx)
		second := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})

		page := requireTeamPage(t, "the first member", &TeamCheckoutArgs{Seats: 5}, first)
		env.setCheckout(t, page, map[string]any{"customer": "cus_synthetic_another"})
		if again := requireTeamPage(t, "another member", &TeamCheckoutArgs{Seats: 5}, second); again != page {
			t.Fatalf("another member was given %s beside %s", again, page)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)

		for index, c := range []struct {
			step string
			args *TeamCheckoutArgs
		}{
			{"more seats", &TeamCheckoutArgs{Seats: 7}},
			{"a year", &TeamCheckoutArgs{Seats: 7, Term: TeamTermYear}},
			{"a page inside ur.io", &TeamCheckoutArgs{Seats: 7, Term: TeamTermYear, UiMode: StripeUiModeEmbedded}},
			{"the first offer again", &TeamCheckoutArgs{Seats: 5}},
		} {
			next := requireTeamPage(t, c.step, c.args, second)
			if next == page {
				t.Fatalf("%s: the page %s sells something else", c.step, next)
			}
			requireOpenTeamCheckouts(t, env, networkId, next)
			connect.AssertEqual(t, len(env.postedCheckoutForms()), index+2)
			env.setCheckout(t, next, map[string]any{"customer": "cus_synthetic_another"})
			page = next
		}
	})
}

// A page that Stripe can't be made to say is closed stays the only one: nothing opens beside it. One that closed although
// the answer was lost is closed, and the new one opens.
func TestTeamCheckoutOpensNothingBesideAPageThatMayBeOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, t.Context())
		page := requireTeamPage(t, "the first page", &TeamCheckoutArgs{Seats: 4}, clientSession)

		env.setOnCheckoutExpire(func(map[string]any) int { return http.StatusServiceUnavailable })
		requireTeamPageRefused(t, "Stripe closes nothing", &TeamCheckoutArgs{Seats: 6}, clientSession, PurchaseErrorCodeStartFailed)
		requireOpenTeamCheckouts(t, env, networkId, page)
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)

		env.setOnCheckoutExpire(func(checkoutSession map[string]any) int {
			checkoutSession["status"] = "expired"
			return http.StatusServiceUnavailable
		})
		next := requireTeamPage(t, "closed, the answer lost", &TeamCheckoutArgs{Seats: 6}, clientSession)
		requireOpenTeamCheckouts(t, env, networkId, next)
	})
}

// The page is paid between the look and its closing, or before it, and no event has come: the answer says that the team
// has a plan and nothing opens, whatever is asked for and whoever asks. Once that plan is over, a new one is sold.
func TestTeamCheckoutJustPaidSellsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, first := newTeamStripeTestNetwork(t, ctx)
		second := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
		page := requireTeamPage(t, "the first page", &TeamCheckoutArgs{Seats: 4}, first)
		env.setCheckout(t, page, map[string]any{"customer": "cus_synthetic_another"})
		env.setOnCheckoutExpire(func(checkoutSession map[string]any) int {
			checkoutSession["status"] = "complete"
			checkoutSession["subscription"] = map[string]any{"id": "sub_synthetic_just_paid", "status": "active"}
			return 0
		})
		requireTeamPageRefused(t, "paid as it was to be closed", &TeamCheckoutArgs{Seats: 6}, second, PurchaseErrorCodeAlreadySubscribed)
		env.setOnCheckoutExpire(nil)
		for _, clientSession := range []*session.ClientSession{first, second} {
			for _, seats := range []int64{4, 6} {
				requireTeamPageRefused(t, "paid and unheard", &TeamCheckoutArgs{Seats: seats}, clientSession, PurchaseErrorCodeAlreadySubscribed)
			}
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
		requireOpenTeamCheckouts(t, env, networkId)

		env.setCheckout(t, page, map[string]any{"subscription": map[string]any{"id": "sub_synthetic_just_paid", "status": "canceled"}})
		requireTeamPage(t, "once that plan is over", &TeamCheckoutArgs{Seats: 4}, second)
	})
}

// The page that sold the network the Pro that its Team credits is no plan of the Team's. That of any other running
// subscription is.
func TestTeamCheckoutPassesThePageOfTheProItCredits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		const pro = "sub_synthetic_checkout_pro"
		env.setSubscription(pro, networkId, false, "active")
		env.setInvoice("in_synthetic_checkout_pro", pro, "paid", "subscription_create", 500)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId: networkId, SubscriptionType: model.SubscriptionTypeSupporter, StartTime: now.Add(-time.Hour), EndTime: now.Add(29 * 24 * time.Hour),
				NetRevenue: model.UsdToNanoCents(5), SubscriptionMarket: model.SubscriptionMarketStripe, TransactionId: "in_synthetic_checkout_pro",
			}))
		})
		env.stateLock.Lock()
		env.checkouts = append(env.checkouts, map[string]any{
			"id": "cs_synthetic_pro_page", "object": "checkout.session", "mode": "subscription", "ui_mode": "hosted", "status": "complete",
			"client_reference_id": networkId.String(), "created": teamCheckoutNow().Unix(), "expires_at": teamCheckoutNow().Add(time.Hour).Unix(),
			"subscription": map[string]any{"id": "sub_synthetic_another", "status": "active"},
		})
		env.stateLock.Unlock()
		requireTeamPageRefused(t, "another subscription's page", &TeamCheckoutArgs{}, clientSession, PurchaseErrorCodeAlreadySubscribed)
		env.setCheckout(t, "cs_synthetic_pro_page", map[string]any{"subscription": map[string]any{"id": pro, "status": "active"}})
		requireTeamPage(t, "the credited Pro's page", &TeamCheckoutArgs{}, clientSession)
		connect.AssertEqual(t, env.postedCheckoutForms()[0].Get("subscription_data[metadata][pro_credit_subscription]"), pro)
	})
}

// One request of a network has the turn. Another waits, is told after its wait, and asks Stripe nothing; other networks do
// not wait; and a turn that fails is over.
func TestPaymentPageIsOneRequestsTurn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		defer testSetPaymentPageWait(200 * time.Millisecond)()
		ran := func(kind string, networkId server.Id) (ran bool, err error) {
			err = paymentPageAlone(ctx, kind, networkId, func() { ran = true })
			return
		}
		if err := paymentPageAlone(ctx, paymentPageTeamPlan, networkId, func() {
			if ran, err := ran(paymentPageTeamPlan, networkId); ran || !errors.Is(err, errPaymentPageBusy) {
				t.Fatalf("a second request within the turn ran %t, %v", ran, err)
			}
			requireTeamPageRefused(t, "without its turn", &TeamCheckoutArgs{}, clientSession, PurchaseErrorCodeStartFailed)
			if ran, err := ran(paymentPageTeamPlan, server.NewId()); !ran || err != nil {
				t.Fatalf("another network waited: %v", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 0)

		// the turn of another process
		connect.AssertEqual(t, server.QueuedOwnedRun(ctx, server.NewPgOwnershipKey(paymentPageTeamPlan, networkId), 0, func(*server.PgOwnedRun) {
			if ran, err := ran(paymentPageTeamPlan, networkId); ran || !errors.Is(err, errPaymentPageBusy) {
				t.Fatalf("a request within another process's turn ran %t, %v", ran, err)
			}
			if ran, err := ran(paymentPageComputePlan, networkId); !ran || err != nil {
				t.Fatalf("a compute plan waited for a Team's: %v", err)
			}
		}), true)

		failed := errors.New("synthetic failure")
		if err := paymentPageAlone(ctx, paymentPageTeamPlan, networkId, func() { panic(failed) }); err == nil {
			t.Fatal("a turn that failed said nothing")
		}
		requireTeamPage(t, "once the turn is over", &TeamCheckoutArgs{}, clientSession)
		connect.AssertEqual(t, paymentPageNetworks.requestCount(networkId), 0)
	})
}

func testSetPaymentPageWait(waitTimeout time.Duration) func() {
	previous := paymentPageSettingsFunc
	paymentPageSettingsFunc = func() *paymentPageSettings {
		settings := defaultPaymentPageSettings()
		settings.WaitTimeout = waitTimeout
		return settings
	}
	return func() { paymentPageSettingsFunc = previous }
}

// One network that asks more often at once than a process has sessions to give holds one of them: another network has its
// turn at once. The requests that waited then run one after the other.
func TestPaymentPageOneNetworkLeavesRoomForOthers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		busyId := server.NewId()
		requestCount := 2 * defaultPaymentPageSettings().ProcessMaxCount
		started, release := make(chan struct{}, requestCount), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var within atomic.Int32
		ended := make(chan error, requestCount)
		for index := range requestCount {
			kind := []string{paymentPageComputePlan, paymentPageTeamPlan}[index%2]
			go func() {
				ended <- paymentPageAlone(ctx, kind, busyId, func() {
					if within.Add(1) != 1 {
						t.Errorf("two requests of one network have a session")
					}
					started <- struct{}{}
					<-release
					within.Add(-1)
				})
			}()
		}
		select {
		case <-started:
		case err := <-ended:
			t.Fatalf("a request ended before its turn: %v", err)
		}
		for deadline := time.Now().Add(10 * time.Second); paymentPageNetworks.requestCount(busyId) < requestCount; time.Sleep(time.Millisecond) {
			if deadline.Before(time.Now()) {
				t.Fatalf("%d of %d requests came", paymentPageNetworks.requestCount(busyId), requestCount)
			}
		}
		connect.AssertEqual(t, len(paymentPageSlots), 1)
		ran := false
		if err := paymentPageAlone(ctx, paymentPageTeamPlan, server.NewId(), func() { ran = true }); err != nil || !ran {
			t.Fatalf("another network had no turn: %v", err)
		}
		unblock()
		for range requestCount {
			connect.AssertEqual(t, <-ended, nil)
		}
		connect.AssertEqual(t, paymentPageNetworks.requestCount(busyId), 0)
		connect.AssertEqual(t, len(paymentPageSlots), 0)
	})
}

// A request's waits are one: what it waited for its network's place is gone from its wait for the turn.
func TestPaymentPageWaitsOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const wait = 3 * time.Second
		defer testSetPaymentPageWait(wait)()
		networkId := server.NewId()
		// another process has the turn all the while
		connect.AssertEqual(t, server.QueuedOwnedRun(ctx, server.NewPgOwnershipKey(paymentPageTeamPlan, networkId), 0, func(*server.PgOwnedRun) {
			startTime := time.Now()
			ended := make(chan error, 2)
			for range 2 {
				go func() {
					ended <- paymentPageAlone(ctx, paymentPageTeamPlan, networkId, func() { t.Error("a request ran within another's turn") })
				}()
			}
			for range 2 {
				connect.AssertEqual(t, errors.Is(<-ended, errPaymentPageBusy), true)
			}
			if waited := time.Since(startTime); 2*wait <= waited {
				t.Errorf("two requests waited %s, one after the other", waited)
			}
		}), true)
	})
}

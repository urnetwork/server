package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// One account with a Stripe and a Google Play subscription that renew, at
// synthetic stores on loopback, and the deletion route in front of it.
type networkRemoveUnavailableFixture struct {
	stripe      *networkRemoveStripeFake
	play        *playCancelFake
	userSession *session.ClientSession
	router      *router.Router
}

const (
	networkRemoveUnavailableInvoiceId      = "in_synthetic_unavailable"
	networkRemoveUnavailableSubscriptionId = "sub_synthetic_unavailable"
	networkRemoveUnavailablePurchaseToken  = "synthetic-unavailable-play"
)

func newNetworkRemoveUnavailableFixture(t testing.TB, ctx context.Context, play *playCancelFake) *networkRemoveUnavailableFixture {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "remove-unavailable", userId)
	now := server.NowUtc()
	fixture := &networkRemoveUnavailableFixture{
		stripe:      newNetworkRemoveStripeFake(t),
		play:        play,
		userSession: networkRemoveTestSession(ctx, networkId, userId),
	}
	addNetworkRemoveStripeRenewal(t, ctx, networkId, networkRemoveUnavailableInvoiceId, now.Add(-time.Hour), now.Add(time.Hour))
	fixture.stripe.add(networkRemoveUnavailableInvoiceId, networkRemoveUnavailableSubscriptionId, "active")
	server.Raise(model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          now.Add(-time.Hour),
		EndTime:            now.Add(time.Hour),
		NetRevenue:         model.UsdToNanoCents(1),
		SubscriptionMarket: model.SubscriptionMarketGoogle,
		PurchaseToken:      networkRemoveUnavailablePurchaseToken,
	}))
	renews := true
	play.subs[networkRemoveUnavailablePurchaseToken] = playCancelTestSubscription("SUBSCRIPTION_STATE_ACTIVE", &renews)
	fixture.router = router.NewRouter(ctx, []*router.Route{
		router.NewRoute("POST", "/auth/network-delete", func(w http.ResponseWriter, r *http.Request) {
			router.WrapNoAuth(func(*session.ClientSession) (*NetworkRemoveResult, error) {
				return NetworkRemove(fixture.userSession)
			}, w, r)
		}),
	})
	return fixture
}

func (self *networkRemoveUnavailableFixture) remove() *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/auth/network-delete", nil)
	request.RemoteAddr = "192.0.2.10:4500"
	response := httptest.NewRecorder()
	self.router.ServeHTTP(response, request)
	return response
}

// The refused deletion is answered 503 with a retry hint and leaves the
// account.
func (self *networkRemoveUnavailableFixture) requireRefused(t testing.TB) {
	t.Helper()
	if w := self.remove(); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
		t.Errorf("answered %d with Retry-After %q, want 503 and 1: %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if model.GetNetwork(self.userSession) == nil {
		t.Fatal("the refused deletion removed the network")
	}
}

func (self *networkRemoveUnavailableFixture) requireRemoved(t testing.TB) {
	t.Helper()
	w := self.remove()
	var result NetworkRemoveResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil || result.Error != nil {
		t.Fatalf("the same request, once the store answers, is answered %d: %s", w.Code, w.Body.String())
	}
	if model.GetNetwork(self.userSession) != nil {
		t.Fatal("the same request left the network")
	}
}

// The reads of the Stripe invoice, and the ends asked of Stripe and Play.
func (self *networkRemoveUnavailableFixture) requireStoreCalls(t testing.TB, wantReads int, wantEnds int) {
	t.Helper()
	reads, stripeEnds := self.stripe.counts(networkRemoveUnavailableInvoiceId, networkRemoveUnavailableSubscriptionId)
	self.play.lock.Lock()
	playEnds := len(self.play.cancelBody)
	self.play.lock.Unlock()
	if reads != wantReads || stripeEnds != wantEnds || playEnds != wantEnds {
		t.Errorf("Stripe was read %d times and asked for %d ends, Play for %d; want %d, %d and %d", reads, stripeEnds, playEnds, wantReads, wantEnds, wantEnds)
	}
}

// While the session store does not answer, a deletion is refused before a
// subscription is read or ended.
func TestNetworkRemoveEndsNoSubscriptionWhileTheStoreIsUnavailable(t *testing.T) {
	play := newPlayCancelFake(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := newNetworkRemoveUnavailableFixture(t, t.Context(), play)
		defer fixture.userSession.Cancel()
		stopped := testutil.ToFloat64(networkRemoveStoppedAfterRenewalEndCounter)

		_, pop := server.Testing_StallAuthRedisDials(48)
		fixture.requireRefused(t)
		pop()
		fixture.requireStoreCalls(t, 0, 0)

		fixture.requireRemoved(t)
		fixture.requireStoreCalls(t, 1, 1)
		if got := testutil.ToFloat64(networkRemoveStoppedAfterRenewalEndCounter); got != stopped {
			t.Errorf("counted %v deletions stopped after ending a renewal, want none", got-stopped)
		}
	})
}

// A store that fails after its check stops the deletion with the renewals
// ended: it is answered 503 with a retry hint, logged with its network and
// counted, and the same request finishes it and ends nothing twice.
func TestNetworkRemoveFinishesAfterTheStoreFailsPastItsCheck(t *testing.T) {
	play := newPlayCancelFake(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := newNetworkRemoveUnavailableFixture(t, t.Context(), play)
		defer fixture.userSession.Cancel()
		stopped := testutil.ToFloat64(networkRemoveStoppedAfterRenewalEndCounter)
		requireStopped := func(want float64) {
			t.Helper()
			if got := testutil.ToFloat64(networkRemoveStoppedAfterRenewalEndCounter) - stopped; got != want {
				t.Errorf("counted %v deletions stopped after ending a renewal, want %v", got, want)
			}
		}

		log := captureStripeErrorTextTestLog(t, func() {
			restore := session.Testing_FailRevocationRecordWrites(errors.New("synthetic session store outage"))
			defer restore()
			fixture.requireRefused(t)
		})
		fixture.requireStoreCalls(t, 1, 1)
		requireStopped(1)
		if want := fixture.userSession.ByJwt.NetworkId.String() + ": account deletion stopped after ending a renewal (2 ended)"; strings.Count(log, want) != 1 {
			t.Errorf("the log does not say once %q", want)
		}

		fixture.requireRemoved(t)
		// Stripe's renewal closed with its first end, so it is not read again
		fixture.requireStoreCalls(t, 1, 1)
		requireStopped(1)
	})
}

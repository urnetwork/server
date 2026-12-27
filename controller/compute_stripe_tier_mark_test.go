//go:build sidecar_pending

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The mark of a move cut between its two updates is Stripe's to keep and a hand's to write (DESIGN-COMPUTE §48.6). One
// that putting the move back does not take away ends its event with an error, for Stripe to deliver again later, after
// a few requests: the event used to ask Stripe over and over until its time was up.
func TestComputeTierMarkThatStaysEndsItsEvent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "mark-stays")
		subscriptionId := self.buy(sidecar.ComputeTierPro)
		client, err := self.instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		// far more than an event needs, so one that never ends is ended here
		const endless = 40
		reads, end := atomic.Int32{}, atomic.Pointer[context.CancelFunc]{}
		target, err := url.Parse(self.rail.Url())
		if err != nil {
			tb.Fatal(err)
		}
		pass := httputil.NewSingleHostReverseProxy(target)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/"+subscriptionId && reads.Add(1) == endless {
				(*end.Load())()
			}
			pass.ServeHTTP(w, r)
		}))
		tb.Cleanup(proxy.Close)
		self.instance.settings.ApiUrl = proxy.URL

		// writes metadata on the subscription at Stripe, as a person at its dashboard can
		write := func(metadata map[string]string) {
			tb.Helper()
			if _, err := client.V1Subscriptions.Update(self.ctx, subscriptionId, &stripe.SubscriptionUpdateParams{Metadata: metadata}); err != nil {
				tb.Fatal(err)
			}
		}
		marked := func() string {
			return self.rail.Subscription(subscriptionId)["metadata"].(map[string]string)[computeStripeMetadataTierStep]
		}
		// hands the webhook the last change of the subscription: how often it read the subscription, and its error
		updated := func() (int32, error) {
			tb.Helper()
			event := &StripeWebhookArgs{}
			if err := json.Unmarshal(self.rail.Events().Last("customer.subscription.updated").Body, event); err != nil {
				tb.Fatal(err)
			}
			ctx, cancel := context.WithCancel(self.ctx)
			defer cancel()
			end.Store(&cancel)
			reads.Store(0)
			_, _, err := self.instance.Webhook(ctx, event)
			return reads.Load(), err
		}

		step := strconv.FormatInt(self.clock.Now().Add(-time.Hour).UnixMilli(), 10)
		write(map[string]string{computeStripeMetadataTierStep: step})
		if _, err := updated(); err != nil || marked() != "" {
			tb.Fatalf("a mark of an hour ago is not taken away: %v, the mark %q", err, marked())
		}
		// the same mark again: Stripe answers the second step back from what it kept of the first, and changes nothing
		write(map[string]string{computeStripeMetadataTierStep: step})
		if count, err := updated(); err == nil || errors.Is(err, context.Canceled) || marked() == "" || endless <= count {
			tb.Fatalf("a mark that stays: %v after %d reads, the mark %q", err, count, marked())
		}
		// a network's id written another way names no tier of that network, so nothing is put back
		write(map[string]string{
			computeStripeMetadataTierStep: strconv.FormatInt(self.clock.Now().Add(-2*time.Hour).UnixMilli(), 10),
			computeStripeMetadataNetwork:  strings.ReplaceAll(self.networkId.String(), "-", ""),
		})
		if count, err := updated(); err == nil || errors.Is(err, context.Canceled) || marked() == "" || endless <= count {
			tb.Fatalf("a mark on a subscription that names no tier: %v after %d reads, the mark %q", err, count, marked())
		}
		self.requireRenews(subscriptionId, "after the marks", sidecar.ComputeTierPro)

		// with the hand's writing gone, the next delivery ends well
		write(map[string]string{computeStripeMetadataTierStep: "", computeStripeMetadataNetwork: self.networkId.String()})
		if _, err := updated(); err != nil {
			tb.Fatalf("a subscription with no mark: %v", err)
		}
	})
}

// Putting a cut move back ends within the time that its lock allows (ComputeLedgerSettings.TierChangeTimeout), whatever
// Stripe does: a Stripe that never answers it would have it still write once the lock let the person's next move in.
func TestComputeTierPutBackEndsBeforeItsLock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "put-back-hangs")
		subscriptionId := self.buy(sidecar.ComputeTierPro)
		client, err := self.instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := client.V1Subscriptions.Update(self.ctx, subscriptionId, &stripe.SubscriptionUpdateParams{Metadata: map[string]string{
			computeStripeMetadataTierStep: strconv.FormatInt(self.clock.Now().Add(-time.Hour).UnixMilli(), 10),
		}}); err != nil {
			tb.Fatal(err)
		}
		event := &StripeWebhookArgs{}
		if err := json.Unmarshal(self.rail.Events().Last("customer.subscription.updated").Body, event); err != nil {
			tb.Fatal(err)
		}
		target, err := url.Parse(self.rail.Url())
		if err != nil {
			tb.Fatal(err)
		}
		// Stripe takes every change of the subscription and answers none, until its caller leaves or the test's bound
		// ends the event
		ctx, cancel := context.WithCancel(self.ctx)
		defer cancel()
		pass := httputil.NewSingleHostReverseProxy(target)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/subscriptions/"+subscriptionId {
				pass.ServeHTTP(w, r)
				return
			}
			// the server tells of a caller that left once the body is read
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
				cancel()
			}
		}))
		tb.Cleanup(proxy.Close)
		self.instance.settings.ApiUrl = proxy.URL
		// only the lock's own time may end it here
		self.instance.settings.RequestTimeout = time.Hour
		ledger := *self.instance.deps.Ledger
		ledger.TierChangeTimeout = 250 * time.Millisecond
		self.instance.deps.Ledger = &ledger
		if _, _, err := self.instance.Webhook(ctx, event); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			tb.Fatalf("a put back that Stripe never answers: %v, ended by the test %t", err, ctx.Err() != nil)
		}
	})
}

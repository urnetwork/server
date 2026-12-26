package controller

// The count of a Checkout session's declined cards
// (subscription_stripe_checkout_cycling.go), which keeps no card: what is kept
// for a session are the ids of Stripe's events, and the cards are read from those
// events and compared in memory. No database, no Redis and no request to Stripe;
// the same through the webhook, Redis and a synthetic Stripe is in
// subscription_stripe_trial_abuse_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

const cyclingTestSessionId = "cs_test_synthetic"

// A watch of one open session, with what it keeps, reads and expires at hand.
type cyclingTestWatch struct {
	*stripeCheckoutCyclingWatch
	// what Redis would hold for the session, the earliest first
	kept []string
	// the card each event names at Stripe, "" for none
	cards map[string]string
	// how many of an event's next reads fail
	failReads map[string]int
	// while set, Stripe answers no read
	down bool
	// the events read, in order
	reads   []string
	expired []string
}

func newCyclingTestWatch() *cyclingTestWatch {
	now := time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)
	self := &cyclingTestWatch{cards: map[string]string{}, failReads: map[string]int{}}
	holder := &stripeCardHolder{settings: defaultStripeCardHoldSettings(), store: newStripeCardHoldTestStore(now)}
	self.stripeCheckoutCyclingWatch = &stripeCheckoutCyclingWatch{
		settings: defaultStripeCheckoutCyclingSettings,
		openSessions: func(ctx context.Context, failure *stripeCardFailure, customerSessionLimit int) ([]*stripeCheckoutCyclingSession, error) {
			if 0 < len(self.expired) {
				return nil, nil
			}
			return []*stripeCheckoutCyclingSession{{Id: cyclingTestSessionId, Status: "open"}}, nil
		},
		addDecline: func(ctx context.Context, checkoutSessionId string, eventId string, now time.Time, retention time.Duration) ([]string, error) {
			if !slices.Contains(self.kept, eventId) {
				self.kept = append(self.kept, eventId)
			}
			return slices.Clone(self.kept), nil
		},
		dropDecline: func(ctx context.Context, checkoutSessionId string, eventId string) error {
			self.kept = slices.DeleteFunc(self.kept, func(kept string) bool { return kept == eventId })
			return nil
		},
		declinedCard: func(ctx context.Context, eventId string) (string, error) {
			self.reads = append(self.reads, eventId)
			if self.down {
				return "", errors.New("synthetic outage")
			}
			if 0 < self.failReads[eventId] {
				self.failReads[eventId] -= 1
				return "", errors.New("synthetic failure")
			}
			return self.cards[eventId], nil
		},
		expire: func(ctx context.Context, checkoutSessionId string) error {
			self.expired = append(self.expired, checkoutSessionId)
			return nil
		},
		holds: func() *stripeCardHolder { return holder },
		now:   func() time.Time { return now },
	}
	return self
}

// decline is a card declined in the session: its event, delivered once.
func (self *cyclingTestWatch) decline(eventId string, card string, reasonClass string) {
	self.cards[eventId] = card
	self.watch(context.Background(), &stripeCardFailure{
		EventId: eventId, CustomerId: "cus_synthetic", OwnerKind: stripeCardFailureOwnerCustomer, OwnerId: "cus_synthetic",
		Kind: stripeCardFailureKindCharge, ReasonClass: reasonClass, CardKey: card,
	})
}

func (self *cyclingTestWatch) requireOpen(t testing.TB, name string) {
	t.Helper()
	if 0 < len(self.expired) {
		t.Fatalf("%s: the session was closed", name)
	}
}

func (self *cyclingTestWatch) requireClosed(t testing.TB, name string) {
	t.Helper()
	if len(self.expired) != 1 || self.expired[0] != cyclingTestSessionId {
		t.Fatalf("%s: expired %v, want the session", name, self.expired)
	}
}

// Two cards leave the session open however often each is tried, and the third
// card closes it. What is kept is one event id for each card, and a failure reads
// at most two events.
func TestThreeDeclinedCardsCloseACheckoutAndNoneIsKept(t *testing.T) {
	watch := newCyclingTestWatch()
	for i, card := range []string{"card:one", "card:one", "pm_two", "card:one", "pm_two", "pm_two", "card:one"} {
		watch.reads = nil
		watch.decline(fmt.Sprintf("evt_%d", i), card, "insufficient_funds")
		watch.requireOpen(t, fmt.Sprintf("the decline %d of two cards", i+1))
		if 2 < len(watch.reads) {
			t.Fatalf("the decline %d read %v", i+1, watch.reads)
		}
	}
	connect.AssertEqual(t, watch.kept, []string{"evt_0", "evt_2"})

	watch.decline("evt_third", "card:three", "insufficient_funds")
	watch.requireClosed(t, "the third card")
	for _, kept := range watch.kept {
		if !strings.HasPrefix(kept, "evt_") {
			t.Errorf("%q is kept", kept)
		}
	}
}

// A failure that names no card is a card of its own.
func TestDeclinesThatNameNoCardCountEach(t *testing.T) {
	watch := newCyclingTestWatch()
	watch.decline("evt_1", "", "other")
	watch.decline("evt_2", "", "other")
	watch.requireOpen(t, "two unnamed cards")
	watch.decline("evt_3", "", "other")
	watch.requireClosed(t, "the third unnamed card")
}

// One card declined twice at the same moment: both events are kept before either
// is compared. The earlier stays, the later is taken out, and neither counts two.
func TestOneCardDeclinedTwiceAtOnceIsOneCard(t *testing.T) {
	watch := newCyclingTestWatch()
	watch.kept = []string{"evt_first", "evt_second"}
	watch.cards["evt_first"], watch.cards["evt_second"] = "card:one", "card:one"
	watch.decline("evt_first", "card:one", "insufficient_funds")
	connect.AssertEqual(t, watch.kept, []string{"evt_first", "evt_second"})
	watch.decline("evt_second", "card:one", "insufficient_funds")
	connect.AssertEqual(t, watch.kept, []string{"evt_first"})
	watch.decline("evt_third", "card:two", "insufficient_funds")
	watch.requireOpen(t, "two cards")
	watch.decline("evt_fourth", "card:three", "insufficient_funds")
	watch.requireClosed(t, "the third card")
}

// A read that fails once is asked again and counts as ever. While Stripe answers
// no read, a customer's session is not closed on a guess; the next declined card
// counts all of them.
func TestADeclinedCardThatCannotBeReadIsCountedLater(t *testing.T) {
	watch := newCyclingTestWatch()
	watch.decline("evt_1", "card:one", "insufficient_funds")
	watch.decline("evt_2", "card:two", "insufficient_funds")
	watch.failReads["evt_1"] = 1
	watch.decline("evt_3", "card:three", "insufficient_funds")
	watch.requireClosed(t, "the third card, after one failed read")

	watch = newCyclingTestWatch()
	watch.decline("evt_1", "card:one", "insufficient_funds")
	watch.decline("evt_2", "card:two", "insufficient_funds")
	watch.failReads["evt_1"], watch.failReads["evt_2"] = 100, 100
	watch.decline("evt_3", "card:three", "insufficient_funds")
	watch.requireOpen(t, "cards that cannot be read")
	connect.AssertEqual(t, watch.kept, []string{"evt_1", "evt_2", "evt_3"})
	watch.failReads = map[string]int{}
	watch.decline("evt_4", "card:three", "insufficient_funds")
	watch.requireClosed(t, "the next decline, of the third card again")
}

// Cards declined while Stripe answers no read are missed only then: afterwards
// each counts once however often it was tried meanwhile, two of them leave the
// session open, and the third card closes it.
func TestCardsDeclinedInAnOutageCountAfterIt(t *testing.T) {
	watch := newCyclingTestWatch()
	watch.decline("evt_1", "card:one", "insufficient_funds")
	watch.down = true
	watch.decline("evt_2", "card:two", "insufficient_funds")
	watch.decline("evt_2_again", "card:two", "insufficient_funds")
	watch.requireOpen(t, "the outage")
	connect.AssertEqual(t, watch.kept, []string{"evt_1", "evt_2", "evt_2_again"})
	watch.down = false
	watch.decline("evt_1_again", "card:one", "insufficient_funds")
	watch.requireOpen(t, "two different cards after the outage")
	watch.decline("evt_3", "card:three", "insufficient_funds")
	watch.requireClosed(t, "the third different card")
}

// A Radar block closes the session at the first card and waits for no read.
func TestARadarBlockClosesACheckoutWithoutAnyRead(t *testing.T) {
	watch := newCyclingTestWatch()
	watch.decline("evt_1", "card:one", "insufficient_funds")
	watch.reads = nil
	watch.decline("evt_2", "card:two", stripeCardFailureReasonBlocked)
	watch.requireClosed(t, "a Radar block")
	connect.AssertEqual(t, len(watch.reads), 0)
}

// The card read from an event at Stripe is the one the webhook read when the
// event came, for both kinds of failure, by fingerprint and without one.
func TestTheCardOfAnEventIsTheOneTheWebhookRead(t *testing.T) {
	card := func(fingerprint string) map[string]any {
		if fingerprint == "" {
			return map[string]any{}
		}
		return map[string]any{"fingerprint": fingerprint}
	}
	events := map[string]map[string]any{}
	want := map[string]string{"evt_none": ""}
	for name, fingerprint := range map[string]string{"print": "synthetic", "id": ""} {
		cardKey := "pm_synthetic"
		if fingerprint != "" {
			cardKey = "card:" + fingerprint
		}
		events["evt_charge_"+name] = map[string]any{"type": "charge.failed", "data": map[string]any{"object": map[string]any{
			"id": "ch_synthetic", "payment_method": "pm_synthetic", "payment_method_details": map[string]any{"type": "card", "card": card(fingerprint)},
		}}}
		events["evt_setup_"+name] = map[string]any{"type": "setup_intent.setup_failed", "data": map[string]any{"object": map[string]any{
			"id": "seti_synthetic", "last_setup_error": map[string]any{"payment_method": map[string]any{"id": "pm_synthetic", "type": "card", "card": card(fingerprint)}},
		}}}
		want["evt_charge_"+name], want["evt_setup_"+name] = cardKey, cardKey
	}
	events["evt_none"] = map[string]any{"type": "charge.failed", "data": map[string]any{"object": map[string]any{"id": "ch_synthetic"}}}
	for eventId, event := range events {
		event["id"] = eventId
	}

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event, ok := events[strings.TrimPrefix(r.URL.Path, "/v1/events/")]
		if !ok || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer sk_test_synthetic" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(event)
	}))
	defer testServer.Close()
	previousBaseUrl, previousTokenFunc := stripeApiBaseUrl, stripeApiTokenFunc
	stripeApiBaseUrl, stripeApiTokenFunc = testServer.URL, func() string { return "sk_test_synthetic" }
	defer func() {
		stripeApiBaseUrl, stripeApiTokenFunc = previousBaseUrl, previousTokenFunc
	}()

	ctx := context.Background()
	recorder := &stripeCardFailureRecorder{settings: defaultStripeCardFailureSettings(), now: time.Now}
	for eventId, event := range events {
		cardKey, err := stripeDeclinedCardOfEvent(ctx, eventId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, cardKey, want[eventId])

		raw, err := json.Marshal(event)
		connect.AssertEqual(t, err, nil)
		var delivered StripeWebhookArgs
		connect.AssertEqual(t, json.Unmarshal(raw, &delivered), nil)
		failure := recorder.readFailure(ctx, &delivered)
		if failure == nil || failure.CardKey != cardKey {
			t.Errorf("%s: the webhook read %+v, Stripe's event names %q", eventId, failure, cardKey)
		}
	}
	if _, err := stripeDeclinedCardOfEvent(ctx, "evt_unknown"); err == nil {
		t.Error("an event Stripe does not have was read")
	}
}

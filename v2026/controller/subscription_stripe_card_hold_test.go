package controller

// Hermetic tests of the holds after card testing (subscription_stripe_card_hold.go)
// and of the purchase start that reads them and spends its budgets
// (subscription_stripe_purchase_limit.go, owner 2026-11-28): what a burst
// holds for each kind of owner, that a hold refuses its network's and its
// address's card purchases for its duration only, the budgets each kind of
// start spends, and the code and words each refusal answers. Redis, Stripe,
// the budgets' database and the key of the address hash are fakes here; the
// composed path through the real ones is subscription_stripe_card_hold_db_test.go.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// An in-memory hold store with the Redis store's rules, on a clock the test
// moves: a hold ends at its expiry and a renewal moves the expiry, and an
// origin ends a retention after its last member was added. Safe for
// concurrent use.
type stripeCardHoldTestStore struct {
	stateLock     sync.Mutex
	now           time.Time
	holdEndTimes  map[string]time.Time
	originMembers map[string][]string
	// by origin key and member, NUL-separated
	originEndTimes map[string]time.Time
	// when set, every call fails with it
	err error
}

func newStripeCardHoldTestStore(now time.Time) *stripeCardHoldTestStore {
	return &stripeCardHoldTestStore{
		now:            now,
		holdEndTimes:   map[string]time.Time{},
		originMembers:  map[string][]string{},
		originEndTimes: map[string]time.Time{},
	}
}

// Moves the store's clock.
func (self *stripeCardHoldTestStore) advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(duration)
}

// Makes every call fail with err, or none for nil.
func (self *stripeCardHoldTestStore) failWith(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.err = err
}

func (self *stripeCardHoldTestStore) hold(ctx context.Context, subjects []string, ownerKind string, duration time.Duration) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return self.err
	}
	for _, subject := range subjects {
		self.holdEndTimes[subject] = self.now.Add(duration)
	}
	return nil
}

func (self *stripeCardHoldTestStore) longestHold(ctx context.Context, subjects []string) (string, time.Duration, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return "", 0, self.err
	}
	subject, remaining := "", time.Duration(0)
	for _, candidate := range subjects {
		if endTime, ok := self.holdEndTimes[candidate]; ok && remaining < endTime.Sub(self.now) {
			subject, remaining = candidate, endTime.Sub(self.now)
		}
	}
	return subject, remaining, nil
}

func (self *stripeCardHoldTestStore) addOrigin(ctx context.Context, key string, members []string, retention time.Duration) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return self.err
	}
	// each member expires a retention after its last add, as in Redis
	for _, member := range members {
		if !slices.Contains(self.originMembers[key], member) {
			self.originMembers[key] = append(self.originMembers[key], member)
		}
		self.originEndTimes[key+"\x00"+member] = self.now.Add(retention)
	}
	return nil
}

func (self *stripeCardHoldTestStore) origin(ctx context.Context, key string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return nil, self.err
	}
	members := []string{}
	for _, member := range self.originMembers[key] {
		if endTime, ok := self.originEndTimes[key+"\x00"+member]; ok && self.now.Before(endTime) {
			members = append(members, member)
		}
	}
	if len(members) == 0 {
		return nil, nil
	}
	return members, nil
}

// The subjects held now, sorted.
func (self *stripeCardHoldTestStore) held() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := []string{}
	for subject, endTime := range self.holdEndTimes {
		if self.now.Before(endTime) {
			held = append(held, subject)
		}
	}
	slices.Sort(held)
	return held
}

// Installs a holder on the store, at the default settings, whose Stripe
// lookups answer from the maps, and returns the hold lines it writes.
func installStripeCardHoldTestHolder(
	t testing.TB,
	store *stripeCardHoldTestStore,
	customerCheckoutSessionIds map[string][]string,
	paymentIntentCheckoutSessionIds map[string]string,
) func() []string {
	linesLock := sync.Mutex{}
	lines := []string{}
	previous := stripeCardHolds
	stripeCardHolds = &stripeCardHolder{
		settings: defaultStripeCardHoldSettings(),
		store:    store,
		customerCheckoutSessionIds: func(ctx context.Context, customerId string, limit int) ([]string, error) {
			return customerCheckoutSessionIds[customerId], nil
		},
		paymentIntentCheckoutSessionId: func(ctx context.Context, paymentIntentId string) (string, error) {
			return paymentIntentCheckoutSessionIds[paymentIntentId], nil
		},
		reportHold: func(line string) {
			linesLock.Lock()
			defer linesLock.Unlock()
			lines = append(lines, line)
		},
	}
	t.Cleanup(func() {
		stripeCardHolds = previous
	})
	return func() []string {
		linesLock.Lock()
		defer linesLock.Unlock()
		return slices.Clone(lines)
	}
}

// Installs the holder of installStripeCardHoldTestHolder, and a recorder at
// the fixed clock whose bursts it holds; returns the hold lines.
func installStripeCardHoldTestRecorder(
	t testing.TB,
	now time.Time,
	customerNetworkIds map[string]server.Id,
	store *stripeCardHoldTestStore,
	customerCheckoutSessionIds map[string][]string,
	paymentIntentCheckoutSessionIds map[string]string,
) func() []string {
	holdLines := installStripeCardHoldTestHolder(t, store, customerCheckoutSessionIds, paymentIntentCheckoutSessionIds)
	installStripeCardFailureTestRecorderHolding(t, now, customerNetworkIds, func(ctx context.Context, failure *stripeCardFailure) {
		stripeCardHolds.holdBurst(ctx, failure)
	})
	return holdLines
}

// A synthetic keyed hash of a test address: the tests have no key for the
// real one.
func stripePurchaseTestAddressHash(clientIp string) [32]byte {
	return sha256.Sum256([]byte("synthetic test address " + clientIp))
}

func stripePurchaseTestAddressHashHex(clientIp string) string {
	addressHash := stripePurchaseTestAddressHash(clientIp)
	return hex.EncodeToString(addressHash[:])
}

// Keys each session's address by its synthetic hash; a session whose address
// does not parse has none, as infrastructure excluded from caller limits.
func installStripePurchaseTestAddresses(t testing.TB) {
	previous := stripePurchaseAddressFunc
	stripePurchaseAddressFunc = func(clientSession *session.ClientSession) *stripePurchaseAddress {
		clientIp, _, err := server.SplitClientAddress(clientSession.ClientAddress)
		if err != nil {
			return nil
		}
		addressHash := stripePurchaseTestAddressHash(clientIp)
		return &stripePurchaseAddress{
			HashHex:  hex.EncodeToString(addressHash[:]),
			BudgetId: server.Id([16]byte(addressHash[:16])),
		}
	}
	t.Cleanup(func() {
		stripePurchaseAddressFunc = previous
	})
}

// A session of a signed-in buyer of the network, or a signed-out one for nil,
// calling from the address.
func stripePurchaseTestSession(ctx context.Context, networkId *server.Id, clientAddress string) *session.ClientSession {
	var byJwt *session.ByJwt
	if networkId != nil {
		byJwt = &session.ByJwt{
			NetworkId: *networkId,
			UserId:    server.NewId(),
		}
	}
	clientSession := session.Testing_CreateClientSession(ctx, byJwt)
	clientSession.ClientAddress = clientAddress
	return clientSession
}

// In-memory budgets with the rules of model.CheckAndRecordAccountActionBudgets,
// on a clock the test moves: a spend takes one from every budget, and only
// when every one has room; a refusal spends nothing and names the budget with
// the longest wait, until its oldest attempt leaves the window. Safe for
// concurrent use.
type stripePurchaseTestBudgets struct {
	stateLock sync.Mutex
	now       time.Time
	// the budget's id and action -> its attempt times, oldest first
	attemptTimes map[string][]time.Time
	// when set, every spend answers it
	err error
}

// Installs the budgets as the purchase starts' spend.
func installStripePurchaseTestBudgets(t testing.TB, now time.Time) *stripePurchaseTestBudgets {
	budgets := &stripePurchaseTestBudgets{
		now:          now,
		attemptTimes: map[string][]time.Time{},
	}
	previous := stripePurchaseSpendBudgets
	stripePurchaseSpendBudgets = budgets.spend
	t.Cleanup(func() {
		stripePurchaseSpendBudgets = previous
	})
	return budgets
}

func (self *stripePurchaseTestBudgets) advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(duration)
}

// Makes every spend answer err, or spend for nil.
func (self *stripePurchaseTestBudgets) failWith(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.err = err
}

func (self *stripePurchaseTestBudgets) spend(ctx context.Context, budgets ...model.AccountActionBudget) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return self.err
	}
	key := func(budget model.AccountActionBudget) string {
		return budget.Id.String() + "/" + budget.Action
	}
	var refusal *model.AccountActionBudgetRefusal
	for _, budget := range budgets {
		attemptTimes := []time.Time{}
		for _, attemptTime := range self.attemptTimes[key(budget)] {
			if !attemptTime.Before(self.now.Add(-budget.Window)) {
				attemptTimes = append(attemptTimes, attemptTime)
			}
		}
		self.attemptTimes[key(budget)] = attemptTimes
		if len(attemptTimes) < budget.Limit {
			continue
		}
		retryAfter := attemptTimes[0].Add(budget.Window).Sub(self.now)
		if refusal == nil || refusal.RetryAfter < retryAfter {
			refusal = &model.AccountActionBudgetRefusal{
				Action:     budget.Action,
				Window:     budget.Window,
				RetryAfter: retryAfter,
			}
		}
	}
	if refusal != nil {
		return refusal
	}
	for _, budget := range budgets {
		self.attemptTimes[key(budget)] = append(self.attemptTimes[key(budget)], self.now)
	}
	return nil
}

// The yearly plan's checkout a card tester runs cards through: the Checkout
// session's customer is one Checkout made, which the server never knew, so
// the burst is the customer's. It holds the network that started the session
// and the address it came from, for a day, at every card purchase entry; the
// same network from another address, and another network from the held
// address, are refused too_many_attempts, while another network from another
// address is not.
func TestStripeCardHoldsTheNetworkAndAddressOfACheckoutCustomersBurst(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)
	store := newStripeCardHoldTestStore(now)
	holdLines := installStripeCardHoldTestRecorder(t, now, nil, store, map[string][]string{
		"cus_synthetic_checkout_made": {"cs_synthetic_trial"},
	}, nil)
	installStripePurchaseTestAddresses(t)
	networkHolds := stripeCardHoldsTotal.WithLabelValues(stripeCardHoldSubjectNetwork)
	addressHolds := stripeCardHoldsTotal.WithLabelValues(stripeCardHoldSubjectAddress)
	networkHoldsBefore, addressHoldsBefore := testutil.ToFloat64(networkHolds), testutil.ToFloat64(addressHolds)
	networkRefusals := stripePurchaseRefusalsTotal.WithLabelValues(stripePurchaseEntryPaymentSheet, stripePurchaseRefusalHoldNetwork)
	addressRefusals := stripePurchaseRefusalsTotal.WithLabelValues(stripePurchaseEntryCheckout, stripePurchaseRefusalHoldAddress)
	networkRefusalsBefore, addressRefusalsBefore := testutil.ToFloat64(networkRefusals), testutil.ToFloat64(addressRefusals)

	networkId := server.NewId()
	trialStart := newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "198.51.100.10:41000"), stripePurchaseEntryCheckout, &networkId, true)
	if refusal := trialStart.holdRefusal(ctx); refusal != nil {
		t.Fatalf("nothing is held before the burst: %+v", refusal)
	}
	trialStart.recordOrigin(ctx, "cs_synthetic_trial")

	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	for i := range 6 {
		event := stripeSetupFailedTestEvent(t, "seti_synthetic_trial", "cus_synthetic_checkout_made", "card_declined", "generic_decline", now.Add(-time.Duration(60-i)*time.Second))
		if result, err := StripeWebhook(event, webhookSession); err != nil || result == nil {
			t.Fatalf("setup_intent.setup_failed: %+v %v", result, err)
		}
	}

	networkSubject := stripeCardHoldNetworkSubject(networkId)
	addressSubject := stripeCardHoldAddressSubject(stripePurchaseTestAddressHashHex("198.51.100.10"))
	want := []string{networkSubject, addressSubject}
	slices.Sort(want)
	if held := store.held(); !slices.Equal(held, want) {
		t.Fatalf("the burst held %q, want the session's network and address %q", held, want)
	}
	if lines := holdLines(); len(lines) != 1 || !strings.Contains(lines[0], "held for 24 hours after the card failure burst of customer cus_synthetic_checkout_made") {
		t.Fatalf("the hold must log one line, got %q", lines)
	}
	if got := testutil.ToFloat64(networkHolds) - networkHoldsBefore; got != 1 {
		t.Fatalf("network holds counted %v, want 1", got)
	}
	if got := testutil.ToFloat64(addressHolds) - addressHoldsBefore; got != 1 {
		t.Fatalf("address holds counted %v, want 1", got)
	}

	// the network, from another address: a payment sheet
	refusal := newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "203.0.113.20:41000"), stripePurchaseEntryPaymentSheet, &networkId, true).holdRefusal(ctx)
	if refusal == nil || refusal.Code != PurchaseErrorCodeTooManyAttempts || !strings.Contains(refusal.Message, "Please try again in 24 hours.") {
		t.Fatalf("the held network must be refused too_many_attempts for 24 hours, got %+v", refusal)
	}
	// another network, from the held address: a data pack
	otherNetworkId := server.NewId()
	refusal = newStripePurchaseStart(stripePurchaseTestSession(ctx, &otherNetworkId, "198.51.100.10:42000"), stripePurchaseEntryCheckout, &otherNetworkId, false).holdRefusal(ctx)
	if refusal == nil || refusal.Code != PurchaseErrorCodeTooManyAttempts {
		t.Fatalf("another network from the held address must be refused, got %+v", refusal)
	}
	// signed out, from the held address
	if refusal := newStripePurchaseStart(stripePurchaseTestSession(ctx, nil, "198.51.100.10:43000"), stripePurchaseEntryPayData, nil, false).holdRefusal(ctx); refusal == nil {
		t.Fatal("a signed-out checkout from the held address must be refused")
	}
	// another network from another address
	if refusal := newStripePurchaseStart(stripePurchaseTestSession(ctx, &otherNetworkId, "203.0.113.20:42000"), stripePurchaseEntryCheckout, &otherNetworkId, true).holdRefusal(ctx); refusal != nil {
		t.Fatalf("another network from another address is not held: %+v", refusal)
	}
	if got := testutil.ToFloat64(networkRefusals) - networkRefusalsBefore; got != 1 {
		t.Fatalf("payment sheet refusals by a network hold counted %v, want 1", got)
	}
	if got := testutil.ToFloat64(addressRefusals) - addressRefusalsBefore; got != 1 {
		t.Fatalf("checkout refusals by an address hold counted %v, want 1", got)
	}
}

// A burst of a network (its customer is the one the server made) holds the
// network and every address that started its card purchases, and no address
// that only started another network's.
func TestStripeCardHoldsTheAddressesOfANetworksBurst(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 7, 30, 0, 0, time.UTC)
	networkId := server.NewId()
	store := newStripeCardHoldTestStore(now)
	installStripeCardHoldTestRecorder(t, now, map[string]server.Id{"cus_synthetic_server_made": networkId}, store, nil, nil)
	installStripePurchaseTestAddresses(t)

	for _, clientAddress := range []string{"198.51.100.31:40000", "198.51.100.32:40000"} {
		newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, clientAddress), stripePurchaseEntryPaymentSheet, &networkId, true).recordOrigin(ctx, "")
	}
	otherNetworkId := server.NewId()
	newStripePurchaseStart(stripePurchaseTestSession(ctx, &otherNetworkId, "203.0.113.33:40000"), stripePurchaseEntryCheckout, &otherNetworkId, false).recordOrigin(ctx, "cs_synthetic_other")

	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	for i := range 6 {
		// a new payment sheet intent each time, one customer
		event := stripeSetupFailedTestEvent(t, "seti_synthetic_sheet_"+string(rune('a'+i)), "cus_synthetic_server_made", "card_declined", "stolen_card", now.Add(-time.Duration(i)*time.Minute))
		if _, err := StripeWebhook(event, webhookSession); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		stripeCardHoldNetworkSubject(networkId),
		stripeCardHoldAddressSubject(stripePurchaseTestAddressHashHex("198.51.100.31")),
		stripeCardHoldAddressSubject(stripePurchaseTestAddressHashHex("198.51.100.32")),
	}
	slices.Sort(want)
	if held := store.held(); !slices.Equal(held, want) {
		t.Fatalf("the network's burst held %q, want the network and its two addresses %q", held, want)
	}
}

// A checkout made without signing in records only its address: the burst of
// its payment intent (no customer) holds that address, and no network.
func TestStripeCardHoldsOnlyTheAddressOfASignedOutCheckoutsBurst(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	store := newStripeCardHoldTestStore(now)
	installStripeCardHoldTestRecorder(t, now, nil, store, nil, map[string]string{
		"pi_synthetic_paydata": "cs_synthetic_paydata",
	})
	installStripePurchaseTestAddresses(t)

	newStripePurchaseStart(stripePurchaseTestSession(ctx, nil, "198.51.100.40:40000"), stripePurchaseEntryPayData, nil, false).recordOrigin(ctx, "cs_synthetic_paydata")

	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	for i := range 6 {
		event := stripeWebhookEvent(t, "charge.failed", map[string]any{
			"id":                     "ch_synthetic_paydata_" + string(rune('a'+i)),
			"object":                 "charge",
			"payment_intent":         "pi_synthetic_paydata",
			"failure_code":           "card_declined",
			"outcome":                map[string]any{"type": "issuer_declined", "reason": "generic_decline"},
			"payment_method_details": map[string]any{"type": "card"},
		})
		event.Created = now.Add(-time.Duration(i) * time.Second).Unix()
		if _, err := StripeWebhook(event, webhookSession); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{stripeCardHoldAddressSubject(stripePurchaseTestAddressHashHex("198.51.100.40"))}
	if held := store.held(); !slices.Equal(held, want) {
		t.Fatalf("the signed-out checkout's burst held %q, want only its address %q", held, want)
	}
}

// A SetupIntent with no customer has no Checkout session Stripe can list: its
// burst holds nothing, and says so.
func TestStripeCardHoldsNothingForASetupIntentWithoutCustomer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 8, 30, 0, 0, time.UTC)
	store := newStripeCardHoldTestStore(now)
	holdLines := installStripeCardHoldTestRecorder(t, now, nil, store, nil, nil)
	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	for i := range 6 {
		event := stripeSetupFailedTestEvent(t, "seti_synthetic_alone", "", "incorrect_number", "", now.Add(-time.Duration(i)*time.Second))
		if _, err := StripeWebhook(event, webhookSession); err != nil {
			t.Fatal(err)
		}
	}
	if held := store.held(); len(held) != 0 {
		t.Fatalf("nothing is known to hold, got %q", held)
	}
	if lines := holdLines(); len(lines) != 1 || !strings.Contains(lines[0], "none for the burst of intent seti_synthetic_alone") {
		t.Fatalf("the burst must say it held nothing, got %q", lines)
	}
}

// A hold ends a day after its burst, naming what is left of it on the way;
// a burst that goes on renews it for a day from then.
func TestStripeCardHoldEndsAfterADayAndABurstThatGoesOnRenewsIt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	endingNetworkId := server.NewId()
	renewedNetworkId := server.NewId()
	store := newStripeCardHoldTestStore(now)
	installStripeCardHoldTestRecorder(t, now, map[string]server.Id{
		"cus_synthetic_ending":  endingNetworkId,
		"cus_synthetic_renewed": renewedNetworkId,
	}, store, nil, nil)
	installStripePurchaseTestAddresses(t)
	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	// count failures of the customer, each its own intent, within the
	// recorder's burst window
	deliver := func(customerId string, count int, first int) {
		for i := first; i < first+count; i += 1 {
			event := stripeSetupFailedTestEvent(t, "seti_"+customerId+"_"+string(rune('a'+i)), customerId, "card_declined", "generic_decline", now.Add(-time.Duration(i)*time.Second))
			if _, err := StripeWebhook(event, webhookSession); err != nil {
				t.Fatal(err)
			}
		}
	}
	refusal := func(networkId server.Id) *stripePurchaseRefusal {
		return newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "203.0.113.50:40000"), stripePurchaseEntryCheckout, &networkId, false).holdRefusal(ctx)
	}

	deliver("cus_synthetic_ending", 6, 0)
	store.advance(24*time.Hour - time.Minute)
	if r := refusal(endingNetworkId); r == nil || !strings.Contains(r.Message, "Please try again in 1 minute.") {
		t.Fatalf("a minute before its end the hold must refuse and name the minute, got %+v", r)
	}
	store.advance(time.Minute)
	if r := refusal(endingNetworkId); r != nil {
		t.Fatalf("the hold must end a day after its burst, got %+v", r)
	}

	// a burst, then the burst going on 12 hours later: 11 failures within the
	// window burst at the sixth and again at the eleventh
	deliver("cus_synthetic_renewed", 6, 0)
	store.advance(12 * time.Hour)
	deliver("cus_synthetic_renewed", 5, 6)
	store.advance(13 * time.Hour)
	if r := refusal(renewedNetworkId); r == nil || !strings.Contains(r.Message, "Please try again in 11 hours.") {
		t.Fatalf("a renewed hold must run a day from its renewal, got %+v", r)
	}
	store.advance(11 * time.Hour)
	if r := refusal(renewedNetworkId); r != nil {
		t.Fatalf("the renewed hold must end a day after the renewal, got %+v", r)
	}
}

// Holds that cannot be read refuse nothing, and holds that cannot be placed
// never fail the webhook.
func TestStripeCardHoldsThatCannotBeReadOrPlacedFailNothing(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	networkId := server.NewId()
	store := newStripeCardHoldTestStore(now)
	installStripeCardHoldTestRecorder(t, now, map[string]server.Id{"cus_synthetic_unreachable": networkId}, store, nil, nil)
	installStripePurchaseTestAddresses(t)
	store.hold(ctx, []string{stripeCardHoldNetworkSubject(networkId)}, stripeCardFailureOwnerNetwork, 24*time.Hour)
	store.failWith(errors.New("synthetic redis unavailable"))

	start := newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "203.0.113.60:40000"), stripePurchaseEntryCheckout, &networkId, true)
	if refusal := start.holdRefusal(ctx); refusal != nil {
		t.Fatalf("unreadable holds must refuse nothing, got %+v", refusal)
	}
	start.recordOrigin(ctx, "cs_synthetic_unreachable")

	webhookSession := session.Testing_CreateClientSession(ctx, nil)
	for i := range 6 {
		event := stripeSetupFailedTestEvent(t, "seti_synthetic_unreachable_"+string(rune('a'+i)), "cus_synthetic_unreachable", "card_declined", "generic_decline", now.Add(-time.Duration(i)*time.Second))
		if result, err := StripeWebhook(event, webhookSession); err != nil || result == nil {
			t.Fatalf("a hold that cannot be placed must not fail the webhook: %+v %v", result, err)
		}
	}
}

// The budgets each kind of start spends: a signed-in free trial the network's
// hourly purchase starts and its daily trials, and its address's daily trials
// and card purchases; a signed-in plan or data pack the network's hourly
// starts and the address's daily card purchases; a checkout made without
// signing in only its address's; and a caller with no address that counts
// only its network's.
func TestStripePurchaseStartSpendsTheBudgetsOfItsKind(t *testing.T) {
	ctx := context.Background()
	installStripePurchaseTestAddresses(t)
	settings := defaultStripePurchaseStartSettings()
	networkId := server.NewId()
	addressHash := stripePurchaseTestAddressHash("198.51.100.70")
	addressBudgetId := server.Id([16]byte(addressHash[:16]))

	budgetsOf := func(start *stripePurchaseStart) []model.AccountActionBudget {
		budgets := start.budgets(settings)
		for _, budget := range budgets {
			if budget.ExtendLimitInTx != nil || budget.AttemptTimeSpread != 0 {
				t.Fatalf("a purchase budget neither grows nor spreads its attempts: %+v", budget)
			}
		}
		return budgets
	}
	same := func(got []model.AccountActionBudget, want []model.AccountActionBudget) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i].Id != want[i].Id || got[i].Action != want[i].Action || got[i].Limit != want[i].Limit || got[i].Window != want[i].Window {
				return false
			}
		}
		return true
	}
	networkHourly := model.AccountActionBudget{Id: networkId, Action: model.AccountActionStripePurchaseStart, Limit: 10, Window: time.Hour}
	networkTrial := model.AccountActionBudget{Id: networkId, Action: model.AccountActionStripeTrialStart, Limit: 3, Window: 24 * time.Hour}
	addressTrial := model.AccountActionBudget{Id: addressBudgetId, Action: model.AccountActionStripeTrialStartAddress, Limit: 10, Window: 24 * time.Hour}
	addressDaily := model.AccountActionBudget{Id: addressBudgetId, Action: model.AccountActionStripePurchaseStartAddress, Limit: 20, Window: 24 * time.Hour}

	trial := budgetsOf(newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "198.51.100.70:40000"), stripePurchaseEntryCheckout, &networkId, true))
	if want := []model.AccountActionBudget{networkHourly, networkTrial, addressTrial, addressDaily}; !same(trial, want) {
		t.Fatalf("a signed-in free trial spends %+v, want %+v", trial, want)
	}
	plan := budgetsOf(newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "198.51.100.70:40000"), stripePurchaseEntryPaymentIntent, &networkId, false))
	if want := []model.AccountActionBudget{networkHourly, addressDaily}; !same(plan, want) {
		t.Fatalf("a signed-in plan or data pack spends %+v, want %+v", plan, want)
	}
	signedOut := budgetsOf(newStripePurchaseStart(stripePurchaseTestSession(ctx, nil, "198.51.100.70:40000"), stripePurchaseEntryPayData, nil, false))
	if want := []model.AccountActionBudget{addressDaily}; !same(signedOut, want) {
		t.Fatalf("a signed-out data pack spends %+v, want %+v", signedOut, want)
	}
	noAddress := budgetsOf(newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "no address"), stripePurchaseEntryPaymentSheet, &networkId, true))
	if want := []model.AccountActionBudget{networkHourly, networkTrial}; !same(noAddress, want) {
		t.Fatalf("a free trial with no address that counts spends %+v, want %+v", noAddress, want)
	}
}

// The owner's caps (2026-11-28) and the hourly budget, with the code and
// words of each refusal.
func TestStripePurchaseStartDefaultSettings(t *testing.T) {
	settings := defaultStripePurchaseStartSettings()
	if settings.NetworkLimit != 10 || settings.NetworkWindow != time.Hour ||
		settings.TrialNetworkLimit != 3 || settings.TrialAddressLimit != 10 || settings.TrialWindow != 24*time.Hour ||
		settings.AddressLimit != 20 || settings.AddressWindow != 24*time.Hour {
		t.Fatalf("purchase start settings %+v", settings)
	}
	if settings == defaultStripePurchaseStartSettings() {
		t.Fatal("each call must return a new instance")
	}
	holdSettings := defaultStripeCardHoldSettings()
	if holdSettings.HoldDuration != 24*time.Hour || holdSettings.OriginRetention != 48*time.Hour {
		t.Fatalf("hold settings %+v", holdSettings)
	}
	if PurchaseErrorCodeTooManyAttempts != "too_many_attempts" {
		t.Fatalf("the refusal code is a wire contract: %q", PurchaseErrorCodeTooManyAttempts)
	}
}

// A network starts at most 3 free trials a day, refused too_many_attempts
// with the wait, and its monthly plan is not a trial; an address starts at
// most 10 free trials a day whatever its networks, and another address is
// not held back. A refusal spends nothing.
func TestStripePurchaseStartCapsFreeTrialsByNetworkAndAddress(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 11, 0, 0, 0, time.UTC)
	installStripePurchaseTestAddresses(t)
	installStripePurchaseTestBudgets(t, now)
	trialNetworkRefusals := stripePurchaseRefusalsTotal.WithLabelValues(stripePurchaseEntryCheckout, stripePurchaseRefusalTrialNetwork)
	trialAddressRefusals := stripePurchaseRefusalsTotal.WithLabelValues(stripePurchaseEntryPaymentSheet, stripePurchaseRefusalTrialAddress)
	trialNetworkBefore, trialAddressBefore := testutil.ToFloat64(trialNetworkRefusals), testutil.ToFloat64(trialAddressRefusals)
	start := func(networkId server.Id, clientAddress string, entry string, trial bool) *stripePurchaseRefusal {
		return newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, clientAddress), entry, &networkId, trial).budgetRefusal(ctx, defaultStripePurchaseStartSettings())
	}

	networkId := server.NewId()
	for i := range 3 {
		if refusal := start(networkId, "198.51.100.80:40000", stripePurchaseEntryCheckout, true); refusal != nil {
			t.Fatalf("free trial %d was refused: %+v", i+1, refusal)
		}
	}
	refusal := start(networkId, "198.51.100.80:40000", stripePurchaseEntryCheckout, true)
	if refusal == nil || refusal.Code != PurchaseErrorCodeTooManyAttempts ||
		refusal.Message != "You have reached the maximum number of attempts for starting a free trial in the last 24 hours. Please try again in 24 hours." {
		t.Fatalf("the fourth free trial of the day must be refused too_many_attempts, got %+v", refusal)
	}
	if refusal := start(networkId, "198.51.100.80:40000", stripePurchaseEntryCheckout, false); refusal != nil {
		t.Fatalf("the monthly plan is not a free trial: %+v", refusal)
	}

	// 3 more networks from the address: 10 free trials from it in all
	for n := range 3 {
		otherNetworkId := server.NewId()
		trials := 3
		if n == 2 {
			trials = 1
		}
		for i := range trials {
			if refusal := start(otherNetworkId, "198.51.100.80:40000", stripePurchaseEntryPaymentSheet, true); refusal != nil {
				t.Fatalf("network %d's free trial %d was refused: %+v", n, i+1, refusal)
			}
		}
		if n == 2 {
			refusal := start(otherNetworkId, "198.51.100.80:40000", stripePurchaseEntryPaymentSheet, true)
			if refusal == nil || refusal.Code != PurchaseErrorCodeTooManyAttempts || !strings.Contains(refusal.Message, "starting a free trial from your network address in the last 24 hours") {
				t.Fatalf("the eleventh free trial from the address must be refused, got %+v", refusal)
			}
			// the refusal spent nothing of the network's trials
			if refusal := start(otherNetworkId, "203.0.113.80:40000", stripePurchaseEntryPaymentSheet, true); refusal != nil {
				t.Fatalf("another address is not held back: %+v", refusal)
			}
		}
	}
	if got := testutil.ToFloat64(trialNetworkRefusals) - trialNetworkBefore; got != 1 {
		t.Fatalf("checkout refusals by the network's free trials counted %v, want 1", got)
	}
	if got := testutil.ToFloat64(trialAddressRefusals) - trialAddressBefore; got != 1 {
		t.Fatalf("payment sheet refusals by the address's free trials counted %v, want 1", got)
	}
}

// An address starts at most 20 card purchases a day, data packs made without
// signing in among them, refused too_many_attempts until the first of them
// leaves the day.
func TestStripePurchaseStartCapsAnAddressesCardPurchasesForTheDay(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	installStripePurchaseTestAddresses(t)
	budgets := installStripePurchaseTestBudgets(t, now)
	start := func() *stripePurchaseRefusal {
		return newStripePurchaseStart(stripePurchaseTestSession(ctx, nil, "198.51.100.90:40000"), stripePurchaseEntryPayData, nil, false).budgetRefusal(ctx, defaultStripePurchaseStartSettings())
	}
	for i := range 20 {
		if refusal := start(); refusal != nil {
			t.Fatalf("data pack checkout %d was refused: %+v", i+1, refusal)
		}
		budgets.advance(time.Minute)
	}
	refusal := start()
	if refusal == nil || refusal.Code != PurchaseErrorCodeTooManyAttempts ||
		refusal.Message != "You have reached the maximum number of attempts for starting a card purchase from your network address in the last 24 hours. Please try again in 24 hours." {
		t.Fatalf("the 21st card purchase of the day from the address must be refused, got %+v", refusal)
	}
	// the first leaves the trailing day a moment past 24 hours, as the budget
	// counts an attempt at the window's start
	budgets.advance(24*time.Hour - 20*time.Minute + time.Second)
	if refusal := start(); refusal != nil {
		t.Fatalf("the first purchase has left the day: %+v", refusal)
	}
}

// The network's hourly budget and a busy budget keep answering rate_limited,
// as before.
func TestStripePurchaseStartKeepsTheHourlyBudgetRateLimited(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	installStripePurchaseTestAddresses(t)
	budgets := installStripePurchaseTestBudgets(t, now)
	networkId := server.NewId()
	start := func() *stripePurchaseRefusal {
		return newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "198.51.100.100:40000"), stripePurchaseEntryCheckout, &networkId, false).budgetRefusal(ctx, defaultStripePurchaseStartSettings())
	}
	for i := range 10 {
		if refusal := start(); refusal != nil {
			t.Fatalf("purchase start %d was refused: %+v", i+1, refusal)
		}
	}
	refusal := start()
	if refusal == nil || refusal.Code != PurchaseErrorCodeRateLimited || !strings.Contains(refusal.Message, "starting a card purchase in the last hour") {
		t.Fatalf("the eleventh purchase start of the hour must be refused rate_limited, got %+v", refusal)
	}
	budgets.failWith(model.ErrAccountActionBudgetsBusy)
	refusal = start()
	if refusal == nil || refusal.Code != PurchaseErrorCodeRateLimited || refusal.Message != stripePurchaseStartBusyMessage {
		t.Fatalf("a busy budget must be refused rate_limited, got %+v", refusal)
	}
}

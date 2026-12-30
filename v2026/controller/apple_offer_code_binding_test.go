package controller

// Root-cause tests for UPGRADE.md A1 (offer-code redemptions carry no
// appAccountToken, so the verify endpoint answered `invalid` and the app
// finished the transaction without any network being credited) and for the
// plain trial bought in Apple's sheet when the code could not be used, which
// was refused the same way (owner 2026-12-08, "bind via signed-in check").
// They drive VerifyAppleTransactionClaims -- the exact input the api/handlers
// pinned-root verifier hands it -- against a fake transactional store (no db,
// fixed clock), so they run without the test database.
// apple_signed_in_binding_db_test.go runs the signed-in binding against the
// database.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const offerCodeTestProductId = "supporter_yearly_26"

// offerCodeTestNow is fixed; purchase dates in the claims are relative to it.
var offerCodeTestNow = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

type offerCodeFakeState struct {
	networks map[server.Id]bool
	offers   map[server.Id]model.OnboardingOffer
	bindings map[string]server.Id
	// the offer identifier each binding was made with
	bindingOffers map[string]string
	// ledger: transaction id -> network
	ledger map[string]server.Id
	// the transactions a refund on record stands for
	refunded map[string]bool
	moves    map[string]model.StorePurchaseMove
}

func (self *offerCodeFakeState) clone() *offerCodeFakeState {
	c := &offerCodeFakeState{
		networks:      map[server.Id]bool{},
		offers:        map[server.Id]model.OnboardingOffer{},
		bindings:      map[string]server.Id{},
		bindingOffers: map[string]string{},
		ledger:        map[string]server.Id{},
		refunded:      map[string]bool{},
		moves:         map[string]model.StorePurchaseMove{},
	}
	for k, v := range self.refunded {
		c.refunded[k] = v
	}
	for k, v := range self.networks {
		c.networks[k] = v
	}
	for k, v := range self.offers {
		c.offers[k] = v
	}
	for k, v := range self.bindings {
		c.bindings[k] = v
	}
	for k, v := range self.bindingOffers {
		c.bindingOffers[k] = v
	}
	for k, v := range self.ledger {
		c.ledger[k] = v
	}
	for k, v := range self.moves {
		c.moves[k] = v
	}
	return c
}

// offerCodeFakeStore is one fake transaction over a staged copy of the state;
// the runner publishes the copy only on commit, like a db rollback.
type offerCodeFakeStore struct {
	state *offerCodeFakeState
}

func (self *offerCodeFakeStore) BoundNetworkId(originalTransactionId string) (server.Id, bool) {
	networkId, ok := self.state.bindings[originalTransactionId]
	return networkId, ok
}

func (self *offerCodeFakeStore) NetworkExists(networkId server.Id) bool {
	return self.state.networks[networkId]
}

func (self *offerCodeFakeStore) OfferForUpdate(networkId server.Id) *model.OnboardingOffer {
	offer, ok := self.state.offers[networkId]
	if !ok {
		return nil
	}
	return &offer
}

func (self *offerCodeFakeStore) Bind(transaction *validatedAppleTransaction, networkId server.Id, offerIdentifier string) bool {
	if _, ok := self.state.bindings[transaction.originalTransactionId]; ok {
		return false
	}
	self.state.bindings[transaction.originalTransactionId] = networkId
	self.state.bindingOffers[transaction.originalTransactionId] = offerIdentifier
	return true
}

func (self *offerCodeFakeStore) RedeemOffer(networkId server.Id, at time.Time) bool {
	// the same predicate as model.RedeemOnboardingOfferInTx
	offer, ok := self.state.offers[networkId]
	if !ok || offer.RedeemedAt != nil || !at.Before(offer.ExpiresAt) {
		return false
	}
	store := model.OnboardingStoreApple
	offer.RedeemedAt = &at
	offer.Store = &store
	self.state.offers[networkId] = offer
	return true
}

func (self *offerCodeFakeStore) Credit(transaction *validatedAppleTransaction) bool {
	if self.state.refunded[transaction.transactionId] {
		transaction.revoked = true
		return false
	}
	if _, ok := self.state.ledger[transaction.transactionId]; ok {
		return false
	}
	self.state.ledger[transaction.transactionId] = transaction.networkId
	return true
}

func (self *offerCodeFakeStore) CreditedNetworkId(transactionId string) (server.Id, bool) {
	networkId, ok := self.state.ledger[transactionId]
	return networkId, ok
}

func (self *offerCodeFakeStore) MovedTo(originalTransactionId string) *model.StorePurchaseMove {
	if move, ok := self.state.moves[originalTransactionId]; ok {
		return &move
	}
	return nil
}

// offerCodeMoveFakeStore is the move rules' view of the binding tests' state:
// every account here has a sign-in, so the rules refuse before they would
// write.
type offerCodeMoveFakeStore struct {
	state *offerCodeFakeState
}

func (self *offerCodeMoveFakeStore) NetworkExists(networkId server.Id) bool {
	return self.state.networks[networkId]
}

func (self *offerCodeMoveFakeStore) NetworkDeleted(networkId server.Id) bool {
	return false
}

func (self *offerCodeMoveFakeStore) GuestReach(networkId server.Id, now time.Time) (model.GuestReach, bool, error) {
	return model.GuestReach{Reason: "it is not a guest account"}, self.state.networks[networkId], nil
}

func (self *offerCodeMoveFakeStore) MovedTo(originalTransactionId string) *model.StorePurchaseMove {
	if move, ok := self.state.moves[originalTransactionId]; ok {
		return &move
	}
	return nil
}

func (self *offerCodeMoveFakeStore) Move(transaction *validatedAppleTransaction, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool {
	panic("the binding tests move no subscription")
}

func (self *offerCodeMoveFakeStore) CreditedNetworkId(transaction *validatedAppleTransaction) (server.Id, bool) {
	networkId, ok := self.state.ledger[transaction.transactionId]
	return networkId, ok
}

func (self *offerCodeMoveFakeStore) CreditKnown(transaction *validatedAppleTransaction) bool {
	return true
}

func (self *offerCodeMoveFakeStore) HoldsWindow(networkId server.Id, transaction *validatedAppleTransaction, now time.Time) bool {
	return self.state.ledger[transaction.transactionId] == networkId
}

func (self *offerCodeMoveFakeStore) Credit(transaction *validatedAppleTransaction) (bool, error) {
	panic("the binding tests move no subscription")
}

func (self *offerCodeMoveFakeStore) Rehome(transaction *validatedAppleTransaction, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) []server.Id {
	panic("the binding tests move no subscription")
}

func (self *offerCodeMoveFakeStore) RecordMove(transaction *validatedAppleTransaction, fromNetworkId server.Id, source storeMoveSource, toNetworkId server.Id, rehomed bool) {
	panic("the binding tests move no subscription")
}

func (self *offerCodeMoveFakeStore) RecordCreditUnknown(transaction *validatedAppleTransaction, toNetworkId server.Id) {
	panic("the binding tests move no subscription")
}

type offerCodeFakeEnv struct {
	state     *offerCodeFakeState
	refreshed []server.Id
	// the support records, once per store, action and evidence
	recorded []*model.PaymentReconciliationEvent
}

// installOfferCodeFakes swaps the binding seams for the fake store and
// restores them when the test ends.
func installOfferCodeFakes(t *testing.T) *offerCodeFakeEnv {
	env := &offerCodeFakeEnv{
		state: (&offerCodeFakeState{}).clone(),
	}
	previousRun := appleOfferCodeBindingRunFunc
	previousName := appleOfferReferenceNameFunc
	previousRefresh := appleOfferCodeProRefreshFunc
	previousLookup := appleOfferCodeBindingLookupFunc
	previousNow := appleVerifyNowFunc
	previousMoveRun := appleSubscriptionMoveRunFunc
	previousMoveLookup := appleSubscriptionMoveLookupFunc
	previousRecord := appleRecordUnownedTransactionFunc
	t.Cleanup(func() {
		appleOfferCodeBindingRunFunc = previousRun
		appleOfferReferenceNameFunc = previousName
		appleOfferCodeProRefreshFunc = previousRefresh
		appleOfferCodeBindingLookupFunc = previousLookup
		appleVerifyNowFunc = previousNow
		appleSubscriptionMoveRunFunc = previousMoveRun
		appleSubscriptionMoveLookupFunc = previousMoveLookup
		appleRecordUnownedTransactionFunc = previousRecord
	})
	appleOfferCodeBindingRunFunc = func(
		ctx context.Context,
		callback func(store appleOfferCodeBindingTx) appleOfferCodeBindingResult,
	) appleOfferCodeBindingResult {
		staged := env.state.clone()
		result := callback(&offerCodeFakeStore{state: staged})
		if result.commit {
			env.state = staged
		}
		return result
	}
	appleOfferReferenceNameFunc = func() string {
		return model.OnboardingAppleOfferReferenceNameDefault
	}
	appleOfferCodeProRefreshFunc = func(ctx context.Context, networkId server.Id) {
		env.refreshed = append(env.refreshed, networkId)
	}
	appleOfferCodeBindingLookupFunc = func(connOwner server.PgConn, ctx context.Context, originalTransactionId string) (server.Id, bool) {
		networkId, ok := env.state.bindings[originalTransactionId]
		return networkId, ok
	}
	appleVerifyNowFunc = func() time.Time {
		return offerCodeTestNow
	}
	appleSubscriptionMoveRunFunc = func(
		ctx context.Context,
		callback func(store storePurchaseMoveTx[*validatedAppleTransaction]) storePurchaseMoveResult,
	) storePurchaseMoveResult {
		return callback(&offerCodeMoveFakeStore{state: env.state})
	}
	appleSubscriptionMoveLookupFunc = func(connOwner server.PgConn, ctx context.Context, originalTransactionId string, tokenNetworkId server.Id) (server.Id, bool) {
		return server.Id{}, false
	}
	// model.AddPaymentReconciliationEventOnce
	appleRecordUnownedTransactionFunc = func(ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
		for _, recorded := range env.recorded {
			if recorded.Store == event.Store && recorded.Action == event.Action && recorded.Evidence == event.Evidence {
				return false, nil
			}
		}
		env.recorded = append(env.recorded, event)
		return true, nil
	}
	return env
}

// addNetwork adds a network; with an offer issued `issuedAgo` before now,
// valid for 5 days, carrying a one-time App Store code.
func (self *offerCodeFakeEnv) addNetwork(withOffer bool, issuedAgo time.Duration) (*session.ClientSession, server.Id) {
	networkId := server.NewId()
	self.state.networks[networkId] = true
	if withOffer {
		code := "ONETIME" + networkId.String()[:8]
		issuedAt := offerCodeTestNow.Add(-issuedAgo)
		self.state.offers[networkId] = model.OnboardingOffer{
			NetworkId:      networkId,
			IssuedAt:       issuedAt,
			ExpiresAt:      issuedAt.Add(5 * 24 * time.Hour),
			IssuedBy:       model.OnboardingOfferIssuedByInApp,
			PercentOff:     25,
			AppleOfferCode: &code,
		}
	}
	clientSession := session.Testing_CreateClientSession(context.Background(), &session.ByJwt{
		NetworkId: networkId,
		UserId:    server.NewId(),
	})
	return clientSession, networkId
}

// offerCodeTestClaims is a redemption as the redeem sheet produces it: no
// appAccountToken, offerType 3 (offer code), the offer's reference name.
func offerCodeTestClaims(originalTransactionId string, transactionId string, purchaseAgo time.Duration) map[string]any {
	purchase := offerCodeTestNow.Add(-purchaseAgo)
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             offerCodeTestProductId,
		"purchaseDate":          float64(purchase.UnixMilli()),
		"expiresDate":           float64(purchase.Add(365 * 24 * time.Hour).UnixMilli()),
		"price":                 float64(29990),
		"offerType":             float64(appleOfferTypeOfferCode),
		"offerIdentifier":       model.OnboardingAppleOfferReferenceNameDefault,
	}
}

func verifyOfferCode(t *testing.T, claims map[string]any, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, []string{offerCodeTestProductId}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

// TestVerifyAppleOfferCodeRedemptionCreditsIssuedNetwork is the A1 defect: a
// redemption of the welcome offer code, reported by the network that was
// issued the code, must credit that network, redeem its offer and bind the
// subscription -- not answer `invalid` (which made the app finish the
// transaction with nobody credited).
func TestVerifyAppleOfferCodeRedemptionCreditsIssuedNetwork(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(true, 24*time.Hour)

	claims := offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusCredited)

	connect.AssertEqual(t, env.state.ledger["tx-1"], networkId)
	connect.AssertEqual(t, env.state.bindings["orig-1"], networkId)
	offer := env.state.offers[networkId]
	connect.AssertEqual(t, offer.RedeemedAt != nil, true)
	connect.AssertEqual(t, offer.RedeemedAt.Equal(offerCodeTestNow.Add(-time.Hour)), true)
	connect.AssertEqual(t, *offer.Store, model.OnboardingStoreApple)
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId})

	// the client retries the same proof: terminal, nothing credited twice
	connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, len(env.state.ledger), 1)
}

// The offerIdentifier may carry the issued code itself rather than the
// reference name; both name the welcome offer.
func TestVerifyAppleOfferCodeMatchesIssuedCode(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(true, 24*time.Hour)

	claims := offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	claims["offerIdentifier"] = *env.state.offers[networkId].AppleOfferCode
	connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.ledger["tx-1"], networkId)
}

// Renewals of a bound subscription credit the bound network, through the
// verify endpoint and through the webhook/reconciler validation, and nobody
// else.
func TestAppleOfferCodeRenewalsCreditBoundNetwork(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(true, 24*time.Hour)
	otherSession, _ := env.addNetwork(true, 24*time.Hour)

	connect.AssertEqual(t, verifyOfferCode(t, offerCodeTestClaims("orig-1", "tx-1", time.Hour), clientSession), VerifyPurchaseStatusCredited)

	// the renewal: a regular (non-offer) transaction of the same subscription,
	// purchased long after the offer expired
	renewal := offerCodeTestClaims("orig-1", "tx-2", time.Minute)
	delete(renewal, "offerType")
	delete(renewal, "offerIdentifier")
	connect.AssertEqual(t, verifyOfferCode(t, renewal, otherSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, verifyOfferCode(t, renewal, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.ledger["tx-2"], networkId)

	// the DID_RENEW webhook for the next renewal resolves the same network
	transaction, err := validateAppleTransactionBound(
		context.Background(),
		AppleNotificationDecodedPayload{
			SignedDate:      offerCodeTestNow.UnixMilli(),
			TransactionInfo: offerCodeTestClaims("orig-1", "tx-3", time.Minute),
		},
		[]string{offerCodeTestProductId},
		true,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, networkId)

	// a webhook for a subscription that was never bound stays invalid
	_, err = validateAppleTransactionBound(
		context.Background(),
		AppleNotificationDecodedPayload{
			SignedDate:      offerCodeTestNow.UnixMilli(),
			TransactionInfo: offerCodeTestClaims("orig-unbound", "tx-9", time.Minute),
		},
		[]string{offerCodeTestProductId},
		true,
	)
	connect.AssertEqual(t, err, errors.New("invalid App Store account token"))
}

// The offer-code redemptions outside the welcome offer's rules, each with the
// session it is reported by and that session's network. Apple charged each
// (offerCodeTestClaims carries a price) unless the caller zeroes the price.
type offerCodeOutsideRulesCase struct {
	name    string
	prepare func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any)
}

var offerCodeOutsideRulesCases = []offerCodeOutsideRulesCase{
	{"never issued an offer", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		clientSession, networkId := env.addNetwork(false, 0)
		return clientSession, networkId, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	}},
	{"offer issued without an App Store code", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		clientSession, networkId := env.addNetwork(true, 24*time.Hour)
		offer := env.state.offers[networkId]
		offer.AppleOfferCode = nil
		env.state.offers[networkId] = offer
		return clientSession, networkId, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	}},
	{"offer already redeemed", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		clientSession, networkId := env.addNetwork(true, 24*time.Hour)
		offer := env.state.offers[networkId]
		redeemedAt := offerCodeTestNow.Add(-2 * time.Hour)
		store := model.OnboardingStoreStripe
		offer.RedeemedAt = &redeemedAt
		offer.Store = &store
		env.state.offers[networkId] = offer
		return clientSession, networkId, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	}},
	{"offer expired before the purchase", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		// issued 6 days ago, valid 5: expired a day ago
		clientSession, networkId := env.addNetwork(true, 6*24*time.Hour)
		return clientSession, networkId, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	}},
	{"purchase before the offer was issued", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		clientSession, networkId := env.addNetwork(true, time.Hour)
		return clientSession, networkId, offerCodeTestClaims("orig-1", "tx-1", 3*time.Hour)
	}},
	{"a different offer code", func(env *offerCodeFakeEnv) (*session.ClientSession, server.Id, map[string]any) {
		clientSession, networkId := env.addNetwork(true, 24*time.Hour)
		claims := offerCodeTestClaims("orig-1", "tx-1", time.Hour)
		claims["offerIdentifier"] = "someone-elses-offer"
		return clientSession, networkId, claims
	}},
}

// Class U of factury support/pro-uncredited-1208: Apple charged an
// offer-code redemption that fell outside the welcome offer's rules (the
// commonest, a code redeemed after the offer expired), and the verify endpoint
// answered invalid, so the app finished the transaction and nobody got Pro.
// Owner 2026-12-08, "Yes, credit every paid one": each is bound to the network
// whose signed-in app reports it and credited, and the welcome offer is left
// as it was, unredeemed or redeemed elsewhere. Its replay credits nothing
// twice.
func TestVerifyAppleChargedOfferCodeOutsideTheWelcomeOfferIsCredited(t *testing.T) {
	for _, c := range offerCodeOutsideRulesCases {
		env := installOfferCodeFakes(t)
		clientSession, networkId, claims := c.prepare(env)
		offersBefore := env.state.clone().offers

		if status := verifyOfferCode(t, claims, clientSession); status != VerifyPurchaseStatusCredited {
			t.Fatalf("%s: answered %s, want %s", c.name, status, VerifyPurchaseStatusCredited)
		}
		connect.AssertEqual(t, env.state.bindings["orig-1"], networkId)
		connect.AssertEqual(t, env.state.bindingOffers["orig-1"], model.AppleBindingChargedOfferCode)
		connect.AssertEqual(t, env.state.ledger["tx-1"], networkId)
		// the rules decide what is offered: the charge redeems nothing
		connect.AssertEqual(t, env.state.offers, offersBefore)
		connect.AssertEqual(t, env.refreshed, []server.Id{networkId})

		connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, len(env.state.bindings), 1)
		connect.AssertEqual(t, len(env.state.ledger), 1)
		connect.AssertEqual(t, len(env.refreshed), 1)
		connect.AssertEqual(t, len(env.recorded), 0)
	}
}

// A free code outside the welcome offer's rules charged nothing: it stays
// invalid and persists nothing (no binding, no redemption, no credit). The
// paid renewal it turns into is not an offer code and binds through the
// signed-in report (TestVerifyAppleTokenlessPurchaseBindsToTheSignedInNetwork).
func TestVerifyAppleFreeOfferCodeOutsideTheWelcomeOfferStaysRefused(t *testing.T) {
	for _, c := range offerCodeOutsideRulesCases {
		env := installOfferCodeFakes(t)
		clientSession, _, claims := c.prepare(env)
		claims["price"] = float64(0)
		before := env.state.clone()

		if status := verifyOfferCode(t, claims, clientSession); status != VerifyPurchaseStatusInvalid {
			t.Fatalf("%s: answered %s, want %s", c.name, status, VerifyPurchaseStatusInvalid)
		}
		connect.AssertEqual(t, env.state.bindings, before.bindings)
		connect.AssertEqual(t, env.state.ledger, before.ledger)
		connect.AssertEqual(t, env.state.offers, before.offers)
		connect.AssertEqual(t, len(env.refreshed), 0)
	}
}

// A charged code that Apple refunded or revoked binds nothing and credits
// nothing. A family member's copy of one is no purchase either: it is a family
// grant (apple_family_grant_controller.go), never a charged code's binding or
// credit.
func TestVerifyAppleChargedOfferCodeRevokedOrSharedIsNotBound(t *testing.T) {
	env := installOfferCodeFakes(t)
	familyEnv := installFamilyGrantFakes(t)
	// issued 6 days ago, valid 5: outside the rules
	clientSession, networkId := env.addNetwork(true, 6*24*time.Hour)

	revoked := offerCodeTestClaims("orig-revoked", "tx-revoked", time.Hour)
	revoked["revocationDate"] = float64(offerCodeTestNow.Add(-time.Minute).UnixMilli())
	connect.AssertEqual(t, verifyOfferCode(t, revoked, clientSession), VerifyPurchaseStatusInvalid)

	shared := offerCodeTestClaims("orig-shared", "tx-shared", time.Hour)
	shared["inAppOwnershipType"] = "FAMILY_SHARED"
	connect.AssertEqual(t, verifyOfferCode(t, shared, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, familyEnv.state.grants["tx-shared"], networkId)
	connect.AssertEqual(t, familyEnv.state.bindingOffers["orig-shared"], model.AppleBindingFamilyShared)

	connect.AssertEqual(t, len(env.state.bindings), 0)
	connect.AssertEqual(t, len(env.state.ledger), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
}

// Refusals of an offer-code report persist nothing (no binding, no
// redemption, no credit): one that names no subscription is invalid, and a
// transaction the ledger credited to another network stays that network's
// (wrong_network), within the welcome offer's rules or outside them.
// Purchases that are not offer codes, and subscriptions bound to another
// network, have their own tests below.
func TestVerifyAppleOfferCodeRefusals(t *testing.T) {
	type testCase struct {
		name    string
		status  string
		prepare func(env *offerCodeFakeEnv) (*session.ClientSession, map[string]any)
	}
	cases := []testCase{
		{"no original transaction id", VerifyPurchaseStatusInvalid, func(env *offerCodeFakeEnv) (*session.ClientSession, map[string]any) {
			clientSession, _ := env.addNetwork(true, 24*time.Hour)
			claims := offerCodeTestClaims("", "tx-1", time.Hour)
			delete(claims, "originalTransactionId")
			return clientSession, claims
		}},
		{"transaction already credited elsewhere", VerifyPurchaseStatusWrongNetwork, func(env *offerCodeFakeEnv) (*session.ClientSession, map[string]any) {
			_, otherNetworkId := env.addNetwork(false, 0)
			env.state.ledger["tx-1"] = otherNetworkId
			clientSession, _ := env.addNetwork(true, 24*time.Hour)
			return clientSession, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
		}},
		{"charged outside the rules, already credited elsewhere", VerifyPurchaseStatusWrongNetwork, func(env *offerCodeFakeEnv) (*session.ClientSession, map[string]any) {
			_, otherNetworkId := env.addNetwork(false, 0)
			env.state.ledger["tx-1"] = otherNetworkId
			// issued 6 days ago, valid 5: outside the rules
			clientSession, _ := env.addNetwork(true, 6*24*time.Hour)
			return clientSession, offerCodeTestClaims("orig-1", "tx-1", time.Hour)
		}},
	}
	for _, c := range cases {
		env := installOfferCodeFakes(t)
		clientSession, claims := c.prepare(env)
		before := env.state.clone()

		if status := verifyOfferCode(t, claims, clientSession); status != c.status {
			t.Fatalf("%s: answered %s, want %s", c.name, status, c.status)
		}
		connect.AssertEqual(t, env.state.bindings, before.bindings)
		connect.AssertEqual(t, env.state.ledger, before.ledger)
		connect.AssertEqual(t, env.state.offers, before.offers)
		connect.AssertEqual(t, len(env.refreshed), 0)
	}
}

// A welcome-offer redemption the ledger already credited to the reporting
// network (a credit by hand from the store's record) binds, redeems the offer
// and answers already_credited, so its renewals resolve. It used to roll back
// as invalid and leave the subscription unbound.
func TestVerifyAppleWelcomeOfferRedemptionCreditedBeforeBindingBinds(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(true, 24*time.Hour)
	env.state.ledger["tx-1"] = networkId

	connect.AssertEqual(t, verifyOfferCode(t, offerCodeTestClaims("orig-1", "tx-1", time.Hour), clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, env.state.bindings["orig-1"], networkId)
	connect.AssertEqual(t, env.state.offers[networkId].RedeemedAt != nil, true)
	connect.AssertEqual(t, len(env.state.ledger), 1)
	connect.AssertEqual(t, len(env.refreshed), 0)
}

// A present but malformed appAccountToken is never treated as an unbound
// redemption.
func TestVerifyAppleMalformedAccountTokenStaysInvalid(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, _ := env.addNetwork(true, 24*time.Hour)
	claims := offerCodeTestClaims("orig-1", "tx-1", time.Hour)
	claims["appAccountToken"] = "not-a-uuid"
	connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusInvalid)
	connect.AssertEqual(t, len(env.state.bindings), 0)
	connect.AssertEqual(t, len(env.state.ledger), 0)
}

// tokenlessTrialTestClaims is the plain trial of the yearly plan bought in
// Apple's sheet: no appAccountToken, an introductory offer (offerType 1),
// free.
func tokenlessTrialTestClaims(originalTransactionId string, transactionId string, purchaseAgo time.Duration) map[string]any {
	purchase := offerCodeTestNow.Add(-purchaseAgo)
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             offerCodeTestProductId,
		"purchaseDate":          float64(purchase.UnixMilli()),
		"expiresDate":           float64(purchase.Add(30 * 24 * time.Hour).UnixMilli()),
		"price":                 float64(0),
		"offerType":             float64(appleOfferTypeIntroductory),
		"offerDiscountType":     "FREE_TRIAL",
		"inAppOwnershipType":    "PURCHASED",
	}
}

// The 2026-12-08 defect: customers whose welcome-offer code could not be used
// bought the plain yearly trial in Apple's sheet. The purchase names no
// network, and the verify endpoint refused it ("no account token and not an
// offer-code purchase"), so the app finished it and nobody was credited.
// Reported by the signed-in app it binds to that network and is credited,
// whether or not the network holds a welcome offer, and its replays credit
// nothing twice.
func TestVerifyAppleTokenlessPurchaseBindsToTheSignedInNetwork(t *testing.T) {
	for _, withOffer := range []bool{false, true} {
		env := installOfferCodeFakes(t)
		clientSession, networkId := env.addNetwork(withOffer, 24*time.Hour)

		claims := tokenlessTrialTestClaims("orig-1", "tx-1", time.Hour)
		connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, env.state.bindings["orig-1"], networkId)
		connect.AssertEqual(t, env.state.bindingOffers["orig-1"], model.AppleBindingSignedInReport)
		connect.AssertEqual(t, env.state.ledger["tx-1"], networkId)
		connect.AssertEqual(t, env.refreshed, []server.Id{networkId})
		if withOffer {
			// a purchase that did not use the welcome offer does not redeem it
			connect.AssertEqual(t, env.state.offers[networkId].RedeemedAt == nil, true)
		}

		connect.AssertEqual(t, verifyOfferCode(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, len(env.state.bindings), 1)
		connect.AssertEqual(t, len(env.state.ledger), 1)
		connect.AssertEqual(t, len(env.refreshed), 1)
		connect.AssertEqual(t, len(env.recorded), 0)
	}
}

// A subscription bound to another network stays that network's: a report
// from another network answers wrong_network, persists nothing, and is
// recorded once per transaction for support (bound_to_another_network, with
// the network it is bound to), however often it reports.
func TestVerifyAppleTokenlessPurchaseOfAnotherNetworkIsRecordedOnce(t *testing.T) {
	env := installOfferCodeFakes(t)
	ownerSession, ownerNetworkId := env.addNetwork(false, 0)
	otherSession, otherNetworkId := env.addNetwork(true, 24*time.Hour)

	claims := tokenlessTrialTestClaims("orig-1", "tx-1", time.Hour)
	connect.AssertEqual(t, verifyOfferCode(t, claims, ownerSession), VerifyPurchaseStatusCredited)
	before := env.state.clone()
	env.refreshed = nil

	for range 2 {
		connect.AssertEqual(t, verifyOfferCode(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)
	}
	// an offer-code redemption of the same subscription is no different
	redemption := offerCodeTestClaims("orig-1", "tx-2", time.Minute)
	connect.AssertEqual(t, verifyOfferCode(t, redemption, otherSession), VerifyPurchaseStatusWrongNetwork)

	connect.AssertEqual(t, env.state.bindings, before.bindings)
	connect.AssertEqual(t, env.state.ledger, before.ledger)
	connect.AssertEqual(t, env.state.offers, before.offers)
	connect.AssertEqual(t, len(env.refreshed), 0)
	connect.AssertEqual(t, len(env.recorded), 2)
	for i, transactionId := range []string{"tx-1", "tx-2"} {
		event := env.recorded[i]
		connect.AssertEqual(t, event.Store, model.SubscriptionMarketApple)
		connect.AssertEqual(t, event.Action, model.PaymentReconcileActionCreditUnfulfillable)
		connect.AssertEqual(t, event.Evidence, transactionId)
		connect.AssertEqual(t, *event.NetworkId, otherNetworkId)
		connect.AssertEqual(t, event.Details["reason"], "bound_to_another_network")
		connect.AssertEqual(t, event.Details["bound_network"], ownerNetworkId.String())
		connect.AssertEqual(t, event.Details["original_transaction"], "orig-1")
	}
}

// A subscription without a token that moved away from the guest it was bound to:
// the binding still names the guest, and a report from the guest that is opened
// again credits it nothing while the account that holds the subscription can be
// reached. It is no question of an account mix-up for support either.
func TestVerifyAppleTokenlessPurchaseMovedAwayIsNotTheBoundNetworks(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(false, 0)
	_, holderNetworkId := env.addNetwork(false, 0)
	env.state.bindings["orig-1"] = networkId
	env.state.moves["orig-1"] = model.StorePurchaseMove{FromNetworkId: networkId, ToNetworkId: holderNetworkId}

	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-1", "tx-2", time.Hour), clientSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, len(env.state.ledger), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
	connect.AssertEqual(t, len(env.recorded), 0)
}

// A family member's copy (inAppOwnershipType FAMILY_SHARED) is not a
// purchase: the organizer pays once, and its credit would record a second
// sale. It is a family grant instead (apple_family_grant_controller.go),
// never this binding or a credit. A purchase Apple refunded or revoked is not
// one to credit: it binds nothing and stays invalid, as before.
func TestVerifyAppleTokenlessFamilyCopyOrRevokedPurchaseIsNotBound(t *testing.T) {
	env := installOfferCodeFakes(t)
	familyEnv := installFamilyGrantFakes(t)
	clientSession, networkId := env.addNetwork(false, 0)

	shared := tokenlessTrialTestClaims("orig-shared", "tx-shared", time.Hour)
	shared["inAppOwnershipType"] = "FAMILY_SHARED"
	connect.AssertEqual(t, verifyOfferCode(t, shared, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, familyEnv.state.grants["tx-shared"], networkId)

	revoked := tokenlessTrialTestClaims("orig-revoked", "tx-revoked", time.Hour)
	revoked["revocationDate"] = float64(offerCodeTestNow.Add(-time.Minute).UnixMilli())
	connect.AssertEqual(t, verifyOfferCode(t, revoked, clientSession), VerifyPurchaseStatusInvalid)

	connect.AssertEqual(t, len(env.state.bindings), 0)
	connect.AssertEqual(t, len(env.state.ledger), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
	connect.AssertEqual(t, len(env.recorded), 0)
}

// Claims from before a refund name none, and the refund is on record: the purchase
// is invalid and binds nothing. The renewal of a bound subscription is invalid the
// same way, and the subscription stays bound.
func TestVerifyAppleTokenlessPurchaseRefundedSinceIsNotBound(t *testing.T) {
	env := installOfferCodeFakes(t)
	clientSession, networkId := env.addNetwork(false, 0)
	env.state.refunded["tx-1"] = true
	env.state.refunded["tx-3"] = true

	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-1", "tx-1", time.Hour), clientSession), VerifyPurchaseStatusInvalid)
	connect.AssertEqual(t, len(env.state.bindings), 0)

	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-2", "tx-2", 2*time.Hour), clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-2", "tx-3", time.Hour), clientSession), VerifyPurchaseStatusInvalid)
	connect.AssertEqual(t, env.state.bindings, map[string]server.Id{"orig-2": networkId})
	connect.AssertEqual(t, env.state.ledger, map[string]server.Id{"tx-2": networkId})
}

// A transaction the ledger credited to another network stays that network's,
// and its subscription is not bound away from it. One credited to the
// reporting network, before any binding, binds and credits nothing twice.
func TestVerifyAppleTokenlessPurchaseCreditedElsewhereStaysThere(t *testing.T) {
	env := installOfferCodeFakes(t)
	_, creditedNetworkId := env.addNetwork(false, 0)
	clientSession, networkId := env.addNetwork(false, 0)
	env.state.ledger["tx-1"] = creditedNetworkId

	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-1", "tx-1", time.Hour), clientSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, len(env.state.bindings), 0)
	connect.AssertEqual(t, env.state.ledger, map[string]server.Id{"tx-1": creditedNetworkId})

	env.state.ledger["tx-2"] = networkId
	connect.AssertEqual(t, verifyOfferCode(t, tokenlessTrialTestClaims("orig-2", "tx-2", time.Hour), clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, env.state.bindings["orig-2"], networkId)
	connect.AssertEqual(t, len(env.state.ledger), 2)
	connect.AssertEqual(t, len(env.refreshed), 0)
	connect.AssertEqual(t, len(env.recorded), 0)
}

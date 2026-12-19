package controller

// Root-cause tests for App Store Family Sharing (owner 2026-12-08, "Give
// family members Pro"; apple_family_grant_controller.go). A family member's
// copy of the organizer's subscription (inAppOwnershipType FAMILY_SHARED) was
// refused as a purchase, so family members got no Pro (68 copies since
// 2026-06, factury support/pro-uncredited-1208). They drive
// VerifyAppleTransactionClaims, the exact input the api/handlers pinned-root
// verifier hands it, against a fake grant store (no db, fixed clock).
// apple_family_grant_db_test.go runs the grants against the database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type familyGrantFakeState struct {
	// original transaction id -> network, and the identifier it was bound with
	bindings      map[string]server.Id
	bindingOffers map[string]string
	// transaction id -> the network it was granted to
	grants map[string]server.Id
}

func (self *familyGrantFakeState) clone() *familyGrantFakeState {
	c := &familyGrantFakeState{
		bindings:      map[string]server.Id{},
		bindingOffers: map[string]string{},
		grants:        map[string]server.Id{},
	}
	for k, v := range self.bindings {
		c.bindings[k] = v
	}
	for k, v := range self.bindingOffers {
		c.bindingOffers[k] = v
	}
	for k, v := range self.grants {
		c.grants[k] = v
	}
	return c
}

// familyGrantFakeStore is one fake transaction over a staged copy of the
// state; the runner publishes the copy only on commit, like a db rollback.
type familyGrantFakeStore struct {
	state *familyGrantFakeState
}

func (self *familyGrantFakeStore) NetworkExists(networkId server.Id) bool {
	return true
}

func (self *familyGrantFakeStore) BoundNetworkId(originalTransactionId string) (server.Id, bool) {
	networkId, ok := self.state.bindings[originalTransactionId]
	return networkId, ok
}

func (self *familyGrantFakeStore) Bind(transaction *validatedAppleTransaction, networkId server.Id) bool {
	if _, ok := self.state.bindings[transaction.originalTransactionId]; ok {
		return false
	}
	self.state.bindings[transaction.originalTransactionId] = networkId
	self.state.bindingOffers[transaction.originalTransactionId] = model.AppleBindingFamilyShared
	return true
}

func (self *familyGrantFakeStore) Grant(transaction *validatedAppleTransaction) (bool, error) {
	if _, ok := self.state.grants[transaction.transactionId]; ok {
		return false, nil
	}
	self.state.grants[transaction.transactionId] = transaction.networkId
	return true, nil
}

type familyGrantFakeEnv struct {
	state     *familyGrantFakeState
	refreshed []server.Id
}

// installFamilyGrantFakes swaps the family grant seams for the fake store,
// and the binding lookup the webhook validation reads for one that sees the
// fake's bindings first, restored when the test ends. It installs no other
// seam, so it composes with the binding and move fakes.
func installFamilyGrantFakes(t *testing.T) *familyGrantFakeEnv {
	env := &familyGrantFakeEnv{
		state: (&familyGrantFakeState{}).clone(),
	}
	previousRun := appleFamilyGrantRunFunc
	previousRefresh := appleFamilyGrantProRefreshFunc
	previousLookup := appleOfferCodeBindingLookupFunc
	previousNow := appleVerifyNowFunc
	t.Cleanup(func() {
		appleFamilyGrantRunFunc = previousRun
		appleFamilyGrantProRefreshFunc = previousRefresh
		appleOfferCodeBindingLookupFunc = previousLookup
		appleVerifyNowFunc = previousNow
	})
	appleFamilyGrantRunFunc = func(
		ctx context.Context,
		callback func(store appleFamilyGrantTx) appleFamilyGrantResult,
	) appleFamilyGrantResult {
		staged := env.state.clone()
		result := callback(&familyGrantFakeStore{state: staged})
		if result.commit {
			env.state = staged
		}
		return result
	}
	appleFamilyGrantProRefreshFunc = func(ctx context.Context, networkId server.Id) {
		env.refreshed = append(env.refreshed, networkId)
	}
	appleOfferCodeBindingLookupFunc = func(connOwner server.PgConn, ctx context.Context, originalTransactionId string) (server.Id, bool) {
		if networkId, ok := env.state.bindings[originalTransactionId]; ok {
			return networkId, true
		}
		return previousLookup(connOwner, ctx, originalTransactionId)
	}
	appleVerifyNowFunc = func() time.Time {
		return offerCodeTestNow
	}
	return env
}

func familyGrantTestSession() (*session.ClientSession, server.Id) {
	networkId := server.NewId()
	return session.Testing_CreateClientSession(context.Background(), &session.ByJwt{
		NetworkId: networkId,
		UserId:    server.NewId(),
	}), networkId
}

// familyGrantTestClaims is a family member's copy as StoreKit signs it: no
// appAccountToken, the copy's own ids, the organizer's price and period.
func familyGrantTestClaims(originalTransactionId string, transactionId string, purchaseAgo time.Duration) map[string]any {
	purchase := offerCodeTestNow.Add(-purchaseAgo)
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             offerCodeTestProductId,
		"purchaseDate":          float64(purchase.UnixMilli()),
		"expiresDate":           float64(purchase.Add(365 * 24 * time.Hour).UnixMilli()),
		"price":                 float64(39990),
		"currency":              "USD",
		"inAppOwnershipType":    "FAMILY_SHARED",
		"transactionReason":     "PURCHASE",
	}
}

func verifyFamilyCopy(t *testing.T, claims map[string]any, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, []string{offerCodeTestProductId}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

// The defect: a family member's signed-in app reported the shared
// subscription and the verify endpoint refused it (invalid), so the family
// member never got Pro. The copy is bound to the reporting network
// (family_shared) and granted as a family grant, never credited as a sale;
// its replay grants nothing twice.
func TestVerifyAppleFamilyCopyIsGrantedToTheSignedInNetwork(t *testing.T) {
	offerCodeEnv := installOfferCodeFakes(t)
	env := installFamilyGrantFakes(t)
	clientSession, networkId := familyGrantTestSession()

	claims := familyGrantTestClaims("family-orig-1", "family-tx-1", time.Hour)
	connect.AssertEqual(t, verifyFamilyCopy(t, claims, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.bindings["family-orig-1"], networkId)
	connect.AssertEqual(t, env.state.bindingOffers["family-orig-1"], model.AppleBindingFamilyShared)
	connect.AssertEqual(t, env.state.grants["family-tx-1"], networkId)
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId})
	// never a sale: nothing reaches the purchase ledger or its bindings
	connect.AssertEqual(t, len(offerCodeEnv.state.ledger), 0)
	connect.AssertEqual(t, len(offerCodeEnv.state.bindings), 0)

	connect.AssertEqual(t, verifyFamilyCopy(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, len(env.state.grants), 1)
	connect.AssertEqual(t, len(env.refreshed), 1)

	// the copy's next transaction (the organizer renewed) is granted to the
	// same network
	renewal := familyGrantTestClaims("family-orig-1", "family-tx-2", time.Minute)
	renewal["transactionReason"] = "RENEWAL"
	connect.AssertEqual(t, verifyFamilyCopy(t, renewal, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.grants["family-tx-2"], networkId)
}

// One copy binds to one network: another network's report answers
// wrong_network and is granted nothing, and nothing is recorded for support
// (a copy is not a payment).
func TestVerifyAppleFamilyCopyBindsToOneNetwork(t *testing.T) {
	offerCodeEnv := installOfferCodeFakes(t)
	env := installFamilyGrantFakes(t)
	clientSession, networkId := familyGrantTestSession()
	otherSession, _ := familyGrantTestSession()

	claims := familyGrantTestClaims("family-orig-1", "family-tx-1", time.Hour)
	connect.AssertEqual(t, verifyFamilyCopy(t, claims, clientSession), VerifyPurchaseStatusCredited)
	before := env.state.clone()
	for range 2 {
		connect.AssertEqual(t, verifyFamilyCopy(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)
	}
	connect.AssertEqual(t, env.state.bindings, before.bindings)
	connect.AssertEqual(t, env.state.grants, before.grants)
	connect.AssertEqual(t, env.state.bindings["family-orig-1"], networkId)
	connect.AssertEqual(t, len(offerCodeEnv.recorded), 0)
}

// A copy Apple revoked (the organizer stopped sharing, left the family or was
// refunded) is never granted, and binds nothing.
func TestVerifyAppleFamilyCopyRevokedIsNotGranted(t *testing.T) {
	installOfferCodeFakes(t)
	env := installFamilyGrantFakes(t)
	clientSession, _ := familyGrantTestSession()

	claims := familyGrantTestClaims("family-orig-1", "family-tx-1", time.Hour)
	claims["revocationDate"] = float64(offerCodeTestNow.Add(-time.Minute).UnixMilli())
	connect.AssertEqual(t, verifyFamilyCopy(t, claims, clientSession), VerifyPurchaseStatusInvalid)
	connect.AssertEqual(t, len(env.state.bindings), 0)
	connect.AssertEqual(t, len(env.state.grants), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
}

// Whatever token a copy carries names the organizer, never the family
// member: the copy is granted to the reporting network through its own
// binding, and the webhook validation of an unbound copy names no network,
// even with a token.
func TestAppleFamilyCopyIsResolvedOnlyByItsOwnBinding(t *testing.T) {
	offerCodeEnv := installOfferCodeFakes(t)
	env := installFamilyGrantFakes(t)
	clientSession, networkId := familyGrantTestSession()
	organizerNetworkId := server.NewId()

	claims := familyGrantTestClaims("family-orig-1", "family-tx-1", time.Hour)
	claims["appAccountToken"] = organizerNetworkId.String()
	connect.AssertEqual(t, verifyFamilyCopy(t, claims, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.grants["family-tx-1"], networkId)
	connect.AssertEqual(t, len(offerCodeEnv.state.ledger), 0)

	unbound := familyGrantTestClaims("family-orig-unbound", "family-tx-9", time.Minute)
	unbound["appAccountToken"] = organizerNetworkId.String()
	_, err := validateAppleTransactionBound(
		context.Background(),
		AppleNotificationDecodedPayload{
			SignedDate:      offerCodeTestNow.UnixMilli(),
			TransactionInfo: unbound,
		},
		[]string{offerCodeTestProductId},
		true,
	)
	connect.AssertEqual(t, err, errAppleAccountTokenInvalid)

	// the bound copy's next transaction resolves to the bound network
	renewal := familyGrantTestClaims("family-orig-1", "family-tx-2", time.Minute)
	transaction, err := validateAppleTransactionBound(
		context.Background(),
		AppleNotificationDecodedPayload{
			SignedDate:      offerCodeTestNow.UnixMilli(),
			TransactionInfo: renewal,
		},
		[]string{offerCodeTestProductId},
		true,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, networkId)
	connect.AssertEqual(t, transaction.familyShared, true)
}

// The credit gate never turns a family member's copy into a sale, on any
// path that reaches it (the webhook, the reconciler, the verify endpoint).
func TestAppleCreditGateRefusesAFamilyCopy(t *testing.T) {
	transaction := &validatedAppleTransaction{
		networkId:     server.NewId(),
		transactionId: "family-tx-1",
		familyShared:  true,
	}
	connect.AssertEqual(t, appleCreditSubscriptionTransactionInTx(nil, context.Background(), server.NewId(), transaction), false)
}

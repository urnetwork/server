package controller

// Root-cause tests for the App Store subscriptions of deleted accounts
// (support inbox 2489; owner 2026-11-17, "Restore moves it."). A customer who
// deleted the account a subscription was bought for kept paying Apple, its
// renewals named a network that is gone, and a restore from the account the
// customer signed in to now answered wrong_network. They drive
// VerifyAppleTransactionClaims, the exact input the api/handlers pinned-root
// verifier hands it, and validateAppleTransactionBound, which the
// notification webhook and the reconciler run, against a fake transactional
// store that reads at ReadCommitted (no db, fixed clock), so they run without
// the test database. apple_subscription_move_db_test.go runs the same paths
// against the database.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const moveTestProductId = "supporter_yearly_26"

// moveTestNow is fixed; the claims' dates are relative to it.
var moveTestNow = time.Date(2026, 11, 17, 19, 0, 0, 0, time.UTC)

type moveFakeEvent struct {
	originalTransactionId string
	fromNetworkId         server.Id
	source                storeMoveSource
	toNetworkId           server.Id
	rehomed               bool
}

// The committed state of the fake database.
type moveFakeState struct {
	networks map[server.Id]bool
	deleted  map[server.Id]bool
	// the guests, with why each can be reached, "" for one nobody can reach.
	// Any other network is no guest
	guestReach map[server.Id]model.GuestReach
	moves      map[string]model.StorePurchaseMove
	// the credit ledger: transaction id -> network
	ledger map[string]server.Id
	// the transactions bought before the ledger was kept
	beforeLedger map[string]bool
	// the transactions the credit gate has nothing to give for
	notCredited map[string]bool
	// open Pro windows: network -> transaction ids
	windows map[server.Id]map[string]bool
	// the transactions whose open window is a hold, which pays for nothing
	holds  map[string]bool
	events []moveFakeEvent
	// the records for support: transaction id -> the network each names
	creditUnknown map[string][]server.Id
}

type moveFakeEnv struct {
	state     *moveFakeState
	refreshed []server.Id
	// the session store's failure, when it cannot be read
	reachErr error
}

// One fake transaction. Its reads see its own writes, then whatever is
// committed when they run (ReadCommitted, as the move's tx), and it publishes
// its writes only on commit, like a db rollback otherwise.
type moveFakeStore struct {
	env    *moveFakeEnv
	moves  map[string]model.StorePurchaseMove
	ledger map[string]server.Id
	opened map[server.Id]map[string]bool
	ended  map[string]bool
	events []moveFakeEvent
	// the transactions recorded for support, with the network each names
	creditUnknown map[string]server.Id
	rehomes       int
	// staleMovedTo answers the first MovedTo from before a concurrent
	// restore's move committed, as a read that ran before that commit
	staleMovedTo bool
}

func (self *moveFakeEnv) newStore() *moveFakeStore {
	return &moveFakeStore{
		env:    self,
		moves:  map[string]model.StorePurchaseMove{},
		ledger: map[string]server.Id{},
		opened: map[server.Id]map[string]bool{},
		ended:  map[string]bool{},

		creditUnknown: map[string]server.Id{},
	}
}

func (self *moveFakeEnv) commit(store *moveFakeStore) {
	for originalTransactionId, move := range store.moves {
		self.state.moves[originalTransactionId] = move
	}
	for transactionId, networkId := range store.ledger {
		self.state.ledger[transactionId] = networkId
	}
	for transactionId := range store.ended {
		for _, transactionIds := range self.state.windows {
			delete(transactionIds, transactionId)
		}
	}
	for networkId, transactionIds := range store.opened {
		if self.state.windows[networkId] == nil {
			self.state.windows[networkId] = map[string]bool{}
		}
		for transactionId := range transactionIds {
			self.state.windows[networkId][transactionId] = true
		}
	}
	self.state.events = append(self.state.events, store.events...)
	for transactionId, networkId := range store.creditUnknown {
		self.state.creditUnknown[transactionId] = append(self.state.creditUnknown[transactionId], networkId)
	}
}

func (self *moveFakeStore) NetworkExists(networkId server.Id) bool {
	return self.env.state.networks[networkId]
}

func (self *moveFakeStore) NetworkDeleted(networkId server.Id) bool {
	return self.env.state.deleted[networkId]
}

func (self *moveFakeStore) GuestReach(networkId server.Id, now time.Time) (model.GuestReach, bool, error) {
	if self.env.reachErr != nil {
		return model.GuestReach{}, false, self.env.reachErr
	}
	if !self.env.state.networks[networkId] {
		return model.GuestReach{}, false, nil
	}
	if reach, ok := self.env.state.guestReach[networkId]; ok {
		return reach, true, nil
	}
	return model.GuestReach{Reason: "it is not a guest account"}, true, nil
}

func (self *moveFakeStore) MovedTo(originalTransactionId string) *model.StorePurchaseMove {
	if move, ok := self.moves[originalTransactionId]; ok {
		return &move
	}
	if self.staleMovedTo {
		self.staleMovedTo = false
		return nil
	}
	if move, ok := self.env.state.moves[originalTransactionId]; ok {
		return &move
	}
	return nil
}

// the primary key sees the committed row of a concurrent move
func (self *moveFakeStore) Move(transaction *validatedAppleTransaction, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool {
	current, exists := self.env.state.moves[transaction.originalTransactionId]
	if own, ok := self.moves[transaction.originalTransactionId]; ok {
		current, exists = own, true
	}
	if replaceToNetworkId == nil {
		if exists {
			return false
		}
	} else if !exists || current.ToNetworkId != *replaceToNetworkId {
		return false
	}
	self.moves[transaction.originalTransactionId] = model.StorePurchaseMove{
		FromNetworkId: fromNetworkId,
		ToNetworkId:   toNetworkId,
	}
	return true
}

func (self *moveFakeStore) CreditedNetworkId(transaction *validatedAppleTransaction) (server.Id, bool) {
	transactionId := transaction.transactionId
	if networkId, ok := self.ledger[transactionId]; ok {
		return networkId, true
	}
	networkId, ok := self.env.state.ledger[transactionId]
	return networkId, ok
}

func (self *moveFakeStore) CreditKnown(transaction *validatedAppleTransaction) bool {
	return !self.env.state.beforeLedger[transaction.transactionId]
}

func (self *moveFakeStore) HoldsWindow(networkId server.Id, transaction *validatedAppleTransaction, now time.Time) bool {
	return self.opened[networkId][transaction.transactionId] ||
		!self.ended[transaction.transactionId] && self.env.state.windows[networkId][transaction.transactionId]
}

func (self *moveFakeStore) open(networkId server.Id, transactionId string) {
	if self.opened[networkId] == nil {
		self.opened[networkId] = map[string]bool{}
	}
	self.opened[networkId][transactionId] = true
}

func (self *moveFakeStore) Credit(transaction *validatedAppleTransaction) (bool, error) {
	if _, credited := self.CreditedNetworkId(transaction); credited || self.env.state.notCredited[transaction.transactionId] {
		return false, nil
	}
	self.ledger[transaction.transactionId] = transaction.networkId
	self.open(transaction.networkId, transaction.transactionId)
	return true, nil
}

func (self *moveFakeStore) Rehome(transaction *validatedAppleTransaction, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) (releasedNetworkIds []server.Id) {
	for _, networkId := range fromNetworkIds {
		if self.HoldsWindow(networkId, transaction, now) && !slices.Contains(releasedNetworkIds, networkId) {
			releasedNetworkIds = append(releasedNetworkIds, networkId)
		}
	}
	if len(releasedNetworkIds) == 0 {
		return nil
	}
	if self.env.state.holds[transaction.transactionId] {
		self.ended[transaction.transactionId] = true
		return releasedNetworkIds
	}
	if _, credited := self.CreditedNetworkId(transaction); !credited {
		// a credit from before the ledger
		self.ledger[transaction.transactionId] = releasedNetworkIds[0]
	}
	self.ended[transaction.transactionId] = true
	self.open(toNetworkId, transaction.transactionId)
	self.rehomes += 1
	return releasedNetworkIds
}

func (self *moveFakeStore) RecordMove(transaction *validatedAppleTransaction, fromNetworkId server.Id, source storeMoveSource, toNetworkId server.Id, rehomed bool) {
	self.events = append(self.events, moveFakeEvent{
		originalTransactionId: transaction.originalTransactionId,
		fromNetworkId:         fromNetworkId,
		source:                source,
		toNetworkId:           toNetworkId,
		rehomed:               rehomed,
	})
}

func (self *moveFakeStore) RecordCreditUnknown(transaction *validatedAppleTransaction, toNetworkId server.Id) {
	self.creditUnknown[transaction.transactionId] = toNetworkId
}

// installMoveFakes swaps the move seams for the fake store and restores them
// when the test ends.
func installMoveFakes(t *testing.T) *moveFakeEnv {
	env := &moveFakeEnv{
		state: &moveFakeState{
			networks:     map[server.Id]bool{},
			deleted:      map[server.Id]bool{},
			guestReach:   map[server.Id]model.GuestReach{},
			moves:        map[string]model.StorePurchaseMove{},
			ledger:       map[string]server.Id{},
			beforeLedger: map[string]bool{},
			notCredited:  map[string]bool{},
			windows:      map[server.Id]map[string]bool{},
			holds:        map[string]bool{},

			creditUnknown: map[string][]server.Id{},
		},
	}
	previousRun := appleSubscriptionMoveRunFunc
	previousRefresh := appleSubscriptionMoveProRefreshFunc
	previousLookup := appleSubscriptionMoveLookupFunc
	previousNow := appleVerifyNowFunc
	t.Cleanup(func() {
		appleSubscriptionMoveRunFunc = previousRun
		appleSubscriptionMoveProRefreshFunc = previousRefresh
		appleSubscriptionMoveLookupFunc = previousLookup
		appleVerifyNowFunc = previousNow
	})
	appleSubscriptionMoveRunFunc = func(
		ctx context.Context,
		callback func(store storePurchaseMoveTx[*validatedAppleTransaction]) storePurchaseMoveResult,
	) storePurchaseMoveResult {
		store := env.newStore()
		result := callback(store)
		if result.commit {
			env.commit(store)
		}
		return result
	}
	appleSubscriptionMoveProRefreshFunc = func(ctx context.Context, networkId server.Id) {
		env.refreshed = append(env.refreshed, networkId)
	}
	// model.GetAppleSubscriptionMoveTargetInConn: the move of the token's
	// network, or any move while the token's network is gone
	appleSubscriptionMoveLookupFunc = func(connOwner server.PgConn, ctx context.Context, originalTransactionId string, tokenNetworkId server.Id) (server.Id, bool) {
		move, ok := env.state.moves[originalTransactionId]
		if !ok || env.state.networks[tokenNetworkId] && move.FromNetworkId != tokenNetworkId {
			return server.Id{}, false
		}
		return move.ToNetworkId, true
	}
	appleVerifyNowFunc = func() time.Time {
		return moveTestNow
	}
	return env
}

func (self *moveFakeEnv) addNetwork() (*session.ClientSession, server.Id) {
	networkId := server.NewId()
	self.state.networks[networkId] = true
	clientSession := session.Testing_CreateClientSession(context.Background(), &session.ByJwt{
		NetworkId: networkId,
		UserId:    server.NewId(),
	})
	return clientSession, networkId
}

// addGuest adds a guest that can be reached for the reason reach, or by nobody
// when reach is empty
func (self *moveFakeEnv) addGuest(reach string) (*session.ClientSession, server.Id) {
	clientSession, networkId := self.addNetwork()
	self.state.guestReach[networkId] = model.GuestReach{Reason: reach}
	return clientSession, networkId
}

// deleteNetwork removes the network as an account deletion does: its row is
// gone and its deletion is recorded
func (self *moveFakeEnv) deleteNetwork(networkId server.Id) {
	delete(self.state.networks, networkId)
	self.state.deleted[networkId] = true
}

// creditToNetwork is a credit of the transaction's paid window made before
// the account was deleted
func (self *moveFakeEnv) creditToNetwork(networkId server.Id, transactionId string) {
	self.state.ledger[transactionId] = networkId
	if self.state.windows[networkId] == nil {
		self.state.windows[networkId] = map[string]bool{}
	}
	self.state.windows[networkId][transactionId] = true
}

// moveTestClaims is a yearly subscription's transaction as StoreKit signs it:
// bought for tokenNetworkId, purchasedAgo before now, paid for a year.
func moveTestClaims(tokenNetworkId server.Id, originalTransactionId string, transactionId string, purchasedAgo time.Duration) map[string]any {
	purchase := moveTestNow.Add(-purchasedAgo)
	return map[string]any{
		"appAccountToken":       tokenNetworkId.String(),
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             moveTestProductId,
		"purchaseDate":          float64(purchase.UnixMilli()),
		"expiresDate":           float64(purchase.Add(365 * 24 * time.Hour).UnixMilli()),
		"price":                 float64(39990),
		"currency":              "USD",
	}
}

func verifyMove(t *testing.T, claims map[string]any, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, []string{moveTestProductId}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

func moveTestRenewal(claims map[string]any) AppleNotificationDecodedPayload {
	return AppleNotificationDecodedPayload{
		NotificationType: "DID_RENEW",
		SignedDate:       moveTestNow.UnixMilli(),
		TransactionInfo:  claims,
	}
}

// The 2489 defect: the account the subscription was bought for is deleted,
// Apple renewed it, and the owner restores it from their new account. The
// restore must credit the new account and move the subscription there, not
// answer wrong_network (which left them paying Apple for nothing).
func TestAppleRestoreMovesSubscriptionOfDeletedAccount(t *testing.T) {
	env := installMoveFakes(t)
	_, deletedNetworkId := env.addNetwork()
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()

	// the renewal Apple charged after the deletion, which no network could
	// be credited for
	claims := moveTestClaims(deletedNetworkId, "orig-1", "tx-2", 24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)

	connect.AssertEqual(t, env.state.ledger["tx-2"], networkId)
	connect.AssertEqual(t, env.state.windows[networkId]["tx-2"], true)
	connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, networkId)
	connect.AssertEqual(t, env.state.events, []moveFakeEvent{{
		originalTransactionId: "orig-1",
		fromNetworkId:         deletedNetworkId,
		source:                storeMoveSourceDeleted,
		toNetworkId:           networkId,
		rehomed:               false,
	}})
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId})
	// nothing of the deleted account comes back
	connect.AssertEqual(t, env.state.networks[deletedNetworkId], false)
	connect.AssertEqual(t, len(env.state.windows[deletedNetworkId]), 0)
}

// The credit gate has nothing to give for the transaction, and no ledger row says that
// another report was faster. The plan moves with nothing credited, and its next renewal
// is the new account's.
func TestAppleRestoreMovesASubscriptionTheGateCreditsNothingFor(t *testing.T) {
	env := installMoveFakes(t)
	_, deletedNetworkId := env.addNetwork()
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()
	env.state.notCredited["tx-1"] = true

	for range 2 {
		connect.AssertEqual(t, verifyMove(t, moveTestClaims(deletedNetworkId, "orig-1", "tx-1", 24*time.Hour), clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, networkId)
		connect.AssertEqual(t, len(env.state.ledger), 0)
		connect.AssertEqual(t, len(env.state.windows[networkId]), 0)
		connect.AssertEqual(t, len(env.state.creditUnknown), 0)
	}
	connect.AssertEqual(t, verifyMove(t, moveTestClaims(deletedNetworkId, "orig-1", "tx-2", time.Hour), clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.ledger["tx-2"], networkId)
}

// A hold is all that is open on an account that is gone. It ends there and pays for
// nothing, so the report credits nothing, on the move and after it.
func TestStoreRestoreOfAHoldAloneCreditsNothing(t *testing.T) {
	for _, movedBefore := range []bool{false, true} {
		env := installMoveFakes(t)
		_, deletedNetworkId := env.addNetwork()
		env.creditToNetwork(deletedNetworkId, "tx-1")
		env.state.holds["tx-1"] = true
		env.deleteNetwork(deletedNetworkId)
		clientSession, networkId := env.addNetwork()
		if movedBefore {
			env.state.moves["orig-1"] = model.StorePurchaseMove{FromNetworkId: deletedNetworkId, ToNetworkId: networkId}
		}

		claims := moveTestClaims(deletedNetworkId, "orig-1", "tx-1", 24*time.Hour)
		connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, len(env.state.windows[deletedNetworkId]), 0)
		connect.AssertEqual(t, len(env.state.windows[networkId]), 0)
		connect.AssertEqual(t, len(env.state.events), 1)
		connect.AssertEqual(t, env.state.events[0].rehomed, false)
	}
}

// The account was deleted inside a paid period the ledger credited to it: the
// rest of that paid window moves to the restoring account, once, and the
// deleted account's window ends.
func TestAppleRestoreMovesDeletedAccountsPaidWindow(t *testing.T) {
	env := installMoveFakes(t)
	_, deletedNetworkId := env.addNetwork()
	env.creditToNetwork(deletedNetworkId, "tx-1")
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()

	claims := moveTestClaims(deletedNetworkId, "orig-1", "tx-1", 30*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)

	connect.AssertEqual(t, env.state.windows[networkId]["tx-1"], true)
	connect.AssertEqual(t, env.state.windows[deletedNetworkId]["tx-1"], false)
	// the ledger keeps the history of the original credit
	connect.AssertEqual(t, env.state.ledger["tx-1"], deletedNetworkId)
	connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, networkId)
	connect.AssertEqual(t, len(env.state.events), 1)
	connect.AssertEqual(t, env.state.events[0].rehomed, true)

	// the client reports the same proof again: nothing moves or opens twice
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, len(env.state.events), 1)
	connect.AssertEqual(t, len(env.state.windows[networkId]), 1)
}

// A live account's purchase stays its own, and a network that is merely not
// found (no deletion record) is never treated as deleted: wrong_network, as
// before, with nothing written.
func TestAppleRestoreOfLiveOrUndeletedAccountStaysRefused(t *testing.T) {
	env := installMoveFakes(t)
	_, liveNetworkId := env.addNetwork()
	clientSession, networkId := env.addNetwork()

	claims := moveTestClaims(liveNetworkId, "orig-live", "tx-live", 24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusWrongNetwork)

	// a token naming a network that is gone without a deletion record
	unknownNetworkId := server.NewId()
	claims = moveTestClaims(unknownNetworkId, "orig-unknown", "tx-unknown", 24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusWrongNetwork)

	connect.AssertEqual(t, len(env.state.moves), 0)
	connect.AssertEqual(t, len(env.state.ledger), 0)
	connect.AssertEqual(t, len(env.state.events), 0)
	connect.AssertEqual(t, len(env.state.windows[networkId]), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
}

// Only an active purchase of the customer's own moves: not one whose paid
// period is over, one Apple refunded or revoked, or a family member's shared
// access, which is a family grant to the reporting network through the copy's
// own binding (apple_family_grant_controller.go), whatever its token names.
func TestAppleRestoreMoveRefusesEndedRevokedOrSharedPurchases(t *testing.T) {
	env := installMoveFakes(t)
	familyEnv := installFamilyGrantFakes(t)
	appleVerifyNowFunc = func() time.Time {
		return moveTestNow
	}
	_, deletedNetworkId := env.addNetwork()
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()

	ended := moveTestClaims(deletedNetworkId, "orig-ended", "tx-ended", 400*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, ended, clientSession), VerifyPurchaseStatusWrongNetwork)

	revoked := moveTestClaims(deletedNetworkId, "orig-revoked", "tx-revoked", 24*time.Hour)
	revoked["revocationDate"] = float64(moveTestNow.Add(-time.Hour).UnixMilli())
	connect.AssertEqual(t, verifyMove(t, revoked, clientSession), VerifyPurchaseStatusWrongNetwork)

	shared := moveTestClaims(deletedNetworkId, "orig-shared", "tx-shared", 24*time.Hour)
	shared["inAppOwnershipType"] = "FAMILY_SHARED"
	connect.AssertEqual(t, verifyMove(t, shared, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, familyEnv.state.grants["tx-shared"], networkId)

	connect.AssertEqual(t, len(env.state.moves), 0)
	connect.AssertEqual(t, len(env.state.ledger), 0)
	connect.AssertEqual(t, len(env.state.events), 0)
}

// The first restore wins. A repeated report from the same account credits
// nothing twice; a report from another account, before or after, stays
// refused, including one whose read ran before the first move committed.
func TestAppleRestoreMoveIsIdempotentAndRaceSafe(t *testing.T) {
	env := installMoveFakes(t)
	_, deletedNetworkId := env.addNetwork()
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()
	otherSession, otherNetworkId := env.addNetwork()

	claims := moveTestClaims(deletedNetworkId, "orig-1", "tx-2", 24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, verifyMove(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)

	// two restores at once: the other account's read ran before the first
	// move committed, and its insert meets the committed move
	previousRun := appleSubscriptionMoveRunFunc
	appleSubscriptionMoveRunFunc = func(
		ctx context.Context,
		callback func(store storePurchaseMoveTx[*validatedAppleTransaction]) storePurchaseMoveResult,
	) storePurchaseMoveResult {
		store := env.newStore()
		store.staleMovedTo = true
		result := callback(store)
		if result.commit {
			env.commit(store)
		}
		return result
	}
	connect.AssertEqual(t, verifyMove(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)
	// the same race from the account that won credits nothing twice
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	appleSubscriptionMoveRunFunc = previousRun

	connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, networkId)
	connect.AssertEqual(t, env.state.ledger["tx-2"], networkId)
	connect.AssertEqual(t, len(env.state.ledger), 1)
	connect.AssertEqual(t, len(env.state.events), 1)
	connect.AssertEqual(t, len(env.state.windows[otherNetworkId]), 0)
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId})
}

// From the move on, the renewals and revocations the notification webhook
// and the reconciler validate resolve to the account the subscription moved
// to, while a new purchase whose token names a live account stays that
// account's.
func TestAppleRenewalAfterMoveResolvesToTheNewAccount(t *testing.T) {
	env := installMoveFakes(t)
	_, deletedNetworkId := env.addNetwork()
	env.deleteNetwork(deletedNetworkId)
	clientSession, networkId := env.addNetwork()

	renewal := moveTestRenewal(moveTestClaims(deletedNetworkId, "orig-1", "tx-3", time.Hour))
	// before the move, nothing names a live network
	transaction, err := validateAppleTransactionBound(context.Background(), renewal, []string{moveTestProductId}, true)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, deletedNetworkId)

	connect.AssertEqual(t, verifyMove(t, moveTestClaims(deletedNetworkId, "orig-1", "tx-2", 24*time.Hour), clientSession), VerifyPurchaseStatusCredited)

	transaction, err = validateAppleTransactionBound(context.Background(), renewal, []string{moveTestProductId}, true)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, networkId)
	connect.AssertEqual(t, *transaction.movedFromNetworkId, deletedNetworkId)

	// a revocation payload (no entitlement fields) resolves the same way
	revocation := AppleNotificationDecodedPayload{
		NotificationType: "REFUND",
		SignedDate:       moveTestNow.UnixMilli(),
		TransactionInfo: map[string]any{
			"appAccountToken":       deletedNetworkId.String(),
			"transactionId":         "tx-2",
			"originalTransactionId": "orig-1",
			"productId":             moveTestProductId,
		},
	}
	transaction, err = validateAppleTransactionBound(context.Background(), revocation, []string{moveTestProductId}, false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, networkId)

	// a later purchase of the same subscription from a live account stays its own
	_, liveNetworkId := env.addNetwork()
	transaction, err = validateAppleTransactionBound(
		context.Background(),
		moveTestRenewal(moveTestClaims(liveNetworkId, "orig-1", "tx-9", time.Hour)),
		[]string{moveTestProductId},
		true,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, liveNetworkId)
	connect.AssertEqual(t, transaction.movedFromNetworkId == nil, true)
}

// A subscription moved to an account that is deleted in turn moves again to
// the account restoring it; it never moves away from a live account.
func TestAppleRestoreMovesAgainFromADeletedMoveTarget(t *testing.T) {
	env := installMoveFakes(t)
	_, firstNetworkId := env.addNetwork()
	env.deleteNetwork(firstNetworkId)
	secondSession, secondNetworkId := env.addNetwork()
	thirdSession, thirdNetworkId := env.addNetwork()

	claims := moveTestClaims(firstNetworkId, "orig-1", "tx-2", 24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, secondSession), VerifyPurchaseStatusCredited)
	// the second account is live: the third stays refused
	connect.AssertEqual(t, verifyMove(t, claims, thirdSession), VerifyPurchaseStatusWrongNetwork)

	env.deleteNetwork(secondNetworkId)
	connect.AssertEqual(t, verifyMove(t, claims, thirdSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, thirdNetworkId)
	connect.AssertEqual(t, env.state.windows[thirdNetworkId]["tx-2"], true)
	connect.AssertEqual(t, env.state.windows[secondNetworkId]["tx-2"], false)
	connect.AssertEqual(t, len(env.state.events), 2)
	connect.AssertEqual(t, env.state.events[1].fromNetworkId, secondNetworkId)
	connect.AssertEqual(t, env.state.events[1].rehomed, true)
}

// The dead end of a guest: a guest has no sign-in, so once its device is gone
// nobody can open the account its App Store plan is on, and a restore from the
// account the person uses now answered wrong_network for as long as they paid.
// The plan moves as a deleted account's does: with the rest of its paid window,
// once, with an audit event that says what it was taken from, and the guest's Pro
// ends. The guest itself stays.
func TestAppleRestoreMovesSubscriptionOfUnreachableGuest(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("")
	env.creditToNetwork(guestNetworkId, "tx-1")
	clientSession, networkId := env.addNetwork()

	claims := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 90*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)

	connect.AssertEqual(t, env.state.windows[networkId]["tx-1"], true)
	connect.AssertEqual(t, env.state.windows[guestNetworkId]["tx-1"], false)
	connect.AssertEqual(t, env.state.ledger, map[string]server.Id{"tx-1": guestNetworkId})
	connect.AssertEqual(t, env.state.moves["orig-1"], model.StorePurchaseMove{
		FromNetworkId: guestNetworkId,
		ToNetworkId:   networkId,
	})
	connect.AssertEqual(t, env.state.events, []moveFakeEvent{{
		originalTransactionId: "orig-1",
		fromNetworkId:         guestNetworkId,
		source:                storeMoveSourceUnreachableGuest,
		toNetworkId:           networkId,
		rehomed:               true,
	}})
	connect.AssertEqual(t, env.state.networks[guestNetworkId], true)
	// both accounts' Pro is read again: the guest's ends, the other's starts
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId, guestNetworkId})

	// the same proof again, and a second person on the same Apple ID
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	otherSession, otherNetworkId := env.addNetwork()
	connect.AssertEqual(t, verifyMove(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, len(env.state.windows[otherNetworkId]), 0)
	connect.AssertEqual(t, len(env.state.events), 1)
}

// A guest that somebody can still open keeps its plan, whoever holds the Apple ID
// it was bought with: a guest that paid minutes ago on another device is one. The
// session store's failure refuses nobody and moves nothing: the app reports again.
func TestAppleRestoreOfReachableGuestStaysRefused(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("a device is signed in to it")
	env.creditToNetwork(guestNetworkId, "tx-1")
	clientSession, networkId := env.addNetwork()

	claims := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 5*time.Minute)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusWrongNetwork)

	env.state.guestReach[guestNetworkId] = model.GuestReach{}
	env.reachErr = errors.New("session store unavailable")
	_, err := VerifyAppleTransactionClaims(claims, []string{moveTestProductId}, clientSession)
	connect.AssertEqual(t, errors.Is(err, env.reachErr), true)

	connect.AssertEqual(t, env.state.windows[guestNetworkId]["tx-1"], true)
	connect.AssertEqual(t, len(env.state.windows[networkId]), 0)
	connect.AssertEqual(t, len(env.state.moves), 0)
	connect.AssertEqual(t, len(env.state.events), 0)
	connect.AssertEqual(t, len(env.refreshed), 0)
}

// A plan that only the guest's last use keeps there comes with the day from which a
// restore takes it, for a person whose phone is lost. No other refusal names a day: not
// one for another reason, and not one of a purchase that would not move then either.
func TestAppleRestoreNamesTheDayAGuestIsFree(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("")
	env.creditToNetwork(guestNetworkId, "tx-1")
	clientSession, _ := env.addNetwork()
	freeDay := time.Date(2027, 1, 24, 0, 0, 0, 0, time.UTC)
	answer := func(claims map[string]any) string {
		result, err := VerifyAppleTransactionClaims(claims, []string{moveTestProductId}, clientSession)
		connect.AssertEqual(t, err, nil)
		result.ExpiryTime = nil
		body, err := json.Marshal(result)
		connect.AssertEqual(t, err, nil)
		return string(body)
	}
	claims := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 5*time.Minute)

	env.state.guestReach[guestNetworkId] = model.GuestReach{Reason: "it was used lately", FreeDay: &freeDay}
	connect.AssertEqual(t, answer(claims), `{"status":"wrong_network","reason":"account_used_lately","retry_day":"2027-01-24"}`)
	ended := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 400*24*time.Hour)
	connect.AssertEqual(t, answer(ended), `{"status":"wrong_network"}`)
	env.state.guestReach[guestNetworkId] = model.GuestReach{Reason: "it has a sign-in"}
	connect.AssertEqual(t, answer(claims), `{"status":"wrong_network"}`)
	connect.AssertEqual(t, len(env.state.moves), 0)

	env.state.guestReach[guestNetworkId] = model.GuestReach{}
	connect.AssertEqual(t, answer(claims), `{"status":"credited"}`)
}

// Apple names the guest in every later renewal, and the guest still exists: the
// renewals must follow the plan, or the next year is paid to the guest again. A
// purchase made for another account under the same subscription stays that
// account's.
func TestAppleRenewalAfterMoveFromGuestResolvesToTheNewAccount(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("")
	env.creditToNetwork(guestNetworkId, "tx-1")
	clientSession, networkId := env.addNetwork()
	connect.AssertEqual(t, verifyMove(t, moveTestClaims(guestNetworkId, "orig-1", "tx-1", 300*24*time.Hour), clientSession), VerifyPurchaseStatusCredited)

	resolve := func(tokenNetworkId server.Id) server.Id {
		transaction, err := validateAppleTransactionBound(
			context.Background(),
			moveTestRenewal(moveTestClaims(tokenNetworkId, "orig-1", "tx-2", time.Hour)),
			[]string{moveTestProductId},
			true,
		)
		connect.AssertEqual(t, err, nil)
		return transaction.networkId
	}
	connect.AssertEqual(t, resolve(guestNetworkId), networkId)
	_, laterNetworkId := env.addNetwork()
	connect.AssertEqual(t, resolve(laterNetworkId), laterNetworkId)
}

// Somebody opens the guest again after its plan moved, from a backup of the old
// phone: the plan's token still names the guest, and its app reports the purchase.
// It must not come back while the account that holds it can be reached, or the two
// would take it from each other. Once that account is gone, it does.
func TestAppleRestoreFromTheGuestAfterTheMove(t *testing.T) {
	env := installMoveFakes(t)
	guestSession, guestNetworkId := env.addGuest("")
	env.creditToNetwork(guestNetworkId, "tx-1")
	clientSession, networkId := env.addNetwork()
	claims := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 90*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)

	env.state.guestReach[guestNetworkId] = model.GuestReach{Reason: "a device is signed in to it"}
	// the period it moved with, and a renewal that no account was credited yet
	renewal := moveTestClaims(guestNetworkId, "orig-1", "tx-2", time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, guestSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, verifyMove(t, renewal, guestSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, len(env.state.windows[guestNetworkId]), 0)
	connect.AssertEqual(t, len(env.state.events), 1)
	// the account it moved to keeps restoring it, though the guest can be reached
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
	connect.AssertEqual(t, verifyMove(t, renewal, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.ledger["tx-2"], networkId)

	env.deleteNetwork(networkId)
	connect.AssertEqual(t, verifyMove(t, renewal, guestSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.windows[guestNetworkId]["tx-2"], true)
	connect.AssertEqual(t, env.state.windows[networkId]["tx-2"], false)
	// and it is the guest's own again
	connect.AssertEqual(t, env.state.moves["orig-1"], model.StorePurchaseMove{
		FromNetworkId: guestNetworkId,
		ToNetworkId:   guestNetworkId,
	})
}

// A plan moves on from a guest it moved to, when nobody can reach that one either,
// and its renewals, which name the first guest for ever, follow it.
func TestAppleRestoreMovesAgainFromAnUnreachableGuest(t *testing.T) {
	env := installMoveFakes(t)
	_, firstNetworkId := env.addGuest("")
	env.creditToNetwork(firstNetworkId, "tx-1")
	secondSession, secondNetworkId := env.addGuest("a device is signed in to it")
	thirdSession, thirdNetworkId := env.addNetwork()

	claims := moveTestClaims(firstNetworkId, "orig-1", "tx-1", 90*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, secondSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, verifyMove(t, claims, thirdSession), VerifyPurchaseStatusWrongNetwork)

	env.state.guestReach[secondNetworkId] = model.GuestReach{}
	connect.AssertEqual(t, verifyMove(t, claims, thirdSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.windows[thirdNetworkId]["tx-1"], true)
	connect.AssertEqual(t, len(env.state.windows[secondNetworkId]), 0)
	connect.AssertEqual(t, env.state.events[1].fromNetworkId, secondNetworkId)
	connect.AssertEqual(t, env.state.events[1].source, storeMoveSourceUnreachableGuest)

	transaction, err := validateAppleTransactionBound(
		context.Background(),
		moveTestRenewal(moveTestClaims(firstNetworkId, "orig-1", "tx-2", time.Hour)),
		[]string{moveTestProductId},
		true,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, transaction.networkId, thirdNetworkId)
}

// A period credited to a third account moves only when that account is gone too.
func TestAppleRestoreMovesAWindowCreditedToAnotherGuest(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("")
	_, creditedNetworkId := env.addGuest("a device is signed in to it")
	env.creditToNetwork(creditedNetworkId, "tx-1")
	clientSession, networkId := env.addNetwork()

	claims := moveTestClaims(guestNetworkId, "orig-1", "tx-1", 90*24*time.Hour)
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusWrongNetwork)
	connect.AssertEqual(t, len(env.state.moves), 0)
	connect.AssertEqual(t, env.state.windows[creditedNetworkId]["tx-1"], true)

	env.state.guestReach[creditedNetworkId] = model.GuestReach{}
	connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.windows[networkId]["tx-1"], true)
	connect.AssertEqual(t, len(env.state.windows[creditedNetworkId]), 0)
	connect.AssertEqual(t, env.refreshed, []server.Id{networkId, creditedNetworkId})
}

// A renewal credited to the old account around the move, which the restore did not
// report, follows the plan when the app reports it.
func TestAppleRestoreMovesARenewalTheOldAccountWasCredited(t *testing.T) {
	env := installMoveFakes(t)
	_, guestNetworkId := env.addGuest("")
	env.creditToNetwork(guestNetworkId, "tx-1")
	env.creditToNetwork(guestNetworkId, "tx-2")
	clientSession, networkId := env.addNetwork()
	connect.AssertEqual(t, verifyMove(t, moveTestClaims(guestNetworkId, "orig-1", "tx-1", 360*24*time.Hour), clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.windows[guestNetworkId]["tx-2"], true)

	renewal := moveTestClaims(guestNetworkId, "orig-1", "tx-2", time.Hour)
	connect.AssertEqual(t, verifyMove(t, renewal, clientSession), VerifyPurchaseStatusCredited)
	connect.AssertEqual(t, env.state.windows[networkId]["tx-2"], true)
	connect.AssertEqual(t, len(env.state.windows[guestNetworkId]), 0)
	connect.AssertEqual(t, verifyMove(t, renewal, clientSession), VerifyPurchaseStatusAlreadyCredited)
}

// A proof signed before a refund still says the purchase is good. The refund ended
// the window it paid for, so there is no rest to move: an account that is deleted,
// or left behind as a guest, must not turn the old proof into Pro again. That holds
// for a purchase from before the ledger as well, whose credit nothing names once its
// window has ended.
func TestAppleRestoreMoveOpensNoWindowThatEnded(t *testing.T) {
	for _, old := range []struct {
		deleted      bool
		beforeLedger bool
	}{{true, false}, {false, false}, {true, true}, {false, true}} {
		env := installMoveFakes(t)
		_, oldNetworkId := env.addGuest("")
		if old.beforeLedger {
			env.state.beforeLedger["tx-1"] = true
		} else {
			env.state.ledger["tx-1"] = oldNetworkId
		}
		if old.deleted {
			env.deleteNetwork(oldNetworkId)
		}
		clientSession, networkId := env.addNetwork()
		claims := moveTestClaims(oldNetworkId, "orig-1", "tx-1", 24*time.Hour)
		for range 2 {
			connect.AssertEqual(t, verifyMove(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, len(env.state.windows[networkId]), 0)
		}
		// the subscription goes on, so its next paid renewal is the new account's
		connect.AssertEqual(t, env.state.moves["orig-1"].ToNetworkId, networkId)
	}
}

// A subscription from before the ledger moves with no window open. No record tells
// whether its payment was credited, so nothing is opened. The move is counted as one of
// unknown credit, and with it the transaction is recorded once for support, under the
// account it moved to. A move that gave Pro, and one of a period that was credited and
// has ended, are counted as that and recorded for nobody.
func TestAppleRestoreOfUnknownCreditIsRecordedForSupport(t *testing.T) {
	for _, move := range []struct {
		credit  string
		prepare func(env *moveFakeEnv, oldNetworkId server.Id)
	}{
		{storeMoveCreditUnknown, func(env *moveFakeEnv, oldNetworkId server.Id) { env.state.beforeLedger["tx-1"] = true }},
		{storeMoveCreditNone, func(env *moveFakeEnv, oldNetworkId server.Id) { env.state.ledger["tx-1"] = oldNetworkId }},
		{storeMoveCreditGiven, func(env *moveFakeEnv, oldNetworkId server.Id) { env.creditToNetwork(oldNetworkId, "tx-1") }},
		{storeMoveCreditGiven, func(env *moveFakeEnv, oldNetworkId server.Id) {}},
	} {
		env := installMoveFakes(t)
		_, oldNetworkId := env.addGuest("")
		move.prepare(env, oldNetworkId)
		clientSession, networkId := env.addNetwork()
		count := storePurchaseMoves.WithLabelValues(string(model.SubscriptionMarketApple), string(storeMoveSourceUnreachableGuest), move.credit)
		before := testutil.ToFloat64(count)
		for range 2 {
			verifyMove(t, moveTestClaims(oldNetworkId, "orig-1", "tx-1", 24*time.Hour), clientSession)
		}
		connect.AssertEqual(t, testutil.ToFloat64(count)-before, 1.0)

		recorded := map[string][]server.Id{}
		if move.credit == storeMoveCreditUnknown {
			recorded["tx-1"] = []server.Id{networkId}
		}
		connect.AssertEqual(t, env.state.creditUnknown, recorded)
	}
}

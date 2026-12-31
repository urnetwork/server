package controller

// The verify endpoint's answer to a Google Play purchase whose account is gone
// (play_purchase_move_controller.go), without a database: the real VerifyPlayPurchase
// and move rules against the fake Publisher API and the fake store of the binding
// tests (installPlayBindingFakes). The rules that both stores share are pinned in
// apple_subscription_move_test.go, and play_purchase_move_db_test.go runs this store's
// own part against the database.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// playMoveFakeStore is one fake transaction of the move rules over a staged copy of
// the binding tests' state.
type playMoveFakeStore struct {
	state *playBindingFakeState
	env   *playBindingFakeEnv
}

func (self *playMoveFakeStore) NetworkExists(networkId server.Id) bool {
	return self.state.networks[networkId]
}

func (self *playMoveFakeStore) NetworkDeleted(networkId server.Id) bool {
	return self.state.deleted[networkId]
}

func (self *playMoveFakeStore) GuestReach(networkId server.Id, now time.Time) (model.GuestReach, bool, error) {
	switch {
	case !self.state.networks[networkId]:
		return model.GuestReach{}, false, nil
	case self.state.unreachableGuests[networkId]:
		return model.GuestReach{}, true, nil
	}
	return model.GuestReach{Reason: "it has a sign-in"}, true, nil
}

func (self *playMoveFakeStore) MovedTo(purchaseToken string) *model.StorePurchaseMove {
	move, ok := self.state.moves[purchaseToken]
	if !ok {
		return nil
	}
	return &move
}

func (self *playMoveFakeStore) Move(purchase *playMovePurchase, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool {
	move, ok := self.state.moves[purchase.purchaseToken]
	if ok != (replaceToNetworkId != nil) || ok && move.ToNetworkId != *replaceToNetworkId {
		return false
	}
	self.state.moves[purchase.purchaseToken] = model.StorePurchaseMove{FromNetworkId: fromNetworkId, ToNetworkId: toNetworkId}
	return true
}

func (self *playMoveFakeStore) CreditedNetworkId(purchase *playMovePurchase) (server.Id, bool) {
	networkId, ok := self.state.ledger[playBindingLedgerKey(purchase.purchaseToken, purchase.maxExpiryTime)]
	return networkId, ok
}

func (self *playMoveFakeStore) CreditKnown(purchase *playMovePurchase) bool {
	return true
}

func (self *playMoveFakeStore) HoldsWindow(networkId server.Id, purchase *playMovePurchase, now time.Time) bool {
	creditedNetworkId, credited := self.CreditedNetworkId(purchase)
	return credited && creditedNetworkId == networkId
}

func (self *playMoveFakeStore) Credit(purchase *playMovePurchase) (bool, error) {
	if _, credited := self.CreditedNetworkId(purchase); credited {
		return false, nil
	}
	self.state.ledger[playBindingLedgerKey(purchase.purchaseToken, purchase.maxExpiryTime)] = purchase.networkId
	return true, nil
}

func (self *playMoveFakeStore) Rehome(purchase *playMovePurchase, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) (releasedNetworkIds []server.Id) {
	for _, networkId := range fromNetworkIds {
		if self.HoldsWindow(networkId, purchase, now) {
			self.state.ledger[playBindingLedgerKey(purchase.purchaseToken, purchase.maxExpiryTime)] = toNetworkId
			return []server.Id{networkId}
		}
	}
	return nil
}

func (self *playMoveFakeStore) RecordMove(purchase *playMovePurchase, fromNetworkId server.Id, source storeMoveSource, toNetworkId server.Id, rehomed bool) {
	self.env.movedPurchaseTokens = append(self.env.movedPurchaseTokens, purchase.purchaseToken)
}

func (self *playMoveFakeStore) RecordCreditUnknown(purchase *playMovePurchase, toNetworkId server.Id) {
	panic("CreditKnown is always true here")
}

// A customer deletes the account the purchase names, or loses the phone of the guest
// that made it, and signs in to another one. The purchase moves there, once, however
// it names its account.
func TestVerifyPlayPurchaseOfAGoneAccountMoves(t *testing.T) {
	naming := map[string]func(env *playBindingFakeEnv, sub *PlaySubscription, networkId server.Id){
		"account id": func(env *playBindingFakeEnv, sub *PlaySubscription, networkId server.Id) {
			sub.ExternalAccountIdentifiers = &PlayExternalAccountIdentifiers{ObfuscatedExternalAccountId: networkId.String()}
		},
		"binding": func(env *playBindingFakeEnv, sub *PlaySubscription, networkId server.Id) {
			env.state.bindings["gone-token"] = playBindingFakeBinding{networkId: networkId, root: "gone-token"}
		},
		"binding of the purchase before": func(env *playBindingFakeEnv, sub *PlaySubscription, networkId server.Id) {
			env.state.bindings["gone-token-before"] = playBindingFakeBinding{networkId: networkId, root: "gone-token-before"}
			sub.LinkedPurchaseToken = "gone-token-before"
		},
		"resubscribe": func(env *playBindingFakeEnv, sub *PlaySubscription, networkId server.Id) {
			sub.OutOfAppPurchaseContext = &PlayOutOfAppPurchaseContext{
				ExpiredExternalAccountIdentifiers: &PlayExternalAccountIdentifiers{ObfuscatedExternalAccountId: networkId.String()},
			}
		},
	}
	for name, nameNetwork := range naming {
		for _, guest := range []bool{false, true} {
			for _, credited := range []bool{false, true} {
				env := installPlayBindingFakes(t)
				env.currentPurchases(t)
				goneNetworkId := server.NewId()
				if guest {
					env.state.networks[goneNetworkId] = true
					env.state.unreachableGuests = map[server.Id]bool{goneNetworkId: true}
				} else {
					env.state.deleted = map[server.Id]bool{goneNetworkId: true}
				}
				clientSession, networkId := env.addNetwork(false, 0)
				otherSession, _ := env.addNetwork(false, 0)
				sub := env.currentPurchase("gone-token")
				nameNetwork(env, sub, goneNetworkId)
				if credited {
					maxExpiryTime, _, _ := playLineItemExpiryRange(sub)
					env.state.ledger[playBindingLedgerKey("gone-token", maxExpiryTime)] = goneNetworkId
				}

				if status := env.verify(t, clientSession, "gone-token"); status != VerifyPurchaseStatusCredited {
					t.Fatalf("named by %s, guest %v, credited %v: answered %s, want credited", name, guest, credited, status)
				}
				connect.AssertEqual(t, env.creditedNetworks(), []server.Id{networkId})
				connect.AssertEqual(t, env.state.moves["gone-token"], model.StorePurchaseMove{FromNetworkId: goneNetworkId, ToNetworkId: networkId})
				connect.AssertEqual(t, env.movedPurchaseTokens, []string{"gone-token"})
				wantRefreshed := []server.Id{networkId}
				if guest && credited {
					// it is still there, and its Pro ends
					wantRefreshed = append(wantRefreshed, goneNetworkId)
				}
				connect.AssertEqual(t, env.refreshed, wantRefreshed)

				// once: another account that has the purchase finds it moved
				connect.AssertEqual(t, env.verify(t, otherSession, "gone-token"), VerifyPurchaseStatusWrongNetwork)
				connect.AssertEqual(t, env.creditedNetworks(), []server.Id{networkId})
				connect.AssertEqual(t, len(env.movedPurchaseTokens), 1)
			}
		}
	}
}

// What doesn't move, though the account it names is gone or may be.
func TestVerifyPlayPurchaseThatDoesNotMove(t *testing.T) {
	cases := []struct {
		name string
		// changes the purchase of a deleted account
		change func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id)
		status string
	}{
		{"the account can be reached", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			env.state.networks[goneNetworkId] = true
		}, VerifyPurchaseStatusWrongNetwork},
		{"not found is not deleted", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			env.state.deleted = nil
		}, VerifyPurchaseStatusWrongNetwork},
		{"canceled and over", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			sub.SubscriptionState = "SUBSCRIPTION_STATE_CANCELED"
			sub.LineItems[0].ExpiryTime = server.NowUtc().Add(-time.Hour).Format(time.RFC3339)
		}, VerifyPurchaseStatusWrongNetwork},
		{"a data plan", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			sub.LineItems[0].ProductId = "data_1tib"
		}, VerifyPurchaseStatusWrongNetwork},
		// it can be paid again, and then moves
		{"on hold", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			sub.SubscriptionState = "SUBSCRIPTION_STATE_ON_HOLD"
		}, VerifyPurchaseStatusPending},
		{"in its grace period", func(env *playBindingFakeEnv, sub *PlaySubscription, goneNetworkId server.Id) {
			sub.SubscriptionState = "SUBSCRIPTION_STATE_IN_GRACE_PERIOD"
		}, VerifyPurchaseStatusPending},
	}
	for _, c := range cases {
		env := installPlayBindingFakes(t)
		env.currentPurchases(t)
		goneNetworkId := server.NewId()
		env.state.deleted = map[server.Id]bool{goneNetworkId: true}
		clientSession, _ := env.addNetwork(false, 0)
		sub := env.currentPurchase("kept-token")
		sub.ExternalAccountIdentifiers = &PlayExternalAccountIdentifiers{ObfuscatedExternalAccountId: goneNetworkId.String()}
		c.change(env, sub, goneNetworkId)

		if status := env.verify(t, clientSession, "kept-token"); status != c.status {
			t.Errorf("%s: answered %s, want %s", c.name, status, c.status)
		}
		connect.AssertEqual(t, len(env.state.moves), 0)
		connect.AssertEqual(t, len(env.state.ledger), 0)
		connect.AssertEqual(t, len(env.refreshed), 0)
	}
}

// currentPurchases sells a data plan beside UR Pro. The move rules read the real clock.
func (self *playBindingFakeEnv) currentPurchases(t *testing.T) {
	previousSkus := playSkusFunc
	skus := map[string]*Sku{"data_1tib": {FeeFraction: 0.15, PriceAmountUsd: 5, BalanceByteCountHumanReadable: "1TiB"}}
	for productId, sku := range previousSkus() {
		skus[productId] = sku
	}
	playSkusFunc = func() map[string]*Sku { return skus }
	t.Cleanup(func() { playSkusFunc = previousSkus })
}

// currentPurchase is an unlinked purchase that is paid now.
func (self *playBindingFakeEnv) currentPurchase(purchaseToken string) *PlaySubscription {
	sub := self.unlinkedPurchase(purchaseToken, time.Hour)
	now := server.NowUtc()
	sub.StartTime = now.Add(-time.Hour).Format(time.RFC3339)
	sub.LineItems[0].ExpiryTime = now.Add(364 * 24 * time.Hour).Format(time.RFC3339)
	return sub
}

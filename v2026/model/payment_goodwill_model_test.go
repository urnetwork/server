package model

// The goodwill marker's shape (payment_goodwill_model.go), without the
// database: an incomplete marker is refused before anything is written. Every
// network, purchase and order is synthetic.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A Play marker needs its purchase and its order and names no transaction; an
// App Store marker needs its transaction. Each incomplete marker is refused
// before its transaction is touched (nil here).
func TestAddPaymentGoodwillRefusesAnIncompleteMarker(t *testing.T) {
	ctx := context.Background()
	networkId := server.NewId()
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, goodwill := range []*PaymentGoodwill{
		{Store: SubscriptionMarketGoogle, NetworkId: networkId, PurchaseToken: "synthetic-goodwill-play-incomplete", Until: until},
		{Store: SubscriptionMarketGoogle, NetworkId: networkId, OrderId: "GPA.0000-0000-0000-60008", Until: until},
		{Store: SubscriptionMarketGoogle, NetworkId: networkId, PurchaseToken: "synthetic-goodwill-play-incomplete", OrderId: "GPA.0000-0000-0000-60008", TransactionId: "synthetic-goodwill-transaction", Until: until},
		{Store: SubscriptionMarketGoogle, NetworkId: networkId, PurchaseToken: "synthetic-goodwill-play-incomplete", OrderId: "GPA.0000-0000-0000-60008"},
		{Store: SubscriptionMarketApple, NetworkId: networkId, Until: until},
		{Store: SubscriptionMarketApple, TransactionId: "synthetic-goodwill-transaction", Until: until},
	} {
		if err := AddPaymentGoodwillInTx(nil, ctx, server.NewId(), goodwill); !errors.Is(err, errPaymentGoodwillIncomplete) {
			t.Fatalf("an incomplete marker was not refused (%v): %+v", err, goodwill)
		}
	}
}

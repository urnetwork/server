package model

// The purchases' reuse slots (purchase_reuse_schema.go) at the crypto
// invoices' insert (CreateCryptoPaymentIntentWithAddressOrReuse): one open
// invoice per network, coin, item and delivery, kept by the unique index
// rather than by a look before the insert. Needs the test database
// (server.DefaultTestEnv). Every network and invoice is synthetic.

import (
	"context"
	"crypto/rand"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A new invoice of the purchase (an account's 1 TiB of data in Monero) at
// now, with an address of its own, which no pool drew.
func purchaseReuseTestInvoice(networkId server.Id, now time.Time, expiresAt time.Time) *CryptoPaymentIntent {
	tokenHash := make([]byte, 32)
	if _, err := rand.Read(tokenHash); err != nil {
		panic(err)
	}
	return &CryptoPaymentIntent{
		IntentId:                 server.NewId(),
		StatusTokenHash:          tokenHash,
		Asset:                    CryptoAssetXmr,
		Delivery:                 CryptoDeliveryAccount,
		NetworkId:                &networkId,
		Item:                     "data_1tib",
		PriceUsdNanoCents:        UsdToNanoCents(5),
		RegularPriceUsdNanoCents: UsdToNanoCents(5),
		Address:                  "synthetic-reuse-" + server.NewId().String(),
		AmountAtomic:             1_000_000,
		RateUsd:                  150,
		QuotedAt:                 now,
		ExpiresAt:                expiresAt,
		CreateTime:               now,
	}
}

// How many invoices of the network there are, and how many hold its
// purchase's slot.
func purchaseReuseTestCounts(t testing.TB, ctx context.Context, networkId server.Id) (invoices int, holders int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					COUNT(*),
					COUNT(*) FILTER (WHERE reusable AND credited_at IS NULL AND voided_at IS NULL)
				FROM crypto_payment_intent
				WHERE network_id = $1
			`,
			networkId,
		).Scan(&invoices, &holders))
	})
	return
}

// Two copies of one purchase both look, and find nothing open, before either
// inserts: the first is held after its look, before its insert, while the
// second runs whole. The first's insert then conflicts on the purchase's slot,
// and it hands out the second's invoice, rolling back what it drew. Without
// the slot both inserted, and the purchase had two open invoices to pay.
func TestCryptoPurchaseCopyThatFindsItsSlotTakenHandsOutTheOther(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchasereuseslot", server.NewId())
		now := server.NowUtc()
		reuse := &CryptoPaymentIntentReuse{
			NetworkId: networkId,
			Asset:     CryptoAssetXmr,
			Item:      "data_1tib",
			Delivery:  CryptoDeliveryAccount,
			Now:       now,
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var stateLock sync.Mutex
		calls := 0
		cryptoPurchaseReuseBeforeInsert = func() {
			call := func() int {
				stateLock.Lock()
				defer stateLock.Unlock()
				calls += 1
				return calls
			}()
			if call == 1 {
				close(entered)
				<-release
			}
		}
		t.Cleanup(func() {
			cryptoPurchaseReuseBeforeInsert = nil
		})

		type copyResult struct {
			open *CryptoPaymentIntent
			err  error
		}
		firstInvoice := purchaseReuseTestInvoice(networkId, now, now.Add(time.Hour))
		first := make(chan copyResult, 1)
		go func() {
			open, err := CreateCryptoPaymentIntentWithAddressOrReuse(ctx, firstInvoice, false, reuse)
			first <- copyResult{open: open, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never reached its insert")
		}

		secondInvoice := purchaseReuseTestInvoice(networkId, now, now.Add(time.Hour))
		open, err := CreateCryptoPaymentIntentWithAddressOrReuse(ctx, secondInvoice, false, reuse)
		connect.AssertEqual(t, err, nil)
		if open != nil {
			t.Fatalf("the second copy found invoice %s open before either inserted", open.IntentId)
		}
		close(release)
		firstResult := <-first
		connect.AssertEqual(t, firstResult.err, nil)
		if firstResult.open == nil || firstResult.open.IntentId != secondInvoice.IntentId {
			t.Fatalf("the first copy was handed %+v, not the second copy's invoice %s", firstResult.open, secondInvoice.IntentId)
		}
		invoices, holders := purchaseReuseTestCounts(t, ctx, networkId)
		if invoices != 1 || holders != 1 {
			t.Fatalf("two copies of one purchase left %d invoices, %d holding the slot; want one", invoices, holders)
		}
	})
}

// An expired invoice keeps the slot until the next purchase takes it: the
// purchase gets a new invoice, which holds the slot, and the expired one no
// longer does. An invoice of the same item for another coin is another
// purchase, with a slot of its own.
func TestCryptoPurchaseSlotPassesFromAnExpiredInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchasereuseexpired", server.NewId())
		now := server.NowUtc()
		reuse := &CryptoPaymentIntentReuse{
			NetworkId: networkId,
			Asset:     CryptoAssetXmr,
			Item:      "data_1tib",
			Delivery:  CryptoDeliveryAccount,
			Now:       now,
		}

		expired := purchaseReuseTestInvoice(networkId, now.Add(-2*time.Hour), now.Add(-time.Hour))
		open, err := CreateCryptoPaymentIntentWithAddressOrReuse(ctx, expired, false, &CryptoPaymentIntentReuse{
			NetworkId: networkId,
			Asset:     CryptoAssetXmr,
			Item:      "data_1tib",
			Delivery:  CryptoDeliveryAccount,
			Now:       now.Add(-2 * time.Hour),
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, open == nil, true)

		next := purchaseReuseTestInvoice(networkId, now, now.Add(time.Hour))
		open, err = CreateCryptoPaymentIntentWithAddressOrReuse(ctx, next, false, reuse)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, open == nil, true)
		invoices, holders := purchaseReuseTestCounts(t, ctx, networkId)
		connect.AssertEqual(t, invoices, 2)
		connect.AssertEqual(t, holders, 1)

		// the next copy is handed the new invoice
		again := purchaseReuseTestInvoice(networkId, now, now.Add(time.Hour))
		open, err = CreateCryptoPaymentIntentWithAddressOrReuse(ctx, again, false, reuse)
		connect.AssertEqual(t, err, nil)
		if open == nil || open.IntentId != next.IntentId {
			t.Fatalf("the next copy was handed %+v, not invoice %s", open, next.IntentId)
		}

		// another coin is another purchase
		otherCoin := purchaseReuseTestInvoice(networkId, now, now.Add(time.Hour))
		otherCoin.Asset = CryptoAssetZec
		open, err = CreateCryptoPaymentIntentWithAddressOrReuse(ctx, otherCoin, false, &CryptoPaymentIntentReuse{
			NetworkId: networkId,
			Asset:     CryptoAssetZec,
			Item:      "data_1tib",
			Delivery:  CryptoDeliveryAccount,
			Now:       now,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, open == nil, true)
		invoices, holders = purchaseReuseTestCounts(t, ctx, networkId)
		connect.AssertEqual(t, invoices, 3)
		connect.AssertEqual(t, holders, 2)
	})
}

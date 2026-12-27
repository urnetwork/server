package controller

// The stores' compute purchases (DESIGN-COMPUTE §9.5, §9.11, §9.12, §48.5, §48.6, D-BAL-8, D-TIER-12, D-TIER-18;
// BAL-M12-09, BAL-M12-10): what the App Store's and Google Play's compute paths share (compute_store_apple.go,
// compute_store_play.go). Every compute product is a compute tier, a monthly subscription in Pro's group.
//
//	ComputeStoreCredit       the one place a store's compute purchase becomes a lot: the network checked to exist
//	                         under the payment network lock's read, then sidecar/controller's ComputeCreditLot as a
//	                         store purchase (kind subscription, a tier's month's grant; market
//	                         app_store or google_play; market_ref the App Store's transaction id or Play's order id,
//	                         never the original transaction id or the purchase token, which renewals share), so a
//	                         report and a notification of one purchase credit it once, whichever comes first. The
//	                         store took the money before its payer was known, so the purchase is credited whatever the
//	                         limits say, and one past its payer's or network's limits is flagged for review (§9.5).
//	                         A network that is gone credits nothing: Play refunds it through its orders API, and on the
//	                         App Store, where only Apple refunds, support answers it from the recorded event.
//	ComputeStoreReverse      a store's refund, revocation or voided purchase reverses its lot (ComputeReverseLot), what
//	                         it paid for staying charged, so the account may go negative (§9.12).
//	computeStoreTierGrant    a tier's month's grant at this renewal (sidecar/controller's ComputeTierGrant): the mail
//	                         enclave's month on the cheapest verified cpu-1 plus the tier's compute credits, the
//	                         enclave's part failing closed to none until the catalog prices cpu-1
//	computeStorePlanChange   §9.5's plan change taking effect at once (TIER-2): the new tier's grant less the old
//	                         tier's for the part of its period the store gives back, so stepping through the tiers in
//	                         one sitting grants about the largest tier's grant, not their sum.
//	computeStoreReported     the device a credited report came from, kept with the network's tier (§48.6), so another
//	                         device's sheet says where the plan is changed.
//	computeStoreGrantPro     each period of a tier grants Pro through Pro's cycle chain (ComputeTierGrantPro), so a
//	                         tier includes Pro as D-TIER-2 has it; computeStoreEndPro ends it with the period's lot.
//
// A store's products are sidecar's ComputeStoreProducts, the compute.* family of the three tiers, each of which grants
// Pro beside its month's grant; Pro's own products credit no compute.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What one store path reads the ledger and the network from. A field left nil takes the process's own: operator's
// global Env, the vault's ledger keys, the default settings, MG-C1 linked, and server's network table.
type ComputeStoreDeps struct {
	Env     func() operator.Env
	Secrets func() sidecarcontroller.ComputeLedgerSecrets
	// The ledger's settings, whose TierPlans are the tiers the stores sell (QD-702).
	Ledger *sidecarmodel.ComputeLedgerSettings
	// A tier's grant, and the catalog's price of the enclave in it: nil takes the defaults and the registered price,
	// which fails closed to the compute credits alone where none is registered.
	TierGrant        *sidecarcontroller.ComputeTierGrantSettings
	TierEnclavePrice sidecarcontroller.ComputeTierEnclavePrice
	// What a tier's Pro records: nil takes the defaults.
	TierPro *ComputeTierProSettings
	// Whether this binary links MG-C1, the ledger's tables: false credits and reverses nothing, answering an error so
	// the store or the app asks again.
	Active func() bool
	// Whether a network still exists, read under the payment network lock as Pro's credits read it.
	NetworkExists func(ctx context.Context, networkId server.Id) (bool, error)

	// The store products Ledger's TierPlans sell (sidecar/controller's ComputeTierProductSettings), made once with the
	// deps.
	products *sidecar.ComputeStoreProductSettings
}

// The deps with the process's own in every field left nil.
func computeStoreDepsOf(deps *ComputeStoreDeps) ComputeStoreDeps {
	filled := ComputeStoreDeps{}
	if deps != nil {
		filled = *deps
	}
	if filled.Env == nil {
		filled.Env = operator.GlobalEnv
	}
	if filled.Secrets == nil {
		secrets := NewComputeServerSecrets(nil)
		filled.Secrets = func() sidecarcontroller.ComputeLedgerSecrets { return secrets }
	}
	if filled.Ledger == nil {
		filled.Ledger = sidecarmodel.DefaultComputeLedgerSettings()
	}
	filled.products = sidecarcontroller.ComputeTierProductSettings(filled.Ledger)
	if filled.TierGrant == nil {
		filled.TierGrant = sidecarcontroller.DefaultComputeTierGrantSettings()
	}
	if filled.TierPro == nil {
		filled.TierPro = DefaultComputeTierProSettings()
	}
	if filled.Active == nil {
		filled.Active = server.SidecarMgC1Linked
	}
	if filled.NetworkExists == nil {
		filled.NetworkExists = computeStoreNetworkExists
	}
	return filled
}

// Whether networkId's row stands, read under the payment network lock in a transaction of its own.
func computeStoreNetworkExists(ctx context.Context, networkId server.Id) (exists bool, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			err := model.LockPaymentNetworkInTx(tx, ctx, networkId)
			if errors.Is(err, model.ErrPaymentNetworkNotFound) {
				exists = false
				return
			}
			server.Raise(err)
			exists = true
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// The ledger is not in this binary: compute purchases wait for one that links MG-C1.
var errComputeStoreInactive = errors.New("compute store: this binary links no MG-C1, so a compute purchase waits for one that does")

// One store purchase to credit (§9.5).
type ComputeStorePurchase struct {
	// app_store or google_play.
	Market    sidecarmodel.ComputeMarket
	NetworkId server.Id
	// The App Store's transaction id or Play's order id: new at every purchase and renewal.
	MarketRef string
	Product   *sidecar.ComputeStoreProduct
	// What it credits: the tier's month's grant, less an immediate plan change's give-back (computeStorePlanChange).
	AmountNanoUsd int64
	// The App Store account's keyed hash (appTransactionId); nil for a Play purchase, which counts to its network alone.
	PayerHash []byte
	// The period it paid for, which the credit makes the network's tier; nil where the caller reports the plan itself.
	Period *sidecarcontroller.ComputeTierChange
}

// What a store credit did.
type ComputeStoreCreditAnswer struct {
	// The lot of the purchase's reference: credited now, or by the report or notification that came first.
	Lot *sidecarmodel.ComputeLot
	// This call credited it.
	Credited bool
	// Past a limit: credited and flagged for review.
	Flagged bool
	// The network is gone, or its account closed: nothing credited.
	Gone bool
	// The store gave its money back: nothing credited, or what was is reversed.
	Refunded bool
	// A plan change whose give-back covers the new plan: nothing to credit, and nothing owed.
	Nothing bool
}

// Credits purchase (see the file header).
func ComputeStoreCredit(env operator.Env, ctx context.Context, deps *ComputeStoreDeps, purchase *ComputeStorePurchase) (*ComputeStoreCreditAnswer, error) {
	filled := computeStoreDepsOf(deps)
	if purchase.Market != sidecarmodel.ComputeMarketAppStore && purchase.Market != sidecarmodel.ComputeMarketGooglePlay {
		return nil, fmt.Errorf("%w: a store purchase is the App Store's or Play's", sidecarcontroller.ErrComputeLedgerArgs)
	}
	if purchase.Product == nil || purchase.MarketRef == "" {
		return nil, fmt.Errorf("%w: a store purchase names its product and its reference", sidecarcontroller.ErrComputeLedgerArgs)
	}
	if !filled.Active() {
		return nil, errComputeStoreInactive
	}
	exists, err := filled.NetworkExists(ctx, purchase.NetworkId)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &ComputeStoreCreditAnswer{Gone: true}, nil
	}
	if purchase.AmountNanoUsd <= 0 {
		return &ComputeStoreCreditAnswer{Nothing: true}, nil
	}
	if !purchase.Product.Monthly {
		return nil, fmt.Errorf("%w: every compute product is a tier, a monthly subscription", sidecarcontroller.ErrComputeLedgerArgs)
	}
	request := &sidecarcontroller.ComputeCreditRequest{
		NetworkId:     purchase.NetworkId,
		Kind:          sidecarmodel.ComputeLotKindSubscription,
		Market:        purchase.Market,
		MarketRef:     purchase.MarketRef,
		AmountNanoUsd: purchase.AmountNanoUsd,
		PayerHash:     purchase.PayerHash,
		Store:         true,
	}
	var answer *sidecarcontroller.ComputeCreditAnswer
	if purchase.Period == nil {
		answer, err = sidecarcontroller.ComputeCreditLot(env, ctx, filled.Ledger, request)
	} else {
		answer, err = sidecarcontroller.ComputeCreditTierPeriod(env, ctx, filled.Ledger, request, purchase.Period)
	}
	if errors.Is(err, sidecarcontroller.ErrComputeAccountClosed) {
		return &ComputeStoreCreditAnswer{Gone: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return &ComputeStoreCreditAnswer{Lot: answer.Lot, Credited: answer.Credited, Flagged: answer.Flagged}, nil
}

// Whether networkId was credited for the store purchase of marketRef, now or before: what lets the app of another
// network finish with the store (VerifyStorePurchaseResult.Held).
func ComputeStoreHeld(env operator.Env, ctx context.Context, deps *ComputeStoreDeps, market sidecarmodel.ComputeMarket, marketRef string, networkId server.Id) (held bool, returnErr error) {
	filled := computeStoreDepsOf(deps)
	if !filled.Active() {
		return false, errComputeStoreInactive
	}
	db, err := env.Db()
	if err != nil {
		return false, err
	}
	returnErr = db.Tx(ctx, func(tx operator.DbTx) error {
		lot, err := sidecarmodel.ComputeLotByMarketRefInTx(env, ctx, tx, market, marketRef, false)
		held = err == nil && lot != nil && lot.NetworkId == networkId
		return err
	})
	return
}

// Reverses the lot of a store's refunded, revoked or voided purchase (§9.12): nil where none was credited for it.
func ComputeStoreReverse(env operator.Env, ctx context.Context, deps *ComputeStoreDeps, market sidecarmodel.ComputeMarket, marketRef string) (*sidecarcontroller.ComputeReverseAnswer, error) {
	filled := computeStoreDepsOf(deps)
	if !filled.Active() {
		return nil, errComputeStoreInactive
	}
	return sidecarcontroller.ComputeReverseLot(env, ctx, filled.Ledger, &sidecarcontroller.ComputeReverseRequest{Market: market, MarketRef: marketRef})
}

// A tier's month's grant at this renewal (see the file header).
func computeStoreTierGrant(env operator.Env, ctx context.Context, deps *ComputeStoreDeps, product *sidecar.ComputeStoreProduct) (int64, error) {
	grant, err := sidecarcontroller.ComputeTierGrant(env, ctx, deps.Ledger, deps.TierGrant, deps.TierEnclavePrice, product)
	if err != nil {
		return 0, err
	}
	if !grant.EnclavePriced {
		glog.Infof("[compute]%s's grant is its compute credits alone: no verified seller's cpu-1 is in the catalog\n", product.Tier.Name())
	}
	return grant.GrantNanoUsd, nil
}

// What an immediate plan change credits (§9.5, TIER-2): the new tier's grant less the old tier's for the part of its
// period, oldStart to oldEnd, that the change at changeTime gives back; nothing below zero. A change outside the old
// period gives nothing back, and the new tier is credited whole.
func computeStorePlanChange(newGrantNanoUsd int64, oldGrantNanoUsd int64, oldStart time.Time, oldEnd time.Time, changeTime time.Time) int64 {
	return sidecarcontroller.ComputeTierPlanChange(newGrantNanoUsd, oldGrantNanoUsd, int64(oldEnd.Sub(oldStart)), int64(oldEnd.Sub(changeTime)))
}

// Grants Pro for a store's tier period (ComputeTierGrantPro), the store's grace past its end.
func computeStoreGrantPro(ctx context.Context, deps *ComputeStoreDeps, period *ComputeTierProPeriod) error {
	period.Grace = deps.TierPro.StoreGrace
	_, err := ComputeTierGrantPro(ctx, deps.TierPro, period)
	return err
}

// Ends the Pro of a store's refunded, revoked or voided tier period by its transaction id (ComputeTierEndPro).
func computeStoreEndPro(ctx context.Context, transactionId string) error {
	_, err := ComputeTierEndPro(ctx, transactionId)
	return err
}

// Records, once per store object, a compute purchase no live network can be credited for, for support: the App
// Store's, which only Apple refunds, or a Play purchase its refund failed for. Never fails the caller.
func computeStoreRecordUnowned(ctx context.Context, market model.SubscriptionMarket, evidence string, reason string, networkId *server.Id) {
	added, err := model.AddPaymentReconciliationEventOnce(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     string(market),
		NetworkId: networkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  evidence,
		Details:   map[string]any{"reason": reason, "leg": "compute"},
	})
	if err != nil {
		glog.Errorf("[compute]store purchase %s: could not record the unowned payment: %s\n", evidence, err)
		return
	}
	if added {
		glog.Errorf("[compute]store purchase %s is paid and no live network can be credited (%s); recorded for support\n", evidence, reason)
	}
}

// Keeps the sidecar of the app a store report came from with the tier marketRef stands for (§48.6), the first report's:
// the client is the one the report's own credential names, never one its body claims, so a report with the network's
// credential, and an app that runs no sidecar, name none. It is a name for a person to read, so an error is logged and
// the report's answer, on which the app finishes the purchase, stays.
func computeStoreReported(clientSession *session.ClientSession, deps *ComputeStoreDeps, result *VerifyStorePurchaseResult, market sidecarmodel.ComputeMarket, marketRef string) {
	if clientSession.ByJwt.ClientId == nil || (result.Status != VerifyPurchaseStatusCredited && result.Status != VerifyPurchaseStatusAlreadyCredited) {
		return
	}
	var reportErr error
	server.HandleError(func() {
		networkId := clientSession.ByJwt.NetworkId
		if sidecarId := model.GetAppSidecarId(clientSession.Ctx, networkId, *clientSession.ByJwt.ClientId); sidecarId != nil {
			_, reportErr = sidecarmodel.ComputeTierReport(deps.Env(), clientSession.Ctx, networkId, market, marketRef, *sidecarId)
		}
	}, func(err error) {
		reportErr = err
	})
	if reportErr != nil {
		glog.Infof("[compute]the device of a store report was not kept: %s\n", reportErr)
	}
}

// Pro through a compute tier (DESIGN-COMPUTE §48.6; D-TIER-2, D-TIER-18; R-TIER-3; server/PRO-GRANT-CYCLE.md;
// entry 23 of DESIGN-SECOND-PASS.md until its fold): every compute tier includes Pro, so each paid period of Compute
// Mini, Compute Pro or Compute Ultra, whichever of the App Store, Google Play and Stripe sold it, grants Pro for the
// period as a Pro purchase does, through Pro's one cycle chain:
//
//	ComputeTierGrantPro  in one ReadCommitted transaction under the payment network lock: a supporter
//	                     subscription_renewal row, its market compute_tier (model.SubscriptionMarketComputeTier), its
//	                     paid_end_time the billing period's end and its end_time that plus the market's grace; the
//	                     period's Pro marker, a zero-byte Pro balance with the same window, as every Pro credit path
//	                     writes it (SupporterPeriodTransferBalance); and model.GrantProCycleInTx, so the cycle the
//	                     period starts gets Pro's full grant at once, and the chain's later cycles come from the
//	                     hourly sweep. Once by the period's transaction id (the App Store's transaction id, Play's order
//	                     id, Stripe's invoice id): a report and a notification of one period, or a replayed webhook,
//	                     grant Pro once. The Pro cache is refreshed after the commit.
//	ComputeTierExtendPro a tier's period made longer by its next bill moved past the paid days of another plan
//	                     (compute_plan_stores.go): one more row from the period's paid end to the bill's new time, its
//	                     transaction id the period's with that time after it, at no revenue, since nothing was charged
//	                     for it. Once however often asked.
//	ComputeTierEndPro    a refund, revocation or voided order of a tier's period ends that period's Pro, and what it
//	                     was made longer by, as Pro's own end paths do
//	                     (model.EndReconciledEntitlementForTransactions): a network still paying for Pro another way
//	                     keeps it.
//
// Overlapping periods keep the chain's boundaries, and a second market never splits a cycle (PRO-GRANT-CYCLE.md), so
// a Pro subscription in another store keeps renewing there beside the tier, and a gamma or crypto Pro term runs to its
// end: nothing is refunded (§48.6). A tier's Pro in a Team network changes nothing there, whose plan already includes
// more: a period of a network on the Team tier, or with a live Team subscription, writes no Pro (a reading: §48.6 says
// "changes nothing", so nothing is written, and a later period of the tier grants Pro once the Team plan has ended).
// Pro itself grants no credits: no Pro product is of compute's family.
//
// The period records a net revenue for its Pro part, which the cycle grant carries pro-rated into the subsidy pool's
// input and which makes the grant paid, so it funds a network's traffic before the daily free grant as a Pro
// subscriber's does: the settings' Pro share, Pro's monthly price (a reading: §48.6 names no figure; the rest of the
// tier's price is the compute ledger's).

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// What a tier's Pro records (QD-702).
type ComputeTierProSettings struct {
	// The net revenue each tier period records for its Pro part: $5, Pro's monthly price (§48.4). A reading, since
	// §48.6 names none.
	ProShareNetRevenue model.NanoCents
	// The grace past a store's period end, a day, as Pro's App Store and Play credits carry it
	// (SubscriptionGracePeriod).
	StoreGrace time.Duration
	// The grace past a Stripe invoice's period end, a day: a tier renews by itself, and a failed renewal is Stripe's
	// billing retry, during which the tier's Pro runs on its grace alone.
	StripeGrace time.Duration
}

// The defaults, the only place one is set.
func DefaultComputeTierProSettings() *ComputeTierProSettings {
	return &ComputeTierProSettings{
		ProShareNetRevenue: model.UsdToNanoCents(5.00),
		StoreGrace:         24 * time.Hour,
		StripeGrace:        24 * time.Hour,
	}
}

// One paid period of a tier, which grants Pro for its length.
type ComputeTierProPeriod struct {
	NetworkId server.Id
	Tier      sidecar.ComputeTier
	// The period's start and the end its payment covers, without grace: the App Store's purchase and expiry dates,
	// Play's line item's start and expiry, Stripe's invoice's billing period.
	StartTime   time.Time
	PaidEndTime time.Time
	// The market's grace past PaidEndTime (the settings' StoreGrace or StripeGrace).
	Grace time.Duration
	// The period's own id, new at every renewal: the App Store's transaction id, Play's order id, Stripe's invoice id.
	TransactionId string
	// The subscription's id, kept across its renewals: the App Store's original transaction id, Play's purchase token,
	// Stripe's subscription id.
	PurchaseToken string
}

// A period ComputeTierGrantPro cannot take.
var errComputeTierProArgs = errors.New("compute tier pro: a period names its network, a tier sold, its transaction and a positive length")

// Grants Pro for period (see the file header); granted is true where this call wrote the period, false for one
// written before, a Team network's, or a network that is gone (model.ErrPaymentNetworkNotFound).
func ComputeTierGrantPro(ctx context.Context, settings *ComputeTierProSettings, period *ComputeTierProPeriod) (granted bool, returnErr error) {
	if settings == nil {
		settings = DefaultComputeTierProSettings()
	}
	if period == nil || period.NetworkId == (server.Id{}) || period.Tier.String() == "" || period.TransactionId == "" ||
		!period.StartTime.Before(period.PaidEndTime) || period.Grace < 0 {
		return false, errComputeTierProArgs
	}
	startTime := period.StartTime.UTC()
	paidEndTime := period.PaidEndTime.UTC()
	endTime := paidEndTime.Add(period.Grace)
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			granted = false
			if err := model.LockPaymentNetworkInTx(tx, ctx, period.NetworkId); err != nil {
				returnErr = err
				return
			}
			// a Team's plan includes more than Pro: the tier's Pro changes nothing there (§48.6)
			if computeTierProTeamInTx(ctx, tx, period.NetworkId) {
				return
			}
			// once a period: its transaction id, under the network's lock
			var written bool
			server.Raise(tx.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1 FROM subscription_renewal
						WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4
					)
				`,
				period.NetworkId,
				model.SubscriptionTypeSupporter,
				model.SubscriptionMarketComputeTier,
				period.TransactionId,
			).Scan(&written))
			if written {
				return
			}
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          period.NetworkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            endTime,
				NetRevenue:         settings.ProShareNetRevenue,
				PurchaseToken:      period.PurchaseToken,
				SubscriptionMarket: model.SubscriptionMarketComputeTier,
				TransactionId:      period.TransactionId,
				PaidEndTime:        &paidEndTime,
			}))
			// a supporter period carries the Pro entitlement; its marker holds no data, the cycle grant does
			model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
				NetworkId:             period.NetworkId,
				StartTime:             startTime,
				EndTime:               endTime,
				StartBalanceByteCount: SupporterPeriodTransferBalance,
				SubsidyNetRevenue:     settings.ProShareNetRevenue,
				BalanceByteCount:      SupporterPeriodTransferBalance,
				Pro:                   true,
				PurchaseToken:         period.PurchaseToken,
			})
			model.GrantProCycleInTx(tx, ctx, period.NetworkId)
			granted = true
		}, server.TxReadCommitted)
	}, func(err error) {
		returnErr = err
	})
	if errors.Is(returnErr, model.ErrPaymentNetworkNotFound) {
		return false, nil
	}
	if returnErr != nil {
		return false, fmt.Errorf("compute tier pro: %w", returnErr)
	}
	if granted {
		// committed: the upgrade is visible at once, not after ProCacheTtl
		model.UpdateProNetwork(ctx, period.NetworkId)
		glog.Infof("[compute]%s's %s period to %s grants Pro\n", period.NetworkId, period.Tier.Name(), paidEndTime.Format(time.RFC3339))
	}
	return granted, nil
}

// What a period made longer adds to its transaction id, before the time in Unix seconds it lasts until.
const computeTierProMoved = "/moved/"

// Makes the Pro of the last paid period of purchaseToken's subscription last until end (see the file header): extended
// is true where this call wrote it, false where it lasts as long already, no period of the subscription wrote Pro (a
// Team network's), or the network is gone.
func ComputeTierExtendPro(ctx context.Context, settings *ComputeTierProSettings, networkId server.Id, tier sidecar.ComputeTier, purchaseToken string, end time.Time) (extended bool, returnErr error) {
	if settings == nil {
		settings = DefaultComputeTierProSettings()
	}
	if networkId == (server.Id{}) || tier.String() == "" || purchaseToken == "" || end.IsZero() {
		return false, errComputeTierProArgs
	}
	paidEndTime := end.UTC()
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			extended = false
			if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
				returnErr = err
				return
			}
			// a period that ended before its time was refunded: what it was made longer by would outlive it
			transactionId := ""
			var startTime time.Time
			result, err := tx.Query(
				ctx,
				`
					SELECT transaction_id, paid_end_time FROM subscription_renewal
					WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND purchase_token = $4 AND
						paid_end_time IS NOT NULL AND paid_end_time <= end_time
					ORDER BY paid_end_time DESC
					LIMIT 1
				`,
				networkId,
				model.SubscriptionTypeSupporter,
				model.SubscriptionMarketComputeTier,
				purchaseToken,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					server.Raise(result.Scan(&transactionId, &startTime))
				}
			})
			startTime = startTime.UTC()
			if transactionId == "" || !startTime.Before(paidEndTime) || computeTierProTeamInTx(ctx, tx, networkId) {
				return
			}
			transactionId, _, _ = strings.Cut(transactionId, computeTierProMoved)
			endTime := paidEndTime.Add(settings.StoreGrace)
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            endTime,
				PurchaseToken:      purchaseToken,
				SubscriptionMarket: model.SubscriptionMarketComputeTier,
				TransactionId:      fmt.Sprintf("%s%s%d", transactionId, computeTierProMoved, paidEndTime.Unix()),
				PaidEndTime:        &paidEndTime,
			}))
			model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
				NetworkId:             networkId,
				StartTime:             startTime,
				EndTime:               endTime,
				StartBalanceByteCount: SupporterPeriodTransferBalance,
				BalanceByteCount:      SupporterPeriodTransferBalance,
				Pro:                   true,
				PurchaseToken:         purchaseToken,
			})
			model.GrantProCycleInTx(tx, ctx, networkId)
			extended = true
		}, server.TxReadCommitted)
	}, func(err error) {
		returnErr = err
	})
	if errors.Is(returnErr, model.ErrPaymentNetworkNotFound) {
		return false, nil
	}
	if returnErr != nil {
		return false, fmt.Errorf("compute tier pro: %w", returnErr)
	}
	if extended {
		model.UpdateProNetwork(ctx, networkId)
		glog.Infof("[compute]%s's %s period lasts until %s, moved past another plan's\n", networkId, tier.Name(), paidEndTime.Format(time.RFC3339))
	}
	return extended, nil
}

// The transaction ids of transactionIds and of what their periods were made longer by.
func computeTierProTransactions(ctx context.Context, transactionIds []string) []string {
	all := slices.Clone(transactionIds)
	server.Db(ctx, func(conn server.PgConn) {
		for _, transactionId := range transactionIds {
			if transactionId == "" {
				continue
			}
			result, err := conn.Query(
				ctx,
				`SELECT transaction_id FROM subscription_renewal WHERE market = $1 AND starts_with(transaction_id, $2)`,
				model.SubscriptionMarketComputeTier,
				transactionId+computeTierProMoved,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					moved := ""
					server.Raise(result.Scan(&moved))
					all = append(all, moved)
				}
			})
		}
	})
	return all
}

// Whether networkId's plan is a Team's in tx: on the Team tier, or with a live Team subscription whose period's
// balance is not written yet. Only a binary that links MG6 has Teams.
func computeTierProTeamInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if !server.SidecarMg6Linked() {
		return false
	}
	return model.ReadNetworkTier(ctx, networkId, tx) == model.NetworkTierTeam || model.GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil
}

// Ends the Pro of a tier's refunded, revoked or voided periods by their transaction ids, and what they were made longer
// by (see the file header): the networks whose Pro it ended, their caches refreshed.
func ComputeTierEndPro(ctx context.Context, transactionIds ...string) (endedNetworkIds []server.Id, returnErr error) {
	server.HandleError(func() {
		endedNetworkIds = model.EndReconciledEntitlementForTransactions(
			ctx, model.SubscriptionMarketComputeTier, computeTierProTransactions(ctx, transactionIds), server.NowUtc(),
		)
	}, func(err error) {
		returnErr = fmt.Errorf("compute tier pro: the end of %v: %w", transactionIds, err)
	})
	return
}

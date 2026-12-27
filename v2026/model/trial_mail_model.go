package model

// The free trials the trial emails read (controller/trial_mail_controller.go):
// the trial-ending reminder before the first charge, and the end confirmations
// after it (Pro started, the trial ended, owner 2026-11-30 decision 1).
//
// The trials come from the subscription rows each store's credit path writes,
// classified as the subscription dashboards classify them
// (subscriptionMetricsRevenueRowsSql): every trial the store billed, whatever
// the app reported. The App Store and Play reminders used to come from the
// app's purchase.completed{trial} event (ListOpenStoreTrialsStarted), which the
// App Store build 2026.8.17 never sends: 1 of 110 App Store trials could get
// the reminder the paywall promises (app onboarding review, 2026-11-30).
//
// The classification is pure (ClassifyTrialWindows) so every rule has a unit
// test; ListTrialRenewalRows only reads the rows.

import (
	"context"
	"sort"
	"time"

	"github.com/urnetwork/server/v2026"
)

// TrialRenewalRow is one supporter window as the trial classifier reads it.
type TrialRenewalRow struct {
	NetworkId     server.Id
	Market        string
	TransactionId string
	PurchaseToken string
	StartTime     time.Time
	EndTime       time.Time
	PaidEndTime   *time.Time
	NetRevenue    int64
	// the App Store ledger's price for the transaction (milliunits of
	// Currency), nil when the ledger has none
	PriceMilliunits *int64
	Currency        string
	// the tier the row was sold at; a store row's is its store country's,
	// which the row keeps in place of the country (owner, 2026-12-10: "Rule
	// outcomes only")
	PriceTier string
	// a Stripe $0 invoice the payment reconcile credited before the card check
	// (SubscriptionMetricsStripeTrialCardGate): a payment sheet abandoned
	// before a card was attached, never a trial
	ReconcileCredited bool
}

// TrialWindow is one free trial: its store, the free period, and the first
// paid window that followed it in the same store, if any yet.
type TrialWindow struct {
	NetworkId server.Id
	// OnboardingStoreApple, OnboardingStorePlay or OnboardingStoreStripe
	Store string
	// the trial's row: its transaction id (App Store, Stripe) or its purchase
	// token (Play)
	Reference string
	StartTime time.Time
	// when the free period ends: the first charge is due then
	EndTime   time.Time
	PriceTier string
	// the first paid window after the trial's start, nil while none
	Paid *TrialPaidWindow
}

// TrialPaidWindow is the paid window that converted a trial.
type TrialPaidWindow struct {
	// when the payment was taken: the paid window's start; on Play the
	// purchase's previous expiry, where its charged period starts
	PaidAt        time.Time
	TransactionId string
	// the App Store ledger's price, nil when unknown
	PriceMilliunits *int64
	Currency        string
}

// The trial rules, as subscriptionMetricsRevenueRowsSql has them.
const (
	// a trial is shorter than any paid period
	trialMaxLength = 27 * 24 * time.Hour
	// Play: the trial and the days Play adds end 2 to 27 days after the start
	playTrialMinLength = 2 * 24 * time.Hour
	// Play: a charged window's expiry is at least 20 days past the previous
	playChargedMinStep = 20 * 24 * time.Hour
	// an App Store row older than the ledger's price is paid above $0.01
	appleLegacyPaidMinNanoCents = 10_000_000
)

// stripeTrialEnd is when a Stripe window's paid period ends, as the
// dashboards read it; false for a row without one (no row of the last months).
func stripeTrialEnd(row *TrialRenewalRow) (time.Time, bool) {
	if row.PaidEndTime == nil {
		return time.Time{}, false
	}
	end := *row.PaidEndTime
	if row.EndTime.Before(end) {
		end = row.EndTime
	}
	return end, true
}

// storeExpiry is when an App Store or Play window's period ends: its end less
// the day of slack the store windows carry.
func storeExpiry(row *TrialRenewalRow) time.Time {
	return row.EndTime.Add(-legacyRenewalStoreGrace)
}

func appleTrialRow(row *TrialRenewalRow) bool {
	return row.PriceMilliunits != nil && *row.PriceMilliunits == 0 &&
		0 < row.NetRevenue &&
		storeExpiry(row).Before(row.StartTime.Add(trialMaxLength))
}

func applePaidRow(row *TrialRenewalRow) bool {
	if row.NetRevenue <= 0 {
		return false
	}
	if row.PriceMilliunits != nil {
		return 0 < *row.PriceMilliunits
	}
	return appleLegacyPaidMinNanoCents < row.NetRevenue
}

// ClassifyTrialWindows finds the free trials in the rows and the paid window
// that followed each: Stripe's $0 invoices shorter than any paid period
// (never one the reconcile credited before the card check), the App Store's
// free transactions that short, and Play's purchases whose windows end 2 to 27
// days after the purchase's start (its trial and the days Play adds, one trial
// per purchase). A trial's conversion is the first paid window in its store
// from its start on: a Stripe invoice that took money, an App Store
// transaction with a price, Play's charged window of the same purchase. The
// rows are one or more networks' windows in any order. Oldest trial first.
func ClassifyTrialWindows(rows []*TrialRenewalRow) []*TrialWindow {
	type networkMarket struct {
		networkId server.Id
		market    string
	}
	byNetworkMarket := map[networkMarket][]*TrialRenewalRow{}
	for _, row := range rows {
		if row == nil {
			continue
		}
		key := networkMarket{row.NetworkId, row.Market}
		byNetworkMarket[key] = append(byNetworkMarket[key], row)
	}
	trials := []*TrialWindow{}
	for key, marketRows := range byNetworkMarket {
		sort.SliceStable(marketRows, func(i, j int) bool {
			if !marketRows[i].StartTime.Equal(marketRows[j].StartTime) {
				return marketRows[i].StartTime.Before(marketRows[j].StartTime)
			}
			return marketRows[i].EndTime.Before(marketRows[j].EndTime)
		})
		switch key.market {
		case SubscriptionMarketStripe:
			trials = append(trials, classifyStripeTrials(marketRows)...)
		case SubscriptionMarketApple:
			trials = append(trials, classifyAppleTrials(marketRows)...)
		case SubscriptionMarketGoogle:
			trials = append(trials, classifyPlayTrials(marketRows)...)
		}
	}
	sort.SliceStable(trials, func(i, j int) bool {
		if !trials[i].StartTime.Equal(trials[j].StartTime) {
			return trials[i].StartTime.Before(trials[j].StartTime)
		}
		if trials[i].NetworkId != trials[j].NetworkId {
			return trials[i].NetworkId.String() < trials[j].NetworkId.String()
		}
		return trials[i].Store < trials[j].Store
	})
	return trials
}

// rows: one network's Stripe windows, by start
func classifyStripeTrials(rows []*TrialRenewalRow) []*TrialWindow {
	trials := []*TrialWindow{}
	for _, row := range rows {
		if row.NetRevenue != 0 || row.ReconcileCredited {
			continue
		}
		end, ok := stripeTrialEnd(row)
		if !ok || !end.Before(row.StartTime.Add(trialMaxLength)) {
			continue
		}
		trial := &TrialWindow{
			NetworkId: row.NetworkId,
			Store:     OnboardingStoreStripe,
			Reference: row.TransactionId,
			StartTime: row.StartTime,
			EndTime:   end,
			PriceTier: row.PriceTier,
		}
		for _, paid := range rows {
			if 0 < paid.NetRevenue && !paid.StartTime.Before(row.StartTime) {
				trial.Paid = &TrialPaidWindow{PaidAt: paid.StartTime, TransactionId: paid.TransactionId}
				break
			}
		}
		trials = append(trials, trial)
	}
	return trials
}

// rows: one network's App Store windows, by start
func classifyAppleTrials(rows []*TrialRenewalRow) []*TrialWindow {
	trials := []*TrialWindow{}
	for _, row := range rows {
		if !appleTrialRow(row) {
			continue
		}
		trial := &TrialWindow{
			NetworkId: row.NetworkId,
			Store:     OnboardingStoreApple,
			Reference: row.TransactionId,
			StartTime: row.StartTime,
			EndTime:   storeExpiry(row),
			PriceTier: row.PriceTier,
		}
		for _, paid := range rows {
			if applePaidRow(paid) && !paid.StartTime.Before(row.StartTime) {
				trial.Paid = &TrialPaidWindow{
					PaidAt:          paid.StartTime,
					TransactionId:   paid.TransactionId,
					PriceMilliunits: paid.PriceMilliunits,
					Currency:        paid.Currency,
				}
				break
			}
		}
		trials = append(trials, trial)
	}
	return trials
}

// rows: one network's Play windows, by start. A purchase's windows share its
// start; each credit moves its expiry.
func classifyPlayTrials(rows []*TrialRenewalRow) []*TrialWindow {
	byPurchase := map[string][]*TrialRenewalRow{}
	purchases := []string{}
	for _, row := range rows {
		if row.NetRevenue <= 0 {
			continue
		}
		if _, ok := byPurchase[row.PurchaseToken]; !ok {
			purchases = append(purchases, row.PurchaseToken)
		}
		byPurchase[row.PurchaseToken] = append(byPurchase[row.PurchaseToken], row)
	}
	trials := []*TrialWindow{}
	for _, token := range purchases {
		credits := byPurchase[token]
		sort.SliceStable(credits, func(i, j int) bool {
			return credits[i].EndTime.Before(credits[j].EndTime)
		})
		var trial *TrialWindow
		var previousExpiry *time.Time
		for _, credit := range credits {
			expiry := storeExpiry(credit)
			isTrial := !expiry.Before(credit.StartTime.Add(playTrialMinLength)) && expiry.Before(credit.StartTime.Add(trialMaxLength))
			isCharged := !expiry.Before(credit.StartTime.Add(trialMaxLength)) &&
				(previousExpiry == nil || !expiry.Before(previousExpiry.Add(playChargedMinStep)))
			switch {
			case isTrial:
				if trial == nil {
					trial = &TrialWindow{
						NetworkId: credit.NetworkId,
						Store:     OnboardingStorePlay,
						Reference: token,
						StartTime: credit.StartTime,
						EndTime:   expiry,
						PriceTier: credit.PriceTier,
					}
				} else {
					if credit.StartTime.Before(trial.StartTime) {
						trial.StartTime = credit.StartTime
					}
					if trial.EndTime.Before(expiry) {
						trial.EndTime = expiry
					}
				}
			case isCharged && trial != nil && trial.Paid == nil:
				paidAt := credit.StartTime
				if previousExpiry != nil {
					paidAt = *previousExpiry
				}
				trial.Paid = &TrialPaidWindow{PaidAt: paidAt, TransactionId: credit.TransactionId}
			}
			e := expiry
			previousExpiry = &e
		}
		if trial != nil {
			trials = append(trials, trial)
		}
	}
	return trials
}

// ListTrialRenewalRows reads the supporter windows on `markets` that started
// in [startFrom, startTo), with each App Store transaction's ledger price and
// whether the reconcile credited a Stripe $0 invoice before the card check.
// Oldest first, at most `limit`.
func ListTrialRenewalRows(ctx context.Context, markets []string, startFrom time.Time, startTo time.Time, limit int) (rows []*TrialRenewalRow) {
	return queryTrialRenewalRows(
		ctx,
		`
				WHERE
					renewal.subscription_type = 'supporter' AND
					renewal.market = ANY($2::text[]) AND
					$3 <= renewal.end_time AND
					$3 <= renewal.start_time AND renewal.start_time < $4
				ORDER BY renewal.start_time, renewal.network_id
				LIMIT $5
		`,
		markets,
		startFrom,
		startTo,
		limit,
	)
}

// queryTrialRenewalRows reads the renewals that where selects, as the trial
// classifier reads them. where's parameters are args, from $2 on.
func queryTrialRenewalRows(ctx context.Context, where string, args ...any) (rows []*TrialRenewalRow) {
	gate := subscriptionMetricsParseStripeTrialCardGate(SubscriptionMetricsStripeTrialCardGate)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				WITH reconcile_credited AS MATERIALIZED (
					SELECT DISTINCT event.evidence AS invoice_id
					FROM payment_reconciliation_event event
					WHERE
						event.store = 'stripe' AND
						event.action = 'credited' AND
						NOT event.dry_run AND
						event.evidence IS NOT NULL AND
						($1::timestamp IS NULL OR event.event_time < $1::timestamp)
				)
				SELECT
					renewal.network_id,
					renewal.market,
					COALESCE(renewal.transaction_id, ''),
					COALESCE(renewal.purchase_token, ''),
					renewal.start_time,
					renewal.end_time,
					renewal.paid_end_time,
					renewal.net_revenue_nano_cents,
					ledger.price_milliunits,
					COALESCE(ledger.currency, ''),
					COALESCE(renewal.price_tier, ''),
					(
						renewal.market = 'stripe' AND
						renewal.net_revenue_nano_cents = 0 AND
						EXISTS (SELECT 1 FROM reconcile_credited credited WHERE credited.invoice_id = renewal.transaction_id)
					)
				FROM subscription_renewal renewal
				LEFT JOIN apple_subscription_transaction ledger ON
					renewal.market = 'apple' AND
					ledger.transaction_id = renewal.transaction_id
			`+where,
			append([]any{gate}, args...)...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &TrialRenewalRow{}
				server.Raise(result.Scan(
					&row.NetworkId,
					&row.Market,
					&row.TransactionId,
					&row.PurchaseToken,
					&row.StartTime,
					&row.EndTime,
					&row.PaidEndTime,
					&row.NetRevenue,
					&row.PriceMilliunits,
					&row.Currency,
					&row.PriceTier,
					&row.ReconcileCredited,
				))
				rows = append(rows, row)
			}
		})
	})
	return
}

// NetworksWithAccountMessageSince are the networks among `networkIds` that
// have a message of the template added at or after `since`. The outbox keeps a
// finished message for its retention (a week), so an older one is not found.
func NetworksWithAccountMessageSince(ctx context.Context, templateName string, networkIds []server.Id, since time.Time) map[server.Id]bool {
	found := map[server.Id]bool{}
	if len(networkIds) == 0 {
		return found
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT network_id
				FROM account_message_outbox
				WHERE
					template_name = $1 AND
					network_id = ANY($2::uuid[]) AND
					$3 <= create_time
			`,
			templateName,
			networkIds,
			since,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				found[networkId] = true
			}
		})
	})
	return found
}

// NetworksWithOpenStripePaymentFailure are the networks among `networkIds`
// with a failed Stripe invoice that is not resolved: Stripe is still retrying
// it, and the dunning notices own the network's mail about it.
func NetworksWithOpenStripePaymentFailure(ctx context.Context, networkIds []server.Id) map[server.Id]bool {
	found := map[server.Id]bool{}
	if len(networkIds) == 0 {
		return found
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT network_id
				FROM stripe_invoice_payment_failure
				WHERE network_id = ANY($1::uuid[]) AND resolve_time IS NULL
			`,
			networkIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				found[networkId] = true
			}
		})
	})
	return found
}

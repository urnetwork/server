package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

func TestSubscriptionMetricsCollectorPublishesCompleteBoundedSnapshot(t *testing.T) {
	refreshedAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	heartbeat := refreshedAt.Add(-30 * time.Minute)
	snapshot := &model.SubscriptionMetricsSnapshot{
		ActiveAccounts: map[string]int64{
			model.SubscriptionMarketApple:              4,
			model.SubscriptionMetricsStoreDeduplicated: 9,
		},
		InGraceAccounts: map[string]int64{
			model.SubscriptionMarketStripe:             3,
			model.SubscriptionMetricsStoreDeduplicated: 2,
		},
		PaymentFailuresOpen: map[string]int64{
			model.SubscriptionMarketStripe: 6,
		},
		PaymentFailuresResolved: map[model.SubscriptionMetricsStoreReasonWindow]int64{
			{Store: model.SubscriptionMarketStripe, Reason: model.StripeInvoicePaymentFailureResolveSubscriptionEnded, Window: model.SubscriptionMetricsWindow7Days}: 4,
		},
		NewPaidAccounts: map[model.SubscriptionMetricsStoreWindow]int64{
			{Store: model.SubscriptionMarketApple, Window: model.SubscriptionMetricsWindow7Days}:              2,
			{Store: model.SubscriptionMetricsStoreDeduplicated, Window: model.SubscriptionMetricsWindow7Days}: 3,
		},
		EngagedAccounts: map[model.SubscriptionMetricsStoreWindow]int64{
			{Store: model.SubscriptionMarketApple, Window: model.SubscriptionMetricsWindow7Days}: 2,
		},
		ChurnedAccounts: map[model.SubscriptionMetricsStoreWindow]int64{
			{Store: model.SubscriptionMarketGoogle, Window: model.SubscriptionMetricsWindow24Hours}: 1,
		},
		ReconciliationEvents: map[model.SubscriptionMetricsStoreActionWindow]int64{
			{Store: model.SubscriptionMarketStripe, Action: model.PaymentReconcileActionCredited, Window: model.SubscriptionMetricsWindow7Days}:              2,
			{Store: model.SubscriptionMarketStripe, Action: model.PaymentReconcileActionCreditUnfulfillable, Window: model.SubscriptionMetricsWindow24Hours}: 1,
			{Store: model.SubscriptionMarketGoogle, Action: model.PaymentReconcileActionError, Window: model.SubscriptionMetricsWindow24Hours}:               40,
			{Store: model.SubscriptionMarketX402, Action: model.PaymentReconcileActionError, Window: model.SubscriptionMetricsWindow7Days}:                   2,
		},
		ReconciliationErrorRuns: map[model.SubscriptionMetricsStoreWindow]int64{
			{Store: model.SubscriptionMarketGoogle, Window: model.SubscriptionMetricsWindow24Hours}: 3,
			{Store: model.SubscriptionMarketX402, Window: model.SubscriptionMetricsWindow7Days}:     1,
		},
		ReconciliationHeartbeat: &heartbeat,
		ReconciliationWatermarks: map[string]time.Time{
			model.SubscriptionMarketApple:  heartbeat.Add(-time.Minute),
			model.SubscriptionMarketGoogle: heartbeat.Add(-2 * time.Minute),
			model.SubscriptionMarketStripe: heartbeat.Add(-3 * time.Minute),
			model.SubscriptionMarketSolana: heartbeat.Add(-4 * time.Minute),
		},
		DataPackFulfillments: map[model.SubscriptionMetricsDataPackWindow]int64{
			{Source: model.SubscriptionMetricsDataPackDeduplicated, Window: model.SubscriptionMetricsWindow7Days}: 5,
		},
		DataPackBytes: map[model.SubscriptionMetricsDataPackWindow]int64{
			{Source: model.SubscriptionMetricsDataPackDeduplicated, Window: model.SubscriptionMetricsWindow7Days}: 11 * model.Tib,
		},
	}

	collector := newSubscriptionMetricsCollector()
	collector.set(snapshot, refreshedAt)
	metricFamilies := gatherSubscriptionMetricFamilies(t, collector)

	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_active_accounts", map[string]string{"store": model.SubscriptionMarketApple}); got != 4 {
		t.Fatalf("active apple = %v, want 4", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_active_accounts", map[string]string{"store": model.SubscriptionMarketSolana}); got != 0 {
		t.Fatalf("missing active store = %v, want a known zero", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_new_paid_accounts", map[string]string{"store": model.SubscriptionMetricsStoreDeduplicated, "window": model.SubscriptionMetricsWindow7Days}); got != 3 {
		t.Fatalf("new paid 7d = %v, want 3", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_new_paid_accounts", map[string]string{"store": model.SubscriptionMarketApple, "window": model.SubscriptionMetricsWindow7Days}); got != 2 {
		t.Fatalf("new paid apple 7d = %v, want 2", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_engaged_accounts", map[string]string{"store": model.SubscriptionMarketApple, "window": model.SubscriptionMetricsWindow7Days}); got != 2 {
		t.Fatalf("engaged apple 7d = %v, want 2", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_churned_accounts", map[string]string{"store": model.SubscriptionMarketGoogle, "window": model.SubscriptionMetricsWindow24Hours}); got != 1 {
		t.Fatalf("churned google 24h = %v, want 1", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketStripe, "action": model.PaymentReconcileActionCredited, "window": model.SubscriptionMetricsWindow7Days}); got != 2 {
		t.Fatalf("stripe credited 7d = %v, want 2", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_data_pack_fulfillments", map[string]string{"source": model.SubscriptionMetricsDataPackDeduplicated, "window": model.SubscriptionMetricsWindow7Days}); got != 5 {
		t.Fatalf("data-pack fulfillments 7d = %v, want 5", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_data_pack_bytes", map[string]string{"source": model.SubscriptionMetricsDataPackDeduplicated, "window": model.SubscriptionMetricsWindow7Days}); got != float64(11*model.Tib) {
		t.Fatalf("data-pack bytes 7d = %v, want %d", got, 11*model.Tib)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_snapshot_timestamp_seconds", nil); got != float64(refreshedAt.Unix()) {
		t.Fatalf("snapshot timestamp = %v, want %d", got, refreshedAt.Unix())
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_in_grace_accounts", map[string]string{"store": model.SubscriptionMarketStripe}); got != 3 {
		t.Fatalf("past due stripe = %v, want 3", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_in_grace_accounts", map[string]string{"store": model.SubscriptionMetricsStoreDeduplicated}); got != 2 {
		t.Fatalf("past due deduplicated = %v, want 2", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_in_grace_accounts", map[string]string{"store": model.SubscriptionMarketApple}); got != 0 {
		t.Fatalf("past due apple = %v, want a known zero", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_payment_failures_open", map[string]string{"store": model.SubscriptionMarketStripe}); got != 6 {
		t.Fatalf("open payment failures = %v, want 6", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_payment_failures_resolved", map[string]string{"store": model.SubscriptionMarketStripe, "reason": model.StripeInvoicePaymentFailureResolveSubscriptionEnded, "window": model.SubscriptionMetricsWindow7Days}); got != 4 {
		t.Fatalf("payment failures resolved by subscription end 7d = %v, want 4", got)
	}
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_payment_failures_resolved", map[string]string{"store": model.SubscriptionMarketStripe, "reason": model.StripeInvoicePaymentFailureResolvePaid, "window": model.SubscriptionMetricsWindow24Hours}); got != 0 {
		t.Fatalf("payment failures resolved paid 24h = %v, want a known zero", got)
	}

	// ten tracked stores (apple, google, stripe, solana, monero, zcash,
	// bittensor, bitcoin, ethereum, gamma) plus the deduplicated series
	if got := len(metricFamilies["urnetwork_subscription_active_accounts"].Metric); got != 11 {
		t.Errorf("active series = %d, want 11 bounded stores", got)
	}
	if got := len(metricFamilies["urnetwork_subscription_engaged_accounts"].Metric); got != 33 {
		t.Errorf("engagement series = %d, want 11 stores x 3 windows", got)
	}
	if got := len(metricFamilies["urnetwork_subscription_new_paid_accounts"].Metric); got != 33 {
		t.Errorf("new-paid series = %d, want 11 stores x 3 windows", got)
	}
	// the alarm actions and the error runs, by tracked store plus x402 and
	// gift, zero included
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketStripe, "action": model.PaymentReconcileActionCreditUnfulfillable, "window": model.SubscriptionMetricsWindow24Hours}, 1},
		{"urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketGoogle, "action": model.PaymentReconcileActionError, "window": model.SubscriptionMetricsWindow24Hours}, 40},
		{"urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketX402, "action": model.PaymentReconcileActionError, "window": model.SubscriptionMetricsWindow7Days}, 2},
		{"urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketGift, "action": model.PaymentReconcileActionCreditUnfulfillable, "window": model.SubscriptionMetricsWindow30Days}, 0},
		{"urnetwork_subscription_reconciliation_events", map[string]string{"store": model.SubscriptionMarketApple, "action": model.PaymentReconcileActionError, "window": model.SubscriptionMetricsWindow24Hours}, 0},
		{"urnetwork_subscription_reconciliation_error_runs", map[string]string{"store": model.SubscriptionMarketGoogle, "window": model.SubscriptionMetricsWindow24Hours}, 3},
		{"urnetwork_subscription_reconciliation_error_runs", map[string]string{"store": model.SubscriptionMarketX402, "window": model.SubscriptionMetricsWindow7Days}, 1},
		{"urnetwork_subscription_reconciliation_error_runs", map[string]string{"store": model.SubscriptionMarketGift, "window": model.SubscriptionMetricsWindow24Hours}, 0},
		{"urnetwork_subscription_reconciliation_error_runs", map[string]string{"store": model.SubscriptionMarketMonero, "window": model.SubscriptionMetricsWindow30Days}, 0},
	} {
		if got := subscriptionMetricValue(t, metricFamilies, c.name, c.labels); got != c.want {
			t.Errorf("%s %v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
	// the lifecycle actions by the ten tracked stores (180), the alarm
	// actions by the twelve alarm stores (72)
	if got := len(metricFamilies["urnetwork_subscription_reconciliation_events"].Metric); got != 252 {
		t.Errorf("reconciliation series = %d, want 10 stores x 6 actions x 3 windows plus 12 stores x 2 actions x 3 windows", got)
	}
	if got := len(metricFamilies["urnetwork_subscription_reconciliation_error_runs"].Metric); got != 36 {
		t.Errorf("reconciliation error run series = %d, want 12 stores x 3 windows", got)
	}
	// x402 and gift publish only the alarm actions
	for _, metric := range metricFamilies["urnetwork_subscription_reconciliation_events"].Metric {
		labels := map[string]string{}
		for _, pair := range metric.Label {
			labels[pair.GetName()] = pair.GetValue()
		}
		if (labels["store"] == model.SubscriptionMarketX402 || labels["store"] == model.SubscriptionMarketGift) &&
			!slices.Contains(model.SubscriptionMetricsReconciliationAlarmActions(), labels["action"]) {
			t.Errorf("reconciliation series %v names a lifecycle action for a store that is not tracked", labels)
		}
	}
	// the markets added after the first six publish a known zero, never no
	// data, until a subscription in them is counted
	for _, store := range []string{
		model.SubscriptionMarketBittensor,
		model.SubscriptionMarketBitcoin,
		model.SubscriptionMarketEthereum,
		model.SubscriptionMarketGamma,
	} {
		if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_active_accounts", map[string]string{"store": store}); got != 0 {
			t.Errorf("active %s = %v, want a known zero", store, got)
		}
		if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_new_paid_accounts", map[string]string{"store": store, "window": model.SubscriptionMetricsWindow30Days}); got != 0 {
			t.Errorf("new paid %s 30d = %v, want a known zero", store, got)
		}
	}
	if got := len(metricFamilies["urnetwork_subscription_data_pack_fulfillments"].Metric); got != 12 {
		t.Errorf("data-pack series = %d, want 3 sources x 4 windows", got)
	}
	if got := len(metricFamilies["urnetwork_subscription_in_grace_accounts"].Metric); got != 11 {
		t.Errorf("past-due series = %d, want 11 bounded stores", got)
	}
	if got := len(metricFamilies["urnetwork_subscription_payment_failures_resolved"].Metric); got != 12 {
		t.Errorf("resolved payment failure series = %d, want 1 store x 4 reasons x 3 windows", got)
	}

	// Replacement deletes a missing source timestamp. A stale previous
	// watermark must not keep a later dashboard snapshot looking observable.
	delete(snapshot.ReconciliationWatermarks, model.SubscriptionMarketGoogle)
	collector.set(snapshot, refreshedAt.Add(time.Minute))
	metricFamilies = gatherSubscriptionMetricFamilies(t, collector)
	if got := len(metricFamilies["urnetwork_subscription_reconciliation_source_timestamp_seconds"].Metric); got != 4 {
		t.Errorf("reconciliation source timestamp series = %d, want heartbeat plus 3 present stores", got)
	}
}

// App Store Family Sharing grants publish apart from the sales (owner
// 2026-12-08, "Give family members Pro": a family grant, not a sale): their
// own two series, every window with a known zero, and nothing in any
// subscription series.
func TestSubscriptionMetricsCollectorPublishesFamilyGrantsApartFromSales(t *testing.T) {
	refreshedAt := time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC)
	snapshot := &model.SubscriptionMetricsSnapshot{
		FamilyGrantAccounts: 7,
		FamilyGrantsStarted: map[string]int64{
			model.SubscriptionMetricsWindow7Days:  3,
			model.SubscriptionMetricsWindow30Days: 9,
		},
	}
	collector := newSubscriptionMetricsCollector()
	collector.set(snapshot, refreshedAt)
	metricFamilies := gatherSubscriptionMetricFamilies(t, collector)

	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_family_grant_accounts", nil); got != 7 {
		t.Fatalf("family grant accounts = %v, want 7", got)
	}
	for window, want := range map[string]float64{
		model.SubscriptionMetricsWindow24Hours: 0,
		model.SubscriptionMetricsWindow7Days:   3,
		model.SubscriptionMetricsWindow30Days:  9,
	} {
		if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_family_grants", map[string]string{"window": window}); got != want {
			t.Errorf("family grants %s = %v, want %v", window, got, want)
		}
	}
	if got := len(metricFamilies["urnetwork_subscription_family_grants"].Metric); got != 3 {
		t.Errorf("family grant series = %d, want 3 windows", got)
	}
	// the sales series know nothing of the grants
	if got := subscriptionMetricValue(t, metricFamilies, "urnetwork_subscription_active_accounts", map[string]string{"store": model.SubscriptionMetricsStoreDeduplicated}); got != 0 {
		t.Errorf("active deduplicated = %v, want 0", got)
	}
	for _, metric := range metricFamilies["urnetwork_subscription_active_accounts"].Metric {
		for _, pair := range metric.Label {
			if pair.GetName() == "store" && pair.GetValue() == model.SubscriptionMarketAppleFamily {
				t.Errorf("the family market is published as a subscription store")
			}
		}
	}
}

// A scrape that has started emitting one generation must finish that exact
// generation even when Taskworker publishes a replacement in the middle.
func TestSubscriptionMetricsCollectorSwapCannotMixScrapeGenerations(t *testing.T) {
	collector := newSubscriptionMetricsCollector()
	oldRefreshedAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	newRefreshedAt := oldRefreshedAt.Add(time.Minute)
	oldSourceTime := oldRefreshedAt.Add(-time.Hour)
	newSourceTime := newRefreshedAt.Add(-time.Hour)
	collector.set(uniformSubscriptionMetricsSnapshot(1, oldSourceTime), oldRefreshedAt)

	metricCh := make(chan prometheus.Metric)
	go func() {
		collector.Collect(metricCh)
		close(metricCh)
	}()
	firstMetric, ok := <-metricCh
	if !ok {
		t.Fatal("collector returned no metrics")
	}

	// The unbuffered collector is now blocked on its next send. This forces the
	// replacement after Collect captured its generation but before it finished.
	collector.set(uniformSubscriptionMetricsSnapshot(2, newSourceTime), newRefreshedAt)
	oldMetrics := []prometheus.Metric{firstMetric}
	for metric := range metricCh {
		oldMetrics = append(oldMetrics, metric)
	}
	requireSubscriptionMetricsGeneration(t, oldMetrics, 1, oldSourceTime, oldRefreshedAt)
	requireSubscriptionMetricsGeneration(
		t,
		collectSubscriptionMetrics(collector),
		2,
		newSourceTime,
		newRefreshedAt,
	)
}

// Collects one generation through the same channel boundary Prometheus uses.
func collectSubscriptionMetrics(collector *subscriptionMetricsCollector) []prometheus.Metric {
	metricCh := make(chan prometheus.Metric)
	go func() {
		collector.Collect(metricCh)
		close(metricCh)
	}()
	metrics := []prometheus.Metric{}
	for metric := range metricCh {
		metrics = append(metrics, metric)
	}
	return metrics
}

// Creates an unmistakable complete generation for the forced interleaving
// test; timestamp families use their own time-valued marker.
func uniformSubscriptionMetricsSnapshot(value int64, sourceTime time.Time) *model.SubscriptionMetricsSnapshot {
	snapshot := &model.SubscriptionMetricsSnapshot{
		ActiveAccounts:             map[string]int64{},
		InGraceAccounts:            map[string]int64{},
		TrialsActive:               map[model.SubscriptionMetricsStorePlan]int64{},
		PaymentFailuresOpen:        map[string]int64{},
		PaymentFailuresResolved:    map[model.SubscriptionMetricsStoreReasonWindow]int64{},
		NewPaidAccounts:            map[model.SubscriptionMetricsStoreWindow]int64{},
		EngagedAccounts:            map[model.SubscriptionMetricsStoreWindow]int64{},
		ChurnedAccounts:            map[model.SubscriptionMetricsStoreWindow]int64{},
		ReconciliationEvents:       map[model.SubscriptionMetricsStoreActionWindow]int64{},
		ReconciliationHeartbeat:    &sourceTime,
		ReconciliationWatermarks:   map[string]time.Time{},
		DataPackFulfillments:       map[model.SubscriptionMetricsDataPackWindow]int64{},
		DataPackBytes:              map[model.SubscriptionMetricsDataPackWindow]int64{},
		UncreditedPayments:         map[string]int64{},
		UncreditedOldestAgeSeconds: map[string]int64{},
	}
	for _, rail := range model.SubscriptionMetricsUncreditedRails() {
		snapshot.UncreditedPayments[rail] = value
		snapshot.UncreditedOldestAgeSeconds[rail] = value
	}
	for _, store := range model.SubscriptionMetricsPaymentFailureStores() {
		snapshot.PaymentFailuresOpen[store] = value
		for _, reason := range model.SubscriptionMetricsPaymentFailureResolveReasons() {
			for _, window := range model.SubscriptionMetricsWindows() {
				snapshot.PaymentFailuresResolved[model.SubscriptionMetricsStoreReasonWindow{Store: store, Reason: reason, Window: window}] = value
			}
		}
	}
	stores := append(model.SubscriptionMetricsStores(), model.SubscriptionMetricsStoreDeduplicated)
	for _, store := range stores {
		snapshot.ActiveAccounts[store] = value
		snapshot.InGraceAccounts[store] = value
		for _, plan := range model.SubscriptionMetricsPlans() {
			snapshot.TrialsActive[model.SubscriptionMetricsStorePlan{Store: store, Plan: plan}] = value
		}
		for _, window := range model.SubscriptionMetricsWindows() {
			key := model.SubscriptionMetricsStoreWindow{Store: store, Window: window}
			snapshot.NewPaidAccounts[key] = value
			snapshot.EngagedAccounts[key] = value
			snapshot.ChurnedAccounts[key] = value
		}
	}
	for _, store := range model.SubscriptionMetricsStores() {
		snapshot.ReconciliationWatermarks[store] = sourceTime
		for _, action := range model.SubscriptionMetricsReconciliationActions() {
			for _, window := range model.SubscriptionMetricsWindows() {
				key := model.SubscriptionMetricsStoreActionWindow{Store: store, Action: action, Window: window}
				snapshot.ReconciliationEvents[key] = value
			}
		}
	}
	snapshot.ReconciliationErrorRuns = map[model.SubscriptionMetricsStoreWindow]int64{}
	for _, store := range model.SubscriptionMetricsReconciliationAlarmStores() {
		for _, window := range model.SubscriptionMetricsWindows() {
			for _, action := range model.SubscriptionMetricsReconciliationAlarmActions() {
				key := model.SubscriptionMetricsStoreActionWindow{Store: store, Action: action, Window: window}
				snapshot.ReconciliationEvents[key] = value
			}
			snapshot.ReconciliationErrorRuns[model.SubscriptionMetricsStoreWindow{Store: store, Window: window}] = value
		}
	}
	dataPackSources := []string{
		model.SubscriptionMetricsDataPackBalanceCode,
		model.SubscriptionMetricsDataPackDirect,
		model.SubscriptionMetricsDataPackDeduplicated,
	}
	dataPackWindows := append(model.SubscriptionMetricsWindows(), model.SubscriptionMetricsWindowAll)
	for _, source := range dataPackSources {
		for _, window := range dataPackWindows {
			key := model.SubscriptionMetricsDataPackWindow{Source: source, Window: window}
			snapshot.DataPackFulfillments[key] = value
			snapshot.DataPackBytes[key] = value
		}
	}
	// the revenue: the forecast and the trials by store and deduplicated,
	// recurring revenue and the conversion rate by store and all
	snapshot.NewForecastRevenueUsd = map[model.SubscriptionMetricsStoreWindow]float64{}
	snapshot.RecurringRevenueUsd = map[model.SubscriptionMetricsStoreWindow]float64{}
	snapshot.TrialExpectedRevenueUsd = map[string]float64{}
	snapshot.TrialsConvertible = map[string]int64{}
	snapshot.TrialConversionRates = map[string]float64{}
	snapshot.TrialConversionTrials = map[model.SubscriptionMetricsStoreOutcome]int64{}
	for _, store := range stores {
		snapshot.TrialExpectedRevenueUsd[store] = float64(value)
		snapshot.TrialsConvertible[store] = value
		for _, window := range model.SubscriptionMetricsWindows() {
			snapshot.NewForecastRevenueUsd[model.SubscriptionMetricsStoreWindow{Store: store, Window: window}] = float64(value)
		}
	}
	for _, store := range append(model.SubscriptionMetricsStores(), model.SubscriptionMetricsStoreAll) {
		snapshot.TrialConversionRates[store] = float64(value)
		for _, window := range model.SubscriptionMetricsWindows() {
			snapshot.RecurringRevenueUsd[model.SubscriptionMetricsStoreWindow{Store: store, Window: window}] = float64(value)
		}
		for _, outcome := range model.SubscriptionMetricsTrialOutcomes() {
			snapshot.TrialConversionTrials[model.SubscriptionMetricsStoreOutcome{Store: store, Outcome: outcome}] = value
		}
	}
	snapshot.RevenueLoaded = true
	// the Family Sharing grants: the accounts, and the grants started by window
	snapshot.FamilyGrantAccounts = value
	snapshot.FamilyGrantsStarted = map[string]int64{}
	for _, window := range model.SubscriptionMetricsWindows() {
		snapshot.FamilyGrantsStarted[window] = value
	}
	return snapshot
}

// Requires every sample to come from one expected immutable generation.
func requireSubscriptionMetricsGeneration(
	t *testing.T,
	metrics []prometheus.Metric,
	businessValue int64,
	sourceTime time.Time,
	refreshedAt time.Time,
) {
	t.Helper()
	// ten tracked stores (apple, google, stripe, solana, monero, zcash,
	// bittensor, bitcoin, ethereum, gamma): monero and zcash added 58 samples
	// to the 152 of four stores, and the active trials 21 (seven stores by
	// three plans); bittensor, bitcoin and ethereum add 29 samples and 3 trial
	// series each (96), and gamma 32 more; the received payments not credited
	// add a count and an oldest age for each of nine rails, x402 the ninth
	// (18); the past-due
	// accounts one per store and deduplicated (11), and Stripe's failed
	// renewals one open count and four reasons by three windows (13); the
	// revenue 121: the forecast and recurring revenue by eleven stores and
	// three windows (66), the expected trial revenue, the convertible trials
	// and the conversion rate by eleven stores (33), and the conversion's
	// trials by eleven stores and two outcomes (22); the revenue refresh
	// failures in a row (1); and the alarm actions (credit_unfulfillable,
	// error) and the error runs by the ten tracked stores, x402 and gift by
	// three windows (108); and the App Store Family Sharing grants, the
	// accounts and the grants started by three windows (4)
	if len(metrics) != 635 {
		t.Fatalf("collected metrics = %d, want 635 bounded samples", len(metrics))
	}
	for _, metric := range metrics {
		var dtoMetric dto.Metric
		if err := metric.Write(&dtoMetric); err != nil {
			t.Fatal(err)
		}
		got := dtoMetric.GetGauge().GetValue()
		desc := metric.Desc().String()
		want := float64(businessValue)
		switch {
		case strings.Contains(desc, `fqName: "urnetwork_subscription_snapshot_timestamp_seconds"`):
			want = float64(refreshedAt.Unix())
		case strings.Contains(desc, `fqName: "urnetwork_subscription_reconciliation_source_timestamp_seconds"`):
			want = float64(sourceTime.Unix())
		case strings.Contains(desc, `fqName: "urnetwork_subscription_revenue_refresh_failures"`):
			// every uniform snapshot's revenue step succeeded
			want = 0
		case !strings.Contains(desc, `fqName: "urnetwork_subscription_`):
			t.Fatalf("unexpected metric descriptor %s", desc)
		}
		if got != want {
			t.Fatalf("mixed subscription snapshot metric %s = %v, want %v", desc, got, want)
		}
	}
}

// Gathers through a private pedantic registry so package-global collectors do
// not affect exact family and label assertions.
func gatherSubscriptionMetricFamilies(t testing.TB, collector prometheus.Collector) map[string]*dto.MetricFamily {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(collector); err != nil {
		t.Fatal(err)
	}
	metricFamilyList, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	metricFamilies := map[string]*dto.MetricFamily{}
	for _, metricFamily := range metricFamilyList {
		metricFamilies[metricFamily.GetName()] = metricFamily
	}
	return metricFamilies
}

// Finds one exact bounded-label series and returns its gauge value.
func subscriptionMetricValue(
	t testing.TB,
	metricFamilies map[string]*dto.MetricFamily,
	name string,
	labels map[string]string,
) float64 {
	t.Helper()
	metricFamily := metricFamilies[name]
	if metricFamily == nil {
		t.Fatalf("metric family %s is absent", name)
	}
	var value *float64
	for _, metric := range metricFamily.Metric {
		matched := len(metric.Label) == len(labels)
		for labelName, labelValue := range labels {
			found := false
			for _, pair := range metric.Label {
				if pair.GetName() == labelName && pair.GetValue() == labelValue {
					found = true
					break
				}
			}
			matched = matched && found
		}
		if !matched {
			continue
		}
		if value != nil {
			t.Fatalf("metric family %s repeated labels %#v", name, labels)
		}
		metricValue := metric.GetGauge().GetValue()
		value = &metricValue
	}
	if value == nil {
		t.Fatalf("metric family %s omitted labels %#v", name, labels)
	}
	return *value
}

func TestScheduleSubscriptionMetricsSyncIsFleetWideRunOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		t.Cleanup(server.Vault.PushSimpleResource(
			"client.yml",
			[]byte("client_ip_hash_pepper: synthetic-subscription-metrics-test-only\n"),
		))
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "192.0.2.10:1", nil)
		defer clientSession.Cancel()
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleSubscriptionMetricsSync(clientSession, tx, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
			ScheduleSubscriptionMetricsSync(clientSession, tx, time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC))
		})

		functionName := task.NewTaskTarget(SubscriptionMetricsSync).TargetFunctionName()
		var count int
		var maxTimeSeconds int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT count(*), max(run_max_time_seconds) FROM pending_task WHERE function_name = $1`,
				functionName,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&count, &maxTimeSeconds))
				}
			})
		})
		if count != 1 {
			t.Fatalf("subscription metrics tasks = %d, want one RunOnce owner", count)
		}
		if got := time.Duration(maxTimeSeconds) * time.Second; got != subscriptionMetricsSyncMaxTime {
			t.Fatalf("subscription metrics max time = %v, want %v", got, subscriptionMetricsSyncMaxTime)
		}
		if subscriptionMetricsSyncMaxTime >= subscriptionMetricsSyncInterval {
			t.Fatalf("subscription metrics max time %v must remain below cadence %v", subscriptionMetricsSyncMaxTime, subscriptionMetricsSyncInterval)
		}
	})
}

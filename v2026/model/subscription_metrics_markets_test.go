package model

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The payment markets added after the dashboard's first six stores. TAO,
// Bitcoin and ETH credit under their chain's market (crypto rail) and Pay with
// Gamma under gamma; each is a subscription the dashboard counts.
var subscriptionMetricsNewMarkets = []string{
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
	SubscriptionMarketGamma,
}

// subscriptionMetricsInList returns the string literals of the one
// `<column> IN (...)` list in query.
func subscriptionMetricsInList(t *testing.T, query string, column string) []string {
	t.Helper()
	matches := regexp.MustCompile(regexp.QuoteMeta(column)+` IN \(([^)]*)\)`).FindAllStringSubmatch(query, -1)
	if len(matches) != 1 {
		t.Fatalf("query has %d `%s IN (...)` lists, want one:\n%s", len(matches), column, query)
	}
	values := []string{}
	for _, literal := range strings.Split(matches[0][1], ",") {
		values = append(values, strings.Trim(strings.TrimSpace(literal), "'"))
	}
	return values
}

// The account and reconciliation queries filter on exactly the published
// store labels, so every market the collector labels is also counted. The
// SQL once named six markets while the labels named nine: TAO, Bitcoin and
// ETH subscriptions were published as a constant zero. The reconciliation
// query reads its lifecycle actions by the published store labels and its
// alarm actions (credit_unfulfillable, error) by the alarm store labels.
func TestSubscriptionMetricsQueriesTrackEveryPublishedStore(t *testing.T) {
	stores := SubscriptionMetricsStores()
	for _, market := range subscriptionMetricsNewMarkets {
		if !slices.Contains(stores, market) {
			t.Errorf("store labels omit %s", market)
		}
	}
	alarmStores := SubscriptionMetricsReconciliationAlarmStores()
	trackedLists := 0
	alarmLists := 0
	for _, match := range regexp.MustCompile(`event\.store IN \(([^)]*)\)`).FindAllStringSubmatch(subscriptionMetricsReconciliationQuery, -1) {
		list := []string{}
		for _, literal := range strings.Split(match[1], ",") {
			list = append(list, strings.Trim(strings.TrimSpace(literal), "'"))
		}
		switch {
		case slices.Equal(list, stores):
			trackedLists += 1
		case slices.Equal(list, alarmStores):
			alarmLists += 1
		default:
			t.Errorf("reconciliation query tracks %v, want the store labels %v or the alarm store labels %v", list, stores, alarmStores)
		}
	}
	// the lifecycle actions; the unfulfillable payments and the errors
	if trackedLists != 1 || alarmLists != 2 {
		t.Errorf("reconciliation query has %d store-label lists and %d alarm-store-label lists, want 1 and 2", trackedLists, alarmLists)
	}
	for name, list := range map[string][]string{
		"account":          subscriptionMetricsInList(t, subscriptionMetricsAccountQuery, "renewal.market"),
		"trial conversion": subscriptionMetricsInList(t, subscriptionMetricsTrialConversionQuery, "renewal.market"),
		"revenue":          subscriptionMetricsInList(t, subscriptionMetricsRevenueQuery, "renewal.market"),
	} {
		if !slices.Equal(list, stores) {
			t.Errorf("%s query tracks %v, want the store labels %v", name, list, stores)
		}
		for _, market := range subscriptionMetricsNewMarkets {
			if !slices.Contains(list, market) {
				t.Errorf("%s query leaves out %s", name, market)
			}
		}
	}
}

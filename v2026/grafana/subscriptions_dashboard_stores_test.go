package grafana

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// subscriptionsDashboardStores is the exporter's tracked store label set
// (model.SubscriptionMetricsStores) as a PromQL alternation.
func subscriptionsDashboardStores() string {
	return strings.Join(model.SubscriptionMetricsStores(), "|")
}

// subscriptionsDashboardAlarmStores is the exporter's alarm store label set
// (model.SubscriptionMetricsReconciliationAlarmStores) as a PromQL
// alternation.
func subscriptionsDashboardAlarmStores() string {
	return strings.Join(model.SubscriptionMetricsReconciliationAlarmStores(), "|")
}

// Every store list on the subscriptions dashboard names exactly the stores the
// exporter labels, except the trial panel's, which names the stores that sell
// a trial, and the reconciliation alarm panels', which name the alarm stores
// (the tracked stores plus x402 and gift). A market the exporter gains then
// fails here until the dashboard shows it: TAO, Bitcoin, ETH and gamma were
// missing from every by-store panel.
func TestSubscriptionsDashboardShowsEveryTrackedStore(t *testing.T) {
	stores := model.SubscriptionMetricsStores()
	for _, market := range []string{
		model.SubscriptionMarketBittensor,
		model.SubscriptionMarketBitcoin,
		model.SubscriptionMarketEthereum,
		model.SubscriptionMarketGamma,
	} {
		if !slices.Contains(stores, market) {
			t.Fatalf("exporter store labels %v omit %s", stores, market)
		}
	}

	alarmStores := model.SubscriptionMetricsReconciliationAlarmStores()
	for _, market := range []string{model.SubscriptionMarketX402, model.SubscriptionMarketGift} {
		if !slices.Contains(alarmStores, market) {
			t.Fatalf("exporter alarm store labels %v omit %s", alarmStores, market)
		}
	}

	dashboard := readTestDashboard(t, "subscriptions.json")
	storeList := regexp.MustCompile(`store=~"([^"]*)"`)
	lists := 0
	alarmLists := 0
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, match := range storeList.FindAllStringSubmatch(target.Expr, -1) {
				// the deduplicated total and the reconciliation heartbeat
				// (all) are not stores
				named := slices.DeleteFunc(strings.Split(match[1], "|"), func(name string) bool {
					return name == model.SubscriptionMetricsStoreDeduplicated || name == model.PaymentReconcileStoreAll
				})
				// the trials by store and plan, the conversion rate in use, and
				// the trials behind the forecast
				if panel.Id == 23 || panel.Id == 35 || panel.Id == 38 {
					if want := model.SubscriptionMetricsTrialStores(); !slices.Equal(named, want) {
						t.Errorf("trial panel %d %q selects stores %v, want the stores that sell a trial %v", panel.Id, panel.Title, named, want)
					}
					continue
				}
				// the payments no network can be credited for, the
				// reconciliation errors and the runs with errors
				if panel.Id == 41 || panel.Id == 42 || panel.Id == 43 {
					alarmLists += 1
					if !slices.Equal(named, alarmStores) {
						t.Errorf("alarm panel %d %q selects stores %v, want the alarm stores %v", panel.Id, panel.Title, named, alarmStores)
					}
					continue
				}
				lists += 1
				if !slices.Equal(named, stores) {
					t.Errorf("panel %d %q selects stores %v, want the tracked stores %v", panel.Id, panel.Title, named, stores)
				}
			}
		}
	}
	// current, new, engaged, churned and past-due subscribers by store, the
	// three reconciliation panels (terminal events and repairs gate on each
	// store's source timestamp too), and the forecast and recurring revenue by
	// store
	if lists != 12 {
		t.Errorf("subscriptions dashboard has %d tracked-store lists, want 12", lists)
	}
	if alarmLists != 3 {
		t.Errorf("subscriptions dashboard has %d alarm-store lists, want 3", alarmLists)
	}

	documentBytes, err := dashboardsFs.ReadFile("dashboards/subscriptions.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"TAO (`bittensor`), Bitcoin, ETH (`ethereum`) and Pay with Gamma (`gamma`)",
		"Stripe, Solana, Monero, Zcash, TAO, Bitcoin, ETH and gamma",
		"Gamma has no reconciliation leg",
		"The crypto markets (Solana, Monero, Zcash, TAO, Bitcoin, ETH) and gamma sell no trial",
	} {
		if !strings.Contains(string(documentBytes), required) {
			t.Errorf("subscriptions dashboard does not say %q", required)
		}
	}
}

// The resolved payment failures panel names exactly the reasons the exporter
// labels (model.SubscriptionMetricsPaymentFailureResolveReasons), and only the
// stores whose failed renewals the server records, so a reason the ledger
// gains fails here until the dashboard shows it.
func TestSubscriptionsDashboardShowsEveryPaymentFailureReason(t *testing.T) {
	dashboard := readTestDashboard(t, "subscriptions.json")
	reasonList := regexp.MustCompile(`reason=~"([^"]*)"`)
	storeName := regexp.MustCompile(`urnetwork_subscription_payment_failures_\w+\{[^}]*store="([^"]*)"`)
	reasonLists := 0
	failureStores := 0
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, match := range reasonList.FindAllStringSubmatch(target.Expr, -1) {
				reasonLists += 1
				if named := strings.Split(match[1], "|"); !slices.Equal(named, model.SubscriptionMetricsPaymentFailureResolveReasons()) {
					t.Errorf("panel %d %q selects reasons %v, want %v", panel.Id, panel.Title, named, model.SubscriptionMetricsPaymentFailureResolveReasons())
				}
			}
			for _, match := range storeName.FindAllStringSubmatch(target.Expr, -1) {
				failureStores += 1
				if !slices.Contains(model.SubscriptionMetricsPaymentFailureStores(), match[1]) {
					t.Errorf("panel %d %q selects payment failures of %s, which records none", panel.Id, panel.Title, match[1])
				}
			}
		}
	}
	if reasonLists != 1 {
		t.Errorf("subscriptions dashboard has %d payment failure reason lists, want 1", reasonLists)
	}
	if failureStores != 2 {
		t.Errorf("subscriptions dashboard selects payment failures %d times, want 2 (open, resolved)", failureStores)
	}
}

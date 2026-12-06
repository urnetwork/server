package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The trial classifier's rules, one store at a time (owner 2026-11-30
// decision 1: the trial emails reach every trial the store billed).

var trialTestStart = time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)

func trialTestPrice(milliunits int64) *int64 {
	return &milliunits
}

func trialTestTime(t time.Time) *time.Time {
	return &t
}

// An App Store trial as the credit path writes it: the free transaction's
// window, 14 days and the store's day of slack, with the placeholder revenue
// and a ledger price of 0.
func appleTrialTestRow(networkId server.Id, start time.Time) *TrialRenewalRow {
	return &TrialRenewalRow{
		NetworkId:       networkId,
		Market:          SubscriptionMarketApple,
		TransactionId:   "apple-trial-" + networkId.String(),
		StartTime:       start,
		EndTime:         start.Add(15 * 24 * time.Hour),
		NetRevenue:      1_000_000,
		PriceMilliunits: trialTestPrice(0),
		Currency:        "USD",
		PriceTier:       "standard",
		Country:         "US",
	}
}

func TestClassifyAppleTrialWithoutAnyAppEvent(t *testing.T) {
	// the reach fix's root cause: an App Store trial is found from its
	// subscription row alone, with no purchase.completed{trial} from the app
	networkId := server.NewId()
	trials := ClassifyTrialWindows([]*TrialRenewalRow{appleTrialTestRow(networkId, trialTestStart)})
	if len(trials) != 1 {
		t.Fatalf("trials = %d, want 1", len(trials))
	}
	trial := trials[0]
	if trial.Store != OnboardingStoreApple || trial.NetworkId != networkId {
		t.Fatalf("trial = %+v", trial)
	}
	if want := trialTestStart.Add(14 * 24 * time.Hour); !trial.EndTime.Equal(want) {
		t.Fatalf("end = %s, want %s (the window less the store's day)", trial.EndTime, want)
	}
	if trial.Paid != nil {
		t.Fatalf("paid = %+v, want none", trial.Paid)
	}
	if trial.PriceTier != "standard" || trial.Country != "US" {
		t.Fatalf("tier and country = %q %q", trial.PriceTier, trial.Country)
	}
}

func TestClassifyAppleTrialConversionAndNonTrials(t *testing.T) {
	networkId := server.NewId()
	trial := appleTrialTestRow(networkId, trialTestStart)
	paid := &TrialRenewalRow{
		NetworkId:       networkId,
		Market:          SubscriptionMarketApple,
		TransactionId:   "apple-paid",
		StartTime:       trialTestStart.Add(14 * 24 * time.Hour),
		EndTime:         trialTestStart.Add(380 * 24 * time.Hour),
		NetRevenue:      27_993_000_000,
		PriceMilliunits: trialTestPrice(39_990),
		Currency:        "USD",
	}
	trials := ClassifyTrialWindows([]*TrialRenewalRow{paid, trial})
	if len(trials) != 1 || trials[0].Paid == nil {
		t.Fatalf("trials = %+v", trials)
	}
	if trials[0].Paid.TransactionId != "apple-paid" || *trials[0].Paid.PriceMilliunits != 39_990 || trials[0].Paid.Currency != "USD" {
		t.Fatalf("paid = %+v", trials[0].Paid)
	}
	if !trials[0].Paid.PaidAt.Equal(paid.StartTime) {
		t.Fatalf("paid at = %s", trials[0].Paid.PaidAt)
	}

	// not trials: a sandbox purchase (no revenue), a row older than the
	// ledger's price, a free promotion longer than any trial
	sandbox := appleTrialTestRow(server.NewId(), trialTestStart)
	sandbox.NetRevenue = 0
	legacy := appleTrialTestRow(server.NewId(), trialTestStart)
	legacy.PriceMilliunits = nil
	long := appleTrialTestRow(server.NewId(), trialTestStart)
	long.EndTime = trialTestStart.Add(40 * 24 * time.Hour)
	if trials := ClassifyTrialWindows([]*TrialRenewalRow{sandbox, legacy, long}); len(trials) != 0 {
		t.Fatalf("trials = %+v, want none", trials)
	}
}

func TestClassifyPlayTrialIsOnePurchase(t *testing.T) {
	networkId := server.NewId()
	token := "play-token"
	row := func(expiryDays float64, revenue int64) *TrialRenewalRow {
		return &TrialRenewalRow{
			NetworkId:     networkId,
			Market:        SubscriptionMarketGoogle,
			PurchaseToken: token,
			TransactionId: "GPA.synthetic",
			StartTime:     trialTestStart,
			EndTime:       trialTestStart.Add(time.Duration(expiryDays*24)*time.Hour + 24*time.Hour),
			NetRevenue:    revenue,
			Country:       "IN",
		}
	}
	// the trial, the days Play adds before its first charge, then the
	// charged year
	trialRow := row(14, 1_000_000)
	added := row(16, 1_000_000)
	charged := row(381, 27_993_000_000)
	trials := ClassifyTrialWindows([]*TrialRenewalRow{charged, added, trialRow})
	if len(trials) != 1 {
		t.Fatalf("trials = %d, want 1 per purchase", len(trials))
	}
	trial := trials[0]
	if trial.Store != OnboardingStorePlay || trial.Reference != token {
		t.Fatalf("trial = %+v", trial)
	}
	if want := trialTestStart.Add(16 * 24 * time.Hour); !trial.EndTime.Equal(want) {
		t.Fatalf("end = %s, want %s (the last of the trial's windows)", trial.EndTime, want)
	}
	if trial.Paid == nil || !trial.Paid.PaidAt.Equal(trialTestStart.Add(16*24*time.Hour)) {
		t.Fatalf("paid = %+v, want the charge at the previous expiry", trial.Paid)
	}

	// a window under 2 days is the grace hold of a failed charge, no trial
	short := row(1, 1_000_000)
	short.PurchaseToken = "other"
	if trials := ClassifyTrialWindows([]*TrialRenewalRow{short}); len(trials) != 0 {
		t.Fatalf("trials = %+v, want none", trials)
	}
}

func TestClassifyStripeTrialLeavesOutPhantoms(t *testing.T) {
	networkId := server.NewId()
	trialEnd := trialTestStart.Add(14 * 24 * time.Hour)
	trial := &TrialRenewalRow{
		NetworkId:     networkId,
		Market:        SubscriptionMarketStripe,
		TransactionId: "in_trial",
		StartTime:     trialTestStart,
		EndTime:       trialEnd.Add(30 * 24 * time.Hour),
		PaidEndTime:   trialTestTime(trialEnd),
		PriceTier:     "standard",
	}
	paid := &TrialRenewalRow{
		NetworkId:     networkId,
		Market:        SubscriptionMarketStripe,
		TransactionId: "in_paid",
		StartTime:     trialEnd,
		EndTime:       trialEnd.Add(395 * 24 * time.Hour),
		PaidEndTime:   trialTestTime(trialEnd.Add(365 * 24 * time.Hour)),
		NetRevenue:    28_000_000_000,
	}
	trials := ClassifyTrialWindows([]*TrialRenewalRow{trial, paid})
	if len(trials) != 1 || !trials[0].EndTime.Equal(trialEnd) || trials[0].Paid == nil || trials[0].Paid.TransactionId != "in_paid" {
		t.Fatalf("trials = %+v", trials)
	}

	// an abandoned payment sheet the reconcile credited before the card check
	phantom := *trial
	phantom.NetworkId = server.NewId()
	phantom.ReconcileCredited = true
	// a trial cut short (cancelled at once): its end is the cut
	cut := *trial
	cut.NetworkId = server.NewId()
	cut.EndTime = trialTestStart.Add(3 * 24 * time.Hour)
	trials = ClassifyTrialWindows([]*TrialRenewalRow{&phantom, &cut})
	if len(trials) != 1 || trials[0].NetworkId != cut.NetworkId || !trials[0].EndTime.Equal(cut.EndTime) {
		t.Fatalf("trials = %+v, want only the cut trial, ending at the cut", trials)
	}
}

func TestClassifyTrialWindowsOrder(t *testing.T) {
	a, b := server.NewId(), server.NewId()
	trials := ClassifyTrialWindows([]*TrialRenewalRow{
		appleTrialTestRow(a, trialTestStart.Add(time.Hour)),
		appleTrialTestRow(b, trialTestStart),
	})
	if len(trials) != 2 || trials[0].NetworkId != b || trials[1].NetworkId != a {
		t.Fatalf("trials not oldest first: %+v", trials)
	}
}

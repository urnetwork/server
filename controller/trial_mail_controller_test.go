// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The daily run the trial tests place themselves at: 03:00 UTC.
var trialMailTestNow = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

func trialMailTestPrice(milliunits int64) *int64 {
	return &milliunits
}

// An App Store trial as its credit path writes it (14 days and the store's
// day of slack, the placeholder revenue, a ledger price of 0), ending `left`
// after the test's run.
func trialMailTestAppleRow(networkId server.Id, left time.Duration) *model.TrialRenewalRow {
	start := trialMailTestNow.Add(left - 14*day)
	return &model.TrialRenewalRow{
		NetworkId:       networkId,
		Market:          model.SubscriptionMarketApple,
		TransactionId:   "apple-trial-" + networkId.String(),
		StartTime:       start,
		EndTime:         start.Add(15 * day),
		NetRevenue:      1_000_000,
		PriceMilliunits: trialMailTestPrice(0),
		Currency:        "USD",
		PriceTier:       model.PriceTierStandard,
		Country:         "US",
	}
}

// A Play trial (one purchase: the trial window), ending `left` after the run.
func trialMailTestPlayRow(networkId server.Id, left time.Duration) *model.TrialRenewalRow {
	start := trialMailTestNow.Add(left - 14*day)
	return &model.TrialRenewalRow{
		NetworkId:     networkId,
		Market:        model.SubscriptionMarketGoogle,
		PurchaseToken: "play-" + networkId.String(),
		TransactionId: "GPA.synthetic",
		StartTime:     start,
		EndTime:       start.Add(15 * day),
		NetRevenue:    1_000_000,
		Country:       "IN",
	}
}

// The root cause of the reminder's reach (app onboarding review, 2026-11-30:
// 1 of 110 App Store trials could get it): the store trials were found only
// from the app's purchase.completed{trial}, which the App Store build
// 2026.8.17 never sends. A trial the store billed and the app never reported
// must get its reminder.
func TestStoreTrialReminderReachesATrialTheAppNeverReported(t *testing.T) {
	apple, play := server.NewId(), server.NewId()
	rows := []*model.TrialRenewalRow{
		trialMailTestAppleRow(apple, 2*day+7*time.Hour),
		trialMailTestPlayRow(play, 2*day+7*time.Hour),
	}
	stores := []string{model.OnboardingStoreApple, model.OnboardingStorePlay}
	reminders := storeTrialRemindersDue(rows, nil, stores, trialMailTestNow)
	got := map[server.Id]*storeTrialReminder{}
	for _, reminder := range reminders {
		got[reminder.NetworkId] = reminder
	}
	if got[apple] == nil || got[apple].Store != model.OnboardingStoreApple {
		t.Fatalf("the App Store trial the app never reported gets no reminder: %+v", reminders)
	}
	if got[play] == nil || got[play].Store != model.OnboardingStorePlay {
		t.Fatalf("the Play trial the app never reported gets no reminder: %+v", reminders)
	}
	if want := trialMailTestNow.Add(2*day + 7*time.Hour); !got[apple].EndTime.Equal(want) {
		t.Fatalf("the reminder's end %s, want the store's %s", got[apple].EndTime, want)
	}
}

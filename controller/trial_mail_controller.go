// SPDX-License-Identifier: MPL-2.0

package controller

// The trial emails of the account mailer (owner 2026-11-30 decision 1): the
// reminder before a free trial's first charge, which every paywall promises,
// and the end confirmations after it. Service mail about the network's own
// subscription: it goes whatever the marketing preference.

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
)

// storeTrialReminder is an App Store or Play trial whose reminder the daily
// task owes.
type storeTrialReminder struct {
	NetworkId server.Id
	Store     string
	StartTime time.Time
	EndTime   time.Time
}

// storeTrialRemindersDue are the store trials whose reminder is due in the run
// at `now`: the first trial purchase the app recorded (purchase.completed
// {trial}) on one of `stores`, started so that its trial ends in the notice
// window, with no outcome recorded.
func storeTrialRemindersDue(renewals []*model.TrialRenewalRow, events []*model.StoreTrial, stores []string, now time.Time) []*storeTrialReminder {
	today := dayStart(now)
	startedTo := today.Add(time.Duration(trialEndingNoticeDays+1)*day - onboarding.TrialLength)
	startedFrom := startedTo.Add(-day - time.Duration(serviceRemindersCatchUpDays)*day)
	if startedFrom.Before(now.Add(-onboarding.TrialLength)) {
		startedFrom = now.Add(-onboarding.TrialLength)
	}
	storeSet := map[string]bool{}
	for _, store := range stores {
		storeSet[store] = true
	}
	reminders := []*storeTrialReminder{}
	for _, trial := range events {
		if trial == nil || !storeSet[trial.Store] || trial.StartedAt.Before(startedFrom) || !trial.StartedAt.Before(startedTo) {
			continue
		}
		reminders = append(reminders, &storeTrialReminder{
			NetworkId: trial.NetworkId,
			Store:     trial.Store,
			StartTime: trial.StartedAt,
			EndTime:   trial.StartedAt.Add(onboarding.TrialLength),
		})
	}
	return reminders
}

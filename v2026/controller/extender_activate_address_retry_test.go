package controller

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// Hosts that share an address and wait for its budget do not come back
// together. The address's limit is fixed, so each hour admits a few of the
// hosts and refuses the rest, whose waits all name the next attempt to leave
// the hour. Drawn over a minute past it, nearly all of those waiting posted in
// the same minute, for one place, and were refused together again. The limit
// admits no more than before, and its places are still taken as they come free.
//
// The hosts, the limit and the clock are synthetic. The refusals are the
// service's own answers, waited out as an activator does.
func TestExtenderActivateAddressRefusalsDoNotComeBackTogether(t *testing.T) {
	settings := DefaultExtenderActivateSettings()
	service := newExtenderActivateService(settings)
	activatorSettings := connect.DefaultExtenderActivatorSettings()
	_, addressAction, _ := extenderActivateRateLimitActions(6)
	limit := settings.addressRateLimit(6)
	window := settings.RateLimitWindow

	const hostCount = 40
	startTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// the hosts start one after another over the first hour
	postTimes := []time.Time{}
	for i := range hostCount {
		postTimes = append(postTimes, startTime.Add(time.Duration(i)*time.Hour/hostCount))
	}

	attemptTimes := []time.Time{}
	admittedTimes := []time.Time{}
	refusedCount := 0
	minuteRefusedCounts := map[int]int{}
	for len(admittedTimes) < hostCount {
		slices.SortFunc(postTimes, time.Time.Compare)
		now := postTimes[0]
		if startTime.Add(24 * time.Hour).Before(now) {
			t.Fatalf("%d of %d hosts were admitted in a day", len(admittedTimes), hostCount)
		}
		allow, budgetRetryAfter := testColdStartBudgetRead(&attemptTimes, limit, nil, window, now)
		if allow {
			attemptTimes = append(attemptTimes, now)
			admittedTimes = append(admittedTimes, now)
			postTimes = postTimes[1:]
			continue
		}
		_, retryAfter, _ := service.budgetRefusalAnswer(model.AccountActionBudgetRefusal{
			Action:     addressAction,
			Window:     window,
			RetryAfter: budgetRetryAfter,
		}, 6, false, nil)
		if retryAfter < budgetRetryAfter {
			t.Fatalf("a refusal asks for %s, before the %s until the address has room", retryAfter, budgetRetryAfter)
		}
		postTimes[0] = now.Add(min(max(retryAfter, activatorSettings.MinRetryAfter), activatorSettings.MaxBackoff))
		refusedCount += 1
		minuteRefusedCounts[int(now.Sub(startTime)/time.Minute)] += 1
	}

	longestMinute := 0
	for _, count := range minuteRefusedCounts {
		longestMinute = max(longestMinute, count)
	}
	doneTime := admittedTimes[len(admittedTimes)-1]
	t.Logf(
		"%d hosts at %d an hour: %d refusals, at most %d in one minute, the last host admitted after %s",
		hostCount, limit, refusedCount, longestMinute, doneTime.Sub(startTime),
	)
	// at most 9 in 400 simulated runs, and at least 24 with the draw of a minute
	if 14 < longestMinute {
		t.Errorf("%d of the %d waiting hosts came back in one minute", longestMinute, hostCount)
	}
	for i := limit; i < len(admittedTimes); i += 1 {
		if admittedTimes[i].Sub(admittedTimes[i-limit]) < window {
			t.Fatalf("the address was admitted %d times within %s", limit+1, window)
		}
	}
	// the hours the limit alone needs, and what the draws may add
	if limitTime := time.Duration((hostCount-1)/limit) * window; limitTime+2*time.Hour < doneTime.Sub(startTime) {
		t.Errorf("the last host was admitted after %s, want at most two hours past the limit's own %s", doneTime.Sub(startTime), limitTime)
	}
}

// No budget's refusal asks for a longer wait than an activator holds a
// family. It cut a longer one to its own most, and the draw with it, so the
// hosts told the longest wait were told one moment. A wait at the most is
// drawn below it instead, and no refusal asks for less than the wait until
// its budget has room.
func TestExtenderActivateBudgetWaitsStayWithinTheActivators(t *testing.T) {
	settings := DefaultExtenderActivateSettings()
	service := newExtenderActivateService(settings)
	maxBackoff := connect.DefaultExtenderActivatorSettings().MaxBackoff
	clientAction, addressAction, accountAction := extenderActivateRateLimitActions(4)

	for _, c := range []struct {
		name            string
		action          string
		accountUnproven bool
		attemptCount    int
		// the draws lie between these, and come within a tenth of both
		wantMin time.Duration
		wantMax time.Duration
	}{
		{name: "the client's", action: clientAction, wantMin: 59 * time.Minute, wantMax: time.Hour},
		{name: "a proven key's", action: extenderActivateProvenAddressRateLimitAction(4), wantMin: 59 * time.Minute, wantMax: time.Hour},
		{name: "the account's", action: accountAction, wantMin: 59 * time.Minute, wantMax: time.Hour},
		{name: "the address's", action: addressAction, wantMin: 59 * time.Minute, wantMax: 89 * time.Minute},
		{name: "an account whose hosts never pass", action: accountAction, accountUnproven: true, attemptCount: 1440, wantMin: maxBackoff - time.Minute, wantMax: maxBackoff},
	} {
		shortest := 24 * time.Hour
		longest := time.Duration(0)
		for range 10000 {
			_, retryAfter, _ := service.budgetRefusalAnswer(model.AccountActionBudgetRefusal{
				Action:     c.action,
				Window:     time.Hour,
				RetryAfter: 59 * time.Minute,
			}, 4, c.accountUnproven, func(minTime time.Time, maxCount int) int {
				return min(c.attemptCount, maxCount)
			})
			shortest = min(shortest, retryAfter)
			longest = max(longest, retryAfter)
		}
		tenth := (c.wantMax - c.wantMin) / 10
		if shortest < c.wantMin || c.wantMin+tenth < shortest || c.wantMax < longest || longest < c.wantMax-tenth {
			t.Errorf("%s refusal asks for %s to %s, want %s to %s", c.name, shortest, longest, c.wantMin, c.wantMax)
		}
	}
}

package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func agentKeyTestFloat(value float64) *float64 {
	return &value
}

// An agent key's payment cap is at most x402's $100 a payment, and an expiry is
// in the future (AGENT-2 step 2: "A payment cap above $100 can't be set").
func TestAgentKeyPolicyArgsRefuseWhatAKeyCannotHold(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	apiKeyId, networkId := server.NewId(), server.NewId()

	_, policyErr := (&AgentKeyPolicyArgs{PaymentCapUsd: agentKeyTestFloat(100.01)}).policy(apiKeyId, networkId, now)
	connect.AssertNotEqual(t, policyErr, nil)
	_, policyErr = (&AgentKeyPolicyArgs{PaymentCapUsd: agentKeyTestFloat(0)}).policy(apiKeyId, networkId, now)
	connect.AssertNotEqual(t, policyErr, nil)
	past := now.Add(-time.Second)
	_, policyErr = (&AgentKeyPolicyArgs{ExpireTime: &past}).policy(apiKeyId, networkId, now)
	connect.AssertNotEqual(t, policyErr, nil)
	_, policyErr = (&AgentKeyPolicyArgs{Locations: []string{"usa"}}).policy(apiKeyId, networkId, now)
	connect.AssertNotEqual(t, policyErr, nil)
	_, policyErr = (&AgentKeyPolicyArgs{SpendCapDayUsd: agentKeyTestFloat(-1)}).policy(apiKeyId, networkId, now)
	connect.AssertNotEqual(t, policyErr, nil)

	expire := now.Add(24 * time.Hour)
	locationId := server.NewId()
	policy, policyErr := (&AgentKeyPolicyArgs{
		SpendCapDayUsd:  agentKeyTestFloat(10),
		ByteCapMonthGib: agentKeyTestFloat(50),
		Locations:       []string{"US", " de ", "us", locationId.String()},
		ExpireTime:      &expire,
		PaymentCapUsd:   agentKeyTestFloat(100),
	}).policy(apiKeyId, networkId, now)
	connect.AssertEqual(t, policyErr, (*AgentKeyPolicyError)(nil))
	connect.AssertEqual(t, *policy.SpendCapDayNanoUsd, UsdToNanoCents(10))
	connect.AssertEqual(t, *policy.ByteCapMonth, ByteCount(50)*Gib)
	connect.AssertEqual(t, policy.Locations, []string{"us", "de", locationId.String()})
	connect.AssertEqual(t, *policy.PaymentCapNanoUsd, UsdToNanoCents(100))
	connect.AssertEqual(t, policy.UsableAt(now), true)
	connect.AssertEqual(t, policy.UsableAt(expire), false)
	capUsd, ok := policy.PaymentCapUsd()
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, capUsd, 100.0)

	revoked := now
	policy.RevokeTime = &revoked
	connect.AssertEqual(t, policy.UsableAt(now), false)

	// no policy: an API key as before
	var none *AgentKeyPolicy
	connect.AssertEqual(t, none.UsableAt(now), true)
	_, ok = none.PaymentCapUsd()
	connect.AssertEqual(t, ok, false)
}

// A key's locations match a location or a place it is filed under, by country
// code or id (AGENT-2 step 1).
func TestAgentKeyLocationMatches(t *testing.T) {
	cityId, countryId := server.NewId(), server.NewId()
	berlin := &Location{CountryCode: "DE", LocationId: cityId, CityLocationId: cityId, CountryLocationId: countryId}
	connect.AssertEqual(t, agentKeyLocationMatches([]string{"de"}, berlin), true)
	connect.AssertEqual(t, agentKeyLocationMatches([]string{countryId.String()}, berlin), true)
	connect.AssertEqual(t, agentKeyLocationMatches([]string{"us", "fr"}, berlin), false)
	connect.AssertEqual(t, agentKeyLocationMatches([]string{server.NewId().String()}, berlin), false)

	// a key with locations refuses a location the server cannot resolve by id
	policy := &AgentKeyPolicy{Locations: []string{"de"}}
	connect.AssertEqual(t, agentKeyLocationAllowed(t.Context(), policy, nil), false)
	connect.AssertEqual(t, agentKeyLocationAllowed(t.Context(), &AgentKeyPolicy{}, nil), true)
}

// Spending past a day's or a month's cap is refused (AGENT-2 step 1).
func TestAgentKeySpendAndBytesWithin(t *testing.T) {
	day, month := UsdToNanoCents(10), UsdToNanoCents(100)
	policy := &AgentKeyPolicy{SpendCapDayNanoUsd: &day, SpendCapMonthNanoUsd: &month}
	connect.AssertEqual(t, agentKeySpendWithin(policy, agentKeySpent{dayNanoUsd: UsdToNanoCents(5)}, UsdToNanoCents(5)), true)
	connect.AssertEqual(t, agentKeySpendWithin(policy, agentKeySpent{dayNanoUsd: UsdToNanoCents(5)}, UsdToNanoCents(5.01)), false)
	connect.AssertEqual(t, agentKeySpendWithin(policy, agentKeySpent{monthNanoUsd: UsdToNanoCents(96)}, UsdToNanoCents(5)), false)
	connect.AssertEqual(t, agentKeySpendWithin(nil, agentKeySpent{dayNanoUsd: UsdToNanoCents(1e6)}, 1), true)

	byteDay := ByteCount(Gib)
	bytePolicy := &AgentKeyPolicy{ByteCapDay: &byteDay}
	connect.AssertEqual(t, agentKeyBytesWithin(bytePolicy, agentKeySpent{dayBytes: Gib - 1}), true)
	connect.AssertEqual(t, agentKeyBytesWithin(bytePolicy, agentKeySpent{dayBytes: Gib}), false)
}

// A usage read covers UTC days, at most 400 of them.
func TestApiKeyUsageRange(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	from, to, message := apiKeyUsageRange(&GetApiKeyUsageArgs{}, now)
	connect.AssertEqual(t, message, "")
	connect.AssertEqual(t, to, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	connect.AssertEqual(t, from, time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC))
	// Both endpoints count, including a leap day when it is the last date.
	for _, count := range []int{1, 400, 401, 402} {
		last := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
		first := last.AddDate(0, 0, 1-count)
		start, end, issue := apiKeyUsageRange(&GetApiKeyUsageArgs{
			From: first.Format(time.DateOnly),
			To:   last.Format(time.DateOnly),
		}, now)
		if count <= ApiKeyUsageReadMaxDays {
			connect.AssertEqual(t, issue, "")
			connect.AssertEqual(t, start, first)
			connect.AssertEqual(t, end, last)
		} else if issue == "" {
			t.Errorf("accepted %d inclusive dates", count)
		}
	}
	_, _, message = apiKeyUsageRange(&GetApiKeyUsageArgs{From: "2025-01-01", To: "2026-12-18"}, now)
	connect.AssertNotEqual(t, message, "")
	_, _, message = apiKeyUsageRange(&GetApiKeyUsageArgs{From: "2026-12-19", To: "2026-12-18"}, now)
	connect.AssertNotEqual(t, message, "")
	_, _, message = apiKeyUsageRange(&GetApiKeyUsageArgs{From: "12/01/2026"}, now)
	connect.AssertNotEqual(t, message, "")
}

// The Team month bought by x402: live, chained when bought ahead, its seats,
// the renewal notice from three days before the end, and the lapse's 24 hours
// (AGENT-3 step 3; AGENT-6 step 3).
func TestTeamPlanFromPeriods(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	month := &teamX402Period{transactionId: "0xa", kind: TeamX402KindMonth, seats: 3, startTime: start, endTime: start.Add(TeamX402PeriodDuration)}
	seat := &teamX402Period{transactionId: "0xb", kind: TeamX402KindSeat, seats: 1, startTime: start.Add(24 * time.Hour), endTime: start.Add(24*time.Hour + TeamX402PeriodDuration)}

	connect.AssertEqual(t, teamPlanFromPeriods(nil, start).Live, false)

	plan := teamPlanFromPeriods([]*teamX402Period{month, seat}, start.Add(2*24*time.Hour))
	connect.AssertEqual(t, plan.Live, true)
	connect.AssertEqual(t, plan.Market, SubscriptionMarketX402)
	connect.AssertEqual(t, plan.Seats, 4)
	connect.AssertEqual(t, *plan.EndTime, month.endTime)
	connect.AssertEqual(t, plan.RenewNotice == nil, true)

	// three days before the end, the notice names the date and the sku
	plan = teamPlanFromPeriods([]*teamX402Period{month}, month.endTime.Add(-TeamRenewNoticeBefore))
	connect.AssertEqual(t, plan.RenewNotice.EndTime, month.endTime)
	connect.AssertEqual(t, plan.RenewNotice.SkuId, TeamX402SkuMonth)

	// a month bought ahead starts where the live one ends: the chain ends later
	next := &teamX402Period{transactionId: "0xc", kind: TeamX402KindMonth, seats: 3, startTime: month.endTime, endTime: month.endTime.Add(TeamX402PeriodDuration)}
	plan = teamPlanFromPeriods([]*teamX402Period{month, next}, month.endTime.Add(-TeamRenewNoticeBefore))
	connect.AssertEqual(t, *plan.EndTime, next.endTime)
	connect.AssertEqual(t, plan.RenewNotice == nil, true)

	// lapsed: not live, and a running MCP enclave runs on 24 hours
	plan = teamPlanFromPeriods([]*teamX402Period{month}, month.endTime.Add(time.Hour))
	connect.AssertEqual(t, plan.Live, false)
	connect.AssertEqual(t, *plan.LapsedTime, month.endTime)
	connect.AssertEqual(t, plan.EnclaveMayRun(month.endTime.Add(time.Hour)), true)
	connect.AssertEqual(t, plan.EnclaveMayRun(month.endTime.Add(TeamLapseEnclaveGrace)), false)
	plan = teamPlanFromPeriods([]*teamX402Period{month}, month.endTime.Add(TeamLapseEnclaveGrace))
	connect.AssertEqual(t, plan.LapseGraceEndTime == nil, true)

	// a seat alone is no Team
	connect.AssertEqual(t, teamPlanFromPeriods([]*teamX402Period{seat}, seat.startTime.Add(time.Hour)).Live, false)
}

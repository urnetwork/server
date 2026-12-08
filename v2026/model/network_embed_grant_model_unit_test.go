package model

// The Embed monthly data grant's months, windows, due rule, sweep times and
// the ops command's plan, without a database. Every time is fixed, so nothing
// depends on the clock.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

func testingEmbedTime(value string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

// The month is the UTC calendar month, the one the per-client data caps use.
func TestEmbedGrantMonthIsTheUtcCalendarMonth(t *testing.T) {
	for _, test := range []struct {
		at    string
		start string
		end   string
	}{
		{"2026-12-07T18:30:00Z", "2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"},
		{"2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"},
		{"2026-11-30T23:59:59.999999Z", "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z"},
		{"2028-02-29T12:00:00Z", "2028-02-01T00:00:00Z", "2028-03-01T00:00:00Z"},
		// a time in another zone is the UTC month it falls in
		{"2026-12-31T22:00:00-06:00", "2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z"},
	} {
		start, end := EmbedGrantMonth(testingEmbedTime(test.at))
		connect.AssertEqual(t, start, testingEmbedTime(test.start))
		connect.AssertEqual(t, end, testingEmbedTime(test.end))
	}
}

// A term counts the start's month as its first, and ends at the start of a
// month.
func TestNetworkEmbedGrantTermEndsAtTheStartOfAMonth(t *testing.T) {
	start := testingEmbedTime("2026-12-07T18:30:00Z")
	connect.AssertEqual(t, NetworkEmbedGrantTermEnd(start, 1), testingEmbedTime("2027-01-01T00:00:00Z"))
	connect.AssertEqual(t, NetworkEmbedGrantTermEnd(start, 12), testingEmbedTime("2027-12-01T00:00:00Z"))
	connect.AssertEqual(t, NetworkEmbedGrantTermEnd(testingEmbedTime("2027-01-31T10:00:00Z"), 1), testingEmbedTime("2027-02-01T00:00:00Z"))
}

// The first month's grant starts with the term; a later month's covers the
// whole month; every grant ends with its month, or the term if that is
// earlier, plus the grace, so consecutive months overlap by exactly the grace
// and no month's data outlasts it.
func TestNetworkEmbedGrantWindowEndsWithItsMonth(t *testing.T) {
	termStart := testingEmbedTime("2026-12-07T18:30:00Z")
	termEnd := NetworkEmbedGrantTermEnd(termStart, 3)

	start, end := NetworkEmbedGrantWindow(termStart, termEnd, testingEmbedTime("2026-12-01T00:00:00Z"))
	connect.AssertEqual(t, start, termStart)
	connect.AssertEqual(t, end, testingEmbedTime("2027-01-01T01:00:00Z"))

	start, end = NetworkEmbedGrantWindow(termStart, termEnd, testingEmbedTime("2027-01-01T00:00:00Z"))
	connect.AssertEqual(t, start, testingEmbedTime("2027-01-01T00:00:00Z"))
	connect.AssertEqual(t, end, testingEmbedTime("2027-02-01T01:00:00Z"))

	// a term stopped mid-month caps the month's window
	stopped := testingEmbedTime("2027-02-10T00:00:00Z")
	start, end = NetworkEmbedGrantWindow(termStart, stopped, testingEmbedTime("2027-02-01T00:00:00Z"))
	connect.AssertEqual(t, start, testingEmbedTime("2027-02-01T00:00:00Z"))
	connect.AssertEqual(t, end, stopped.Add(EmbedGrantGrace))

	connect.AssertEqual(t, EmbedGrantGrace, time.Hour)
	grace, ok := grantGrace(GrantKindEmbed)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, grace, EmbedGrantGrace)
}

// A month is due once: inside the term, with data to grant, and not yet
// granted. The month already granted, or any month outside the term, is not.
func TestNetworkEmbedGrantDueOncePerMonthInsideTheTerm(t *testing.T) {
	december := testingEmbedTime("2026-12-01T00:00:00Z")
	november := testingEmbedTime("2026-11-01T00:00:00Z")
	grant := &NetworkEmbedGrant{
		MonthlyByteCount: Tib,
		StartTime:        testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:          testingEmbedTime("2027-12-01T00:00:00Z"),
	}
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2026-12-07T18:29:59Z")), false)
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2026-12-07T18:30:00Z")), true)
	grant.CycleStartTime = &november
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2026-12-20T00:00:00Z")), true)
	grant.CycleStartTime = &december
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2026-12-31T23:59:59Z")), false)
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2027-01-01T00:00:00Z")), true)
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2027-12-01T00:00:00Z")), false)
	grant.MonthlyByteCount = 0
	connect.AssertEqual(t, grant.Due(testingEmbedTime("2027-01-01T00:00:00Z")), false)
	var none *NetworkEmbedGrant
	connect.AssertEqual(t, none.Due(testingEmbedTime("2027-01-01T00:00:00Z")), false)
}

// The sweep runs hourly, and at the start of the month when that comes first,
// so a new month's grant starts with the month.
func TestNextNetworkEmbedGrantSweepTimeMeetsTheMonthStart(t *testing.T) {
	connect.AssertEqual(t, NextNetworkEmbedGrantSweepTime(testingEmbedTime("2026-12-07T18:30:00Z")), testingEmbedTime("2026-12-07T19:30:00Z"))
	connect.AssertEqual(t, NextNetworkEmbedGrantSweepTime(testingEmbedTime("2026-12-31T23:15:00Z")), testingEmbedTime("2027-01-01T00:00:00Z"))
	connect.AssertEqual(t, NextNetworkEmbedGrantSweepTime(testingEmbedTime("2026-12-31T23:00:00Z")), testingEmbedTime("2027-01-01T00:00:00Z"))
}

// The previous month's grant leaves the balance summary once the next month's
// starts, as the other recurring grants do; it stays spendable for the grace.
func TestEmbedGrantSupersededByTheNextMonth(t *testing.T) {
	december := &TransferBalance{
		BalanceId: server.NewId(),
		StartTime: testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:   testingEmbedTime("2027-01-01T01:00:00Z"),
		GrantKind: GrantKindEmbed,
	}
	january := &TransferBalance{
		BalanceId: server.NewId(),
		StartTime: testingEmbedTime("2027-01-01T00:00:00Z"),
		EndTime:   testingEmbedTime("2027-02-01T01:00:00Z"),
		GrantKind: GrantKindEmbed,
	}
	superseded := SupersededGrants([]*TransferBalance{december, january})
	connect.AssertEqual(t, superseded[december.BalanceId], true)
	connect.AssertEqual(t, superseded[january.BalanceId], false)
	connect.AssertEqual(t, len(SupersededGrants([]*TransferBalance{december})), 0)
}

func testingEmbedStarterPlan(args NetworkEmbedStarterArgs, now time.Time, grant *NetworkEmbedGrant) *NetworkEmbedStarterPlan {
	plan := &NetworkEmbedStarterPlan{
		Time:          now,
		Args:          args,
		NetworkExists: true,
		ClientLimit:   LimitTopLevelClientIdsPerNetwork,
		Grant:         grant,
	}
	decideNetworkEmbedStarterPlan(plan)
	return plan
}

// A new plan starts its term at the commit and grants the current month at
// once, in full, to the month's end plus the grace.
func TestNetworkEmbedStarterPlanNewGrantsTheMonthAtOnce(t *testing.T) {
	now := testingEmbedTime("2026-12-07T18:30:00Z")
	args := NetworkEmbedStarterArgs{
		NetworkId:        server.NewId(),
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: Tib,
		Months:           12,
		ClientLimit:      100_000,
	}
	plan := testingEmbedStarterPlan(args, now, nil)
	connect.AssertEqual(t, len(plan.Refusals), 0)
	connect.AssertEqual(t, plan.NextGrant.StartTime, now)
	connect.AssertEqual(t, plan.NextGrant.EndTime, testingEmbedTime("2027-12-01T00:00:00Z"))
	connect.AssertEqual(t, plan.NextGrant.MonthlyByteCount, Tib)
	connect.AssertEqual(t, plan.GrantsMonth, true)
	connect.AssertEqual(t, plan.MonthGrantStartTime, now)
	connect.AssertEqual(t, plan.MonthGrantEndTime, testingEmbedTime("2027-01-01T01:00:00Z"))
	connect.AssertEqual(t, len(plan.Digest), 64)
}

// A rerun during the term keeps the term's start, so --months counts from the
// first month, and a month already granted is not granted again: the new
// amount applies from the next month.
func TestNetworkEmbedStarterPlanRerunKeepsTheTermAndTheMonth(t *testing.T) {
	december := testingEmbedTime("2026-12-01T00:00:00Z")
	balanceId := server.NewId()
	grant := &NetworkEmbedGrant{
		NetworkId:        server.NewId(),
		MonthlyByteCount: Tib,
		StartTime:        testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:          testingEmbedTime("2027-12-01T00:00:00Z"),
		CycleStartTime:   &december,
		BalanceId:        &balanceId,
		CreateTime:       testingEmbedTime("2026-12-07T18:30:00Z"),
		UpdateTime:       testingEmbedTime("2026-12-07T18:30:00Z"),
	}
	args := NetworkEmbedStarterArgs{
		NetworkId:        grant.NetworkId,
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: 2 * Tib,
		Months:           24,
		ClientLimit:      100_000,
	}
	plan := testingEmbedStarterPlan(args, testingEmbedTime("2026-12-20T00:00:00Z"), grant)
	connect.AssertEqual(t, len(plan.Refusals), 0)
	connect.AssertEqual(t, plan.NextGrant.StartTime, grant.StartTime)
	connect.AssertEqual(t, plan.NextGrant.EndTime, testingEmbedTime("2028-12-01T00:00:00Z"))
	connect.AssertEqual(t, plan.NextGrant.CycleStartTime, &december)
	connect.AssertEqual(t, plan.GrantsMonth, false)

	// in the next month it is due again
	plan = testingEmbedStarterPlan(args, testingEmbedTime("2027-01-03T00:00:00Z"), grant)
	connect.AssertEqual(t, plan.GrantsMonth, true)
	connect.AssertEqual(t, plan.MonthGrantStartTime, testingEmbedTime("2027-01-01T00:00:00Z"))

	// a term that would already have ended is refused: that is a stop
	args.Months = 1
	plan = testingEmbedStarterPlan(args, testingEmbedTime("2027-01-03T00:00:00Z"), grant)
	connect.AssertEqual(t, len(plan.Refusals), 1)
	connect.AssertEqual(t, plan.Digest, "")
}

// After a term ends, a set starts a new term now; a month the old term
// already granted is still not granted twice.
func TestNetworkEmbedStarterPlanAfterTheTermStartsANewTerm(t *testing.T) {
	december := testingEmbedTime("2026-12-01T00:00:00Z")
	grant := &NetworkEmbedGrant{
		NetworkId:        server.NewId(),
		MonthlyByteCount: Tib,
		StartTime:        testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:          testingEmbedTime("2026-12-10T00:00:00Z"),
		CycleStartTime:   &december,
	}
	args := NetworkEmbedStarterArgs{
		NetworkId:        grant.NetworkId,
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: Tib,
		Months:           3,
		ClientLimit:      1000,
	}
	now := testingEmbedTime("2026-12-15T00:00:00Z")
	plan := testingEmbedStarterPlan(args, now, grant)
	connect.AssertEqual(t, len(plan.Refusals), 0)
	connect.AssertEqual(t, plan.NextGrant.StartTime, now)
	connect.AssertEqual(t, plan.NextGrant.EndTime, testingEmbedTime("2027-03-01T00:00:00Z"))
	connect.AssertEqual(t, plan.GrantsMonth, false)

	now = testingEmbedTime("2027-02-15T00:00:00Z")
	plan = testingEmbedStarterPlan(args, now, grant)
	connect.AssertEqual(t, plan.NextGrant.StartTime, now)
	connect.AssertEqual(t, plan.GrantsMonth, true)
	connect.AssertEqual(t, plan.MonthGrantStartTime, now)
}

// A stop ends a running term now; without one it is refused.
func TestNetworkEmbedStarterPlanStop(t *testing.T) {
	args := NetworkEmbedStarterArgs{NetworkId: server.NewId(), Action: NetworkEmbedStarterStop}
	now := testingEmbedTime("2027-02-15T00:00:00Z")
	plan := testingEmbedStarterPlan(args, now, nil)
	connect.AssertEqual(t, len(plan.Refusals), 1)
	connect.AssertEqual(t, plan.Digest, "")

	grant := &NetworkEmbedGrant{
		NetworkId:        args.NetworkId,
		MonthlyByteCount: Tib,
		StartTime:        testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:          testingEmbedTime("2027-12-01T00:00:00Z"),
	}
	plan = testingEmbedStarterPlan(args, now, grant)
	connect.AssertEqual(t, len(plan.Refusals), 0)
	connect.AssertEqual(t, plan.NextGrant.EndTime, now)
	connect.AssertEqual(t, plan.NextGrant.StartTime, grant.StartTime)
	connect.AssertEqual(t, plan.GrantsMonth, false)
	// the plan's own copy: the read row is unchanged
	connect.AssertEqual(t, grant.EndTime, testingEmbedTime("2027-12-01T00:00:00Z"))

	ended := *grant
	ended.EndTime = testingEmbedTime("2027-01-01T00:00:00Z")
	plan = testingEmbedStarterPlan(args, now, &ended)
	connect.AssertEqual(t, len(plan.Refusals), 1)
}

// Each input is bounded, a missing network is refused, and a show decides
// nothing.
func TestNetworkEmbedStarterPlanRefusals(t *testing.T) {
	now := testingEmbedTime("2026-12-07T18:30:00Z")
	valid := NetworkEmbedStarterArgs{
		NetworkId:        server.NewId(),
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: Tib,
		Months:           12,
		ClientLimit:      100_000,
	}
	for _, mutate := range []func(*NetworkEmbedStarterArgs){
		func(args *NetworkEmbedStarterArgs) { args.MonthlyByteCount = 0 },
		func(args *NetworkEmbedStarterArgs) { args.MonthlyByteCount = MaxNetworkEmbedGrantMonthlyByteCount + 1 },
		func(args *NetworkEmbedStarterArgs) { args.Months = 0 },
		func(args *NetworkEmbedStarterArgs) { args.Months = MaxNetworkEmbedGrantMonths + 1 },
		func(args *NetworkEmbedStarterArgs) { args.ClientLimit = 0 },
		func(args *NetworkEmbedStarterArgs) { args.ClientLimit = MaxNetworkTopLevelClientLimit + 1 },
	} {
		args := valid
		mutate(&args)
		plan := testingEmbedStarterPlan(args, now, nil)
		connect.AssertEqual(t, len(plan.Refusals), 1)
		connect.AssertEqual(t, plan.Digest, "")
	}

	plan := &NetworkEmbedStarterPlan{Time: now, Args: valid}
	decideNetworkEmbedStarterPlan(plan)
	connect.AssertEqual(t, len(plan.Refusals), 1)
	connect.AssertEqual(t, plan.Digest, "")

	show := testingEmbedStarterPlan(NetworkEmbedStarterArgs{NetworkId: valid.NetworkId, Action: NetworkEmbedStarterShow}, now, nil)
	connect.AssertEqual(t, len(show.Refusals), 0)
	connect.AssertEqual(t, show.Digest, "")
	connect.AssertEqual(t, show.NextGrant == nil, true)
}

// The digest is the same for the same inputs and state, at any time in the
// month, and changes with any input, the month, the Embed flag, the client
// allowance, or any field of the allowance row (a grant in between moves its
// month, balance and update time).
func TestNetworkEmbedStarterDigestBindsTheInputsAndTheState(t *testing.T) {
	december := testingEmbedTime("2026-12-01T00:00:00Z")
	balanceId := server.NewId()
	grant := &NetworkEmbedGrant{
		NetworkId:        server.NewId(),
		MonthlyByteCount: Tib,
		StartTime:        testingEmbedTime("2026-12-07T18:30:00Z"),
		EndTime:          testingEmbedTime("2027-12-01T00:00:00Z"),
		CycleStartTime:   &december,
		BalanceId:        &balanceId,
		CreateTime:       testingEmbedTime("2026-12-07T18:30:00Z"),
		UpdateTime:       testingEmbedTime("2026-12-07T18:30:00Z"),
	}
	args := NetworkEmbedStarterArgs{
		NetworkId:        grant.NetworkId,
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: Tib,
		Months:           12,
		ClientLimit:      100_000,
	}
	now := testingEmbedTime("2026-12-20T00:00:00Z")
	base := testingEmbedStarterPlan(args, now, grant).Digest
	connect.AssertEqual(t, testingEmbedStarterPlan(args, testingEmbedTime("2026-12-21T05:00:00Z"), grant).Digest, base)

	digests := map[string]string{"base": base}
	record := func(name string, digest string) {
		for other, seen := range digests {
			if seen == digest {
				t.Fatalf("%s has the digest of %s", name, other)
			}
		}
		digests[name] = digest
	}
	{
		changed := args
		changed.MonthlyByteCount = 2 * Tib
		record("bytes", testingEmbedStarterPlan(changed, now, grant).Digest)
	}
	{
		changed := args
		changed.Months = 13
		record("months", testingEmbedStarterPlan(changed, now, grant).Digest)
	}
	{
		changed := args
		changed.ClientLimit = 50_000
		record("client limit", testingEmbedStarterPlan(changed, now, grant).Digest)
	}
	record("month", testingEmbedStarterPlan(args, testingEmbedTime("2027-01-02T00:00:00Z"), grant).Digest)
	{
		plan := testingEmbedStarterPlan(args, now, grant)
		plan.EmbedEnabled = true
		plan.EmbedEverEnabled = true
		decideNetworkEmbedStarterPlan(plan)
		record("embed", plan.Digest)
	}
	{
		plan := testingEmbedStarterPlan(args, now, grant)
		plan.ClientLimit = 100_000
		plan.ClientLimitOverride = true
		decideNetworkEmbedStarterPlan(plan)
		record("allowance", plan.Digest)
	}
	{
		granted := *grant
		granted.UpdateTime = testingEmbedTime("2026-12-08T00:00:00Z")
		record("update", testingEmbedStarterPlan(args, now, &granted).Digest)
	}
	{
		granted := *grant
		otherBalanceId := server.NewId()
		granted.BalanceId = &otherBalanceId
		record("balance", testingEmbedStarterPlan(args, now, &granted).Digest)
	}
	record("no allowance", testingEmbedStarterPlan(args, now, nil).Digest)
	{
		stop := NetworkEmbedStarterArgs{NetworkId: args.NetworkId, Action: NetworkEmbedStarterStop}
		record("stop", testingEmbedStarterPlan(stop, now, grant).Digest)
	}
}

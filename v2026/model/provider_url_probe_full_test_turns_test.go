package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func testingFullTestAsked(ctx context.Context, now time.Time, settings *ProviderFullTestSettings, clientIds ...server.Id) (asked []server.Id) {
	providers := []ProviderUrlProbeDue{}
	for _, clientId := range clientIds {
		providers = append(providers, ProviderUrlProbeDue{ClientId: clientId})
	}
	markProviderUrlProbeFullTestTurns(ctx, now, providers, settings)
	for _, provider := range providers {
		if provider.FullTest {
			asked = append(asked, provider.ClientId)
		}
	}
	return
}

// The settings with a redis limit that a busy machine keeps: these tests are of
// what is stored, not of how fast.
func testingProviderFullTestSettings() *ProviderFullTestSettings {
	settings := DefaultProviderFullTestSettings()
	settings.RedisTimeout = 10 * time.Second
	return settings
}

func testingFullTestIds(count int) (clientIds []server.Id) {
	for range count {
		clientIds = append(clientIds, server.NewId())
	}
	return
}

// Which claimed turns carry a full test: those of a provider the stage covers,
// whose last full test leaves just the time for every try within the cadence,
// and which was not asked lately. Without a plan none is.
func TestProviderFullTestTurnsOfferedAndDue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		// the limits have a test of their own
		settings.MinuteMultiple = 24 * 60
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		never, fresh, due, notOffered := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, never, fresh, due, notOffered)), 0)

		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, []server.Id{never, fresh, due}, time.Hour, settings), nil)
		edge := settings.Stages[0].Cadence - time.Duration(settings.MaxTryCount)*ProviderUrlProbeRenewalSpacing
		connect.AssertEqual(t, recordProviderFullTest(ctx, fresh, now.Add(-edge+time.Second), providerFullTestMeasured, settings), nil)
		connect.AssertEqual(t, recordProviderFullTest(ctx, due, now.Add(-edge), providerFullTestMeasured, settings), nil)
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 4}, settings), nil)

		connect.AssertEqual(t, testingFullTestAsked(ctx, now, settings, never, fresh, due, notOffered), []server.Id{never, due})
		// not again while the turn may still run
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now.Add(settings.RetryAge-time.Second), settings, never, due)), 0)
		connect.AssertEqual(t, testingFullTestAsked(ctx, now.Add(settings.RetryAge), settings, never, due), []server.Id{never, due})
	})
}

// A minute asks at most its share of the stage, whoever is due.
func TestProviderFullTestTurnsKeepTheMinuteShare(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		// 1,440 providers in 24 hours are one a minute, and three at the most
		clientIds := testingFullTestIds(1440)
		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, clientIds, time.Hour, settings), nil)
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 1440}, settings), nil)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds[:1]...)), 1)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds[1:64]...)), 2)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds[64:128]...)), 0)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now.Add(time.Minute), settings, clientIds[128:192]...)), 3)
	})
}

// A figure is a full test. A turn without one is asked again, and the third in
// a row is the full test; a figure starts the count over. A failed web check
// counts only for a turn that was asked.
func TestProviderFullTestResults(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		settings.MinuteMultiple = 24 * 60
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		clientId := server.NewId()
		tested := func(at time.Time) bool {
			inputs, err := readProviderFullTestInputs(ctx, at, settings)
			connect.AssertEqual(t, err, nil)
			testTime, ok := inputs.clientIdTestTimes[clientId]
			return ok && testTime.Equal(at)
		}
		record := func(at time.Time, result providerFullTestResult) {
			connect.AssertEqual(t, recordProviderFullTest(ctx, clientId, at, result, settings), nil)
		}
		// not asked: ordinary turns of a provider that fails its web checks
		for i := range 2 * settings.MaxTryCount {
			record(now.Add(time.Duration(i)*time.Second), providerFullTestNoWebCheck)
		}
		connect.AssertEqual(t, tested(now.Add(5*time.Second)), false)

		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, []server.Id{clientId}, time.Hour, settings), nil)
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 1}, settings), nil)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientId)), 1)
		record(now.Add(10*time.Second), providerFullTestNoWebCheck)
		record(now.Add(11*time.Second), providerFullTestFailed)
		connect.AssertEqual(t, tested(now.Add(11*time.Second)), false)
		record(now.Add(12*time.Second), providerFullTestMeasured)
		connect.AssertEqual(t, tested(now.Add(12*time.Second)), true)
		record(now.Add(13*time.Second), providerFullTestNoFigure)
		record(now.Add(14*time.Second), providerFullTestFailed)
		connect.AssertEqual(t, tested(now.Add(14*time.Second)), false)
		record(now.Add(15*time.Second), providerFullTestFailed)
		connect.AssertEqual(t, tested(now.Add(15*time.Second)), true)

		// what a day and the last half hour count: the provider's downloads, not
		// failed web checks nor downloads without a verdict
		inputs, err := readProviderFullTestInputs(ctx, now.Add(15*time.Second), settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, inputs.dayCount, int64(4))
		connect.AssertEqual(t, inputs.measuredCount, 1)
		connect.AssertEqual(t, inputs.failedCount, 3)
		// the last figure stays the one before the failed tries
		connect.AssertEqual(t, inputs.clientIdFigureTimes, map[server.Id]time.Time{clientId: now.Add(12 * time.Second)})
	})
}

// The schedule goes from stage to stage by itself: not before a stage's time,
// not with too few providers tested, not in a hold, and not from a stop.
func TestProviderFullTestStagesAdvance(t *testing.T) {
	settings := DefaultProviderFullTestSettings()
	settings.Holds = nil
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	offer, others := testingFullTestIds(20), testingFullTestIds(10)
	inputsAt := func(now time.Time, testedCount int) *providerFullTestInputs {
		inputs := &providerFullTestInputs{
			clientIdTestTimes: map[server.Id]time.Time{},
			// one with a figure in time, one whose last figure is older
			clientIdFigureTimes: map[server.Id]time.Time{
				offer[0]: now.Add(-settings.TargetAge),
				offer[1]: now.Add(-settings.TargetAge - time.Second),
			},
			offerReady:     true,
			offerClientIds: offer,
			allClientIds:   append(append([]server.Id{}, offer...), others...),
		}
		for _, clientId := range inputs.allClientIds[:testedCount] {
			inputs.clientIdTestTimes[clientId] = now.Add(-time.Hour)
		}
		return inputs
	}
	next := func(status ProviderFullTestStatus, now time.Time, inputs *providerFullTestInputs) ProviderFullTestStatus {
		return nextProviderFullTestStatus(status, now, inputs, settings)
	}

	// runs the schedule for duration, as often as it is advanced
	run := func(status ProviderFullTestStatus, duration time.Duration) ProviderFullTestStatus {
		for until := status.UpdateTime.Add(duration); status.UpdateTime.Before(until); {
			now := status.UpdateTime.Add(settings.AdvanceInterval)
			status = next(status, now, inputsAt(now, 20))
		}
		return status
	}

	status := run(ProviderFullTestStatus{StageStartTime: start, PassStartTime: start, UpdateTime: start}, 24*time.Hour-settings.AdvanceInterval)
	connect.AssertEqual(t, status.StageName, "offer_24h")
	now := start.Add(24 * time.Hour)
	// 18 of 20 are under 95 %
	connect.AssertEqual(t, next(status, now, inputsAt(now, 18)).StageName, "offer_24h")
	held := *settings
	held.Holds = []ProviderFullTestHold{{From: now, Until: now.Add(time.Second)}}
	connect.AssertEqual(t, nextProviderFullTestStatus(status, now, inputsAt(now, 19), &held).StageName, "offer_24h")
	connect.AssertEqual(t, nextProviderFullTestStatus(status, now.Add(time.Second), inputsAt(now, 19), &held).StageName, "offer_8h")
	status = next(status, now, inputsAt(now, 19))
	connect.AssertEqual(t, status.StageName, "offer_8h")
	connect.AssertEqual(t, status.StageStartTime, now)
	connect.AssertEqual(t, status.ProviderCount, 20)
	stageStart := now

	// a stop near the end of the stage: it ends once it ran its whole time
	status = run(status, 24*time.Hour-2*settings.AdvanceInterval)
	now = status.UpdateTime.Add(settings.AdvanceInterval)
	behind := inputsAt(now, 20)
	behind.overdueShare = 0.04
	status = next(status, now, behind)
	connect.AssertEqual(t, status.Stop, ProviderFullTestStopOverdue)
	now = now.Add(settings.StopDuration - time.Second)
	status = next(status, now, inputsAt(now, 20))
	connect.AssertEqual(t, status.Stop, ProviderFullTestStopOverdue)
	now = now.Add(time.Second)
	status = next(status, now, inputsAt(now, 20))
	connect.AssertEqual(t, status.Stop, ProviderFullTestStopNone)
	connect.AssertEqual(t, status.StageName, "offer_8h")
	connect.AssertEqual(t, status.StageStartTime, stageStart)
	connect.AssertEqual(t, status.PassStartTime, stageStart)
	connect.AssertEqual(t, status.OverdueDuration, settings.StopDuration)
	now = now.Add(settings.AdvanceInterval)
	status = next(status, now, inputsAt(now, 20))

	// the last stage covers every provider the URL probe admits
	connect.AssertEqual(t, status.StageName, "all_8h")
	connect.AssertEqual(t, status.StageStartTime, now)
	connect.AssertEqual(t, status.OverdueDuration, time.Duration(0))
	connect.AssertEqual(t, status.ProviderCount, 30)
	connect.AssertEqual(t, status.NeverTestedCount, 10)
	connect.AssertEqual(t, status.WithinTargetAge, 20)
	connect.AssertEqual(t, status.FigureWithinTargetAge, 1)
	connect.AssertEqual(t, status.OldestTestAge, time.Hour)
	connect.AssertEqual(t, run(status, 10*24*time.Hour).StageName, "all_8h")
}

// A stage ends after a full pass over its providers, whatever else goes on.
// Web checks fall behind for minutes several times a day without the full
// tests' doing: that stops the pass for as long, and the stage still ends. One
// they stop for longer than it ran does not, nor one whose providers are not
// all tested, however long it lasts. A day whose share is used up early stops
// the pass until the next, for however much of every day. Failed downloads
// start the pass over, and the tests from before them count no more.
func TestProviderFullTestStageEndsAfterAFullPass(t *testing.T) {
	settings := DefaultProviderFullTestSettings()
	settings.Holds = nil
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clientIds := testingFullTestIds(20)
	// how long the first stage lasts, 0 for one that has not ended after 10
	// days. Its providers are tested once a day, all but untestedCount, and
	// change may alter what is read at a time since the start
	stageDuration := func(untestedCount int, change func(time.Duration, *providerFullTestInputs)) time.Duration {
		status := ProviderFullTestStatus{StageStartTime: start, PassStartTime: start, UpdateTime: start}
		for now := start; now.Before(start.Add(10 * 24 * time.Hour)); {
			now = now.Add(settings.AdvanceInterval)
			inputs := &providerFullTestInputs{clientIdTestTimes: map[server.Id]time.Time{}, offerReady: true, offerClientIds: clientIds}
			for i, clientId := range clientIds[untestedCount:] {
				// the i-th at the i-th hour of each day
				testTime := start.Add(time.Duration(i) * time.Hour)
				if days := now.Sub(testTime) / (24 * time.Hour); testTime.Before(now) {
					inputs.clientIdTestTimes[clientId] = testTime.Add(days * 24 * time.Hour)
				}
			}
			change(now.Sub(start), inputs)
			if status = nextProviderFullTestStatus(status, now, inputs, settings); status.StageStartTime.After(start) {
				return status.StageStartTime.Sub(start)
			}
		}
		return 0
	}
	overdueEvery := func(period time.Duration, overdue time.Duration) func(time.Duration, *providerFullTestInputs) {
		return func(at time.Duration, inputs *providerFullTestInputs) {
			if at%period < overdue {
				inputs.overdueShare = 0.05
			}
		}
	}
	failedAt := func(from time.Duration) func(time.Duration, *providerFullTestInputs) {
		return func(at time.Duration, inputs *providerFullTestInputs) {
			if from <= at && at < from+10*time.Minute {
				inputs.measuredCount, inputs.failedCount = 100, 100
				// both at once are the fault
				inputs.overdueShare = 0.05
			}
		}
	}
	nothing := func(time.Duration, *providerFullTestInputs) {}

	connect.AssertEqual(t, stageDuration(0, nothing), 24*time.Hour)
	connect.AssertEqual(t, stageDuration(1, nothing), 24*time.Hour)
	connect.AssertEqual(t, stageDuration(2, nothing), time.Duration(0))
	short := stageDuration(0, overdueEvery(4*time.Hour, 10*time.Minute))
	if short <= 24*time.Hour || 30*time.Hour < short {
		t.Errorf("beside short stops the stage lasts %s", short)
	}
	connect.AssertEqual(t, stageDuration(0, overdueEvery(4*time.Hour, 3*time.Hour)), time.Duration(0))
	// a day's share used up at 10:00 every day, from 12:00 on the first one: 10
	// hours of each of the next two days and 4 of the third
	usedUp := stageDuration(0, func(at time.Duration, inputs *providerFullTestInputs) {
		if 10 <= start.Add(at).Hour() {
			inputs.dayCount = 100
		}
	})
	if usedUp < 63*time.Hour+30*time.Minute || 64*time.Hour+30*time.Minute < usedUp {
		t.Errorf("with a day's share used up early the stage lasts %s", usedUp)
	}
	// the stop itself is 35 minutes, and a pass of 24 hours follows it
	if failed := stageDuration(0, failedAt(20*time.Hour)); failed < 44*time.Hour+30*time.Minute || 45*time.Hour < failed {
		t.Errorf("after failed downloads at the 20th hour the stage lasts %s", failed)
	}

	// tests from before the pass are within the cadence and not of the pass
	status := nextProviderFullTestStatus(ProviderFullTestStatus{PassStartTime: start, RunDuration: 24 * time.Hour, UpdateTime: start.Add(time.Hour)}, start.Add(time.Hour), &providerFullTestInputs{
		clientIdTestTimes: map[server.Id]time.Time{clientIds[0]: start.Add(-time.Second)},
		offerReady:        true,
		offerClientIds:    clientIds[:1],
	}, settings)
	connect.AssertEqual(t, status.StageName, "offer_24h")
	connect.AssertEqual(t, status.WithinCadence, 1)
	connect.AssertEqual(t, status.WithinPass, 0)
}

// The schedule's own dates: no stage begins while the epoch of 2027-01-01
// closes.
func TestProviderFullTestHoldsAroundTheEpochClose(t *testing.T) {
	settings := DefaultProviderFullTestSettings()
	clientId := server.NewId()
	for _, test := range []struct {
		now   time.Time
		stage string
	}{
		{time.Date(2026, 12, 31, 21, 59, 59, 0, time.UTC), "offer_8h"},
		{time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), "offer_24h"},
		{time.Date(2027, 1, 1, 23, 59, 59, 0, time.UTC), "offer_24h"},
		{time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), "offer_8h"},
	} {
		status := nextProviderFullTestStatus(ProviderFullTestStatus{RunDuration: 24 * time.Hour, UpdateTime: test.now}, test.now, &providerFullTestInputs{
			clientIdTestTimes: map[server.Id]time.Time{clientId: test.now},
			offerReady:        true,
			offerClientIds:    []server.Id{clientId},
		}, settings)
		if status.StageName != test.stage {
			t.Errorf("at %s the stage is %s, want %s", test.now, status.StageName, test.stage)
		}
	}
}

// Each reason that stops the schedule, at its bound. Failed downloads and a
// missing offer start the stage's pass over; the others only stop its time.
func TestProviderFullTestStops(t *testing.T) {
	settings := DefaultProviderFullTestSettings()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	offer := testingFullTestIds(4)
	for _, test := range []struct {
		name   string
		change func(*providerFullTestInputs)
		stop   string
		until  time.Time
	}{
		{"nothing", func(*providerFullTestInputs) {}, ProviderFullTestStopNone, time.Time{}},
		{"no offer", func(inputs *providerFullTestInputs) { inputs.offerReady = false }, ProviderFullTestStopOffer, now},
		{"at the overdue bound", func(inputs *providerFullTestInputs) { inputs.overdueShare = 0.03 }, ProviderFullTestStopNone, time.Time{}},
		{"over it", func(inputs *providerFullTestInputs) { inputs.overdueShare = 0.031 }, ProviderFullTestStopOverdue, now.Add(30 * time.Minute)},
		{"at the failure bound", func(inputs *providerFullTestInputs) { inputs.measuredCount, inputs.failedCount = 120, 80 }, ProviderFullTestStopNone, time.Time{}},
		{"over it", func(inputs *providerFullTestInputs) { inputs.measuredCount, inputs.failedCount = 119, 81 }, ProviderFullTestStopFailures, now.Add(30 * time.Minute)},
		{"too few to say", func(inputs *providerFullTestInputs) { inputs.measuredCount, inputs.failedCount = 0, 199 }, ProviderFullTestStopNone, time.Time{}},
		// four providers in 24 hours, and a quarter more
		{"below the day's share", func(inputs *providerFullTestInputs) { inputs.dayCount = 4 }, ProviderFullTestStopNone, time.Time{}},
		{"the day's share", func(inputs *providerFullTestInputs) { inputs.dayCount = 5 }, ProviderFullTestStopDay, time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)},
	} {
		inputs := &providerFullTestInputs{offerReady: true, offerClientIds: offer}
		test.change(inputs)
		passStart, run := now.Add(-time.Hour), time.Hour
		status := nextProviderFullTestStatus(ProviderFullTestStatus{PassStartTime: passStart, RunDuration: run - 5*time.Minute, UpdateTime: now.Add(-5 * time.Minute)}, now, inputs, settings)
		if status.Stop != test.stop || !status.StopUntil.Equal(test.until) {
			t.Errorf("%s: stop %q until %s, want %q until %s", test.name, status.Stop, status.StopUntil, test.stop, test.until)
		}
		if test.stop == ProviderFullTestStopFailures || test.stop == ProviderFullTestStopOffer {
			passStart, run = now, 0
		}
		if !status.PassStartTime.Equal(passStart) || status.RunDuration != run {
			t.Errorf("%s: the pass began at %s and ran %s, want %s and %s", test.name, status.PassStartTime, status.RunDuration, passStart, run)
		}
	}
}

// A stopped schedule asks no turn, and asks again once its reason is gone.
func TestProviderFullTestStopTakesThePlanAway(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		settings.MinuteMultiple = 24 * 60
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		clientIds := testingFullTestIds(3)
		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, clientIds, 24*time.Hour, settings), nil)
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 100, Overdue: 4}, settings), nil)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds...)), 0)
		status, ok, err := GetProviderFullTestStatus(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, status.Stop, ProviderFullTestStopOverdue)

		// a census within the interval changes nothing
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now.Add(settings.AdvanceInterval-time.Second), ProviderUrlProbeFleet{Eligible: 100}, settings), nil)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds...)), 0)
		now = now.Add(settings.StopDuration)
		connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 100}, settings), nil)
		connect.AssertEqual(t, len(testingFullTestAsked(ctx, now, settings, clientIds...)), 3)
	})
}

// A provider whose first tries carry nothing still ends its full test within
// the cadence: turns a renewal spacing apart, the last of which counts.
func TestProviderFullTestLastTryEndsWithinTheCadence(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		// the last stage's cadence, for a provider on offer
		settings.Stages = []ProviderFullTestStage{{Name: "offer_8h", Cadence: 8 * time.Hour}}
		start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		clientId := server.NewId()
		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, []server.Id{clientId}, 24*time.Hour, settings), nil)
		connect.AssertEqual(t, recordProviderFullTest(ctx, clientId, start, providerFullTestMeasured, settings), nil)
		asked := 0
		for now := start.Add(ProviderUrlProbeRenewalSpacing); !now.After(start.Add(settings.Stages[0].Cadence)); now = now.Add(ProviderUrlProbeRenewalSpacing) {
			connect.AssertEqual(t, advanceProviderFullTestPlan(ctx, now, ProviderUrlProbeFleet{Eligible: 1}, settings), nil)
			if len(testingFullTestAsked(ctx, now, settings, clientId)) == 0 {
				continue
			}
			asked += 1
			connect.AssertEqual(t, recordProviderFullTest(ctx, clientId, now, providerFullTestFailed, settings), nil)
		}
		connect.AssertEqual(t, asked, settings.MaxTryCount)
		inputs, err := readProviderFullTestInputs(ctx, start.Add(settings.Stages[0].Cadence), settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, start.Before(inputs.clientIdTestTimes[clientId]), true)
	})
}

// From the export to the claim: a complete export publishes who is on offer,
// and a claim marks those of its turns whose provider is among them.
func TestProviderFullTestMarksTheClaimsOfTheExportsOffer(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Synthetic City", "Synthetic Region", "Synthetic Country", "zz")
		rollup := func(provider *egressTestProvider) {
			testingInsertProviderReliabilityWitness(ctx, provider.clientId)
			now := server.NowUtc()
			UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		}
		offered := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil)
		rollup(offered)
		connect.AssertEqual(t, UpdateClientScores(ctx, time.Hour, 1), nil)
		// admitted to the URL probe since, and in no export yet
		later := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil)
		rollup(later)

		settings := testingProviderFullTestSettings()
		inputs, err := readProviderFullTestInputs(ctx, server.NowUtc(), settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, inputs.offerReady, true)
		connect.AssertEqual(t, inputs.offerClientIds, []server.Id{offered.clientId})
		connect.AssertEqual(t, len(getProviderUrlProbeEligibleClientIds(ctx)), 2)

		connect.AssertEqual(t, AdvanceProviderFullTestPlan(ctx, server.NowUtc(), ProviderUrlProbeFleet{Eligible: 2}), nil)
		marked := map[server.Id]bool{}
		for _, provider := range ClaimProviderUrlProbeDue(ctx, server.NowUtc().Add(time.Second), 10, 0, 1) {
			marked[provider.ClientId] = provider.FullTest
		}
		connect.AssertEqual(t, marked, map[server.Id]bool{offered.clientId: true, later.clientId: false})
	})
}

// Sets of more members than a page, read and written whole: every provider on
// offer once and with its last test, and a new offer that replaces the old.
func TestProviderFullTestSetsLargerThanAPage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := testingProviderFullTestSettings()
		settings.PageCount = 100
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		// over the 128 members that Redis keeps in one piece
		clientIds := testingFullTestIds(1001)
		for _, offer := range [][]server.Id{clientIds, clientIds[500:]} {
			connect.AssertEqual(t, publishProviderFullTestOffer(ctx, offer, time.Hour, settings), nil)
			for _, clientId := range offer {
				connect.AssertEqual(t, recordProviderFullTest(ctx, clientId, now, providerFullTestMeasured, settings), nil)
			}
			inputs, err := readProviderFullTestInputs(ctx, now, settings)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, inputs.offerReady, true)
			connect.AssertEqual(t, len(inputs.offerClientIds), len(offer))
			offered := map[server.Id]bool{}
			for _, clientId := range inputs.offerClientIds {
				offered[clientId] = true
			}
			for _, clientId := range offer {
				connect.AssertEqual(t, offered[clientId], true)
				connect.AssertEqual(t, inputs.clientIdTestTimes[clientId], now)
				connect.AssertEqual(t, inputs.clientIdFigureTimes[clientId], now)
			}
		}
	})
}

// The zero-carry judge's whole-day check against the database
// (provider_zero_carry.go, readProviderZeroCarryWholeDay): a provider whose
// day of contracts outgrows the confirming read's bounds is judged on its
// whole day, in a statement of its own, under the same rule.
//
// The root cause these pin: the confirming read searched at most
// OlderSearchLimit contracts past its read limit, and a search that reached
// that bound made no verdict, so a zombie that closed more contracts a day
// than the read limit and the bound together (old builds on Main closed
// 12,700 to 16,000 a day in December 2026, against 3,000) was never excluded,
// however many client networks its empty contracts came from. And the search
// past the read limit cleared a provider on any byte, so a few noise
// contracts kept a zombie whose newest contracts were held to a 1 KiB floor.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The judge's bounds scaled down: a read of 25 contracts and a search of 10
// past it, so a day of some 70 contracts is past both, as a day of 16,000 is
// past 3,000 on Main. The whole-day bound and the checks per run are the
// defaults.
func zeroCarryWholeDayTestSettings() *ProviderZeroCarrySettings {
	settings := zeroCarryTestSettings()
	settings.ContractReadLimit = 25
	settings.OlderSearchLimit = 10
	return settings
}

// A busy day of empty contracts whose clients all tried to send: from each
// network, newestPerNetwork closed half an hour ago and olderPerNetwork five
// hours ago.
func zeroCarryWholeDayTestBusyDay(
	ctx context.Context,
	t testing.TB,
	provider *egressTestProvider,
	networkIds []server.Id,
	newestPerNetwork int,
	olderPerNetwork int,
) {
	t.Helper()
	zeroCarryTestContractsWith(ctx, t, provider, networkIds, newestPerNetwork, zeroCarryTestContract{closedAgo: 30 * time.Minute, sourceReport: "unacked"})
	zeroCarryTestContractsWith(ctx, t, provider, networkIds, olderPerNetwork, zeroCarryTestContract{closedAgo: 5 * time.Hour, sourceReport: "unacked"})
}

// The whole-day counts of a judgement with only the given outcomes nonzero.
func zeroCarryWholeDayTestCounts(nonzero map[string]int) map[string]int {
	counts := map[string]int{}
	for _, outcome := range ProviderZeroCarryWholeDayOutcomes {
		counts[outcome] = nonzero[outcome]
	}
	return counts
}

// A zombie busier than the confirming read's bounds, whose empty contracts
// come from three networks two weeks old, is excluded: its whole day carried
// nothing. Before the whole-day check its search reached its bound, and it
// was kept as too busy to confirm whatever its day held.
func TestZeroCarryWholeDayCheckExcludesTheBusyZombie(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Rustavi", "Kvemo Kartli", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()

		// 30 contracts past the read limit, and 42 more five hours ago, past
		// the confirming read's search of 10
		zombie := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryWholeDayTestBusyDay(ctx, t, zombie, zeroCarryTestNetworks(ctx, 3), 10, 14)
		egressTestPasses(ctx, t)

		judgement := JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		if !zeroCarryTestHeld(ctx, zombie) {
			t.Fatal("a zombie busier than the confirming read's bounds holds no verdict")
		}
		connect.AssertEqual(t, judgement.ConfirmedCount, 1)
		connect.AssertEqual(t, judgement.KeptCappedCount, 1)
		connect.AssertEqual(t, judgement.Created, 1)
		verdict := GetProviderZeroCarryVerdict(ctx, zombie.clientId, server.NowUtc())
		if verdict == nil || verdict.ContractCount != 25 || verdict.NetworkCount != 3 || verdict.CarriedByteCount != 0 {
			t.Fatalf("the busy zombie's verdict counts %+v", verdict)
		}
		// the one whole-day check made it
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(map[string]int{ProviderZeroCarryWholeDayVerdict: 1}))
		// the contracts read: the evidence read's 25, the confirming read's 25
		// and the 10 its search examined, and the whole-day check's 25 and the
		// 42 its search examined, the rest of the day
		connect.AssertEqual(t, judgement.ContractRowCount, 25+25+10+25+42)
	})
}

// A provider as busy whose day carried is kept: one contract that carried
// 50 KB ten hours ago, past the confirming read's search, or a single byte
// for a network a day short of two weeks old, which keeps the provider under
// the 1 KiB floor that holds older networks' contracts.
func TestZeroCarryWholeDayCheckKeepsABusyProviderThatCarried(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Batumi", "Adjara", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()

		carried := zeroCarryTestCandidate(ctx, t, city)
		carriedNetworks := zeroCarryTestNetworks(ctx, 3)
		zeroCarryWholeDayTestBusyDay(ctx, t, carried, carriedNetworks, 10, 14)
		zeroCarryTestContracts(ctx, t, carried, carriedNetworks[:1], 1, 50*1024, 10*time.Hour)

		oneByte := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryWholeDayTestBusyDay(ctx, t, oneByte, zeroCarryTestNetworks(ctx, 3), 10, 14)
		young := zeroCarryTestNetworksCreated(ctx, 1, server.NowUtc().Add(-ProviderZeroCarryMinNetworkAge+24*time.Hour))
		zeroCarryTestContracts(ctx, t, oneByte, young, 1, 1, 10*time.Hour)
		egressTestPasses(ctx, t)

		judgement := JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		if zeroCarryTestHeld(ctx, carried) {
			t.Error("a busy provider that carried 50 KB that day is zero-carry")
		}
		if zeroCarryTestHeld(ctx, oneByte) {
			t.Error("a busy provider that carried a byte that day is zero-carry")
		}
		connect.AssertEqual(t, judgement.ConfirmedCount, 2)
		connect.AssertEqual(t, judgement.Created, 0)
		// each was checked on its whole day, which found what it carried
		connect.AssertEqual(t, judgement.KeptCappedCount, 2)
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(map[string]int{ProviderZeroCarryWholeDayOlderCarried: 2}))
	})
}

// The framing protection holds for a busy provider: however many empty
// contracts its day holds, a verdict needs ProviderZeroCarryMinNetworks
// client networks two weeks old. Thousands of contracts from two networks,
// or from two and a network a day short of two weeks, exclude no one: not
// through the judge, and not through the whole-day check's own evidence,
// which applies the same rule.
func TestZeroCarryWholeDayCheckNeedsTheNetworkRule(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Kutaisi", "Imereti", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()
		young := func(n int) []server.Id {
			return zeroCarryTestNetworksCreated(ctx, n, server.NowUtc().Add(-ProviderZeroCarryMinNetworkAge+24*time.Hour))
		}

		// 70 empty contracts from two networks two weeks old
		twoNetworks := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryWholeDayTestBusyDay(ctx, t, twoNetworks, zeroCarryTestNetworks(ctx, 2), 15, 20)
		// 72 from two such networks and one a day short of two weeks
		youngThird := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryWholeDayTestBusyDay(ctx, t, youngThird, append(zeroCarryTestNetworks(ctx, 2), young(1)...), 10, 14)
		egressTestPasses(ctx, t)

		judgement := JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		if zeroCarryTestHeld(ctx, twoNetworks) {
			t.Error("a busy provider is zero-carry on two networks")
		}
		if zeroCarryTestHeld(ctx, youngThird) {
			t.Error("a busy provider is zero-carry on two networks and a young one")
		}
		connect.AssertEqual(t, judgement.Created, 0)
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(nil))

		// the whole-day check, asked directly, reads both days whole and
		// finds nothing carried, and still makes no verdict on two networks
		for name, provider := range map[string]*egressTestProvider{"two networks": twoNetworks, "a young third": youngThird} {
			evidence, complete := readProviderZeroCarryWholeDay(ctx, server.NowUtc(), providerZeroCarryPageRow{clientId: provider.clientId, candidate: true}, settings)
			if !complete || evidence.NetworkCount != 2 || evidence.OlderCarried || evidence.OlderCapped || evidence.ZeroCarry() ||
				providerZeroCarryWholeDayOutcome(evidence, false) != ProviderZeroCarryWholeDayIdle {
				t.Errorf("%s: the whole-day check read %+v (complete %t)", name, evidence, complete)
			}
		}
	})
}

// A run makes at most WholeDayCheckLimit whole-day checks; a capped provider
// past them is deferred, counted as such, and checked on the pass's next run
// that reaches it.
func TestZeroCarryWholeDayChecksAreBoundedPerRun(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Gori", "Shida Kartli", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()
		settings.WholeDayCheckLimit = 1

		zombies := []*egressTestProvider{}
		for range 2 {
			zombie := zeroCarryTestCandidate(ctx, t, city)
			zeroCarryWholeDayTestBusyDay(ctx, t, zombie, zeroCarryTestNetworks(ctx, 3), 10, 14)
			zombies = append(zombies, zombie)
		}
		egressTestPasses(ctx, t)
		held := func() int {
			count := 0
			for _, zombie := range zombies {
				if zeroCarryTestHeld(ctx, zombie) {
					count += 1
				}
			}
			return count
		}

		judgement := JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		connect.AssertEqual(t, judgement.KeptCappedCount, 2)
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(map[string]int{
			ProviderZeroCarryWholeDayVerdict:  1,
			ProviderZeroCarryWholeDayDeferred: 1,
		}))
		connect.AssertEqual(t, judgement.Created, 1)
		connect.AssertEqual(t, held(), 1)

		// the next pass skips the excluded one and checks the deferred one
		judgement = JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(map[string]int{ProviderZeroCarryWholeDayVerdict: 1}))
		connect.AssertEqual(t, judgement.Created, 1)
		connect.AssertEqual(t, held(), 2)
	})
}

// A whole-day check whose statement runs past the statement timeout makes no
// verdict and ends nothing else: here another transaction holds a lock the
// statement needs until the check returns, so the statement waits past its
// timeout whatever the machine's speed. The pooled connection is reused at
// once, and once the lock is gone the same check reads the day whole.
func TestZeroCarryWholeDayCheckPastItsTimeoutMakesNoVerdict(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Zugdidi", "Samegrelo", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()
		settings.StatementTimeout = 200 * time.Millisecond

		zombie := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryWholeDayTestBusyDay(ctx, t, zombie, zeroCarryTestNetworks(ctx, 3), 10, 14)
		candidate := providerZeroCarryPageRow{clientId: zombie.clientId, candidate: true}

		locked := make(chan struct{})
		release := make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE contract_close_report_evidence IN ACCESS EXCLUSIVE MODE`))
				close(locked)
				<-release
			}, server.OptNoRetry())
		}()
		<-locked
		evidence, complete := readProviderZeroCarryWholeDay(ctx, server.NowUtc(), candidate, settings)
		close(release)
		<-holderDone
		if complete || evidence.ZeroCarry() || providerZeroCarryWholeDayOutcome(evidence, !complete) != ProviderZeroCarryWholeDayTimeout {
			t.Fatalf("a whole-day check past its timeout read %+v (complete %t)", evidence, complete)
		}

		evidence, complete = readProviderZeroCarryWholeDay(ctx, server.NowUtc(), candidate, settings)
		if !complete || !evidence.ZeroCarry() || evidence.OlderExaminedCount != 42 {
			t.Fatalf("the whole-day check after the lock read %+v (complete %t)", evidence, complete)
		}
	})
}

// The rest of the day is held to the floor the newest contracts' sum is held
// to (owner 2026-12-10: "Same 1 KiB floor"): past the read limit a contract
// of a network two weeks old that carried under 1 KiB is noise, and only one
// of 1 KiB or more keeps the provider. A provider whose whole day holds only
// contracts under 1 KiB is excluded, busy or not; one with a contract of
// 1 KiB or more anywhere in its day is kept, and a network under two weeks
// old keeps it with any byte.
func TestZeroCarryRestOfTheDayIsHeldToTheOneKibFloor(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Telavi", "Kakheti", "Georgia", "ge")
		settings := zeroCarryWholeDayTestSettings()
		floor := ProviderZeroCarryMaxCarriedByteCount
		young := func() []server.Id {
			return zeroCarryTestNetworksCreated(ctx, 1, server.NowUtc().Add(-ProviderZeroCarryMinNetworkAge+24*time.Hour))
		}
		// 30 empty contracts half an hour ago, past the read limit of 25: a
		// day the confirming read searches whole when little else is in it
		quietDay := func(provider *egressTestProvider, networkIds []server.Id) {
			zeroCarryTestContractsWith(ctx, t, provider, networkIds, 10, zeroCarryTestContract{closedAgo: 30 * time.Minute, sourceReport: "unacked"})
		}

		// under the floor: three contracts of 1 KiB less a byte ten hours
		// ago, past a busy day, which only the whole-day check reaches, and
		// past a quiet day, which the confirming read's search reaches
		busyNoise := zeroCarryTestCandidate(ctx, t, city)
		busyNoiseNetworks := zeroCarryTestNetworks(ctx, 3)
		zeroCarryWholeDayTestBusyDay(ctx, t, busyNoise, busyNoiseNetworks, 10, 14)
		zeroCarryTestContracts(ctx, t, busyNoise, busyNoiseNetworks, 1, floor-1, 10*time.Hour)
		quietNoise := zeroCarryTestCandidate(ctx, t, city)
		quietNoiseNetworks := zeroCarryTestNetworks(ctx, 3)
		quietDay(quietNoise, quietNoiseNetworks)
		zeroCarryTestContracts(ctx, t, quietNoise, quietNoiseNetworks, 1, floor-1, 10*time.Hour)

		// at the floor: the busy day with one contract of exactly 1 KiB eleven
		// hours ago, past its noise, and the quiet day with one ten hours ago
		busyKib := zeroCarryTestCandidate(ctx, t, city)
		busyKibNetworks := zeroCarryTestNetworks(ctx, 3)
		zeroCarryWholeDayTestBusyDay(ctx, t, busyKib, busyKibNetworks, 10, 14)
		zeroCarryTestContracts(ctx, t, busyKib, busyKibNetworks, 1, floor-1, 10*time.Hour)
		zeroCarryTestContracts(ctx, t, busyKib, busyKibNetworks[:1], 1, floor, 11*time.Hour)
		quietKib := zeroCarryTestCandidate(ctx, t, city)
		quietKibNetworks := zeroCarryTestNetworks(ctx, 3)
		quietDay(quietKib, quietKibNetworks)
		zeroCarryTestContracts(ctx, t, quietKib, quietKibNetworks[:1], 1, floor, 10*time.Hour)
		// 2 KiB among the newest contracts, past their sum's floor
		newestKib := zeroCarryTestCandidate(ctx, t, city)
		newestKibNetworks := zeroCarryTestNetworks(ctx, 3)
		quietDay(newestKib, newestKibNetworks)
		zeroCarryTestContracts(ctx, t, newestKib, newestKibNetworks[:1], 1, 2*floor, 20*time.Minute)
		// one byte ten hours ago, for a network a day short of two weeks old
		quietYoung := zeroCarryTestCandidate(ctx, t, city)
		quietDay(quietYoung, zeroCarryTestNetworks(ctx, 3))
		zeroCarryTestContracts(ctx, t, quietYoung, young(), 1, 1, 10*time.Hour)
		egressTestPasses(ctx, t)

		judgement := JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, settings)
		for name, provider := range map[string]*egressTestProvider{"busy": busyNoise, "quiet": quietNoise} {
			if !zeroCarryTestHeld(ctx, provider) {
				t.Errorf("a %s provider whose day holds only contracts under 1 KiB holds no verdict", name)
			}
		}
		for name, provider := range map[string]*egressTestProvider{
			"busy provider with 1 KiB in its day":            busyKib,
			"quiet provider with 1 KiB in its day":           quietKib,
			"provider with 2 KiB among its newest contracts": newestKib,
			"provider with a byte for a young network":       quietYoung,
		} {
			if zeroCarryTestHeld(ctx, provider) {
				t.Errorf("a %s is zero-carry", name)
			}
		}
		connect.AssertEqual(t, judgement.Created, 2)
		// the busy days were checked whole: the noise made a verdict, the
		// kilobyte kept its provider
		connect.AssertEqual(t, judgement.WholeDayCounts, zeroCarryWholeDayTestCounts(map[string]int{
			ProviderZeroCarryWholeDayVerdict:      1,
			ProviderZeroCarryWholeDayOlderCarried: 1,
		}))
	})
}

//go:build sidecar_pending

package model

// What a plan stores with us without credit (network_storage_included.go; owner decision 1341), on the tables of MG2,
// MG6 and MG-C1: the amount of every plan, what lies above it alone in the hourly sample, and no refusal at or under it
// with a balance of zero.

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

const (
	testStorageIncludedGb     = int64(1_000_000_000)
	testStorageIncludedPro    = 10 * testStorageIncludedGb
	testStorageIncludedNoPlan = int64(256 << 20)
)

// Has the plans include what they are sold with, a Team made before seats were sold 200 GB.
func testingStorageIncluded(t testing.TB) {
	t.Helper()
	t.Cleanup(testingSetTeamProConfig())
	t.Cleanup(Testing_SetNetworkStorageIncluded(testStorageIncludedPro, testStorageIncludedNoPlan))
	t.Cleanup(Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{quotaStorageLimitKey: 200 * testStorageIncludedGb}))
}

// A network whose log is with us.
func testingStorageIncludedNetwork(t testing.TB, ctx context.Context) server.Id {
	t.Helper()
	networkId := testingSidecarLimitNetwork(t, ctx)
	server.Tx(ctx, func(tx server.PgTx) {
		holdNetworkLogInTx(ctx, tx, networkId, server.NowUtc())
	})
	return networkId
}

// Pro, running or ended.
func testingStorageIncludedPro(ctx context.Context, networkId server.Id, running bool) {
	now := server.NowUtc()
	end := now.Add(30 * 24 * time.Hour)
	if !running {
		end = now.Add(-time.Hour)
	}
	testingAddProSubscriptionBalance(ctx, networkId, now.Add(-31*24*time.Hour), end)
}

// A Team whose subscriptions hold the seats of each count; none is one made before seats were sold.
func testingStorageIncludedTeam(t testing.TB, ctx context.Context, seatCounts ...int64) (networkId server.Id, seats []*TeamSeat) {
	t.Helper()
	networkId = testingCreateTeamNetwork(t, ctx)
	start, end := testingTeamPeriod()
	testingAddTeamGrant(t, ctx, networkId, start, end)
	for i, seatCount := range seatCounts {
		seat := &TeamSeat{
			Market:          SubscriptionMarketStripe,
			SubscriptionRef: "sub_included_" + networkId.String() + string(rune('a'+i)),
			NetworkId:       networkId,
			SeatCount:       seatCount,
			NextSeatCount:   seatCount,
			Renews:          true,
			StartTime:       start,
			PeriodStartTime: start,
			PeriodEndTime:   end,
		}
		testingStorageIncludedPutSeat(t, ctx, seat)
		seats = append(seats, seat)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		holdNetworkLogInTx(ctx, tx, networkId, server.NowUtc())
	})
	return
}

func testingStorageIncludedPutSeat(t testing.TB, ctx context.Context, seat *TeamSeat) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		connect.AssertEqual(t, PutTeamSeatInTx(ctx, tx, seat), nil)
	})
}

// The network as a device, the hourly sample and evs see it.
type testStorageIncludedRead struct {
	// the limits answer's storage_included
	included int64
	// the bytes the hour is charged for, 0 where the sample does not name the network
	sampled int64
	refusal *sidecar.QuotaRefusal
}

func testingStorageIncludedRead(t testing.TB, ctx context.Context, networkId server.Id) *testStorageIncludedRead {
	t.Helper()
	NetworkTierOfFresh(ctx, networkId)
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	limits := NetworkQuotaLimits(ctx, networkId)
	if limits.StorageHosted == nil || !*limits.StorageHosted {
		t.Fatalf("its storage is not with us: %+v", limits)
	}
	sampled, named := testingStoragePlanSampled(t, ctx, networkId)
	if named && sampled <= 0 {
		t.Fatalf("the sample names a network at %d bytes", sampled)
	}
	return &testStorageIncludedRead{
		included: limits.StorageIncluded,
		sampled:  sampled,
		refusal:  testingOverLimit(t, ctx).StorageNetworkIdRefusals[connect.Id(networkId)],
	}
}

// Fails unless the network stores storedByteCount with included of them included, the rest charged, and is refused as
// refused says.
func requireStorageIncluded(t testing.TB, ctx context.Context, name string, networkId server.Id, storedByteCount int64, included int64, refused bool) {
	t.Helper()
	testingStorageChargeStored(ctx, networkId, storedByteCount)
	read := testingStorageIncludedRead(t, ctx, networkId)
	above := max(0, storedByteCount-included)
	if included == proSidecarLimitNone {
		above = 0
	}
	if read.included != included || read.sampled != above || (read.refusal != nil) != refused {
		t.Errorf("%s, %d stored: %d included, %d charged, refusal %+v; want %d, %d and refused %t",
			name, storedByteCount, read.included, read.sampled, read.refusal, included, above, refused)
	}
	if state := testingNetworkQuotaState(t, ctx, networkId); state.StoredByteCount != storedByteCount {
		t.Errorf("%s: %d bytes are left of %d", name, state.StoredByteCount, storedByteCount)
	}
	credit, err := ReadNetworkStorageCredit(ctx, networkId, 0, 0)
	connect.AssertEqual(t, err, nil)
	if !credit.Paid {
		included = 0
	}
	requireStorageBundle(t, ctx, name, networkId, storedByteCount, included, read.sampled)
}

// Fails unless a network that neither a plan nor credit pays for, and that a plan's end or its move names, stores
// storedByteCount and may add no file and no mail, however little that is: evs refuses it, its devices read no room, and
// the hour charges what lies above NoPlanByteCount as ever.
func requireStorageUnpaid(t testing.TB, ctx context.Context, name string, networkId server.Id, storedByteCount int64) {
	t.Helper()
	testingStorageChargeStored(ctx, networkId, storedByteCount)
	_, err := RunNetworkPlanEndPass(ctx, server.NowUtc(), nil, nil, nil)
	connect.AssertEqual(t, err, nil)
	read := testingStorageIncludedRead(t, ctx, networkId)
	if above := max(0, storedByteCount-testStorageIncludedNoPlan); read.refusal == nil || !read.refusal.Upgrade || read.included != 0 || read.sampled != above {
		t.Errorf("%s, %d stored: %d included, %d charged, refusal %+v; want none, %d and refused",
			name, storedByteCount, read.included, read.sampled, read.refusal, above)
	}
	if storedByteCount <= testStorageIncludedNoPlan && read.refusal != nil {
		connect.AssertEqual(t, *read.refusal, *networkStorageSuspendedRefusal(storedByteCount))
	}
	if state := testingNetworkQuotaState(t, ctx, networkId); state.StoredByteCount != storedByteCount {
		t.Errorf("%s: %d bytes are left of %d", name, state.StoredByteCount, storedByteCount)
	}
}

// Fails unless the balance's bar begins with storedByteCount of included, and the hour charges the bytes above them, sampled,
// and no other. A network whose included is 0 or has no end has no such part.
func requireStorageBundle(t testing.TB, ctx context.Context, name string, networkId server.Id, storedByteCount int64, included int64, sampled int64) {
	t.Helper()
	bundle, err := ReadNetworkStorageBundle(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	if included <= 0 {
		if bundle != nil {
			t.Errorf("%s: the balance begins with storage: %+v", name, bundle)
		}
		return
	}
	ledger := sidecarmodel.DefaultComputeLedgerSettings()
	want := NetworkStorageBundle{
		IncludedByteCount: included, HeldByteCount: storedByteCount, MonthNanoUsd: ledger.StorageNanoUsd(included, ledger.StorageMonthTime),
	}
	if bundle == nil || *bundle != want {
		t.Errorf("%s, %d stored: the balance begins with %+v, want %+v", name, storedByteCount, bundle, want)
		return
	}
	if charged := max(0, bundle.HeldByteCount-bundle.IncludedByteCount); charged != sampled {
		t.Errorf("%s: %d bytes above the included ones, and the hour charges %d", name, charged, sampled)
	}
}

// Every plan at no credit at all: one byte, the amount itself and one byte more. A network without a compute account, as
// a new Team is, and one whose account holds zero read the same.
func TestStorageIncludedByPlanWithoutCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)

		pro := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, pro, true)
		proEnded := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, proEnded, false)
		compute := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, compute, true)
		testingStorageChargeTier(ctx, compute, sidecarmodel.ComputeTierStateActive)
		// a payment tried again past the day of grace of its Pro: the tier reads free and the plan stands
		retried := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, retried, false)
		testingStorageChargeTier(ctx, retried, sidecarmodel.ComputeTierStateRetry)
		computeEnded := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, computeEnded, false)
		testingStorageChargeTier(ctx, computeEnded, sidecarmodel.ComputeTierStateEnded)
		team, _ := testingStorageIncludedTeam(t, ctx, 3)
		// Pro beside a Team adds nothing
		teamAndPro, _ := testingStorageIncludedTeam(t, ctx, 3, 2)
		testingStorageIncludedPro(ctx, teamAndPro, true)
		teamBeforeSeats, _ := testingStorageIncludedTeam(t, ctx)
		// its log came here from its own device, and nobody paid
		arrived := testingStorageIncludedNetwork(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_log_arrival (network_id, move_id, state, state_time) VALUES ($1, $2, 3, $3)
			`, arrived, server.NewId(), server.NowUtc()))
		})
		own := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, own, true)
		connect.AssertEqual(t, SetNetworkSidecarLimit(ctx, own, quotaStorageLimitKey, 50*testStorageIncludedGb, "storage included test"), nil)

		for _, plan := range []struct {
			name      string
			networkId server.Id
			included  int64
			paid      bool
		}{
			{name: "Pro", networkId: pro, included: testStorageIncludedPro, paid: true},
			{name: "Pro that ended", networkId: proEnded, included: testStorageIncludedNoPlan},
			{name: "a compute plan", networkId: compute, included: testStorageIncludedPro, paid: true},
			{name: "a compute plan whose payment is tried again", networkId: retried, included: testStorageIncludedPro, paid: true},
			{name: "a compute plan that ended", networkId: computeEnded, included: testStorageIncludedNoPlan},
			{name: "a Team of 3 seats", networkId: team, included: 3 * testStorageIncludedPro, paid: true},
			{name: "a Team of 3 and 2 seats beside Pro", networkId: teamAndPro, included: 5 * testStorageIncludedPro, paid: true},
			{name: "a Team from before the seats", networkId: teamBeforeSeats, included: 200 * testStorageIncludedGb, paid: true},
			{name: "a moved log and no plan", networkId: arrived, included: testStorageIncludedNoPlan},
			{name: "a row of its own", networkId: own, included: 50 * testStorageIncludedGb, paid: true},
		} {
			for _, account := range []bool{false, true} {
				name := plan.name
				if account {
					testingStorageChargeAccount(ctx, plan.networkId, sidecarmodel.ComputeAccountStateActive)
					name += ", a balance of zero"
				}
				if !plan.paid {
					for _, storedByteCount := range []int64{1, plan.included - 1, plan.included, plan.included + 1} {
						requireStorageUnpaid(t, ctx, name, plan.networkId, storedByteCount)
					}
					continue
				}
				requireStorageIncluded(t, ctx, name, plan.networkId, 0, plan.included, false)
				requireStorageIncluded(t, ctx, name, plan.networkId, 1, plan.included, false)
				requireStorageIncluded(t, ctx, name, plan.networkId, plan.included-1, plan.included, false)
				requireStorageIncluded(t, ctx, name, plan.networkId, plan.included, plan.included, false)
				requireStorageIncluded(t, ctx, name, plan.networkId, plan.included+1, plan.included, true)
			}
			credit, err := ReadNetworkStorageCredit(ctx, plan.networkId, 0, 0)
			connect.AssertEqual(t, err, nil)
			if credit.Paid != plan.paid || credit.IncludedByteCount != plan.included || credit.StoredByteCount != plan.included+1 ||
				credit.MissingNanoUsd != 1 || credit.RoomByteCount != 0 {
				t.Errorf("%s: %+v", plan.name, credit)
			}
		}
		// the pool is what the tier answers for the seats
		connect.AssertEqual(t, Pro().TeamTierFor(5).Sidecar.Limit(quotaStorageLimitKey), 5*testStorageIncludedPro)
	})
}

// Two networks the amounts do not reach: one whose own row sets no end, and one whose log our servers held before
// networks kept their own and that never paid, which stays as it was (owner decision 1188). Neither is charged or
// refused, whatever it stores.
func TestStorageIncludedWithoutEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		own := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, own, true)
		connect.AssertEqual(t, SetNetworkSidecarLimit(ctx, own, quotaStorageLimitKey, proSidecarLimitNone, "storage included test"), nil)
		requireStorageIncluded(t, ctx, "a row without an end", own, 900*testStorageIncludedGb, proSidecarLimitNone, false)
		credit, err := ReadNetworkStorageCredit(ctx, own, 900*testStorageIncludedGb, 0)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *credit, NetworkStorageCredit{
			Paid: true, StoredByteCount: 900 * testStorageIncludedGb, IncludedByteCount: proSidecarLimitNone, RoomByteCount: math.MaxInt64,
		})
		held := testingStorageIncludedNetwork(t, ctx)
		requireStorageIncluded(t, ctx, "a log held before", held, 900*testStorageIncludedGb, proSidecarLimitNone, false)
	})
}

// A network that keeps its own storage has the included storage once it may move here, at nothing used whatever of it lies
// with us and no credit pays for; before that, without a plan and where the plan includes none it has no such part.
func TestStorageBundleOfANetworkThatKeepsItsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
		pro := testingSidecarLimitNetwork(t, ctx)
		testingStorageIncludedPro(ctx, pro, true)
		community := testingSidecarLimitNetwork(t, ctx)
		for _, open := range []bool{false, true} {
			restore := server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  storage_move: {enabled: %t}\n", open))
			included := int64(0)
			if open {
				included = testStorageIncludedPro
			}
			for _, networkId := range []server.Id{pro, community} {
				NetworkTierOfFresh(ctx, networkId)
				networkDowngradeGraceSnapshotLocal.forget(networkId)
			}
			requireStorageBundle(t, ctx, fmt.Sprintf("Pro, the move open %t", open), pro, 0, included, 0)
			requireStorageBundle(t, ctx, fmt.Sprintf("no plan, the move open %t", open), community, 0, 0, 0)
			restore()
		}

		// what lies here of a log that is with its own devices is on no credit, so it uses nothing of the included bytes
		restore := server.Testing_PushSidecarConfig("sidecar:\n  storage_move: {enabled: true}\n")
		testingStorageChargeStored(ctx, pro, 4*testStorageIncludedGb)
		if _, named := testingStoragePlanSampled(t, ctx, pro); named {
			t.Errorf("the hour charges a network that keeps its own storage")
		}
		requireStorageBundle(t, ctx, "Pro with bytes no credit pays for", pro, 0, testStorageIncludedPro, 0)
		restore()

		// its log is here: the move matters no more
		server.Tx(ctx, func(tx server.PgTx) {
			holdNetworkLogInTx(ctx, tx, pro, server.NowUtc())
		})
		networkDowngradeGraceSnapshotLocal.forget(pro)
		requireStorageIncluded(t, ctx, "Pro after its move", pro, 4*testStorageIncludedGb, testStorageIncludedPro, false)
		requireStorageIncluded(t, ctx, "Pro after its move", pro, 0, testStorageIncludedPro, false)

		t.Cleanup(Testing_SetNetworkStorageIncluded(0, testStorageIncludedNoPlan))
		requireStorageBundle(t, ctx, "a plan that includes none", pro, 0, 0, 0)
	})
}

// A debt that suspended the account, or credit that went for something else, refuses nothing at or under the amount and
// no reserve is asked of it; above it the store is read-only, as it was, until a payment covers the part above.
func TestStorageIncludedWhateverTheAccountOwes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		networkId := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, networkId, true)
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateSuspended)
		testingStorageChargeSettled(ctx, networkId, -5_000_000_000)
		requireStorageIncluded(t, ctx, "suspended", networkId, testStorageIncludedPro, testStorageIncludedPro, false)
		requireStorageIncluded(t, ctx, "suspended", networkId, testStorageIncludedPro+testStorageIncludedGb, testStorageIncludedPro, true)
		refusal := testingStorageIncludedRead(t, ctx, networkId).refusal
		connect.AssertEqual(t, refusal.LimitKey, quotaStorageLimitKey)
		credit, err := ReadNetworkStorageCredit(ctx, networkId, 0, 0)
		connect.AssertEqual(t, err, nil)
		ledger := sidecarmodel.DefaultComputeLedgerSettings()
		target := ledger.StorageRetentionTargetNanoUsd(testStorageIncludedGb)
		connect.AssertEqual(t, credit.MissingNanoUsd, target+5_000_000_000)
		connect.AssertEqual(t, credit.RoomByteCount, int64(0))

		// a reserve that an hour left unfunded, for 40 GB above the amount
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeSettled(ctx, networkId, 0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_reserve (
					reserve_id, kind, period_start, network_id, amount_nano_usd, target_nano_usd, held_bytes, drawn_nano_usd, source, renew
				)
				VALUES ($1, $2, now(), $3, 0, $4, $5, 0, $6, false)
			`, server.NewId(), int16(sidecarmodel.ComputeReserveKindStorageRetention), networkId,
				ledger.StorageRetentionTargetNanoUsd(40*testStorageIncludedGb), 40*testStorageIncludedGb, int16(sidecarmodel.ComputeReserveSourceHourlyRecompute)))
		})
		requireStorageIncluded(t, ctx, "unfunded", networkId, 50*testStorageIncludedGb, testStorageIncludedPro, true)
		refusal = testingStorageIncludedRead(t, ctx, networkId).refusal
		connect.AssertEqual(t, *refusal, *networkStorageReserveRefusal(ledger.StorageRetentionTargetNanoUsd(40*testStorageIncludedGb), 0))
		// what is deleted ends it at once, with the reserve as the hour left it
		requireStorageIncluded(t, ctx, "unfunded", networkId, testStorageIncludedPro, testStorageIncludedPro, false)
		// and so does a payment that covers what is left above
		requireStorageIncluded(t, ctx, "unfunded", networkId, testStorageIncludedPro+testStorageIncludedGb, testStorageIncludedPro, true)
		testingStorageChargeSettled(ctx, networkId, target-1)
		requireStorageIncluded(t, ctx, "a nano-USD short", networkId, testStorageIncludedPro+testStorageIncludedGb, testStorageIncludedPro, true)
		testingStorageChargeSettled(ctx, networkId, target)
		requireStorageIncluded(t, ctx, "paid", networkId, testStorageIncludedPro+testStorageIncludedGb, testStorageIncludedPro, false)
	})
}

// What is refused, what the credit is said to lack and what a plan's part is worth all go by the settings' own ledger, as
// the reserve and the hourly charge do (TIER-27): under one whose gigabyte is a thousandth, a network that stores such a
// gigabyte above its plan needs the credit of a whole one. By the defaults' price a thousandth of it would do.
func TestStorageIncludedIsPricedByItsLedger(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		ledger := sidecarmodel.DefaultComputeLedgerSettings()
		target, month := ledger.StorageRetentionTargetNanoUsd(testStorageIncludedGb), ledger.StorageNanoUsd(testStorageIncludedPro, ledger.StorageMonthTime)
		ledger.StorageGbByteCount /= 1000
		t.Cleanup(Testing_SetNetworkStorageLedger(ledger))
		networkId := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, networkId, true)
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeStored(ctx, networkId, testStorageIncludedPro+testStorageIncludedGb/1000)

		testingStorageChargeSettled(ctx, networkId, target-1)
		refusal := testingStorageIncludedRead(t, ctx, networkId).refusal
		if refusal == nil || refusal.Limit != target {
			t.Fatalf("a nano-USD short of the ledger's price: refused as %+v, want for %d", refusal, target)
		}
		credit, err := ReadNetworkStorageCredit(ctx, networkId, 0, 0)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credit.MissingNanoUsd, int64(1))

		testingStorageChargeSettled(ctx, networkId, target)
		if refusal := testingStorageIncludedRead(t, ctx, networkId).refusal; refusal != nil {
			t.Errorf("paid at the ledger's price, and refused as %+v", refusal)
		}
		bundle, err := ReadNetworkStorageBundle(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, bundle.MonthNanoUsd, 1000*month)
	})
}

// A seat more raises the pool at once. One that is removed counts until its paid time ends; then the pool falls, new
// files are refused, and what is stored stays.
func TestStorageIncludedFollowsThePaidSeats(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		networkId, _ := testingStorageIncludedTeam(t, ctx, 2)
		stored := 25 * testStorageIncludedGb
		requireStorageIncluded(t, ctx, "2 seats", networkId, stored, 2*testStorageIncludedPro, true)

		// a third is weighed before it is bought
		credit, err := ReadNetworkStorageCredit(ctx, networkId, 0, 3)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *credit, NetworkStorageCredit{
			Paid: true, StoredByteCount: stored, IncludedByteCount: 3 * testStorageIncludedPro, RoomByteCount: 5 * testStorageIncludedGb,
		})
		requireStorageIncluded(t, ctx, "2 seats still", networkId, stored, 2*testStorageIncludedPro, true)

		now := server.NowUtc()
		third := &TeamSeat{
			Market:          SubscriptionMarketStripe,
			SubscriptionRef: "sub_included_third_" + networkId.String(),
			NetworkId:       networkId,
			SeatCount:       1,
			NextSeatCount:   1,
			Renews:          true,
			StartTime:       now.Add(-48 * time.Hour),
			PeriodStartTime: now.Add(-48 * time.Hour),
			PeriodEndTime:   now.Add(28 * 24 * time.Hour),
		}
		testingStorageIncludedPutSeat(t, ctx, third)
		requireStorageIncluded(t, ctx, "a third seat", networkId, stored, 3*testStorageIncludedPro, false)

		// removed, and paid until its period ends
		third.NextSeatCount, third.Renews = 0, false
		third.EndTime = &third.PeriodEndTime
		testingStorageIncludedPutSeat(t, ctx, third)
		requireStorageIncluded(t, ctx, "the third removed", networkId, stored, 3*testStorageIncludedPro, false)

		// its paid time is over
		ended := now.Add(-time.Hour)
		third.PeriodEndTime, third.EndTime = ended, &ended
		testingStorageIncludedPutSeat(t, ctx, third)
		requireStorageIncluded(t, ctx, "the third's time over", networkId, stored, 2*testStorageIncludedPro, true)
	})
}

// A plan that ends leaves room for the settings alone: what is stored stays and is charged above it where there is
// credit, and is refused more where there is none. A network that never had a plan is no Team before it pays, and is
// weighed as one all the same.
func TestStorageIncludedFallsWithThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		networkId := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, networkId, true)
		stored := 4 * testStorageIncludedGb
		requireStorageIncluded(t, ctx, "Pro", networkId, stored, testStorageIncludedPro, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1 AND pro = true`, networkId, server.NowUtc().Add(-time.Minute)))
		})
		requireStorageUnpaid(t, ctx, "Pro ended", networkId, stored)
		requireStorageUnpaid(t, ctx, "Pro ended, nearly nothing left", networkId, 1)
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeSettled(ctx, networkId, 5_000_000_000)
		requireStorageIncluded(t, ctx, "Pro ended, with credit", networkId, stored, testStorageIncludedNoPlan, false)

		buyer := testingSidecarLimitNetwork(t, ctx)
		credit, err := ReadNetworkStorageCredit(ctx, buyer, 21*testStorageIncludedGb, 2)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *credit, NetworkStorageCredit{
			IncludedByteCount: 2 * testStorageIncludedPro,
			MissingNanoUsd:    sidecarmodel.DefaultComputeLedgerSettings().StorageRetentionTargetNanoUsd(testStorageIncludedGb),
			RoomByteCount:     2 * testStorageIncludedPro,
		})
		for _, refused := range [][2]int64{{-1, 0}, {0, -1}} {
			if _, err := ReadNetworkStorageCredit(ctx, buyer, refused[0], refused[1]); err == nil {
				t.Errorf("%v was read", refused)
			}
		}
	})
}

// After a plan's end a network adds no file and no mail with us until something pays: credit or a plan ends the refusal
// at the next read, before the hourly pass runs again. A log that moved here before any payment is held to it from the
// first byte. A network with an amount of its own, and one whose log was here before networks kept their own and that
// never paid, are not.
func TestStorageAfterAPlansEndTakesNothingNew(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingStorageIncluded(t)
		ended := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, ended, false)
		requireStorageUnpaid(t, ctx, "Pro ended", ended, 4096)

		testingStorageChargeAccount(ctx, ended, sidecarmodel.ComputeAccountStateActive)
		requireStorageUnpaid(t, ctx, "a balance of zero", ended, 4096)
		testingStorageChargeSettled(ctx, ended, 5_000_000_000)
		requireStorageIncluded(t, ctx, "credit", ended, 4096, testStorageIncludedNoPlan, false)
		testingStorageChargeAccount(ctx, ended, sidecarmodel.ComputeAccountStateSuspended)
		requireStorageUnpaid(t, ctx, "a suspended account", ended, 4096)
		testingStorageIncludedPro(ctx, ended, true)
		requireStorageIncluded(t, ctx, "Pro again", ended, 4096, testStorageIncludedPro, false)

		moved := testingStorageIncludedNetwork(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_log_arrival (network_id, move_id, state, state_time) VALUES ($1, $2, 3, $3)
			`, moved, server.NewId(), server.NowUtc()))
		})
		requireStorageUnpaid(t, ctx, "a moved log and nothing stored", moved, 0)
		testingStorageIncludedPro(ctx, moved, true)
		requireStorageIncluded(t, ctx, "a moved log, then Pro", moved, 0, testStorageIncludedPro, false)

		own := testingStorageIncludedNetwork(t, ctx)
		testingStorageIncludedPro(ctx, own, false)
		connect.AssertEqual(t, SetNetworkSidecarLimit(ctx, own, quotaStorageLimitKey, testStorageIncludedGb, "storage included test"), nil)
		held := testingStorageIncludedNetwork(t, ctx)
		for _, networkId := range []server.Id{own, held} {
			testingStorageChargeStored(ctx, networkId, 4096)
		}
		_, err := RunNetworkPlanEndPass(ctx, server.NowUtc(), nil, nil, nil)
		connect.AssertEqual(t, err, nil)
		requireStorageIncluded(t, ctx, "an amount of its own", own, 4096, testStorageIncludedGb, false)
		requireStorageIncluded(t, ctx, "a log held before", held, 4096, proSidecarLimitNone, false)
	})
}

// The room is the most bytes whose reserve the credit funds: one more is missing a nano-USD, and nothing overflows.
func TestStorageIncludedRoomIsWhatTheCreditFunds(t *testing.T) {
	ledger := sidecarmodel.DefaultComputeLedgerSettings()
	for _, held := range []int64{1, 2, 49_315_069, 1_000_000_000, 4_931_506_850} {
		byteCount := storageByteCountOfNanoUsd(ledger, held)
		if at, past := ledger.StorageRetentionTargetNanoUsd(byteCount), ledger.StorageRetentionTargetNanoUsd(byteCount+1); held < at || past <= held {
			t.Errorf("%d nano-USD fund %d bytes, which reserve %d and one more %d", held, byteCount, at, past)
		}
	}
	connect.AssertEqual(t, storageByteCountOfNanoUsd(ledger, 0), int64(0))
	connect.AssertEqual(t, storageByteCountOfNanoUsd(ledger, -1), int64(0))
	free := *ledger
	free.StorageGbMonthNanoUsd = 0
	connect.AssertEqual(t, storageByteCountOfNanoUsd(&free, 0), int64(math.MaxInt64))

	credit := &NetworkStorageCredit{StoredByteCount: 12 * testStorageIncludedGb, IncludedByteCount: testStorageIncludedPro}
	credit.fill(ledger, 0, ledger.StorageRetentionTargetNanoUsd(5*testStorageIncludedGb))
	connect.AssertEqual(t, credit.MissingNanoUsd, int64(0))
	if credit.RoomByteCount < 3*testStorageIncludedGb || 3*testStorageIncludedGb+100 < credit.RoomByteCount {
		t.Errorf("room for %d bytes", credit.RoomByteCount)
	}
	credit = &NetworkStorageCredit{StoredByteCount: 12 * testStorageIncludedGb, IncludedByteCount: testStorageIncludedPro}
	credit.fill(ledger, math.MaxInt64, 0)
	if credit.MissingNanoUsd <= 0 || credit.RoomByteCount != 0 {
		t.Errorf("the largest addition: %+v", credit)
	}
}

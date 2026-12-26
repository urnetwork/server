// Database-backed checks of the batched daily free grant
// (free_grant_day_model.go): each network gets each day once, whatever stops,
// repeats or races the run.
package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// New networks, in the order the day is walked in.
func freeGrantTestNetworks(ctx context.Context, count int) (networkIds []server.Id) {
	for range count {
		networkIds = append(networkIds, server.NewId())
	}
	slices.SortFunc(networkIds, server.Id.Cmp)
	for _, networkId := range networkIds {
		Testing_CreateNetwork(ctx, networkId, "freeday-"+networkId.String(), server.NewId())
	}
	return
}

func freeGrantTestSettings(batchNetworkCount int) *FreeGrantSettings {
	settings := DefaultFreeGrantSettings()
	settings.BatchNetworkCount = batchNetworkCount
	return settings
}

// The start byte counts of the network's free grants that start at startTime.
func freeGrantTestByteCounts(ctx context.Context, networkId server.Id, startTime time.Time) (byteCounts []ByteCount) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT start_balance_byte_count
				FROM transfer_balance
				WHERE network_id = $1 AND start_time = $2 AND grant_kind = $3
			`,
			networkId,
			startTime,
			GrantKindFree,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var byteCount ByteCount
				server.Raise(result.Scan(&byteCount))
				byteCounts = append(byteCounts, byteCount)
			}
		})
	})
	return
}

// Every network holds exactly one free grant of the day, of byteCount.
func assertFreeGrantDay(t testing.TB, ctx context.Context, networkIds []server.Id, startTime time.Time, byteCount ByteCount) {
	t.Helper()
	for i, networkId := range networkIds {
		byteCounts := freeGrantTestByteCounts(ctx, networkId, startTime)
		if len(byteCounts) != 1 || byteCounts[0] != byteCount {
			t.Errorf("network %d holds %v of the day, want one grant of %d", i, byteCounts, byteCount)
		}
	}
}

var errFreeGrantTestStop = errors.New("the test stops the run")

// Runs one page of the day and stops: the page is committed and the run never
// learns it, as when the worker is killed or a commit's answer is lost.
func freeGrantTestStopAfterFirstPage(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
	byteCount ByteCount,
	batchNetworkCount int,
	runIds ...server.Id,
) {
	settings := freeGrantTestSettings(batchNetworkCount)
	settings.afterBatch = func(day *FreeGrantDay) {
		panic(errFreeGrantTestStop)
	}
	defer func() {
		if r := recover(); r != nil && r != errFreeGrantTestStop {
			panic(r)
		}
	}()
	AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, byteCount, settings, runIds...)
}

// A run that stops after every page, each time under another task, still gives
// every network the day once: a page's grants are visible as soon as the page
// commits, and the next run goes on after them. The one-transaction grant kept
// nothing of a stopped run, and another task gave the whole day again.
func TestFreeGrantDayGoesOnFromTheLastCommittedPage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 7)
		startTime, endTime := FreeGrantWindow(server.NowUtc())

		freeGrantTestStopAfterFirstPage(ctx, startTime, endTime, 1*Mib, 3, server.NewId())
		assertFreeGrantDay(t, ctx, networkIds[:3], startTime, 1*Mib)
		for _, networkId := range networkIds[3:] {
			connect.AssertEqual(t, len(freeGrantTestByteCounts(ctx, networkId, startTime)), 0)
		}
		connect.AssertEqual(t, GetFreeGrantDay(ctx, startTime).Complete(), false)

		runs := 1
		for ; !GetFreeGrantDay(ctx, startTime).Complete(); runs += 1 {
			if 20 < runs {
				t.Fatal("the day does not finish")
			}
			freeGrantTestStopAfterFirstPage(ctx, startTime, endTime, 1*Mib, 3, server.NewId())
		}
		// pages of 3, 3 and 1 networks, in two passes
		connect.AssertEqual(t, runs, 6)
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		day := GetFreeGrantDay(ctx, startTime)
		connect.AssertEqual(t, day.ScannedCount, int64(7))
		connect.AssertEqual(t, day.GrantedCount, int64(7))
		connect.AssertEqual(t, day.RepairedCount, int64(0))
	})
}

// No transaction grants more networks than a page, which bounds how long one
// holds back vacuum and what a failure loses. The one-transaction grant wrote
// every network's row in one.
func TestFreeGrantTransactionsAreOnePage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 9)
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, freeGrantTestSettings(4), server.NewId())
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)

		var transactions int
		var maxGrants int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT COUNT(*), MAX(grant_count)
					FROM (
						SELECT COUNT(*) AS grant_count
						FROM transfer_balance
						WHERE grant_kind = $1 AND start_time = $2
						GROUP BY xmin::text
					) AS grant_transaction
				`,
				GrantKindFree,
				startTime,
			).Scan(&transactions, &maxGrants))
		})
		connect.AssertEqual(t, transactions, 3)
		connect.AssertEqual(t, maxGrants, 4)
	})
}

// Two runs of one day at once, under two tasks, take turns: each network gets the
// day once, and it is counted once.
func TestFreeGrantDayTwoRunsAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 24)
		startTime, endTime := FreeGrantWindow(server.NowUtc())

		failures := make(chan error, 2)
		for range 2 {
			go server.HandleError(func() {
				AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, freeGrantTestSettings(2), server.NewId())
				failures <- nil
			}, func(err error) {
				failures <- err
			})
		}
		for range 2 {
			connect.AssertEqual(t, <-failures, nil)
		}
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		day := GetFreeGrantDay(ctx, startTime)
		connect.AssertEqual(t, day.Complete(), true)
		connect.AssertEqual(t, day.ScannedCount, int64(24))
		connect.AssertEqual(t, day.GrantedCount, int64(24))
		connect.AssertEqual(t, day.RepairedCount, int64(0))
	})
}

// A sign-up's grant and the daily run's page for the same network, at the same
// moment: the second waits for the first's transaction and adds nothing, in
// either order. Neither sees the other's row, so only the shared balance id
// stops the second one.
func TestFreeGrantSignUpAndDailyRunAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		signUp := func(tx server.PgTx, networkId server.Id) bool {
			return AddDailyFreeGrantInTx(ctx, tx, networkId, 1*Mib, startTime, endTime)
		}
		page := func(tx server.PgTx, networkId server.Id) bool {
			return 0 < insertFreeGrantsInTx(ctx, tx, startTime, endTime, []*freeGrant{{networkId: networkId, byteCount: 1 * Mib}})
		}
		for _, order := range []struct {
			name   string
			first  func(tx server.PgTx, networkId server.Id) bool
			second func(tx server.PgTx, networkId server.Id) bool
		}{
			{name: "the sign-up first", first: signUp, second: page},
			{name: "the daily run first", first: page, second: signUp},
		} {
			networkId := freeGrantTestNetworks(ctx, 1)[0]
			secondGranted := make(chan bool, 1)
			secondFailed := make(chan error, 1)
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, order.first(tx, networkId), true)
				go server.HandleError(func() {
					var granted bool
					server.Tx(ctx, func(tx server.PgTx) {
						granted = order.second(tx, networkId)
					}, server.TxReadCommitted, server.TxLockTimeout(30*time.Second))
					secondGranted <- granted
				}, func(err error) {
					secondFailed <- err
				})
				// without the shared id the second never waits
				if err := waitForPaymentLockWaiter(ctx, "INSERT INTO transfer_balance"); err != nil {
					t.Errorf("%s: %v", order.name, err)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			select {
			case granted := <-secondGranted:
				if granted {
					t.Errorf("%s: the second granted the day again", order.name)
				}
			case err := <-secondFailed:
				t.Errorf("%s: the second failed: %v", order.name, err)
			}
			assertFreeGrantDay(t, ctx, []server.Id{networkId}, startTime, 1*Mib)
		}
	})
}

// The networks that sign up during the day: one the run already passed, one it
// has not reached, and one just before midnight, which gets that day from its
// sign-up and the next day from the next run.
func TestFreeGrantSignUpsDuringTheDay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 6)
		signUp := func(networkId server.Id, now time.Time) (granted bool) {
			startTime, endTime := FreeGrantWindow(now)
			server.Tx(ctx, func(tx server.PgTx) {
				granted = AddDailyFreeGrantInTx(ctx, tx, networkId, 1*Mib, startTime, endTime)
			}, server.TxReadCommitted)
			return
		}
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		lastMoment := startTime.Add(24*time.Hour - time.Nanosecond)

		freeGrantTestStopAfterFirstPage(ctx, startTime, endTime, 1*Mib, 3)
		connect.AssertEqual(t, signUp(networkIds[0], lastMoment), false)
		connect.AssertEqual(t, signUp(networkIds[5], startTime), true)
		connect.AssertEqual(t, signUp(networkIds[5], lastMoment), false)
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, freeGrantTestSettings(3))
		connect.AssertEqual(t, day.ScannedCount, int64(6))
		connect.AssertEqual(t, day.GrantedCount, int64(5))
		connect.AssertEqual(t, day.RepairedCount, int64(0))
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)

		late := freeGrantTestNetworks(ctx, 1)[0]
		connect.AssertEqual(t, signUp(late, lastMoment), true)
		nextStartTime, nextEndTime := FreeGrantWindow(lastMoment.Add(time.Nanosecond))
		AddFreeTransferBalanceToAllNetworksWithSettings(ctx, nextStartTime, nextEndTime, 1*Mib, freeGrantTestSettings(3))
		networkIds = append(networkIds, late)
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		assertFreeGrantDay(t, ctx, networkIds, nextStartTime, 1*Mib)
	})
}

// The day's grants an earlier release wrote have random ids. The run finds them
// by network and day, and grants only the rest. An extra free grant given by
// hand starts when it is given, so it does not stand in for the day.
func TestFreeGrantDayWithEarlierAndExtraGrants(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 5)
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		extraStartTime := startTime.Add(time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, networkId := range networkIds[1:3] {
				server.Raise(AddGrantTransferBalanceInTx(tx, ctx, networkId, GrantKindFree, 1*Mib, startTime, endTime))
			}
			server.Raise(AddGrantTransferBalanceInTx(tx, ctx, networkIds[4], GrantKindFree, 7*Mib, extraStartTime, endTime))
		})
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, freeGrantTestSettings(2))
		connect.AssertEqual(t, day.ScannedCount, int64(5))
		connect.AssertEqual(t, day.GrantedCount, int64(3))
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		assertFreeGrantDay(t, ctx, networkIds[4:], extraStartTime, 7*Mib)
	})
}

// The day's amounts are those of its first call. A pro.yml change in the middle
// of the day reaches every network the next day, not some of them now.
func TestFreeGrantDayKeepsItsAmounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		config := Pro()
		previousConfig := *config
		defer func() { *config = previousConfig }()

		networkIds := freeGrantTestNetworks(ctx, 6)
		// Seeker holders in the first page and in the last
		for _, i := range []int{0, 5} {
			clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkIds[i], server.NewId(), "seeker", false, false))
			connect.AssertEqual(t, MarkWalletSeekerHolder("0x"+networkIds[i].String(), clientSession), nil)
		}

		config.seekerDataMultiplier = 3
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		freeGrantTestStopAfterFirstPage(ctx, startTime, endTime, 1*Mib, 2)
		// no multiplier: the holders of the later pages still get the day's
		config.seekerDataMultiplier = 1
		AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 2*Mib, freeGrantTestSettings(2))
		assertFreeGrantDay(t, ctx, networkIds[1:5], startTime, 1*Mib)
		assertFreeGrantDay(t, ctx, []server.Id{networkIds[0], networkIds[5]}, startTime, 3*Mib)

		config.seekerDataMultiplier = 5
		nextStartTime, nextEndTime := FreeGrantWindow(startTime.AddDate(0, 0, 1))
		AddFreeTransferBalanceToAllNetworksWithSettings(ctx, nextStartTime, nextEndTime, 2*Mib, freeGrantTestSettings(2))
		assertFreeGrantDay(t, ctx, networkIds[1:5], nextStartTime, 2*Mib)
		assertFreeGrantDay(t, ctx, []server.Id{networkIds[0], networkIds[5]}, nextStartTime, 10*Mib)
	})
}

// A grant that is missing after its page is found by the second pass, granted and
// counted; one that goes missing after the day is complete, by the next call
// that is not a replay of the same task.
func TestFreeGrantDayRepairsMissingGrants(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 5)
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		remove := func(networkId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`DELETE FROM transfer_balance WHERE network_id = $1 AND start_time = $2`,
					networkId,
					startTime,
				))
			})
		}

		settings := freeGrantTestSettings(2)
		removed := false
		settings.afterBatch = func(day *FreeGrantDay) {
			if !removed {
				removed = true
				remove(networkIds[1])
			}
		}
		runId := server.NewId()
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings, runId)
		connect.AssertEqual(t, day.GrantedCount, int64(5))
		connect.AssertEqual(t, day.RepairedCount, int64(1))
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		completeTime := *GetFreeGrantDay(ctx, startTime).CompleteTime

		remove(networkIds[4])
		day = AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings, runId)
		connect.AssertEqual(t, day.RepairedCount, int64(1))
		connect.AssertEqual(t, len(freeGrantTestByteCounts(ctx, networkIds[4], startTime)), 0)

		day = AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings)
		connect.AssertEqual(t, day.RepairedCount, int64(2))
		connect.AssertEqual(t, day.ScannedCount, int64(5))
		connect.AssertEqual(t, *GetFreeGrantDay(ctx, startTime).CompleteTime, completeTime)
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
	})
}

// Networks removed while the day runs, the one at the cursor included, neither
// stop the walk nor get a grant after they are gone.
func TestFreeGrantDayPassesRemovedNetworks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 6)
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		settings := freeGrantTestSettings(2)
		removed := false
		settings.afterBatch = func(day *FreeGrantDay) {
			if removed {
				return
			}
			removed = true
			connect.AssertEqual(t, day.cursorNetworkId, networkIds[1])
			server.Tx(ctx, func(tx server.PgTx) {
				for _, networkId := range networkIds[1:3] {
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE network_id = $1`, networkId))
				}
			})
		}
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings)
		connect.AssertEqual(t, day.Complete(), true)
		connect.AssertEqual(t, day.ScannedCount, int64(5))
		connect.AssertEqual(t, len(freeGrantTestByteCounts(ctx, networkIds[2], startTime)), 0)
		assertFreeGrantDay(t, ctx, append([]server.Id{networkIds[0]}, networkIds[3:]...), startTime, 1*Mib)
	})
}

// A worker of an earlier release that takes over a half-granted day's task finds
// the task's receipt and grants nothing. Without the receipt it would grant the
// day to every network again, in one transaction with random ids.
func TestFreeGrantDayLeavesTheTaskReceipt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 4)
		startTime, endTime := FreeGrantWindow(server.NowUtc())
		runId := server.NewId()
		freeGrantTestStopAfterFirstPage(ctx, startTime, endTime, 1*Mib, 2, runId)
		server.Tx(ctx, func(tx server.PgTx) {
			// the first statement of the earlier release's grant
			connect.AssertEqual(t, claimTransferGrantRunInTx(ctx, tx, GrantKindFree, startTime, endTime, []server.Id{runId}), false)
		})
		connect.AssertEqual(t, HasTransferGrantRun(ctx, GrantKindFree, startTime), true)
		connect.AssertEqual(t, HasTransferGrantRun(ctx, GrantKindFree, endTime), false)

		// the same task goes on in this release
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, freeGrantTestSettings(2), runId)
		connect.AssertEqual(t, day.Complete(), true)
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
	})
}

// The walk itself rests between its pages, in both passes, until its window
// ends, and still gives every network the day once. On a fake clock: each page
// takes 2 s, so with a window of 11 s the third rest is cut to 1 s and the later
// pages follow at once. Without the rests the list is empty.
func TestFreeGrantDayRestsBetweenPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkIds := freeGrantTestNetworks(ctx, 7)
		startTime, endTime := FreeGrantWindow(server.NowUtc())

		clock := startTime
		pageCount := 0
		rests := []time.Duration{}
		settings := freeGrantTestSettings(3)
		settings.RestWindow = 11 * time.Second
		settings.now = func() time.Time {
			return clock
		}
		settings.afterBatch = func(day *FreeGrantDay) {
			pageCount += 1
			clock = clock.Add(2 * time.Second)
		}
		settings.rest = func(ctx context.Context, rest time.Duration) {
			rests = append(rests, rest)
			clock = clock.Add(rest)
		}
		day := AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings)

		connect.AssertEqual(t, day.Complete(), true)
		assertFreeGrantDay(t, ctx, networkIds, startTime, 1*Mib)
		// pages of 3, 3 and 1 networks, in two passes
		connect.AssertEqual(t, pageCount, 6)
		connect.AssertEqual(t, rests, []time.Duration{2 * time.Second, 2 * time.Second, 1 * time.Second})
	})
}

// A worker that is told to stop does not sit out a rest first. The rest here is
// an hour long; the run ends with its context, and the next run goes on from the
// committed page.
func TestFreeGrantRestEndsWithTheRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		networkIds := freeGrantTestNetworks(t.Context(), 4)
		startTime, endTime := FreeGrantWindow(server.NowUtc())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		clock := startTime
		settings := freeGrantTestSettings(2)
		settings.MaxRest = 1 * time.Hour
		settings.RestWindow = 24 * time.Hour
		settings.now = func() time.Time {
			return clock
		}
		settings.afterBatch = func(day *FreeGrantDay) {
			clock = clock.Add(1 * time.Hour)
			cancel()
		}
		func() {
			// the page after the rest raises the canceled context
			defer func() {
				recover()
			}()
			AddFreeTransferBalanceToAllNetworksWithSettings(ctx, startTime, endTime, 1*Mib, settings)
		}()
		assertFreeGrantDay(t, t.Context(), networkIds[:2], startTime, 1*Mib)
		connect.AssertEqual(t, GetFreeGrantDay(t.Context(), startTime).Complete(), false)

		day := AddFreeTransferBalanceToAllNetworksWithSettings(t.Context(), startTime, endTime, 1*Mib, freeGrantTestSettings(2))
		connect.AssertEqual(t, day.Complete(), true)
		assertFreeGrantDay(t, t.Context(), networkIds, startTime, 1*Mib)
	})
}

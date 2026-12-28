package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
)

// Looks once now, whatever look is due, and keeps what it found.
func payoutNewestEpochsTestLook(t testing.TB) {
	t.Helper()
	payoutGroupNewestEpochs.clear()
	if _, err := payoutGroupNewestEpochs.get(t.Context()); err != nil {
		t.Fatalf("look the newest epochs up: %v", err)
	}
}

type payoutNewestEpochsTestNode struct {
	Relation    string                       `json:"Relation Name"`
	ActualLoops float64                      `json:"Actual Loops"`
	HitBlocks   float64                      `json:"Shared Hit Blocks"`
	ReadBlocks  float64                      `json:"Shared Read Blocks"`
	Plans       []payoutNewestEpochsTestNode `json:"Plans"`
}

// The blocks the statement touches, and the most times one of its scans of the
// resolutions runs, as a custom plan and as a generic one.
func payoutNewestEpochsTestCost(t testing.TB, mode string, sql string, types string, literals string) (blocks float64, scanLoops float64) {
	t.Helper()
	ctx := t.Context()
	var plans []struct {
		Plan payoutNewestEpochsTestNode
	}
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		responses, err := conn.Conn().PgConn().Exec(ctx, fmt.Sprintf(
			`BEGIN READ ONLY; SET LOCAL plan_cache_mode = %s; `+
				`PREPARE payout_epochs_read%s AS %s; `+
				`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE payout_epochs_read%s; `+
				`DEALLOCATE payout_epochs_read; COMMIT`,
			mode, types, sql, literals,
		)).ReadAll()
		server.Raise(err)
		for _, response := range responses {
			if 0 < len(response.Rows) {
				server.Raise(json.Unmarshal(response.Rows[0][0], &plans))
			}
		}
	}, server.OptReadOnly(), server.OptNoRetry())
	if len(plans) != 1 {
		t.Fatalf("%d plans, want 1", len(plans))
	}
	var walk func(payoutNewestEpochsTestNode)
	walk = func(node payoutNewestEpochsTestNode) {
		if node.Relation == "st_payout_wallet_resolution" {
			scanLoops = max(scanLoops, node.ActualLoops)
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(plans[0].Plan)
	return plans[0].Plan.HitBlocks + plans[0].Plan.ReadBlocks, scanLoops
}

// While an epoch's resolutions are written, a look passes each of them once,
// and a read that names its epochs passes none: it costs the same few blocks
// per client and epoch as before.
func TestPayoutNewestEpochsCostWhileAnEpochIsWritten(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const writtenCount = 20000
		newestEpoch := payoutCloseTestSettle(ctx, writtenCount)

		clients := []string{}
		for _, clientId := range payoutCloseTestClientIds() {
			clients = append(clients, "'"+clientId.String()+"'")
		}
		keys, noIds, epochs := payoutSettledEpochArgs([]payoutNewestEpoch{{
			deploymentKey: string(testStDeploymentKey), noId: 1, epoch: int64(newestEpoch),
		}}, payoutCloseTestSettledEpochs)
		readLiterals := fmt.Sprintf("(ARRAY[%s]::uuid[], ARRAY['%s']::varchar[], ARRAY[%s]::bigint[], ARRAY[%s]::bigint[])",
			strings.Join(clients, ","), strings.Join(keys, "','"),
			strings.Trim(strings.ReplaceAll(fmt.Sprint(noIds), " ", ","), "[]"),
			strings.Trim(strings.ReplaceAll(fmt.Sprint(epochs), " ", ","), "[]"))
		// an index descent and the row of each client and epoch
		maxReadBlocks := float64(8 * payoutCloseTestReadClients * payoutCloseTestSettledEpochs)

		payoutCloseTestWhileWritten(ctx, newestEpoch+1, writtenCount, func() {
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				blocks, scanLoops := payoutNewestEpochsTestCost(t, mode, payoutNewestEpochsSql, "", "")
				if blocks < writtenCount/2 || 2*writtenCount < blocks || scanLoops != 1 {
					t.Errorf("%s: a look touches %.0f blocks in at most %.0f loops of a scan, want each of %d written rows once", mode, blocks, scanLoops, writtenCount)
				}
				if blocks, _ := payoutNewestEpochsTestCost(t, mode, providerEarningColdkeysSql, "(uuid[], varchar[], bigint[], bigint[])", readLiterals); blocks <= 0 || maxReadBlocks < blocks {
					t.Errorf("%s: a read touches %.0f blocks, want at most %.0f", mode, blocks, maxReadBlocks)
				}
			}
			newestEpochs, err := lookUpPayoutNewestEpochs(ctx)
			if err != nil || len(newestEpochs) != 1 || newestEpochs[0].epoch != int64(newestEpoch) {
				t.Errorf("a look while the epoch is written finds %v (%v), want epoch %d", newestEpochs, err, newestEpoch)
			}
		})
		newestEpochs, err := lookUpPayoutNewestEpochs(ctx)
		if err != nil || len(newestEpochs) != 1 || newestEpochs[0].epoch != int64(newestEpoch+1) {
			t.Errorf("a look after the epoch committed finds %v (%v), want epoch %d", newestEpochs, err, newestEpoch+1)
		}
	})
}

// While a process knows no epochs because its looks fail, it answers as after
// any failed read: the same exits, one failed read a request. The first look
// that succeeds brings the whole answer back.
func TestFindProviders2WithoutKnownEpochsAnswersAsAfterAFailedRead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		scores := []*ClientScore{}
		resolutions := []*StPayoutWalletResolution{}
		for i := range 4 {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			scores = append(scores, score)
			resolutions = append(resolutions, &StPayoutWalletResolution{
				ClientId:          score.ClientId,
				NetworkId:         score.NetworkId,
				Mode:              protocol.EarningWalletModeNetwork,
				Coldkey:           testStCkey(byte(0x21 + i)),
				ConsentHash:       [32]byte{1},
				ConsentGeneration: 1,
				HeadHash:          [32]byte{1},
				HeadGeneration:    1,
			})
		}
		if err := AddStPayoutWalletResolutions(ctx, testStDeploymentKey, 9, 1, resolutions); err != nil {
			t.Fatal(err)
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)
		unavailable := findProviders2PayoutGroupReads.WithLabelValues("unavailable")
		find := func() (count int, failedReads float64) {
			before := testutil.ToFloat64(unavailable)
			count = len(payoutOutageTestFind(ctx, t, locationId, nil, nil))
			return count, testutil.ToFloat64(unavailable) - before
		}

		previousRead := readFindProviders2PayoutGroups
		t.Cleanup(func() { readFindProviders2PayoutGroups = previousRead })
		readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
			return nil, errors.New("synthetic failed read")
		}
		wantCount, wantFailedReads := find()
		readFindProviders2PayoutGroups = previousRead

		previous := payoutGroupNewestEpochs
		t.Cleanup(func() { payoutGroupNewestEpochs = previous })
		payoutGroupNewestEpochs = newPayoutNewestEpochs(func(context.Context) ([]payoutNewestEpoch, error) {
			return nil, errors.New("synthetic failed look")
		}, time.Now)
		if count, failedReads := find(); count != wantCount || failedReads != wantFailedReads {
			t.Errorf("without known epochs, the answer holds %d exits after %g failed reads, want %d and %g as after a failed read", count, failedReads, wantCount, wantFailedReads)
		}

		payoutGroupNewestEpochs = newPayoutNewestEpochs(lookUpPayoutNewestEpochs, time.Now)
		payoutNewestEpochsTestLook(t)
		if count, failedReads := find(); count != len(scores) || failedReads != 0 {
			t.Errorf("with the epochs known, the answer holds %d exits after %g failed reads, want %d and none", count, failedReads, len(scores))
		}
	})
}

// A clock the test moves.
type payoutNewestEpochsTestClock struct {
	stateLock sync.Mutex
	time      time.Time
}

func (self *payoutNewestEpochsTestClock) now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.time
}

func (self *payoutNewestEpochsTestClock) add(d time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.time = self.time.Add(d)
}

// However many reads ask, one look runs at a time. Reads wait for it only
// while no epochs are known, each no longer than its own context, and share its
// end. Later reads get the known epochs while a look runs, and a look that
// fails leaves them in use.
func TestPayoutNewestEpochsLooksOnceAtATime(t *testing.T) {
	ctx := t.Context()
	clock := &payoutNewestEpochsTestClock{time: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	type lookResult struct {
		epoch int64
		err   error
	}
	failedLook := errors.New("synthetic failed look")
	started := make(chan struct{}, 100)
	results := make(chan lookResult)
	var running, maxRunning atomic.Int64
	epochs := newPayoutNewestEpochs(func(lookCtx context.Context) ([]payoutNewestEpoch, error) {
		if _, ok := lookCtx.Deadline(); !ok {
			t.Error("a look has no time limit")
		}
		maxRunning.Store(max(maxRunning.Load(), running.Add(1)))
		defer running.Add(-1)
		started <- struct{}{}
		result := <-results
		if result.err != nil {
			return nil, result.err
		}
		return []payoutNewestEpoch{{deploymentKey: "synthetic", noId: 1, epoch: result.epoch}}, nil
	}, clock.now)
	// the end of the look that runs
	runningDone := func() chan struct{} {
		epochs.stateLock.Lock()
		defer epochs.stateLock.Unlock()
		if epochs.running == nil {
			t.Fatal("no look runs")
		}
		return epochs.running.done
	}
	checkKnown := func(when string, wantEpoch int64) {
		t.Helper()
		var asks sync.WaitGroup
		for range 50 {
			asks.Go(func() {
				newestEpochs, err := epochs.get(ctx)
				if err != nil || len(newestEpochs) != 1 || newestEpochs[0].epoch != wantEpoch {
					t.Errorf("%s: %v (%v), want epoch %d", when, newestEpochs, err, wantEpoch)
				}
			})
		}
		asks.Wait()
	}

	// a read whose time ends does not end the look, which 50 reads wait for
	endedCtx, end := context.WithCancel(ctx)
	end()
	if _, err := epochs.get(endedCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("a read whose time ended returns %v, want its context's error", err)
	}
	<-started
	errs := make(chan error, 50)
	for range 50 {
		go func() {
			_, err := epochs.get(ctx)
			errs <- err
		}()
	}
	results <- lookResult{err: failedLook}
	// reads that came after the end wait for a look of their own
	failedCount, waitingCount := 0, 50
	for 0 < waitingCount {
		select {
		case err := <-errs:
			waitingCount -= 1
			if errors.Is(err, failedLook) {
				failedCount += 1
			} else if err != nil {
				t.Errorf("a waiting read returns %v, want the look's error", err)
			}
		case <-started:
			results <- lookResult{err: failedLook}
		}
	}
	if failedCount != 50 {
		t.Errorf("%d of 50 reads failed with their look, want all", failedCount)
	}

	// the next read looks again at once, and the epochs are known
	go func() {
		<-started
		results <- lookResult{epoch: 7}
	}()
	if newestEpochs, err := epochs.get(ctx); err != nil || len(newestEpochs) != 1 || newestEpochs[0].epoch != 7 {
		t.Fatalf("a read during a look that succeeds returns %v (%v), want epoch 7", newestEpochs, err)
	}

	// no look before three quarters of the interval, one after five quarters
	clock.add(payoutNewestEpochsInterval*3/4 - time.Millisecond)
	checkKnown("before the next look is due", 7)
	epochs.stateLock.Lock()
	early := epochs.running != nil
	epochs.stateLock.Unlock()
	if early {
		t.Error("a look runs before it is due")
	}
	clock.add(payoutNewestEpochsInterval/2 + time.Millisecond)
	checkKnown("while the next look runs", 7)
	<-started
	done := runningDone()
	results <- lookResult{err: failedLook}
	<-done
	checkKnown("after a failed look", 7)
	clock.add(payoutNewestEpochsInterval * 5 / 4)
	checkKnown("while the look after it runs", 7)
	<-started
	done = runningDone()
	results <- lookResult{epoch: 8}
	<-done
	checkKnown("after an epoch settled", 8)

	// a look that clear overtakes leaves nothing behind
	clock.add(payoutNewestEpochsInterval * 5 / 4)
	checkKnown("while a last look runs", 8)
	<-started
	done = runningDone()
	epochs.clear()
	results <- lookResult{epoch: 9}
	<-done
	epochs.stateLock.Lock()
	known := epochs.known
	epochs.stateLock.Unlock()
	if known {
		t.Error("a look started before clear left its epochs")
	}
	if maxRunning.Load() != 1 {
		t.Errorf("%d looks ran at once, want 1", maxRunning.Load())
	}
}

// Processes started together spread their looks over half the interval.
func TestPayoutNewestEpochsWaitIsSpread(t *testing.T) {
	const drawCount = 1000
	halves := [2]int{}
	for range drawCount {
		wait := payoutNewestEpochsWait()
		if wait < payoutNewestEpochsInterval*3/4 || payoutNewestEpochsInterval*5/4 <= wait {
			t.Fatalf("a wait of %v, want three to five quarters of %v", wait, payoutNewestEpochsInterval)
		}
		if wait < payoutNewestEpochsInterval {
			halves[0] += 1
		} else {
			halves[1] += 1
		}
	}
	// each half holds about 500 of them
	if halves[0] < drawCount/4 || halves[1] < drawCount/4 {
		t.Errorf("%d waits below the interval and %d from it, want them spread", halves[0], halves[1])
	}
}

// The epochs a read names: the newest few of each scope, none below zero.
func TestPayoutSettledEpochArgs(t *testing.T) {
	keys, noIds, epochs := payoutSettledEpochArgs([]payoutNewestEpoch{
		{deploymentKey: "a", noId: 1, epoch: 9},
		{deploymentKey: "b", noId: 2, epoch: 1},
	}, 4)
	got := fmt.Sprint(keys, noIds, epochs)
	if want := "[a a a a b b] [1 1 1 1 2 2] [6 7 8 9 0 1]"; got != want {
		t.Errorf("the epochs are %s, want %s", got, want)
	}
	if keys, _, _ := payoutSettledEpochArgs(nil, 4); len(keys) != 0 {
		t.Errorf("no scope names %d epochs, want none", len(keys))
	}
}

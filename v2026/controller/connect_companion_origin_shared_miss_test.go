package controller

// Two waits of one process for the same pair, and the miss they may share
// (model/contract_origin_lookup.go), against an owner on the in-memory shard
// broker. Virtual time pins every read.

import (
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
)

// Two requests of one process wait for the same pair. The origin commits, and
// its notice goes out, during the first request's read and after that read's
// snapshot, before any subscription: the notice reaches nobody. The second
// request comes after that read missed and before the subscription's
// acknowledgement. It does not take the first one's miss, which no notice could
// clear: it reads at once and finds the origin, as it did when the bucket
// channel's notice cleared the miss before Build B. The first request finds it
// at its first retry, 100 ms after it started, as before.
func TestCompanionOriginWaitBeforeItsSubscriptionTakesNoSharedMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		owner := newOriginDeliveryTestOwner(t.Context(), broker)
		defer owner.Close()
		sourceId, destinationId := server.NewId(), server.NewId()
		keep := warmOriginDeliveryTestBucket(owner, 0, sourceId, destinationId)
		defer keep.Close()
		// the acknowledgement arrives 5 ms after the miss
		broker.SetLatency(5 * time.Millisecond)
		start := time.Now()
		var committed atomic.Bool
		want := &model.TransferEscrow{}
		type testWait struct {
			startTime time.Duration
			ownReads  []time.Duration
			foundTime time.Duration
			escrow    *model.TransferEscrow
			err       error
		}
		run := func(wait *testWait, duringFirstRead func()) {
			wait.startTime = time.Since(start)
			watch := owner.Watch(sourceId, destinationId)
			defer watch.Close()
			wait.escrow, wait.err = waitForCompanionOrigin(t.Context(), watch, func() (*model.TransferEscrow, error) {
				wait.ownReads = append(wait.ownReads, time.Since(start))
				found := committed.Load()
				if len(wait.ownReads) == 1 && duringFirstRead != nil {
					duringFirstRead()
				}
				if found {
					return want, nil
				}
				return nil, model.ErrMissingCompanionOrigin
			}, companionOriginWaitEvents{
				arm: func() <-chan struct{} {
					update, _ := watch.Update()
					return update
				},
				missed: func() <-chan struct{} {
					registration, _ := watch.Missed()
					return registration
				},
			})
			wait.foundTime = time.Since(start)
		}
		first, second := &testWait{}, &testWait{}
		firstDone, secondDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(firstDone)
			run(first, func() {
				// the read's snapshot is taken; its answer comes at 4 ms
				time.Sleep(2 * time.Millisecond)
				committed.Store(true)
				publishOriginDeliveryTestEdge(broker, originDeliveryTestPairChannel, sourceId, destinationId)
				time.Sleep(2 * time.Millisecond)
			})
		}()
		time.Sleep(6 * time.Millisecond)
		go func() {
			defer close(secondDone)
			run(second, nil)
		}()
		<-firstDone
		<-secondDone
		if !slices.Equal(first.ownReads, []time.Duration{0, 100 * time.Millisecond}) || first.err != nil || first.escrow != want {
			t.Fatalf("the first request: reads %v err %v, want its origin at its first retry", first.ownReads, first.err)
		}
		if !slices.Equal(second.ownReads, []time.Duration{second.startTime}) || second.err != nil || second.escrow != want || second.foundTime != second.startTime {
			t.Fatalf("the second request started at %s: own reads %v err %v found at %s, want the origin by its own first read", second.startTime, second.ownReads, second.err, second.foundTime)
		}
	})
}

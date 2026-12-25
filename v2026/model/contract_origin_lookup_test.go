package model

// Barriers and virtual time isolate repeated missing reads from successful
// contract writes. The source callback represents both origin SQL statements.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
)

// No worker is needed for coordinator-only controls; notification controls
// below use the real owner and its synthetic subscription transport. The
// watch's read is fenced, as once its pair's subscription is acknowledged.
func testContractOriginLookupWatch(ctx context.Context) *ContractOriginWatch {
	return &ContractOriginWatch{
		owner:  &ContractOriginNotifications{ctx: ctx},
		pair:   &contractOriginPair{version: connect.NewMonitorValue(uint64(0))},
		fenced: true,
	}
}

func TestContractOriginLookupCoalescesMissingWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 64
		lookupCounts := []int64{}
		for _, watch := range []*ContractOriginWatch{nil, testContractOriginLookupWatch(t.Context())} {
			var lookups atomic.Int64
			release := make(chan struct{})
			results := make(chan error, requests)
			for range requests {
				go func() {
					_, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
						lookups.Add(1)
						<-release
						return nil, ErrMissingCompanionOrigin
					})
					results <- err
				}()
			}
			synctest.Wait()
			close(release)
			for range requests {
				if err := <-results; err != ErrMissingCompanionOrigin {
					t.Fatalf("missing result changed: %v", err)
				}
			}
			lookupCounts = append(lookupCounts, lookups.Load())
		}
		if lookupCounts[0] != requests || lookupCounts[1] != 1 {
			t.Fatalf("missing lookup callbacks before/after = %v, want [64 1]", lookupCounts)
		}
		t.Logf("64 concurrent same-pair missing requests: callback attempts %d -> %d; source-derived two-read count %d -> %d", lookupCounts[0], lookupCounts[1], 2*lookupCounts[0], 2*lookupCounts[1])
	})
}

// Before its pair's subscription is acknowledged a request neither shares its
// miss nor takes another's, pending or recent: no edge could clear it.
func TestContractOriginLookupUnfencedReadsShareNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fenced := testContractOriginLookupWatch(t.Context())
		unfenced := &ContractOriginWatch{owner: fenced.owner, pair: fenced.pair}
		calls := 0
		miss := func() (*TransferEscrow, error) {
			calls += 1
			return nil, ErrMissingCompanionOrigin
		}
		// a fenced request's recent miss is shared with fenced requests only
		fenced.Lookup(t.Context(), false, miss)
		fenced.Lookup(t.Context(), false, miss)
		if calls != 1 {
			t.Fatalf("two fenced reads ran %d times, want 1", calls)
		}
		unfenced.Lookup(t.Context(), false, miss)
		if calls != 2 {
			t.Fatal("an unfenced request took a shared miss")
		}
		// an unfenced request's miss is shared with no one
		time.Sleep(contractOriginMissingReuseTimeout)
		unfenced.Lookup(t.Context(), false, miss)
		fenced.Lookup(t.Context(), false, miss)
		if calls != 4 {
			t.Fatalf("an unfenced request's miss was shared: %d reads, want 4", calls)
		}
		// nor does an unfenced request wait for a pending fenced read
		time.Sleep(contractOriginMissingReuseTimeout)
		release := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			fenced.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				<-release
				return nil, ErrMissingCompanionOrigin
			})
		}()
		synctest.Wait()
		start := time.Now()
		want := &TransferEscrow{}
		got, err := unfenced.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil || time.Since(start) != 0 {
			t.Fatalf("an unfenced request waited %s for another's read: got=%v err=%v", time.Since(start), got, err)
		}
		close(release)
		<-finished
	})
}

// The origin commits, and its notice goes out, during the first request's read
// and before the pair is subscribed, so the notice reaches nobody. A second
// request that comes between that miss and the subscription's acknowledgement
// must not take the miss: it reads for itself and finds the origin. Before this
// rule it took the miss, and waited 100 ms more than when the bucket channel's
// notice cleared it.
func TestContractOriginLookupBeforeTheSubscriptionTakesNoSharedMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		owner, _ := testDeliveryOwner(t.Context(), broker, DefaultContractOriginNotificationSettings(), nil)
		defer owner.Close()
		const bucket = 13
		keep := owner.Watch(testContractOriginPairInBucket(bucket))
		defer keep.Close()
		synctest.Wait()
		sourceId, destinationId := testContractOriginPairInBucket(bucket)
		pairChannel := contractOriginPairChannel(contractOriginPairHash(sourceId, destinationId))
		broker.SetLatency(5 * time.Millisecond)
		first := owner.Watch(sourceId, destinationId)
		defer first.Close()
		first.Update()
		if _, err := first.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
			if receivers := broker.Publish(pairChannel, ""); receivers != 0 {
				t.Fatalf("the early notice reached %d sockets, want none", receivers)
			}
			return nil, ErrMissingCompanionOrigin
		}); err != ErrMissingCompanionOrigin {
			t.Fatalf("the first request ended with %v", err)
		}
		if _, held := first.Missed(); !held {
			t.Fatal("the miss was not held")
		}
		synctest.Wait()

		second := owner.Watch(sourceId, destinationId)
		defer second.Close()
		if _, fenced := second.Update(); fenced {
			t.Fatal("the second read was fenced before the acknowledgement")
		}
		want := &TransferEscrow{}
		if got, err := second.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil }); got != want || err != nil {
			t.Fatalf("the second request took a miss that its origin had ended: got=%v err=%v", got, err)
		}
	})
}

func TestContractOriginLookupSuccessesCreateIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 32
		watch := testContractOriginLookupWatch(t.Context())
		var calls atomic.Int64
		release := make(chan struct{})
		results := make(chan *TransferEscrow, requests)
		for range requests {
			go func() {
				escrow, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
					calls.Add(1)
					<-release
					return &TransferEscrow{}, nil
				})
				if err != nil {
					t.Errorf("successful creation failed: %v", err)
				}
				results <- escrow
			}()
		}
		synctest.Wait()
		close(release)
		seen := map[*TransferEscrow]bool{}
		for range requests {
			result := <-results
			if result == nil || seen[result] {
				t.Fatal("successful contract result was shared")
			}
			seen[result] = true
		}
		if calls.Load() != requests {
			t.Fatalf("successful create calls = %d, want %d", calls.Load(), requests)
		}
	})
}

func TestContractOriginLookupSlowLeaderDoesNotRetainFollower(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		start := time.Now()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				time.Sleep(time.Second)
				return nil, ErrMissingCompanionOrigin
			})
		}()
		synctest.Wait()
		want := &TransferEscrow{}
		got, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil || time.Since(start) != 100*time.Millisecond {
			t.Fatalf("slow leader retained independent follower: got=%v err=%v elapsed=%v", got, err, time.Since(start))
		}
		<-finished
	})
}

func TestContractOriginLookupMissingExpiresFromReadStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		calls := 0
		create := func() (*TransferEscrow, error) {
			calls++
			if calls == 1 {
				time.Sleep(90 * time.Millisecond)
				return nil, ErrMissingCompanionOrigin
			}
			return &TransferEscrow{}, nil
		}
		_, _ = watch.Lookup(t.Context(), false, create)
		if _, err := watch.Lookup(t.Context(), false, create); err != ErrMissingCompanionOrigin || calls != 1 {
			t.Fatalf("recent miss not reused: err=%v calls=%d", err, calls)
		}
		time.Sleep(10 * time.Millisecond)
		if got, err := watch.Lookup(t.Context(), false, create); got == nil || err != nil || calls != 2 {
			t.Fatalf("read completion extended absence: got=%v err=%v calls=%d", got, err, calls)
		}
	})
}

func TestContractOriginLookupEventDuringReadInvalidatesMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		release := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				<-release
				return nil, ErrMissingCompanionOrigin
			})
		}()
		synctest.Wait()
		watch.pair.lookup.invalidate()
		close(release)
		<-finished
		want := &TransferEscrow{}
		got, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil {
			t.Fatalf("pre-event absence was republished: got=%v err=%v", got, err)
		}
	})
}

func TestContractOriginLookupDeadlineBypassesPendingAndCachedMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		release := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				<-release
				return nil, ErrMissingCompanionOrigin
			})
		}()
		synctest.Wait()
		want := &TransferEscrow{}
		for range 2 {
			got, err := watch.Lookup(t.Context(), true, func() (*TransferEscrow, error) { return want, nil })
			if got != want || err != nil {
				t.Fatalf("final lookup did not run independently: got=%v err=%v", got, err)
			}
			if release != nil {
				close(release)
				<-finished
				release = nil
			}
		}
	})
}

func TestContractOriginLookupCancellationAndOperationalFailureAreNotShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		leaderCtx, cancel := context.WithCancel(t.Context())
		leader := make(chan error, 1)
		go func() {
			_, err := watch.Lookup(leaderCtx, false, func() (*TransferEscrow, error) {
				<-leaderCtx.Done()
				return nil, leaderCtx.Err()
			})
			leader <- err
		}()
		synctest.Wait()
		want := &TransferEscrow{}
		follower := make(chan *TransferEscrow, 1)
		go func() {
			got, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
			if err != nil {
				t.Errorf("leader cancellation escaped to follower: %v", err)
			}
			follower <- got
		}()
		synctest.Wait()
		cancel()
		if err := <-leader; err != context.Canceled {
			t.Fatalf("leader cancellation changed: %v", err)
		}
		if got := <-follower; got != want {
			t.Fatal("independent follower did not create")
		}
		operational := errors.Join(ErrMissingCompanionOrigin, errors.New("synthetic unavailable source"))
		_, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return nil, operational })
		if err != operational {
			t.Fatal("operational result changed")
		}
		got, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil {
			t.Fatal("joined operational failure became a cached absence")
		}
	})
}

func TestContractOriginLookupCanceledFollowerDoesNotCancelLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		release := make(chan struct{})
		finished := make(chan error, 1)
		go func() {
			_, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				<-release
				return nil, ErrMissingCompanionOrigin
			})
			finished <- err
		}()
		synctest.Wait()
		followerCtx, cancel := context.WithCancel(t.Context())
		follower := make(chan error, 1)
		go func() {
			_, err := watch.Lookup(followerCtx, false, func() (*TransferEscrow, error) {
				t.Error("canceled follower opened a transaction")
				return nil, nil
			})
			follower <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-follower; err != context.Canceled {
			t.Fatalf("follower cancellation changed: %v", err)
		}
		close(release)
		if err := <-finished; err != ErrMissingCompanionOrigin {
			t.Fatalf("follower canceled leader: %v", err)
		}
	})
}

func TestContractOriginLookupPanicReleasesFollower(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := testContractOriginLookupWatch(t.Context())
		release := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			defer func() { _ = recover() }()
			_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
				<-release
				panic("synthetic lookup failure")
			})
		}()
		synctest.Wait()
		want := &TransferEscrow{}
		follower := make(chan *TransferEscrow, 1)
		go func() {
			got, _ := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
			follower <- got
		}()
		synctest.Wait()
		close(release)
		<-finished
		if got := <-follower; got != want {
			t.Fatal("panic retained or failed another caller")
		}
	})
}

func TestContractOriginLookupRestartAcknowledgementInvalidatesMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opened := make(chan testContractOriginOpen, contractOriginBucketCount)
		owner := testContractOriginOwner(t.Context(), DefaultContractOriginNotificationSettings(), opened)
		defer owner.Close()
		sourceId, destinationId := server.NewId(), server.NewId()
		watch := owner.Watch(sourceId, destinationId)
		defer watch.Close()
		first := <-opened
		first.subscription.events <- &redis.Subscription{Kind: "ssubscribe", Channel: first.channel, Count: 1}
		synctest.Wait()
		// the watch missed, so its pair is held and subscribed, and its reads are
		// fenced from then on
		watch.Update()
		watch.Missed()
		synctest.Wait()
		if _, fenced := watch.Update(); !fenced {
			t.Fatal("the fixture's read is not fenced")
		}
		first.subscription.events <- errors.New("synthetic Redis restart")
		second := <-opened
		_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return nil, ErrMissingCompanionOrigin })
		// the held pair resubscribes, and its acknowledgement resyncs it
		second.subscription.events <- &redis.Subscription{Kind: "ssubscribe", Channel: second.channel, Count: 1}
		synctest.Wait()
		want := &TransferEscrow{}
		got, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil {
			t.Fatal("reconnected acknowledgement retained pre-ack absence")
		}
		_, _ = watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return nil, ErrMissingCompanionOrigin })
		watch.Close()
		replacement := owner.Watch(sourceId, destinationId)
		defer replacement.Close()
		got, err = replacement.Lookup(t.Context(), false, func() (*TransferEscrow, error) { return want, nil })
		if got != want || err != nil {
			t.Fatal("retired pair's absence survived a new registration")
		}
	})
}

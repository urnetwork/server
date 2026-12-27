package controller

// Whole companion waits against an owner on the in-memory shard broker, where
// the subscription comes late, fails, recovers, or is dropped
// (CPUOPT7-ORIGIN-DELIVERY.md Build B). Virtual time pins every read. The
// orderings of one wait are in connect_companion_origin_delivery_test.go.

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
)

// The subscription cannot be opened when the wait starts, so the wait polls on
// its schedule. Redis answers again at 700 ms, and the owner's next try, at 1 s,
// subscribes the pair: the wait reads again at once, not at its 1.1 s poll. An
// origin that committed while there was no subscription, whose notice reached
// nobody, is found by that read. One that commits later wakes the wait itself,
// by its notice. Only reads after the recovery are fenced.
func TestCompanionOriginWaitFollowsARecoveringSubscription(t *testing.T) {
	for _, c := range []struct {
		commit    time.Duration
		wantReads []time.Duration
		wantEvent float64
	}{
		{
			commit:    800 * time.Millisecond,
			wantReads: []time.Duration{0, 100 * time.Millisecond, 600 * time.Millisecond, time.Second},
		},
		{
			commit:    1730 * time.Millisecond,
			wantReads: []time.Duration{0, 100 * time.Millisecond, 600 * time.Millisecond, time.Second, 1500 * time.Millisecond, 1730 * time.Millisecond},
			wantEvent: 1,
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			broker := redisshardtest.NewBroker()
			broker.SetFailOpen(true)
			time.AfterFunc(700*time.Millisecond, func() { broker.SetFailOpen(false) })
			owner := newOriginDeliveryTestOwner(t.Context(), broker)
			defer owner.Close()
			sourceId, destinationId := server.NewId(), server.NewId()
			registrationsBefore := testutil.ToFloat64(companionOriginWakeCounter.WithLabelValues("registration"))
			eventsBefore := testutil.ToFloat64(companionOriginWakeCounter.WithLabelValues("event"))
			wait := runOriginDeliveryTestWait(t.Context(), broker, owner, sourceId, destinationId, originDeliveryTestCommit{at: c.commit}, originDeliveryTestPairChannel, 0)
			if wait.err != nil || wait.escrow == nil || !slices.Equal(wait.reads, c.wantReads) {
				t.Fatalf("commit at %s: reads %v err %v, want the origin found by %v", c.commit, wait.reads, wait.err, c.wantReads)
			}
			for i, fenced := range wait.fenced {
				if fenced != (time.Second <= wait.reads[i]) {
					t.Fatalf("commit at %s: read %d at %s fenced=%t; only reads after the recovery are", c.commit, i, wait.reads[i], fenced)
				}
			}
			if registrations := testutil.ToFloat64(companionOriginWakeCounter.WithLabelValues("registration")) - registrationsBefore; registrations != 1 {
				t.Fatalf("commit at %s: %v registration wakes, want 1", c.commit, registrations)
			}
			if events := testutil.ToFloat64(companionOriginWakeCounter.WithLabelValues("event")) - eventsBefore; events != c.wantEvent {
				t.Fatalf("commit at %s: %v event wakes, want %v", c.commit, events, c.wantEvent)
			}
		})
	}
}

// A wait holds its pair's subscription only while it waits. Whether it finds
// the origin, gives up at 3 s or is canceled, the pair is unsubscribed as soon
// as the request closes its watch, and later notices reach nobody.
func TestCompanionOriginWaitDropsItsSubscriptionWhenItEnds(t *testing.T) {
	for _, outcome := range []string{"found", "gave up", "canceled"} {
		synctest.Test(t, func(t *testing.T) {
			broker := redisshardtest.NewBroker()
			owner := newOriginDeliveryTestOwner(t.Context(), broker)
			defer owner.Close()
			sourceId, destinationId := server.NewId(), server.NewId()
			pairChannel := model.Testing_ContractOriginPublications(sourceId, destinationId)[0][0]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			commit := originDeliveryTestCommit{never: true}
			want := model.ErrMissingCompanionOrigin
			switch outcome {
			case "found":
				commit = originDeliveryTestCommit{at: 250 * time.Millisecond}
				want = nil
			case "canceled":
				time.AfterFunc(250*time.Millisecond, cancel)
				want = context.Canceled
			}
			var subscribersDuringWait atomic.Int64
			time.AfterFunc(200*time.Millisecond, func() { subscribersDuringWait.Store(int64(broker.Subscribers(pairChannel))) })
			wait := runOriginDeliveryTestWait(ctx, broker, owner, sourceId, destinationId, commit, originDeliveryTestPairChannel, 0)
			if !errors.Is(wait.err, want) || (want == nil && wait.escrow == nil) {
				t.Fatalf("%s: the wait ended with %v after %s", outcome, wait.err, wait.elapsed)
			}
			if subscribers := subscribersDuringWait.Load(); subscribers != 1 {
				t.Fatalf("%s: the pair had %d subscribers during the wait, want this one", outcome, subscribers)
			}
			synctest.Wait()
			if subscribers := broker.Subscribers(pairChannel); subscribers != 0 {
				t.Fatalf("%s: %d subscribers stay after the wait ended", outcome, subscribers)
			}
			if receivers := broker.Publish(pairChannel, ""); receivers != 0 {
				t.Fatalf("%s: a notice after the wait reached %d sockets", outcome, receivers)
			}
		})
	}
}

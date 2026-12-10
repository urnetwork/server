// Pins the order in which the extender writers lock an extender's rows: its row
// first, then its addresses (lockNetworkExtenderInTx).
package model

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// How long the rendezvous holds the first writer to reach it for a second. Far
// below the transactions' lock timeout (server.PgLockTimeout), which a writer
// queued on the extender's row behind a held one must not reach.
const extenderLockRendezvousWindow = 500 * time.Millisecond

// Holds each writer that reaches it, after the writer deactivated its own
// address and before it locks the extender's other addresses, until a second
// writer is there too or the window passes, and counts how many were ever
// there at once.
//
// Two writers that each lock their own address first both get there, each
// holding the address the other then waits for: the deadlock PostgreSQL breaks
// after deadlock_timeout. Two that take the extender's row first never do,
// since the second still waits for that row.
type extenderLockRendezvous struct {
	window    time.Duration
	stateLock sync.Mutex
	inside    int
	maxInside int
	met       chan struct{}
	metClosed bool
}

func newExtenderLockRendezvous(window time.Duration) *extenderLockRendezvous {
	return &extenderLockRendezvous{
		window: window,
		met:    make(chan struct{}),
	}
}

func (self *extenderLockRendezvous) arrive() {
	self.stateLock.Lock()
	self.inside += 1
	self.maxInside = max(self.maxInside, self.inside)
	if self.inside == 2 && !self.metClosed {
		self.metClosed = true
		close(self.met)
	}
	self.stateLock.Unlock()

	select {
	case <-self.met:
	case <-time.After(self.window):
	}

	self.stateLock.Lock()
	self.inside -= 1
	self.stateLock.Unlock()
}

// The most writers that were inside the rendezvous at once.
func (self *extenderLockRendezvous) maxInsideAtOnce() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.maxInside
}

// Runs the writers on their own goroutines, released together, and fails the
// test with whatever one of them raised.
func runExtenderWritersAtOnce(t testing.TB, writers ...func()) {
	start := make(chan struct{})
	raised := make([]any, len(writers))
	var wait sync.WaitGroup
	for i, writer := range writers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer func() {
				raised[i] = recover()
			}()
			<-start
			writer()
		}()
	}
	close(start)
	wait.Wait()
	for i, r := range raised {
		if r != nil {
			t.Fatalf("writer %d raised: %v", i, r)
		}
	}
}

// The revocations queued for one extender.
func testLockOrderRevocationCount(ctx context.Context, extenderId server.Id) int {
	count := 0
	for _, publish := range Testing_GetNetworkExtenderPublishes(ctx) {
		if publish.ExtenderId == extenderId && publish.Kind == NetworkExtenderPublishKindRevocation {
			count += 1
		}
	}
	return count
}

// Two workers of one probe pass that fail the two families of one extender at
// once queue on the extender's row.
//
// Each deactivates its own address and then locks the extender's other active
// addresses to decide the revocation. Taking its own address first, each held
// the address the other waited for, and PostgreSQL broke the cycle after
// deadlock_timeout: on Main 9 to 16 an hour from 2026-12-09, one for about a
// quarter of the dual-stack identities the probes revoked, each at the end of
// a pass. The extender was still revoked exactly once, by the transaction run
// again, and still must be.
func TestRecordNetworkExtenderProbeResultBothFamiliesAtOnceQueueOnTheExtender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		publicKey := []byte("extender-public-key-lockorder-001")

		sign, _ := testRecordSigner()
		activated := ActivateNetworkExtender(ctx, testExtenderActivation(publicKey, 4, "192.0.2.17"), sign)
		ActivateNetworkExtender(ctx, testExtenderActivation(publicKey, 6, "2001:db8::17"), sign)
		extenderId := activated.Extender.ExtenderId

		probe := func(ipVersion int) *NetworkExtenderProbeOutcome {
			return RecordNetworkExtenderProbeResult(
				ctx,
				extenderId,
				ipVersion,
				false,
				server.NowUtc(),
				ExtenderTestingMaxConsecutiveProbeFailures,
				testRevocationSigner(),
			)
		}
		// both families one failure short of the budget
		for range ExtenderTestingMaxConsecutiveProbeFailures - 1 {
			probe(4)
			probe(6)
		}

		rendezvous := newExtenderLockRendezvous(extenderLockRendezvousWindow)
		Testing_NetworkExtenderProbeBarrier = rendezvous.arrive
		t.Cleanup(func() {
			Testing_NetworkExtenderProbeBarrier = nil
		})

		outcomes := make([]*NetworkExtenderProbeOutcome, 2)
		runExtenderWritersAtOnce(
			t,
			func() { outcomes[0] = probe(4) },
			func() { outcomes[1] = probe(6) },
		)
		Testing_NetworkExtenderProbeBarrier = nil

		// never both inside, each holding its own address
		connect.AssertEqual(t, rendezvous.maxInsideAtOnce(), 1)

		connect.AssertEqual(t, outcomes[0].AddressDeactivated, true)
		connect.AssertEqual(t, outcomes[1].AddressDeactivated, true)
		// the second to commit revokes it
		connect.AssertEqual(t, outcomes[0].ExtenderRevoked != outcomes[1].ExtenderRevoked, true)

		stored := Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Extender.Active, false)
		connect.AssertEqual(t, stored.Extender.RevokeTime != nil, true)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		connect.AssertEqual(t, stored.Addresses[1].Active, false)
		connect.AssertEqual(t, testLockOrderRevocationCount(ctx, extenderId), 1)
	})
}

// An activation that retires an identity it displaced on one family, and a
// probe that fails the identity's other family at the same moment, queue on
// the identity's row.
//
// The retirement deactivated the displaced address first and then locked the
// identity's other addresses, as a probe's failure did, so the two held one
// address each and waited for the other's.
func TestRetireDisplacedNetworkExtendersAndAProbeOfTheOtherFamilyQueueOnTheExtender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sign, _ := testRecordSigner()

		olderKey := []byte("extender-public-key-lockorder-old1")
		older := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 4, "192.0.2.43", 443, connect.ExtenderCarrierTcp,
		), sign)
		ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 6, "2001:db8::43", 443, connect.ExtenderCarrierTcp,
		), sign)
		olderId := older.Extender.ExtenderId

		probe := func() *NetworkExtenderProbeOutcome {
			return RecordNetworkExtenderProbeResult(
				ctx,
				olderId,
				6,
				false,
				server.NowUtc(),
				ExtenderTestingMaxConsecutiveProbeFailures,
				testRevocationSigner(),
			)
		}
		// the other family one failure short of the budget
		for range ExtenderTestingMaxConsecutiveProbeFailures - 1 {
			probe()
		}

		// a new identity of the network at the older one's ipv4 tcp address
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-lockorder-new1"), 4, "192.0.2.43", 443, connect.ExtenderCarrierTcp,
		), sign)

		rendezvous := newExtenderLockRendezvous(extenderLockRendezvousWindow)
		Testing_NetworkExtenderProbeBarrier = rendezvous.arrive
		Testing_NetworkExtenderRetireBarrier = rendezvous.arrive
		t.Cleanup(func() {
			Testing_NetworkExtenderProbeBarrier = nil
			Testing_NetworkExtenderRetireBarrier = nil
		})

		var retirements []*NetworkExtenderRetirement
		var outcome *NetworkExtenderProbeOutcome
		runExtenderWritersAtOnce(
			t,
			func() {
				retirements = RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())
			},
			func() { outcome = probe() },
		)
		Testing_NetworkExtenderProbeBarrier = nil
		Testing_NetworkExtenderRetireBarrier = nil

		// never both inside, each holding one of the identity's addresses
		connect.AssertEqual(t, rendezvous.maxInsideAtOnce(), 1)

		connect.AssertEqual(t, len(retirements), 1)
		connect.AssertEqual(t, retirements[0].ExtenderId, olderId)
		connect.AssertEqual(t, outcome.AddressDeactivated, true)
		// the second to commit revokes it
		connect.AssertEqual(t, retirements[0].ExtenderRevoked != outcome.ExtenderRevoked, true)

		stored := Testing_GetNetworkExtender(ctx, olderId)
		connect.AssertEqual(t, stored.Extender.Active, false)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		// retired, not failed, so no probe for its return takes it back
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 0)
		connect.AssertEqual(t, stored.Addresses[1].Active, false)
		connect.AssertEqual(t, testLockOrderRevocationCount(ctx, olderId), 1)

		newerStored := Testing_GetNetworkExtender(ctx, newer.Extender.ExtenderId)
		connect.AssertEqual(t, newerStored.Extender.Active, true)
	})
}

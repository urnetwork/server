// Pins the order in which the extender writers lock an extender's rows: its row
// first, then its addresses (lockNetworkExtenderInTx).
package model

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Only a bound on a broken run: a writer that sees none of the rendezvous's
// conditions this long fails the test instead of hanging it. The conditions
// themselves are read from the database, never from a wait.
const extenderLockRendezvousStuck = 60 * time.Second

// How often a writer held in the rendezvous reads the database again.
const extenderLockRendezvousPoll = 10 * time.Millisecond

// Holds each writer that reaches it, after the writer deactivated its own
// address and before it locks the extender's other addresses, until it can
// tell the order the writers lock in, and counts how many were ever there at
// once. It lets the writer go on when:
//   - a second writer is there too. Both hold their own address, and each
//     then waits for the other's: the deadlock PostgreSQL breaks after
//     deadlock_timeout;
//   - another backend of this database waits for a lock in a statement on an
//     extender table. Here that is the other writer, queued on the extender's
//     row, which it locks before anything else;
//   - every other writer has returned, so no second one can come.
//
// What it decides on is what the database reports, so it decides the same
// whatever the machine's load.
type extenderLockRendezvous struct {
	ctx       context.Context
	stateLock sync.Mutex
	inside    int
	maxInside int
	// writers started and not yet returned
	running   int
	stuck     bool
	met       chan struct{}
	metClosed bool
}

func newExtenderLockRendezvous(ctx context.Context) *extenderLockRendezvous {
	return &extenderLockRendezvous{
		ctx: ctx,
		met: make(chan struct{}),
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
	defer func() {
		self.stateLock.Lock()
		self.inside -= 1
		self.stateLock.Unlock()
	}()

	stuckTime := time.Now().Add(extenderLockRendezvousStuck)
	for {
		select {
		case <-self.met:
			return
		default:
		}
		self.stateLock.Lock()
		alone := self.running <= 1
		self.stateLock.Unlock()
		if alone || testExtenderLockWaiting(self.ctx) {
			return
		}
		if time.Now().After(stuckTime) {
			self.stateLock.Lock()
			self.stuck = true
			self.stateLock.Unlock()
			return
		}
		select {
		case <-self.met:
			return
		case <-time.After(extenderLockRendezvousPoll):
		}
	}
}

// The most writers that were inside the rendezvous at once.
func (self *extenderLockRendezvous) maxInsideAtOnce() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.maxInside
}

// Whether a writer gave up on the rendezvous.
func (self *extenderLockRendezvous) gaveUp() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stuck
}

// Runs the writers on their own goroutines, released together, and fails the
// test with whatever one of them raised.
func (self *extenderLockRendezvous) runWritersAtOnce(t testing.TB, writers ...func()) {
	self.stateLock.Lock()
	self.running = len(writers)
	self.stateLock.Unlock()
	start := make(chan struct{})
	raised := make([]any, len(writers))
	var wait sync.WaitGroup
	for i, writer := range writers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer func() {
				self.stateLock.Lock()
				self.running -= 1
				self.stateLock.Unlock()
			}()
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

// Whether another backend of this database waits for a lock in a statement on
// an extender table.
func testExtenderLockWaiting(ctx context.Context) (waiting bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE
					datname = current_database() AND
					pid != pg_backend_pid() AND
					wait_event_type = 'Lock' AND
					query LIKE '%network_extender%'
			)
			`,
		).Scan(&waiting))
	})
	return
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

		rendezvous := newExtenderLockRendezvous(ctx)
		Testing_NetworkExtenderProbeBarrier = rendezvous.arrive
		t.Cleanup(func() {
			Testing_NetworkExtenderProbeBarrier = nil
		})

		outcomes := make([]*NetworkExtenderProbeOutcome, 2)
		rendezvous.runWritersAtOnce(
			t,
			func() { outcomes[0] = probe(4) },
			func() { outcomes[1] = probe(6) },
		)
		Testing_NetworkExtenderProbeBarrier = nil

		// never both inside, each holding its own address
		connect.AssertEqual(t, rendezvous.gaveUp(), false)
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

		rendezvous := newExtenderLockRendezvous(ctx)
		Testing_NetworkExtenderProbeBarrier = rendezvous.arrive
		Testing_NetworkExtenderRetireBarrier = rendezvous.arrive
		t.Cleanup(func() {
			Testing_NetworkExtenderProbeBarrier = nil
			Testing_NetworkExtenderRetireBarrier = nil
		})

		var retirements []*NetworkExtenderRetirement
		var outcome *NetworkExtenderProbeOutcome
		rendezvous.runWritersAtOnce(
			t,
			func() {
				retirements = RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())
			},
			func() { outcome = probe() },
		)
		Testing_NetworkExtenderProbeBarrier = nil
		Testing_NetworkExtenderRetireBarrier = nil

		// never both inside, each holding one of the identity's addresses
		connect.AssertEqual(t, rendezvous.gaveUp(), false)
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

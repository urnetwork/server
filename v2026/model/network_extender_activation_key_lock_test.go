package model

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Two families of one new key the volunteer share selected activate at once.
// The first, on an address an open record listed, decides open, stores, and is
// held inside its transaction (its signer) while the second, on a fresh
// address, starts. The store reads committed rows
// (ActivateNetworkExtenderWithinWebRtcOnlyRoom), where a repeatable read upsert
// of the second failed to serialize and decided again, so the activations of
// a key take turns on the key's lock before they decide. Root cause guarded:
// without the turn the second decided gated before the first committed, and
// its upsert stored the gated tier over a key the first had queued for the
// mesh. Observable: the second waits, then keeps the open tier the first
// stored, and queues its record for the mesh as the first did.
func TestActivationsOfOneKeyDecideTheTierInTurn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		// an open extender lists 2001:db8:90::/64, so an address there is
		// published
		ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-key-lock-publisher"), 6, "2001:db8:90::1"), testVolunteerGatedSigner)

		key := []byte("synthetic-key-lock-volunteer")
		var group sync.WaitGroup
		defer group.Wait()
		firstHold := newTestMeasurementRaceHold()
		defer firstHold.let()

		first := goTestMeasurementRace(t, &group, func() *NetworkExtenderWithAddresses {
			return ActivateNetworkExtender(
				ctx,
				testVolunteerGatedActivation(key, 6, "2001:db8:90::100"),
				func(extender *NetworkExtender, addresses []*NetworkExtenderAddress, issueTime time.Time) ([]byte, error) {
					// the signer runs in the store's transaction, after its
					// upserts
					firstHold.hold()
					return testVolunteerGatedSigner(extender, addresses, issueTime)
				},
			)
		})
		firstHold.await(t)
		second := goTestMeasurementRace(t, &group, func() *NetworkExtenderWithAddresses {
			return ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, 4, "192.0.2.100"), testVolunteerGatedSigner)
		})
		awaitTestMeasurementRaceLockWait(t, ctx)
		firstHold.let()

		firstActivated := receiveTestMeasurementRace(t, first)
		secondActivated := receiveTestMeasurementRace(t, second)
		if firstActivated == nil || secondActivated == nil || firstActivated.Extender.ExtenderId != secondActivated.Extender.ExtenderId {
			t.Fatalf("the two families were not stored as one extender")
		}
		extenderId := firstActivated.Extender.ExtenderId
		connect.AssertEqual(t, testVolunteerGatedStoredTier(ctx, extenderId), connect.ExtenderDirectoryTierOpen)
		connect.AssertEqual(t, testVolunteerGatedRecordRows(ctx, extenderId), 2)
	})
}

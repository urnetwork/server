//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-11's step 5, the beacon's half: past the rate of Chutes' evidence endpoint the broker reads a model's evidence
// once a window under a beacon's nonce, and a device goes on with it for the machines its own read assigned
// (DESIGN-COMPUTE §5.6).
package sidecare2e

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// See INTEGRATION.md, TEEP-11, step 5.
func runUserTeep11Beacon(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	const window = 10 * time.Minute
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true},
		answer, "It shuts at nine.", "The lease is filed.")
	args.Harness = userTeepLongClaim
	cached := args.Broker
	args.Broker = func(settings *computeservice.ComputeEngineSettings) {
		cached(settings)
		settings.Broker.BeaconEnabled = true
	}
	// the broker reads the stand-in vendor's chain, which her device's settings pin too, and asks no drand relay
	args.Deps = func(world *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
		world.settings.Broker.Attest = world.seller.evidence.AttestSettings()
		deps.BeaconRounds = world.seller.evidence.Beacon()
	}
	runUserTeeCaseOf(t, "TEEP-11", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		settings := service.Settings()
		settings.EvidenceReadMaxCount, settings.EvidenceReadWindow, settings.EvidenceRetryAfterSent = 1, window, true
		answered := func() []*computetest.FakeTeeEvidenceRead {
			reads := []*computetest.FakeTeeEvidenceRead{}
			for _, read := range service.EvidenceReads() {
				switch {
				case read.Err == nil:
					reads = append(reads, read)
				case !errors.Is(read.Err, computetest.ErrFakeTeeRate):
					t.Fatalf("the endpoint refused a read for more than its rate: %v", read.Err)
				}
			}
			return reads
		}
		dana := world.addPerson(ctx, "user-teep-11-beacon-dana")

		// Her device's own read is the one the endpoint answers in this window. The read ahead of the next call is over
		// the rate, and so is the broker's, so a call with no checked machine waits for capacity: never a lesser check.
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		awaitPassiveVaultT3(t, ctx, "the read ahead and the broker's to be refused", func(context.Context) (bool, error) {
			return 3 <= len(service.EvidenceReads()), nil
		})
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorCapacity, userTeepEvidenceRate)
		if reads := answered(); len(reads) != 1 {
			t.Fatalf("the endpoint answered %d reads in its first window, wanted her device's one", len(reads))
		}
		world.reached("the endpoint's rate")

		// The endpoint takes one read again, and it is the broker's, under a beacon's nonce. Her agent goes on with it,
		// and so does another in the same window, with no read more.
		world.clock.Advance(window)
		world.seller.clock.Advance(window)
		beacons := world.seller.evidence.Beacon().Reads()
		agent.requireServed(ctx, "And when does it shut?", "It shuts at nine.", userTeeRegion)
		second := dana.newAgent("lease", userTeeModel, sidecar.HarnessHedgeOff)
		second.requireServed(ctx, "File the harbor's lease.", "The lease is filed.", userTeeRegion)
		reads := answered()
		if len(reads) != 2 {
			t.Fatalf("the endpoint answered %d reads, wanted the broker's one after her device's", len(reads))
		}
		if next := world.seller.evidence.Beacon().Reads(); next != beacons+1 {
			t.Fatalf("the broker read the beacon %d times in one window", next-beacons)
		}
		requireUserTeepBeaconNonce(t, world, reads[1].Nonce)
		world.cutAt(ctx, 0, 1, dana)

		// A device that never read the list itself takes nothing the broker relays.
		bob := world.addPerson(ctx, "user-teep-11-beacon-bob")
		bob.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorCapacity, userTeepEvidenceRate)

		if calls := world.provider.Calls(); len(calls) != 0 {
			t.Fatalf("a provider with no TEE was sent %d calls", len(calls))
		}
		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana, bob)
		world.requirePrivate(map[string]string{"TEEP-11 prompt": "Juniper canary", "TEEP-11 answer": "Maple canary"})
	})
}

// The nonce of the read the broker made is a round's of the chain her device pins, from the window just past.
func requireUserTeepBeaconNonce(t testing.TB, world *userTeeWorld, nonce string) {
	t.Helper()
	beacon, err := sidecar.NewAttestBeacon(world.seller.evidence.AttestSettings())
	if err != nil {
		t.Fatal(err)
	}
	now := world.seller.clock.Now()
	newest, err := world.seller.evidence.Beacon().Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for round := newest.Round; 0 < round; round -= 1 {
		want, err := beacon.Verify(world.seller.evidence.Beacon().Round(round), now)
		if err != nil {
			break
		}
		if hex.EncodeToString(want[:]) == nonce {
			return
		}
	}
	t.Fatalf("the broker's read carries %s, no fresh round's nonce", nonce)
}

func TestE2eFeatSignedPolicyBeacon(t *testing.T) {
	runUserTeep11Beacon(t)
}

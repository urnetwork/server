package controller

// An activation accepted on the tcp carrier retires the older identities of its
// own network at the tcp address it proved (model.RetireDisplacedNetworkExtenders).
// A provider that restarted without its state registered a new device with a
// new identity at its address every twenty minutes or so; each older identity
// stayed active, carried by gossip, until the probes failed it as "extender
// leaf is not signed by the record key" and revoked it about an hour later.

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The address the restarting provider activates from, and its tcp port.
const testRetireExtenderIp = "198.51.100.30"
const testRetireExtenderTcpPort = 443

// The newer identity of a network at the tcp address retires the older one at
// once: it is revoked, its revocation is queued for gossip, and it is out of
// the probes, active and for its return. Another network's identity at the
// same address is untouched.
func TestExtenderActivateRetiresTheOlderIdentityOfItsNetworkAtItsTcpAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderConfig(t, nil)

		settings := DefaultExtenderActivateSettings()
		// the activations of this test spend no budget that could refuse one
		settings.AddressIpv4RateLimit = 100
		settings.ProvenAddressIpv4RateLimit = 100
		service := newExtenderActivateService(settings)
		service.testProbes = testFakeExtenderProbes(nil)

		account := newTestExtenderAccount(ctx)
		otherAccount := newTestExtenderAccount(ctx)
		// each restart of a provider that keeps no state is a new device with a
		// new identity key, at the same address
		older := account.newHost(t, ctx)
		other := otherAccount.newHost(t, ctx)
		newer := account.newHost(t, ctx)

		activate := func(host *testExtenderHost) server.Id {
			t.Helper()
			result, err := service.activate(&ExtenderActivateArgs{
				PublicKeyHex: hex.EncodeToString(host.publicKey),
				TcpPort:      testRetireExtenderTcpPort,
				Carriers:     []string{connect.ExtenderCarrierTcp},
			}, host.session(ctx, testRetireExtenderIp))
			if err != nil {
				t.Fatal(err)
			}
			if !result.Activated {
				t.Fatalf("the activation was refused: %s", result.Error)
			}
			return *result.ExtenderId
		}

		olderId := activate(older)
		otherId := activate(other)
		newerId := activate(newer)

		olderStored := model.Testing_GetNetworkExtender(ctx, olderId)
		t.Logf(
			"after the newer identity of its network activated at its tcp address, the older identity is active %t",
			olderStored.Extender.Active,
		)
		if olderStored.Extender.Active || olderStored.Extender.RevokeTime == nil {
			t.Fatalf("the older identity of the network is still active at the tcp address its newer identity holds")
		}
		connect.AssertEqual(t, len(olderStored.Addresses), 1)
		connect.AssertEqual(t, olderStored.Addresses[0].Active, false)
		// left with no failures, so the probes for an address's return leave it
		// alone
		connect.AssertEqual(t, olderStored.Addresses[0].ConsecutiveProbeFailures, 0)

		// the revocation is queued for gossip, after the older identity's record
		revocationCount := 0
		for _, publish := range model.Testing_GetNetworkExtenderPublishes(ctx) {
			if publish.ExtenderId == olderId && publish.Kind == model.NetworkExtenderPublishKindRevocation {
				revocationCount += 1
				if !publish.CreateTime.After(*olderStored.Extender.RecordIssueTime) {
					t.Fatalf("the revocation at %s is not after the older identity's record at %s",
						publish.CreateTime, *olderStored.Extender.RecordIssueTime)
				}
			}
		}
		connect.AssertEqual(t, revocationCount, 1)

		// the newer identity and the other network's identity are active and
		// probed; the older one is in neither probe set
		for _, extenderId := range []server.Id{newerId, otherId} {
			stored := model.Testing_GetNetworkExtender(ctx, extenderId)
			connect.AssertEqual(t, stored.Extender.Active, true)
			connect.AssertEqual(t, len(stored.Addresses), 1)
			connect.AssertEqual(t, stored.Addresses[0].Active, true)
		}
		probedExtenderIds := map[server.Id]bool{}
		for _, target := range model.GetActiveNetworkExtenderProbeTargets(ctx) {
			probedExtenderIds[target.ExtenderId] = true
		}
		connect.AssertEqual(t, probedExtenderIds[olderId], false)
		connect.AssertEqual(t, probedExtenderIds[newerId], true)
		connect.AssertEqual(t, probedExtenderIds[otherId], true)
		for _, target := range model.GetNetworkExtenderRecoveryProbeTargets(
			ctx,
			server.NowUtc().Add(-24*time.Hour),
			// the probes' failure budget (taskworker ExtenderMaxConsecutiveProbeFailures)
			6,
		) {
			if target.ExtenderId == olderId {
				t.Fatalf("the retired identity is probed for its return")
			}
		}
	})
}

// Pins which identities an activation retires at the tcp address it proved.
package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// One activation of publicKey by a new client of networkId, accepted on the tcp
// carrier at ip and tcpPort: what a provider that restarts without its state
// posts with each new identity.
func testRetireExtenderActivation(
	networkId server.Id,
	publicKey []byte,
	ipVersion int,
	ip string,
	tcpPort int,
	carriers ...string,
) *NetworkExtenderActivation {
	activation := testExtenderActivation(publicKey, ipVersion, ip)
	activation.NetworkId = networkId
	activation.TcpPort = tcpPort
	activation.Carriers = carriers
	return activation
}

// The publishes of one extender of the given kind.
func testRetireExtenderPublishCount(ctx context.Context, extenderId server.Id, kind int) int {
	count := 0
	for _, publish := range Testing_GetNetworkExtenderPublishes(ctx) {
		if publish.ExtenderId == extenderId && publish.Kind == kind {
			count += 1
		}
	}
	return count
}

// The newer identity of a network at a tcp address retires the older one there:
// its address is deactivated with no failures, so no probe for its return takes
// it back, and it is revoked with a revocation queued after its newest record.
// Another network's identity at the same address keeps its place.
func TestRetireDisplacedNetworkExtendersRetiresTheOlderIdentityOfTheNetworkAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		otherNetworkId := server.NewId()
		sign, _ := testRecordSigner()

		older := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-older-1"), 4, "192.0.2.40", 443, connect.ExtenderCarrierTcp,
		), sign)
		other := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			otherNetworkId, []byte("extender-public-key-retire-other-1"), 4, "192.0.2.40", 443, connect.ExtenderCarrierTcp,
		), sign)
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-newer-1"), 4, "192.0.2.40", 443, connect.ExtenderCarrierTcp,
		), sign)

		retirements := RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())
		connect.AssertEqual(t, len(retirements), 1)
		connect.AssertEqual(t, retirements[0].ExtenderId, older.Extender.ExtenderId)
		connect.AssertEqual(t, retirements[0].IpVersion, 4)
		connect.AssertEqual(t, retirements[0].ExtenderRevoked, true)

		olderStored := Testing_GetNetworkExtender(ctx, older.Extender.ExtenderId)
		connect.AssertEqual(t, olderStored.Extender.Active, false)
		connect.AssertEqual(t, olderStored.Extender.RevokeTime != nil, true)
		connect.AssertEqual(t, olderStored.Extender.RevokeTime.After(*olderStored.Extender.RecordIssueTime), true)
		connect.AssertEqual(t, olderStored.Addresses[0].Active, false)
		connect.AssertEqual(t, olderStored.Addresses[0].ConsecutiveProbeFailures, 0)
		connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, older.Extender.ExtenderId, NetworkExtenderPublishKindRevocation), 1)

		for _, kept := range []*NetworkExtenderWithAddresses{other, newer} {
			stored := Testing_GetNetworkExtender(ctx, kept.Extender.ExtenderId)
			connect.AssertEqual(t, stored.Extender.Active, true)
			connect.AssertEqual(t, stored.Addresses[0].Active, true)
			connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, kept.Extender.ExtenderId, NetworkExtenderPublishKindRevocation), 0)
		}

		connect.AssertEqual(t, len(GetNetworkExtenderRecoveryProbeTargets(
			ctx,
			server.NowUtc().AddDate(0, 0, -1),
			ExtenderTestingMaxConsecutiveProbeFailures,
		)), 0)

		// a second pass finds nothing left to retire
		connect.AssertEqual(t, len(RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())), 0)
	})
}

// Only the same tcp address is displaced. The network's identity on another
// port of the ip is a second extender behind the same address, and its
// identity accepted on the webrtc carrier alone is reached through its own
// client, so both keep their place.
func TestRetireDisplacedNetworkExtendersKeepsOtherPortsAndWebRtcOnlyAddresses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sign, _ := testRecordSigner()

		otherPort := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-port-01"), 4, "192.0.2.41", 8443, connect.ExtenderCarrierTcp,
		), sign)
		webRtcOnly := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-webrtc-1"), 4, "192.0.2.41", 443, connect.ExtenderCarrierWebRtc,
		), sign)
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-newer-2"), 4, "192.0.2.41", 443, connect.ExtenderCarrierTcp,
		), sign)

		connect.AssertEqual(t, len(RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())), 0)
		for _, kept := range []*NetworkExtenderWithAddresses{otherPort, webRtcOnly, newer} {
			stored := Testing_GetNetworkExtender(ctx, kept.Extender.ExtenderId)
			connect.AssertEqual(t, stored.Extender.Active, true)
			connect.AssertEqual(t, stored.Addresses[0].Active, true)
		}
	})
}

// An activation that was not accepted on the tcp carrier proved no tcp address,
// and retires nothing there.
func TestRetireDisplacedNetworkExtendersRetiresNothingForAWebRtcActivation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sign, _ := testRecordSigner()

		older := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-older-3"), 4, "192.0.2.43", 443, connect.ExtenderCarrierTcp,
		), sign)
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-newer-3"), 4, "192.0.2.43", 443, connect.ExtenderCarrierWebRtc,
		), sign)

		connect.AssertEqual(t, len(RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())), 0)
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, older.Extender.ExtenderId).Extender.Active, true)
	})
}

// The displaced address alone is retired: an older identity on both families
// keeps its other family's address, which the activation proved nothing about,
// and stays active with it, as the probes leave an extender that keeps a
// family (TestRecordNetworkExtenderProbeResultKeepsTheExtenderWhileAFamilyRemains).
func TestRetireDisplacedNetworkExtendersKeepsTheOtherFamily(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sign, _ := testRecordSigner()
		olderKey := []byte("extender-public-key-retire-older-4")

		older := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 4, "192.0.2.44", 443, connect.ExtenderCarrierTcp,
		), sign)
		ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 6, "2001:db8::44", 443, connect.ExtenderCarrierTcp,
		), sign)
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-newer-4"), 4, "192.0.2.44", 443, connect.ExtenderCarrierTcp,
		), sign)

		retirements := RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())
		connect.AssertEqual(t, len(retirements), 1)
		connect.AssertEqual(t, retirements[0].ExtenderRevoked, false)

		olderStored := Testing_GetNetworkExtender(ctx, older.Extender.ExtenderId)
		connect.AssertEqual(t, olderStored.Extender.Active, true)
		connect.AssertEqual(t, len(olderStored.Addresses), 2)
		for _, address := range olderStored.Addresses {
			connect.AssertEqual(t, address.Active, address.IpVersion == 6)
		}
		connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, older.Extender.ExtenderId, NetworkExtenderPublishKindRevocation), 0)
	})
}

// An older identity that takes the tcp address back retires no newer one, so
// two identities of a network never retire each other in turn; the probes
// judge the newer one.
func TestRetireDisplacedNetworkExtendersNeverRetiresANewerIdentity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sign, _ := testRecordSigner()
		olderKey := []byte("extender-public-key-retire-older-5")

		older := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 4, "192.0.2.45", 443, connect.ExtenderCarrierTcp,
		), sign)
		newer := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, []byte("extender-public-key-retire-newer-5"), 4, "192.0.2.45", 443, connect.ExtenderCarrierTcp,
		), sign)
		connect.AssertEqual(t, len(RetireDisplacedNetworkExtenders(ctx, newer, 4, server.NowUtc(), testRevocationSigner())), 1)

		reactivated := ActivateNetworkExtender(ctx, testRetireExtenderActivation(
			networkId, olderKey, 4, "192.0.2.45", 443, connect.ExtenderCarrierTcp,
		), sign)
		connect.AssertEqual(t, reactivated.Extender.ExtenderId, older.Extender.ExtenderId)
		connect.AssertEqual(t, len(RetireDisplacedNetworkExtenders(ctx, reactivated, 4, server.NowUtc(), testRevocationSigner())), 0)

		for _, kept := range []*NetworkExtenderWithAddresses{reactivated, newer} {
			stored := Testing_GetNetworkExtender(ctx, kept.Extender.ExtenderId)
			connect.AssertEqual(t, stored.Extender.Active, true)
			connect.AssertEqual(t, stored.Addresses[0].Active, true)
		}
	})
}

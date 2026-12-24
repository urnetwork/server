package model

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Which addresses the rate limits take for a known extender's
// (KnownExtenderAddress). Addresses are documentation addresses.

// An ipv4 address is known by itself, and an ipv6 one by its /64, whichever of
// its host's addresses it dials from. A v4-mapped address is its ipv4 address,
// a zone is not part of an address, and an invalid address is no one's.
func TestKnownExtenderAddressMatchesAnIpv4AddressAndAnIpv6Prefix(t *testing.T) {
	restore := Testing_SetKnownExtenderAddresses(netip.MustParseAddr("192.0.2.80"), netip.MustParseAddr("2001:db8:80::10"))
	defer restore()
	for ip, want := range map[string]bool{
		"192.0.2.80":           true,
		"::ffff:192.0.2.80":    true,
		"2001:db8:80::10":      true,
		"2001:db8:80::9e:1":    true,
		"2001:db8:80::10%eth0": true,
		"192.0.2.81":           false,
		"::ffff:192.0.2.81":    false,
		"2001:db8:80:1::10":    false,
		"2001:db8:81::10":      false,
	} {
		if got := KnownExtenderAddress(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s is a known extender's: %t, want %t", ip, got, want)
		}
	}
	if KnownExtenderAddress(netip.Addr{}) {
		t.Error("an invalid address is a known extender's")
	}
}

// Without a snapshot no address is known, and the lookup starts no load: the
// admission it serves must not wait, and a load it started would leave the
// first connections of a process without their extender.
func TestKnownExtenderAddressNeverStartsTheFirstLoad(t *testing.T) {
	state := newExtenderAddressCacheState()
	previous := currentExtenderAddressCache
	currentExtenderAddressCache = state
	t.Cleanup(func() {
		currentExtenderAddressCache = previous
	})
	if KnownExtenderAddress(netip.MustParseAddr("192.0.2.80")) {
		t.Error("an address is known before the first load")
	}
	if state.snapshot.Load() != nil || state.loading.Load() != nil {
		t.Fatal("the lookup started a load")
	}
}

// A snapshot that could not be refreshed is trusted for
// knownExtenderSnapshotMaxAge, and then every address is an ordinary one again.
func TestKnownExtenderAddressEndsWithAnOldSnapshot(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.80")
	owner := server.NewId()
	loadTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	snapshot := &extenderAddressCacheSnapshot{
		knownPrefixes: map[netip.Prefix]server.Id{knownExtenderPrefix(ip): owner},
		loadTime:      loadTime,
	}
	if ownerNetworkId, known := snapshot.knownExtender(ip, loadTime.Add(knownExtenderSnapshotMaxAge)); !known || ownerNetworkId != owner {
		t.Errorf("at the snapshot's oldest trusted age the owner is %s/%t, want %s", ownerNetworkId, known, owner)
	}
	if _, known := snapshot.knownExtender(ip, loadTime.Add(knownExtenderSnapshotMaxAge+time.Nanosecond)); known {
		t.Error("known past the snapshot's oldest trusted age")
	}
}

// The directory's load keeps, for the rate limits, the active addresses of
// active extenders that a probe or the activation reached within
// knownExtenderReachedWithin. An address nothing reached for longer stays
// tagged with its extender, as before, but is an ordinary address to the
// limits. Two extenders in one /64 are both known, though a third address of it
// is tagged with neither; the limits of an owner take the one of the lower id.
func TestKnownExtenderAddressIsAnActiveOneThatWasReachedLately(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		long := now.Add(-2 * knownExtenderReachedWithin)
		lately := now.Add(-knownExtenderReachedWithin / 2)
		address := func(ip string, active bool, activateTime time.Time, lastProbeSuccessTime *time.Time) *NetworkExtenderAddress {
			extenderAddress := testExtenderCacheAddress(ip, active)
			extenderAddress.ActivateTime = activateTime
			extenderAddress.LastProbeSuccessTime = lastProbeSuccessTime
			return extenderAddress
		}
		testKnownExtender(ctx, "known-probed", true, address("192.0.2.101", true, long, &lately))
		testKnownExtender(ctx, "known-activated", true, address("192.0.2.102", true, lately, nil))
		unreached := testKnownExtender(ctx, "known-unreached", true, address("192.0.2.103", true, long, &long))
		testKnownExtender(ctx, "known-inactive-address", true, address("192.0.2.104", false, long, &lately))
		testKnownExtender(ctx, "known-inactive-extender", false, address("192.0.2.105", true, long, &lately))
		sharing1 := testKnownExtender(ctx, "known-sharing-1", true, address("2001:db8:101::10", true, long, &lately))
		sharing2 := testKnownExtender(ctx, "known-sharing-2", true, address("2001:db8:101::20", true, long, &lately))
		sharingOwner := sharing1.NetworkId
		if sharing2.NetworkId.Less(sharingOwner) {
			sharingOwner = sharing2.NetworkId
		}

		Testing_ResetExtenderAddressCache()
		Testing_RefreshExtenderAddressCache()

		for ip, want := range map[string]bool{
			"192.0.2.101":      true,
			"192.0.2.102":      true,
			"192.0.2.103":      false,
			"192.0.2.104":      false,
			"192.0.2.105":      false,
			"192.0.2.106":      false,
			"2001:db8:101::10": true,
			"2001:db8:101::30": true,
		} {
			if got := KnownExtenderAddress(netip.MustParseAddr(ip)); got != want {
				t.Errorf("%s is a known extender's: %t, want %t", ip, got, want)
			}
		}
		if owner, _ := knownExtenderOwnerLoaded(netip.MustParseAddr("2001:db8:101::30")); owner != sharingOwner {
			t.Errorf("the shared /64's owner is %s, want %s", owner, sharingOwner)
		}
		if extenderId, found := ActiveExtenderIdForAddress(netip.MustParseAddr("192.0.2.103")); !found || extenderId != unreached.ExtenderId {
			t.Errorf("the unreached extender's address is tagged %s/%t, want %s/true", extenderId, found, unreached.ExtenderId)
		}
		if extenderId, found := ActiveExtenderIdForAddress(netip.MustParseAddr("2001:db8:101::30")); found {
			t.Errorf("an address of a shared /64 is tagged %s, want none", extenderId)
		}
	})
}

// An extender of a network that exists.
func testKnownExtender(ctx context.Context, name string, active bool, addresses ...*NetworkExtenderAddress) *NetworkExtender {
	extender := testExtenderCacheExtender(ctx, name, active, addresses...)
	Testing_CreateNetwork(ctx, extender.NetworkId, name, server.NewId())
	return extender
}

// Runs withdraw on one of two known extenders, and checks that a minute later
// that one is an ordinary address to the limits and the other is still known.
// The lookup itself starts the load that ends it, once the snapshot is
// extenderAddressCacheStaleAfter old: a process that refuses every connection
// registers none, and would otherwise never load again.
func testKnownExtenderEndsWith(t *testing.T, withdraw func(ctx context.Context, extender *NetworkExtender, adminUserId server.Id)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		address := func(ip string) *NetworkExtenderAddress {
			extenderAddress := testExtenderCacheAddress(ip, true)
			extenderAddress.ActivateTime = server.NowUtc()
			return extenderAddress
		}
		withdrawnIp, keptIp := netip.MustParseAddr("192.0.2.111"), netip.MustParseAddr("192.0.2.112")
		withdrawn := testExtenderCacheExtender(ctx, "known-withdrawn", true, address(withdrawnIp.String()))
		adminUserId := server.NewId()
		Testing_CreateNetwork(ctx, withdrawn.NetworkId, "known-withdrawn", adminUserId)
		testKnownExtender(ctx, "known-kept", true, address(keptIp.String()))
		Testing_ResetExtenderAddressCache()
		t.Cleanup(Testing_ResetExtenderAddressCache)

		if KnownExtenderAddress(withdrawnIp) {
			t.Fatal("known before the first load")
		}
		if !KnownExtenderAddressLoaded(withdrawnIp) || !KnownExtenderAddress(withdrawnIp) || !KnownExtenderAddress(keptIp) {
			t.Fatal("an extender is not known once the directory is loaded")
		}

		withdraw(ctx, withdrawn, adminUserId)
		// the snapshot a minute later
		stale := *currentExtenderAddressCache.snapshot.Load()
		stale.loadTime = stale.loadTime.Add(-extenderAddressCacheStaleAfter)
		currentExtenderAddressCache.snapshot.Store(&stale)
		deadline := time.Now().Add(30 * time.Second)
		for KnownExtenderAddress(withdrawnIp) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if KnownExtenderAddress(withdrawnIp) {
			t.Error("the withdrawn extender is still known")
		}
		if !KnownExtenderAddress(keptIp) {
			t.Error("the other extender is no longer known")
		}
	})
}

// A ban of its network ends an extender's higher limits. The ban leaves the
// extender active in the directory, so a banned network's extender kept them.
func TestKnownExtenderAddressEndsWithItsNetworksBan(t *testing.T) {
	testKnownExtenderEndsWith(t, func(ctx context.Context, extender *NetworkExtender, adminUserId server.Id) {
		BanNetwork(ctx, extender.NetworkId, NetworkBanReasonHostedProxySmtp)
	})
}

// A deletion of its network ends them at once, before the deletion's cleanup
// retires the extender.
func TestKnownExtenderAddressEndsWithItsNetworksDeletion(t *testing.T) {
	testKnownExtenderEndsWith(t, func(ctx context.Context, extender *NetworkExtender, adminUserId server.Id) {
		if removed, _ := RemoveNetwork(ctx, extender.NetworkId, &adminUserId); !removed {
			panic("the network was not removed")
		}
	})
}

// So does its own revocation, also where the row is still marked active.
func TestKnownExtenderAddressEndsWithItsRevocation(t *testing.T) {
	testKnownExtenderEndsWith(t, func(ctx context.Context, extender *NetworkExtender, adminUserId server.Id) {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_extender SET revoke_time = $2 WHERE extender_id = $1`,
				extender.ExtenderId,
				server.NowUtc(),
			))
		})
	})
}

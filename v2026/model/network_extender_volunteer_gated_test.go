package model

// The store's half of the volunteer share of the gated tier
// (connect/EXTENDER.md R1; owner 2026-12-12, "Half gated, then more"): which
// activations the share selected are signed into the gated tier. A published
// extender stays open, a gated one keeps its tier while the share selects it,
// and a new key is gated only on an address no open record listed, from a
// build that keeps its own record off every open channel. Database backed;
// every address is a documentation one and every key synthetic.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// An activation the share selected, from a build that names its run.
func testVolunteerGatedActivation(publicKey []byte, ipVersion int, ip string) *NetworkExtenderActivation {
	activation := testExtenderActivation(publicKey, ipVersion, ip)
	activation.VolunteerGated = true
	activation.VolunteerGatedBuild = true
	return activation
}

// The record rows an extender has on the publish queue, the mesh's.
func testVolunteerGatedRecordRows(ctx context.Context, extenderId server.Id) int {
	count := 0
	for _, publish := range Testing_GetNetworkExtenderPublishes(ctx) {
		if publish.ExtenderId == extenderId && publish.Kind == NetworkExtenderPublishKindRecord {
			count += 1
		}
	}
	return count
}

// The tier the store keeps for an extender, -1 for none. Read here because
// Testing_GetNetworkExtender does not read the tier.
func testVolunteerGatedStoredTier(ctx context.Context, extenderId server.Id) int {
	tier := -1
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT directory_tier FROM network_extender WHERE extender_id = $1`, extenderId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&tier))
			}
		})
	})
	return tier
}

// A signer safe to call from several activations at once.
func testVolunteerGatedSigner(extender *NetworkExtender, addresses []*NetworkExtenderAddress, issueTime time.Time) ([]byte, error) {
	return []byte("record"), nil
}

// A new key the share selected, on an address no open record listed, is
// signed into the gated tier and queued for no open channel, and its other
// family keeps the tier.
func TestVolunteerGatedNewKeyOnAFreshAddressIsGated(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := []byte("synthetic-volunteer-fresh")

		gated := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, 4, "192.0.2.21"), testVolunteerGatedSigner)
		if gated == nil || gated.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated {
			t.Fatalf("a selected new key on a fresh address = %+v, want the gated tier", gated)
		}
		if rows := testVolunteerGatedRecordRows(ctx, gated.Extender.ExtenderId); rows != 0 {
			t.Fatalf("a gated activation queued %d records for the mesh", rows)
		}

		again := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, 6, "2001:db8:21::1"), testVolunteerGatedSigner)
		if again.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated || testVolunteerGatedRecordRows(ctx, gated.Extender.ExtenderId) != 0 {
			t.Fatal("the gated key's other family left the gated tier")
		}
	})
}

// A new key from a build that does not name its run is signed open, since
// such a build would serve its own gated record in its feed sample. A key the
// share leaves out is signed open as before.
func TestVolunteerGatedNeedsTheBuildAndTheShare(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		oldBuild := testVolunteerGatedActivation([]byte("synthetic-volunteer-old-build"), 4, "192.0.2.22")
		oldBuild.VolunteerGatedBuild = false
		open := ActivateNetworkExtender(ctx, oldBuild, testVolunteerGatedSigner)
		if open.Extender.DirectoryTier != connect.ExtenderDirectoryTierOpen || testVolunteerGatedRecordRows(ctx, open.Extender.ExtenderId) != 1 {
			t.Fatalf("an older build's activation = tier %d, want open and queued", open.Extender.DirectoryTier)
		}

		unselected := ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-volunteer-unselected"), 4, "192.0.2.23"), testVolunteerGatedSigner)
		if unselected.Extender.DirectoryTier != connect.ExtenderDirectoryTierOpen || testVolunteerGatedRecordRows(ctx, unselected.Extender.ExtenderId) != 1 {
			t.Fatal("a key the share left out was not signed open")
		}
	})
}

// A new key on an address an open record listed is signed open: the address
// is published already, by any network's extender, active or not, and IPv6
// counts by the /64. An address only a gated extender holds is unpublished;
// a canary's address is published.
func TestVolunteerGatedPublishedAddressStaysOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		openV4 := ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-volunteer-open-v4"), 4, "192.0.2.30"), testVolunteerGatedSigner)
		ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-volunteer-open-v6"), 6, "2001:db8:30::5"), testVolunteerGatedSigner)
		// the published address stays published once it is no longer active
		Testing_DeactivateNetworkExtenderAddress(ctx, openV4.Extender.ExtenderId, 4)

		gatedHolder := ActivateNetworkExtender(ctx, testVolunteerGatedActivation([]byte("synthetic-volunteer-gated-holder"), 4, "192.0.2.40"), testVolunteerGatedSigner)
		if gatedHolder.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated {
			t.Fatal("the gated holder was not gated")
		}

		// a canary in the gated tier, so its address is published by the
		// designation alone
		canary := ActivateNetworkExtender(ctx, testVolunteerGatedActivation([]byte("synthetic-volunteer-canary"), 4, "192.0.2.50"), testVolunteerGatedSigner)
		if canary.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated {
			t.Fatal("the canary was not gated")
		}
		if err := SetNetworkExtenderCanaryChannel(ctx, canary.Extender.ExtenderId, connect.ExtenderChannelDns, false); err != nil {
			t.Fatal(err)
		}

		for i, c := range []struct {
			name      string
			ipVersion int
			ip        string
			tier      int
		}{
			{"an ipv4 address an open extender listed", 4, "192.0.2.30", connect.ExtenderDirectoryTierOpen},
			{"another address of an open extender's /64", 6, "2001:db8:30::99", connect.ExtenderDirectoryTierOpen},
			{"a canary's address", 4, "192.0.2.50", connect.ExtenderDirectoryTierOpen},
			{"an address only a gated extender holds", 4, "192.0.2.40", connect.ExtenderDirectoryTierGated},
			{"a neighbouring ipv4 address", 4, "192.0.2.31", connect.ExtenderDirectoryTierGated},
			{"another /64", 6, "2001:db8:31::5", connect.ExtenderDirectoryTierGated},
		} {
			key := []byte(fmt.Sprintf("synthetic-volunteer-address-%d", i))
			activated := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, c.ipVersion, c.ip), testVolunteerGatedSigner)
			if activated.Extender.DirectoryTier != c.tier {
				t.Fatalf("%s: tier %d, want %d", c.name, activated.Extender.DirectoryTier, c.tier)
			}
			wantRows := 0
			if c.tier == connect.ExtenderDirectoryTierOpen {
				wantRows = 1
			}
			if rows := testVolunteerGatedRecordRows(ctx, activated.Extender.ExtenderId); rows != wantRows {
				t.Fatalf("%s: %d records queued for the mesh, want %d", c.name, rows, wantRows)
			}
		}
	})
}

// Root cause guarded: raising the share must never gate a published extender.
// A key signed open and selected afterwards stays open on every address, a
// fresh one included, and is queued for the mesh at each activation.
func TestVolunteerGatedPublishedKeyStaysOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := []byte("synthetic-volunteer-published")

		open := ActivateNetworkExtender(ctx, testExtenderActivation(key, 4, "192.0.2.60"), testVolunteerGatedSigner)
		if open.Extender.DirectoryTier != connect.ExtenderDirectoryTierOpen {
			t.Fatal("the unselected key was not signed open")
		}
		for i, c := range []struct {
			ipVersion int
			ip        string
		}{
			{6, "2001:db8:60::1"},
			{4, "192.0.2.61"},
		} {
			selected := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, c.ipVersion, c.ip), testVolunteerGatedSigner)
			if selected.Extender.DirectoryTier != connect.ExtenderDirectoryTierOpen {
				t.Fatalf("the published key moved to the gated tier on %s", c.ip)
			}
			if rows := testVolunteerGatedRecordRows(ctx, open.Extender.ExtenderId); rows != i+2 {
				t.Fatalf("the published key has %d records queued, want %d", rows, i+2)
			}
		}
	})
}

// A gated key keeps its tier while the share selects it, on an address an open
// record listed too, and a share that no longer selects it signs it open at
// its next activation.
func TestVolunteerGatedKeyKeepsItsTierWhileSelected(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := []byte("synthetic-volunteer-kept")

		gated := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, 4, "192.0.2.70"), testVolunteerGatedSigner)
		if gated.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated {
			t.Fatal("the selected key was not gated")
		}
		ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-volunteer-neighbour"), 4, "192.0.2.71"), testVolunteerGatedSigner)

		moved := ActivateNetworkExtender(ctx, testVolunteerGatedActivation(key, 4, "192.0.2.71"), testVolunteerGatedSigner)
		if moved.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated || testVolunteerGatedRecordRows(ctx, gated.Extender.ExtenderId) != 0 {
			t.Fatal("the gated key left the gated tier on a published address")
		}

		lowered := ActivateNetworkExtender(ctx, testExtenderActivation(key, 4, "192.0.2.71"), testVolunteerGatedSigner)
		if lowered.Extender.DirectoryTier != connect.ExtenderDirectoryTierOpen || testVolunteerGatedRecordRows(ctx, gated.Extender.ExtenderId) != 1 {
			t.Fatal("a key the share no longer selects was not signed open")
		}
	})
}

// The operator's fleet is gated by its network as before, whatever the share
// says.
func TestVolunteerGatedLeavesTheDurablePolicyAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for i, selected := range []bool{false, true} {
			activation := testExtenderActivation([]byte(fmt.Sprintf("synthetic-volunteer-durable-%d", i)), 4, fmt.Sprintf("192.0.2.%d", 80+i))
			activation.DirectoryTier = connect.ExtenderDirectoryTierGated
			activation.VolunteerGated = selected
			activation.VolunteerGatedBuild = selected
			activated := ActivateNetworkExtender(ctx, activation, testVolunteerGatedSigner)
			if activated.Extender.DirectoryTier != connect.ExtenderDirectoryTierGated || testVolunteerGatedRecordRows(ctx, activated.Extender.ExtenderId) != 0 {
				t.Fatalf("a durable network's extender (selected %v) left the gated tier", selected)
			}
		}
	})
}

// Root cause guarded: two families of one new key that decide apart, one on a
// fresh address and one on a published one, must never leave a key that is
// both queued for the mesh and gated. The decision and the upsert are one
// transaction under the key's lock, so the later of the two waits for the
// first, decides over the row it stored, and keeps its tier.
func TestVolunteerGatedConcurrentFamiliesNeverGateAPublishedKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		ActivateNetworkExtender(ctx, testExtenderActivation([]byte("synthetic-volunteer-publisher"), 6, "2001:db8:90::1"), testVolunteerGatedSigner)

		for round := range 8 {
			key := []byte(fmt.Sprintf("synthetic-volunteer-concurrent-%d", round))
			activations := []*NetworkExtenderActivation{
				testVolunteerGatedActivation(key, 4, fmt.Sprintf("192.0.2.%d", 100+round)),
				testVolunteerGatedActivation(key, 6, fmt.Sprintf("2001:db8:90::%d", 100+round)),
			}
			activated := make([]*NetworkExtenderWithAddresses, len(activations))
			var wg sync.WaitGroup
			for i, activation := range activations {
				wg.Add(1)
				go func() {
					defer wg.Done()
					activated[i] = ActivateNetworkExtender(ctx, activation, testVolunteerGatedSigner)
				}()
			}
			wg.Wait()

			if activated[0] == nil || activated[1] == nil || activated[0].Extender.ExtenderId != activated[1].Extender.ExtenderId {
				t.Fatalf("round %d: the two families were not stored as one extender", round)
			}
			storedTier := testVolunteerGatedStoredTier(ctx, activated[0].Extender.ExtenderId)
			rows := testVolunteerGatedRecordRows(ctx, activated[0].Extender.ExtenderId)
			switch storedTier {
			case connect.ExtenderDirectoryTierGated:
				if rows != 0 {
					t.Fatalf("round %d: a gated key has %d records queued for the mesh", round, rows)
				}
			case connect.ExtenderDirectoryTierOpen:
				if rows == 0 {
					t.Fatalf("round %d: an open key was never queued", round)
				}
			default:
				t.Fatalf("round %d: the store keeps tier %d", round, storedTier)
			}
			for i, one := range activated {
				if one.Extender.DirectoryTier != storedTier {
					t.Fatalf("round %d: activation %d signed tier %d, the store keeps %d", round, i, one.Extender.DirectoryTier, storedTier)
				}
			}
		}
	})
}

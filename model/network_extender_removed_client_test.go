package model

// The withdrawal of an extender whose client was removed
// (network_extender_removed_client.go), against the tables. Each test's
// extender answers every probe: nothing but its client's removal ends it.

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// One activated extender of a client that exists.
type testRemovedClientExtender struct {
	networkId  server.Id
	clientId   server.Id
	publicKey  []byte
	extenderId server.Id
}

// Activates the index-th extender on both families, the open tier's, under an
// active top-level client of a network of its own.
func createTestRemovedClientExtender(ctx context.Context, index int, sign NetworkExtenderRecordSigner) *testRemovedClientExtender {
	publicKey := fmt.Appendf(nil, "extender-public-key-removed-%04d", index)
	extender := &testRemovedClientExtender{
		networkId: testExtenderNetworkId(publicKey),
		clientId:  server.NewId(),
		publicKey: publicKey,
	}
	Testing_CreateDevice(ctx, extender.networkId, server.NewId(), extender.clientId, "test", "test")
	for ipVersion, ip := range map[int]string{
		4: fmt.Sprintf("192.0.2.%d", 1+index),
		6: fmt.Sprintf("2001:db8:%x::1", 1+index),
	} {
		activation := testExtenderActivation(publicKey, ipVersion, ip)
		activation.ClientId = extender.clientId
		extender.extenderId = ActivateNetworkExtender(ctx, activation, sign).Extender.ExtenderId
	}
	return extender
}

func testNetworkSession(ctx context.Context, networkId server.Id) *session.ClientSession {
	return &session.ClientSession{
		Ctx:   ctx,
		ByJwt: &session.ByJwt{NetworkId: networkId},
	}
}

// Whether each way a record or an address of the extender leaves the operator
// still carries it.
func testExtenderPublications(ctx context.Context, extenderId server.Id, sign NetworkExtenderRecordSigner) map[string]bool {
	record, _ := GetActiveNetworkExtenderForRecord(ctx, extenderId)
	return map[string]bool{
		"record": record != nil,
		"drip":   PublishNetworkExtenderRecord(ctx, extenderId, sign),
		"dns": slices.ContainsFunc(
			GetActiveNetworkExtenderDnsAddresses(ctx, server.NowUtc()),
			func(address *NetworkExtenderDnsAddress) bool {
				return address.ExtenderId == extenderId
			},
		),
		"bootstrap": slices.ContainsFunc(
			GetRandomActiveNetworkExtenders(ctx, 100, server.Id{}),
			func(extender *NetworkExtenderWithAddresses) bool {
				return extender.Extender.ExtenderId == extenderId
			},
		),
	}
}

func assertTestExtenderPublished(t testing.TB, ctx context.Context, extenderId server.Id, sign NetworkExtenderRecordSigner, published bool) {
	t.Helper()
	for publication, carried := range testExtenderPublications(ctx, extenderId, sign) {
		if carried != published {
			t.Fatalf("%s carries the extender = %t, want %t", publication, carried, published)
		}
	}
}

func testRevokeRemovedClients(ctx context.Context, limit int) int {
	return RevokeNetworkExtendersOfRemovedClients(ctx, server.NowUtc(), limit, testRevocationSigner())
}

// Removes the client by one of the paths that end a client, and requires that
// nothing signs for its extender from the removal on, that the next withdrawal
// revokes it with a revocation that wins over its newest record, and that no
// probe brings it back. Another client's extender keeps its place throughout.
func testRemovedClientExtenderIsWithdrawn(t *testing.T, gone bool, remove func(ctx context.Context, extender *testRemovedClientExtender)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sign, _ := testRecordSigner()
		removed := createTestRemovedClientExtender(ctx, 0, sign)
		kept := createTestRemovedClientExtender(ctx, 1, sign)
		// one family is down when the client goes, which the probes would
		// probe for its return
		testDeactivateByProbes(ctx, removed.extenderId, 6)
		assertTestExtenderPublished(t, ctx, removed.extenderId, sign, true)
		connect.AssertEqual(t, testRevokeRemovedClients(ctx, 10), 0)

		remove(ctx, removed)

		if !gone {
			// a client that is gone was inactive long before, or is a reaped
			// child, which only the withdrawal finds
			assertTestExtenderPublished(t, ctx, removed.extenderId, sign, false)
		}
		connect.AssertEqual(t, testRevokeRemovedClients(ctx, 10), 1)

		stored := Testing_GetNetworkExtender(ctx, removed.extenderId)
		connect.AssertEqual(t, stored.Extender.Active, false)
		connect.AssertEqual(t, stored.Extender.RevokeTime.After(*stored.Extender.RecordIssueTime), true)
		connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, removed.extenderId, NetworkExtenderPublishKindRevocation), 1)
		connect.AssertEqual(t, len(stored.Addresses), 2)
		for _, address := range stored.Addresses {
			connect.AssertEqual(t, address.Active, false)
			connect.AssertEqual(t, address.ConsecutiveProbeFailures, 0)
		}
		assertTestExtenderPublished(t, ctx, removed.extenderId, sign, false)
		connect.AssertEqual(t, len(GetNetworkExtenderRecoveryProbeTargets(ctx, testRecoveryLastWorkedSince(), ExtenderTestingMaxConsecutiveProbeFailures)), 0)

		assertTestExtenderPublished(t, ctx, kept.extenderId, sign, true)
		connect.AssertEqual(t, testRevokeRemovedClients(ctx, 10), 0)
	})
}

// A network removes one client.
func TestRemovedClientExtenderIsWithdrawnAfterRemoveNetworkClient(t *testing.T) {
	testRemovedClientExtenderIsWithdrawn(t, false, func(ctx context.Context, extender *testRemovedClientExtender) {
		result, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: extender.clientId},
			testNetworkSession(ctx, extender.networkId),
		)
		server.Raise(err)
		if result.Error != nil {
			panic(result.Error.Message)
		}
	})
}

// A network removes its clients in bulk.
func TestRemovedClientExtenderIsWithdrawnAfterRemoveNetworkClients(t *testing.T) {
	testRemovedClientExtenderIsWithdrawn(t, false, func(ctx context.Context, extender *testRemovedClientExtender) {
		_, err := RemoveNetworkClients(
			&RemoveNetworkClientsArgs{ClientIds: []server.Id{extender.clientId}},
			testNetworkSession(ctx, extender.networkId),
		)
		server.Raise(err)
	})
}

// The task marks a top-level client nobody signed in with for a long time.
func TestRemovedClientExtenderIsWithdrawnAfterTheIdleMark(t *testing.T) {
	testRemovedClientExtenderIsWithdrawn(t, false, func(ctx context.Context, extender *testRemovedClientExtender) {
		now := server.NowUtc()
		testSetClientAuthTime(ctx, extender.clientId, now.Add(-48*time.Hour))
		RemoveDisconnectedNetworkClients(ctx, now.Add(-24*time.Hour), now.Add(-96*time.Hour), now.Add(-24*time.Hour))
	})
}

// The task deletes a child client while it is still active.
func TestRemovedClientExtenderIsWithdrawnAfterTheChildReap(t *testing.T) {
	testRemovedClientExtenderIsWithdrawn(t, true, func(ctx context.Context, extender *testRemovedClientExtender) {
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`,
				extender.clientId,
				server.NewId(),
			))
		})
		testSetClientAuthTime(ctx, extender.clientId, now.Add(-48*time.Hour))
		RemoveDisconnectedNetworkClients(ctx, now.Add(-24*time.Hour), now.Add(-24*time.Hour), now.Add(-96*time.Hour))
	})
}

func testSetClientAuthTime(ctx context.Context, clientId server.Id, authTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_client SET auth_time = $2, create_time = $2 WHERE client_id = $1`,
			clientId,
			authTime,
		))
	})
}

// The gated tier's records leave through a release, which a removed client's
// extender is in no more.
func TestRemovedClientExtenderIsInNoRelease(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sign, _ := testRecordSigner()
		extender := createTestRemovedClientExtender(ctx, 0, sign)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_extender SET directory_tier = $2 WHERE extender_id = $1`,
				extender.extenderId,
				connect.ExtenderDirectoryTierGated,
			))
		})
		connect.AssertEqual(t, len(GetActiveGatedNetworkExtenders(ctx)), 1)
		_, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: extender.clientId},
			testNetworkSession(ctx, extender.networkId),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(GetActiveGatedNetworkExtenders(ctx)), 0)
	})
}

// A probe for the return of an extender the probes revoked finds its host
// answering again after its client was removed. The host is not selected, and
// a probe that was already on its way restores nothing and signs nothing.
func TestRemovedClientExtenderIsNotRestoredByItsAnsweringHost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sign, _ := testRecordSigner()
		extender := createTestRemovedClientExtender(ctx, 0, sign)
		testDeactivateByProbes(ctx, extender.extenderId, 4)
		testDeactivateByProbes(ctx, extender.extenderId, 6)
		recoveryTargets := func() int {
			return len(GetNetworkExtenderRecoveryProbeTargets(ctx, testRecoveryLastWorkedSince(), ExtenderTestingMaxConsecutiveProbeFailures))
		}
		connect.AssertEqual(t, recoveryTargets(), 2)
		recordCount := testRetireExtenderPublishCount(ctx, extender.extenderId, NetworkExtenderPublishKindRecord)

		_, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: extender.clientId},
			testNetworkSession(ctx, extender.networkId),
		)
		connect.AssertEqual(t, err, nil)

		connect.AssertEqual(t, recoveryTargets(), 0)
		outcome := RecordNetworkExtenderRecoveryProbeResult(
			ctx,
			extender.extenderId,
			4,
			netip.MustParseAddr("192.0.2.1"),
			true,
			server.NowUtc(),
			testRecoveryLastWorkedSince(),
			ExtenderTestingMaxConsecutiveProbeFailures,
			sign,
		)
		connect.AssertEqual(t, *outcome, NetworkExtenderRecoveryOutcome{})
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, extender.extenderId).Extender.Active, false)
		connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, extender.extenderId, NetworkExtenderPublishKindRecord), recordCount)
	})
}

// A client removed while the probes of its activation ran stores nothing. Its
// host signs in again as a new client and activates the same key: the
// extender is back with a record issued after the revocation, and the next
// withdrawal leaves it.
func TestRemovedClientExtenderReturnsUnderItsNewClientAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sign, _ := testRecordSigner()
		extender := createTestRemovedClientExtender(ctx, 0, sign)
		_, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: extender.clientId},
			testNetworkSession(ctx, extender.networkId),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testRevokeRemovedClients(ctx, 10), 1)
		revokeTime := *Testing_GetNetworkExtender(ctx, extender.extenderId).Extender.RevokeTime

		overtaken := testExtenderActivation(extender.publicKey, 4, "192.0.2.1")
		overtaken.ClientId = extender.clientId
		connect.AssertEqual(t, ActivateNetworkExtender(ctx, overtaken, sign) == nil, true)
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, extender.extenderId).Extender.Active, false)

		returned := testExtenderActivation(extender.publicKey, 4, "192.0.2.1")
		Testing_CreateDevice(ctx, extender.networkId, server.NewId(), returned.ClientId, "test", "test")
		activated := ActivateNetworkExtender(ctx, returned, sign)
		connect.AssertEqual(t, activated.Extender.ExtenderId, extender.extenderId)
		connect.AssertEqual(t, activated.Extender.RecordIssueTime.After(revokeTime), true)
		connect.AssertEqual(t, testRevokeRemovedClients(ctx, 10), 0)
		assertTestExtenderPublished(t, ctx, extender.extenderId, sign, true)
	})
}

// A bulk removal is withdrawn a bounded batch at a time, each extender once.
func TestRevokeNetworkExtendersOfRemovedClientsIsBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sign, _ := testRecordSigner()
		extenderIds := []server.Id{}
		for i := range 5 {
			extender := createTestRemovedClientExtender(ctx, i, sign)
			extenderIds = append(extenderIds, extender.extenderId)
			_, err := RemoveNetworkClient(
				&RemoveNetworkClientArgs{ClientId: extender.clientId},
				testNetworkSession(ctx, extender.networkId),
			)
			connect.AssertEqual(t, err, nil)
		}
		for _, count := range []int{2, 2, 1, 0} {
			connect.AssertEqual(t, testRevokeRemovedClients(ctx, 2), count)
		}
		for _, extenderId := range extenderIds {
			connect.AssertEqual(t, testRetireExtenderPublishCount(ctx, extenderId, NetworkExtenderPublishKindRevocation), 1)
		}
	})
}

package model

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-playground/assert/v2"
	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

func TestNetworkClientLifecycleClassesAreBounded(t *testing.T) {
	active := true
	inactive := false
	sourceClientId := server.NewId()
	for _, test := range []struct {
		name   string
		active *bool
		source *server.Id
		want   NetworkClientLifecycle
	}{
		{name: "missing", want: NetworkClientLifecycleMissing},
		{name: "active top", active: &active, want: NetworkClientLifecycleActiveTop},
		{name: "inactive top", active: &inactive, want: NetworkClientLifecycleInactiveTop},
		{name: "active derived", active: &active, source: &sourceClientId, want: NetworkClientLifecycleActiveDerived},
		{name: "inactive derived", active: &inactive, source: &sourceClientId, want: NetworkClientLifecycleInactiveDerived},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := networkClientLifecycle(test.active, test.source); got != test.want {
				t.Fatalf("networkClientLifecycle() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestGetProvideRelationshipDetailsLifecycle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkA := server.NewId()
		networkB := server.NewId()
		activeTop := server.NewId()
		activeDerived := server.NewId()
		activeGrandchild := server.NewId()
		inactiveTop := server.NewId()
		inactiveDerived := server.NewId()
		missingSource := server.NewId()
		rotatedProberClient := server.NewId()

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_client (
					client_id, network_id, active, source_client_id
				) VALUES
					($1, $2, true, NULL),
					($3, $2, true, $1),
					($4, $5, false, NULL),
					($6, $5, false, $4),
					($7, $2, true, $3)
				`,
				activeTop,
				networkA,
				activeDerived,
				inactiveTop,
				networkB,
				inactiveDerived,
				activeGrandchild,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO prober_identity (singleton, network_id, client_id)
				VALUES (true, $1, $2)
				ON CONFLICT (singleton) DO UPDATE
				SET
					network_id = excluded.network_id,
					client_id = excluded.client_id
				`,
				networkA,
				activeTop,
			))
			// Credential rotation changes the singleton's current client without
			// changing ownership of existing or nested clients in its network.
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE prober_identity SET client_id = $1 WHERE singleton`,
				rotatedProberClient,
			))
		})

		for _, test := range []struct {
			name        string
			source      server.Id
			destination server.Id
			// each end's network, nil for a client the server does not have
			sourceNetwork      *server.Id
			destinationNetwork *server.Id
			want               ProvideRelationshipDetails
		}{
			{
				name:               "same network derived destination",
				source:             activeTop,
				destination:        activeDerived,
				sourceNetwork:      &networkA,
				destinationNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModeNetwork,
					SourceLifecycle:      NetworkClientLifecycleActiveTop,
					DestinationLifecycle: NetworkClientLifecycleActiveDerived,
					SourceOwner:          NetworkClientSourceOwnerEgressProber,
					DestinationOwner:     NetworkClientSourceOwnerEgressProber,
				},
			},
			{
				name:               "cross network inactive destination",
				source:             activeTop,
				destination:        inactiveDerived,
				sourceNetwork:      &networkA,
				destinationNetwork: &networkB,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleActiveTop,
					DestinationLifecycle: NetworkClientLifecycleInactiveDerived,
					SourceOwner:          NetworkClientSourceOwnerEgressProber,
					DestinationOwner:     NetworkClientSourceOwnerOther,
				},
			},
			{
				name:               "inactive source and top destination",
				source:             inactiveDerived,
				destination:        inactiveTop,
				sourceNetwork:      &networkB,
				destinationNetwork: &networkB,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModeNetwork,
					SourceLifecycle:      NetworkClientLifecycleInactiveDerived,
					DestinationLifecycle: NetworkClientLifecycleInactiveTop,
					SourceOwner:          NetworkClientSourceOwnerOther,
					DestinationOwner:     NetworkClientSourceOwnerOther,
				},
			},
			{
				name:          "missing destination",
				source:        activeTop,
				destination:   server.NewId(),
				sourceNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleActiveTop,
					DestinationLifecycle: NetworkClientLifecycleMissing,
					SourceOwner:          NetworkClientSourceOwnerEgressProber,
					DestinationOwner:     NetworkClientSourceOwnerUnknown,
				},
			},
			{
				name:               "self",
				source:             activeTop,
				destination:        activeTop,
				sourceNetwork:      &networkA,
				destinationNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModeNetwork,
					SourceLifecycle:      NetworkClientLifecycleActiveTop,
					DestinationLifecycle: NetworkClientLifecycleActiveTop,
					SourceOwner:          NetworkClientSourceOwnerEgressProber,
					DestinationOwner:     NetworkClientSourceOwnerEgressProber,
				},
			},
			{
				name:               "ordinary source",
				source:             inactiveTop,
				destination:        activeTop,
				sourceNetwork:      &networkB,
				destinationNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleInactiveTop,
					DestinationLifecycle: NetworkClientLifecycleActiveTop,
					SourceOwner:          NetworkClientSourceOwnerOther,
					DestinationOwner:     NetworkClientSourceOwnerEgressProber,
				},
			},
			{
				name:               "nested prober descendant after root rotation",
				source:             activeGrandchild,
				destination:        inactiveTop,
				sourceNetwork:      &networkA,
				destinationNetwork: &networkB,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleActiveDerived,
					DestinationLifecycle: NetworkClientLifecycleInactiveTop,
					SourceOwner:          NetworkClientSourceOwnerEgressProber,
					DestinationOwner:     NetworkClientSourceOwnerOther,
				},
			},
			{
				name:               "missing source remains unknown",
				source:             missingSource,
				destination:        activeTop,
				destinationNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleMissing,
					DestinationLifecycle: NetworkClientLifecycleActiveTop,
					SourceOwner:          NetworkClientSourceOwnerUnknown,
					DestinationOwner:     NetworkClientSourceOwnerEgressProber,
				},
			},
			{
				name:               "ordinary source to nested prober descendant",
				source:             inactiveTop,
				destination:        activeGrandchild,
				sourceNetwork:      &networkB,
				destinationNetwork: &networkA,
				want: ProvideRelationshipDetails{
					Mode:                 ProvideModePublic,
					SourceLifecycle:      NetworkClientLifecycleInactiveTop,
					DestinationLifecycle: NetworkClientLifecycleActiveDerived,
					SourceOwner:          NetworkClientSourceOwnerOther,
					DestinationOwner:     NetworkClientSourceOwnerEgressProber,
				},
			},
		} {
			got := GetProvideRelationshipDetails(ctx, test.source, test.destination)
			// the networks by value: C13's seal reads them on every leg (a1a62b6a0)
			if !equalProvideRelationshipTestNetworkIds(got.SourceNetworkId, test.sourceNetwork) || !equalProvideRelationshipTestNetworkIds(got.DestinationNetworkId, test.destinationNetwork) {
				t.Fatalf("%s: GetProvideRelationshipDetails() networks = (%v, %v), want (%v, %v)", test.name, got.SourceNetworkId, got.DestinationNetworkId, test.sourceNetwork, test.destinationNetwork)
			}
			got.SourceNetworkId, got.DestinationNetworkId = nil, nil
			if got != test.want {
				t.Fatalf("%s: GetProvideRelationshipDetails() = %+v, want %+v", test.name, got, test.want)
			}
			if got := GetProvideRelationship(ctx, test.source, test.destination); got != test.want.Mode {
				t.Fatalf("%s: GetProvideRelationship() = %d, want %d", test.name, got, test.want.Mode)
			}
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE prober_identity SET network_id = NULL WHERE singleton`))
		})
		if got := GetProvideRelationshipDetails(ctx, activeTop, inactiveTop); got.SourceOwner != NetworkClientSourceOwnerUnknown || got.DestinationOwner != NetworkClientSourceOwnerUnknown {
			t.Fatalf("null prober network endpoint owners = (%q, %q), want unknown", got.SourceOwner, got.DestinationOwner)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM prober_identity WHERE singleton`))
		})
		if got := GetProvideRelationshipDetails(ctx, activeTop, inactiveTop); got.SourceOwner != NetworkClientSourceOwnerUnknown || got.DestinationOwner != NetworkClientSourceOwnerUnknown {
			t.Fatalf("missing prober singleton endpoint owners = (%q, %q), want unknown", got.SourceOwner, got.DestinationOwner)
		}
	})
}

// Whether two optional network ids name the same network, or are both absent.
func equalProvideRelationshipTestNetworkIds(a *server.Id, b *server.Id) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// A handler's lifecycle: a connection under it, its heartbeat, expiry once its
// process ended, and removal of the retired row. Each cutoff is set after the
// event it must follow, so nothing waits.
func TestNetworkClientHandlerLifecycle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()

		handlerId := CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := ConnectNetworkClient(
			ctx,
			clientId,
			"192.0.2.1:0",
			handlerId,
		)
		connect.AssertEqual(t, err, nil)

		err = HeartbeatNetworkClientHandler(ctx, handlerId)
		connect.AssertEqual(t, err, nil)

		connected := GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, true)

		// a live process stamps the writer set, so expiry can tell that this
		// handler's process ended
		liveHandlerId := CreateNetworkClientHandler(ctx)
		connect.AssertEqual(t, PublishProviderLivenessWriter(ctx, liveHandlerId), nil)

		// a cutoff after the last heartbeat makes the handler stale
		CloseExpiredNetworkClientHandlers(ctx, server.NowUtc().Add(time.Second))

		connected = GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, false)

		// a cutoff after the retirement removes the retired row
		RemoveDisconnectedNetworkClients(ctx, time.Now().Add(time.Second), time.Now(), time.Time{})

		err = DisconnectNetworkClient(ctx, connectionId)
		connect.AssertNotEqual(t, err, nil)

		err = HeartbeatNetworkClientHandler(ctx, handlerId)
		connect.AssertNotEqual(t, err, nil)
	})
}

// The handler lifecycle over an IPv6 client address.
func TestNetworkClientHandlerLifecycleIpv6(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()

		handlerId := CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := ConnectNetworkClient(
			ctx,
			clientId,
			"2001:db8:4683:4e00:3a76:dcec:7cb:f180:40894",
			handlerId,
		)
		connect.AssertEqual(t, err, nil)

		err = HeartbeatNetworkClientHandler(ctx, handlerId)
		connect.AssertEqual(t, err, nil)

		connected := GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, true)

		// a live process stamps the writer set, so expiry can tell that this
		// handler's process ended
		liveHandlerId := CreateNetworkClientHandler(ctx)
		connect.AssertEqual(t, PublishProviderLivenessWriter(ctx, liveHandlerId), nil)

		// a cutoff after the last heartbeat makes the handler stale
		CloseExpiredNetworkClientHandlers(ctx, server.NowUtc().Add(time.Second))

		connected = GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, false)

		// a cutoff after the retirement removes the retired row
		RemoveDisconnectedNetworkClients(ctx, time.Now().Add(time.Second), time.Now(), time.Time{})

		err = DisconnectNetworkClient(ctx, connectionId)
		connect.AssertNotEqual(t, err, nil)

		err = HeartbeatNetworkClientHandler(ctx, handlerId)
		connect.AssertNotEqual(t, err, nil)
	})
}

// An open connection whose ephemeral handler row is already gone must be
// repaired even though it cannot appear in the expired-handler query.
func TestCloseExpiredNetworkClientHandlersClosesOrphanedConnections(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		orphanHandlerId := CreateNetworkClientHandler(ctx)
		orphanConnectionId, _, _, _, err := ConnectNetworkClient(
			ctx,
			server.NewId(),
			"192.0.2.1:20000",
			orphanHandlerId,
		)
		connect.AssertEqual(t, err, nil)

		liveHandlerId := CreateNetworkClientHandler(ctx)
		liveConnectionId, _, _, _, err := ConnectNetworkClient(
			ctx,
			server.NewId(),
			"192.0.2.2:20000",
			liveHandlerId,
		)
		connect.AssertEqual(t, err, nil)

		// Simulate the durable failure found on main: the handler was removed,
		// but its connection row remained connected. The control handler stays
		// newer than the cutoff so the repair cannot pass by closing everything.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM network_client_handler WHERE handler_id = $1`,
				orphanHandlerId,
			))
		})

		CloseExpiredNetworkClientHandlers(ctx, server.NowUtc().Add(-time.Hour))

		connect.AssertEqual(t, GetNetworkClientConnectionStatus(ctx, orphanConnectionId).Connected, false)
		connect.AssertEqual(t, GetNetworkClientConnectionStatus(ctx, liveConnectionId).Connected, true)
		connect.AssertEqual(t, HeartbeatNetworkClientHandler(ctx, liveHandlerId), nil)
	})
}

func TestNetworkClientLifecycle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()

		handlerId := CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := ConnectNetworkClient(
			ctx,
			clientId,
			"192.0.2.1:0",
			handlerId,
		)
		connect.AssertEqual(t, err, nil)

		select {
		case <-time.After(1 * time.Second):
		}

		connected := GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, true)

		err = DisconnectNetworkClient(ctx, connectionId)
		connect.AssertEqual(t, err, nil)

		connected = GetNetworkClientConnectionStatus(ctx, connectionId).Connected
		connect.AssertEqual(t, connected, false)

		RemoveDisconnectedNetworkClients(ctx, time.Now(), time.Now(), time.Time{})

		err = DisconnectNetworkClient(ctx, connectionId)
		connect.AssertNotEqual(t, err, nil)
	})
}

// Round trip of the pending client connection marker through the real write
// (SetPendingNetworkClientConnection) and read (GetNetworkClients, which reads
// the per-client keys in a plain pipeline) paths, pinning the per-client key
// format (`{pcc_<clientId>}`) and the expiry. The test redis is standalone,
// not a cluster, so this proves functional equivalence of the per-client-tag
// keys and the pipelined per-key gets that replaced the cross-slot mget, not
// slot placement.
func TestPendingNetworkClientConnection(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()

		Testing_CreateNetwork(ctx, networkId, "test", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    userId,
		})
		authClientResult, err := AuthNetworkClient(
			&AuthNetworkClientArgs{
				Description: "test device",
				DeviceSpec:  "test spec",
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, authClientResult.Error, nil)
		clientId := *authClientResult.ClientId

		connect.AssertEqual(t, fmt.Sprintf("{pcc_%s}", clientId), pendingClientConnectionKey(clientId))

		// no pending connection yet
		clientsResult, err := GetNetworkClients(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 1, len(clientsResult.Clients))
		connect.AssertEqual(t, 0, len(clientsResult.Clients[0].Connections))

		expire := 1 * time.Second
		SetPendingNetworkClientConnection(ctx, clientId, expire)
		server.Redis(ctx, func(r server.RedisClient) {
			ttl := r.TTL(ctx, pendingClientConnectionKey(clientId)).Val()
			connect.AssertEqual(t, true, 0 < ttl && ttl <= expire)
		})

		clientsResult, err = GetNetworkClients(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 1, len(clientsResult.Clients))
		connect.AssertEqual(t, 1, len(clientsResult.Clients[0].Connections))
		pendingConnection := clientsResult.Clients[0].Connections[0]
		connect.AssertEqual(t, clientId, pendingConnection.ClientId)
		// a pending connection is marked with the client id as connection id
		connect.AssertEqual(t, clientId, pendingConnection.ConnectionId)

		// after the expiry the marker is gone (the pipelined read tolerates
		// the missing key)
		select {
		case <-time.After(expire + 500*time.Millisecond):
		}
		clientsResult, err = GetNetworkClients(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 1, len(clientsResult.Clients))
		connect.AssertEqual(t, 0, len(clientsResult.Clients[0].Connections))
	})
}

// Round trip of the client error counters through ClientError, asserting the
// four per-call increments behave exactly as before the key split (each call
// bumps all four counters by one) and that every key carries the ttl. Pins
// the split key formats: client-scoped `{ce_<clientId>}...` and
// network-scoped `{cen_<networkId>}...`. The test redis is standalone, not a
// cluster, so this proves functional equivalence of the split-tag keys and
// the plain (auto-routing) pipeline, not slot placement.
func TestClientErrorCounters(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()
		connectionId := server.NewId()

		errorMessage := "test error"
		connect.AssertEqual(t, fmt.Sprintf("{ce_%s}count", clientId), clientErrorCountKey(clientId))
		connect.AssertEqual(t, fmt.Sprintf("{ce_%s}message_%s", clientId, errorMessage), clientErrorMessageCountKey(clientId, errorMessage))
		connect.AssertEqual(t, fmt.Sprintf("{cen_%s}count", networkId), networkErrorCountKey(networkId))
		connect.AssertEqual(t, fmt.Sprintf("{cen_%s}message_%s", networkId, errorMessage), networkErrorMessageCountKey(networkId, errorMessage))

		ClientError(ctx, networkId, clientId, connectionId, "read", fmt.Errorf("%s", errorMessage))
		ClientError(ctx, networkId, clientId, connectionId, "read", fmt.Errorf("%s", errorMessage))

		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range []string{
				clientErrorCountKey(clientId),
				clientErrorMessageCountKey(clientId, errorMessage),
				networkErrorCountKey(networkId),
				networkErrorMessageCountKey(networkId, errorMessage),
			} {
				count, err := r.Get(ctx, key).Int64()
				connect.AssertEqual(t, nil, err)
				connect.AssertEqual(t, int64(2), count)

				ttl := r.TTL(ctx, key).Val()
				connect.AssertEqual(t, true, 0 < ttl && ttl <= 5*time.Minute)
			}
		})
	})
}

// The provide mirror keys (`{pm_<clientId>}pms`, `{pm_<clientId>}sk_<n>`,
// `{pm_<clientId>}rp`) are caches over postgres and must carry a ttl so idle
// clients' keys expire instead of accumulating without bound. Asserts the ttl
// after each real cache-write path: SetProvide for the provide modes list and
// secret keys, and the GetClientIdentity read-through refill for the identity.
func TestProvideMirrorTtl(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()
		secretKey := make([]byte, 32)
		cryptorand.Read(secretKey)

		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic: secretKey,
		})

		// the identity read-through caches the (empty) identity with a ttl
		identity := GetClientIdentity(ctx, clientId)
		connect.AssertNotEqual(t, nil, identity)

		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range []string{
				provideModesKey(clientId),
				provideModeSecretKeyKey(clientId, ProvideModePublic),
				clientIdentityKey(clientId),
			} {
				ttl := r.TTL(ctx, key).Val()
				connect.AssertEqual(t, true, 0 < ttl && ttl <= provideMirrorTtl)
			}
		})
	})
}

func TestSetProvide(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		newSecretKeys := func() map[ProvideMode][]byte {
			k := make([]byte, 32)
			cryptorand.Read(k)
			return map[ProvideMode][]byte{
				ProvideModePublic: k,
			}
		}

		clientId := server.NewId()
		secretKeys := newSecretKeys()

		startTime := server.NowUtc()

		changeCount, provideModes := GetProvideKeyChanges(ctx, clientId, startTime)
		connect.AssertEqual(t, changeCount, 0)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{})

		for provideMode, _ := range secretKeys {
			_, err := GetProvideSecretKey(ctx, clientId, provideMode)
			connect.AssertNotEqual(t, err, nil)
		}

		SetProvide(ctx, clientId, secretKeys)

		for provideMode, secretKey := range secretKeys {
			k, err := GetProvideSecretKey(ctx, clientId, provideMode)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, k, secretKey)
		}

		changeCount, provideModes = GetProvideKeyChanges(ctx, clientId, startTime)
		connect.AssertEqual(t, changeCount, 1)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic: true,
		})

		n := 32
		for range n {
			secretKeys = newSecretKeys()
			SetProvide(ctx, clientId, secretKeys)
		}

		changeCount, provideModes = GetProvideKeyChanges(ctx, clientId, startTime)
		connect.AssertEqual(t, changeCount, n+1)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic: true,
		})

		RemoveOldProvideKeyChanges(ctx, server.NowUtc())

		changeCount, provideModes = GetProvideKeyChanges(ctx, clientId, startTime)
		connect.AssertEqual(t, changeCount, 0)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic: true,
		})

	})
}

// RemoveNetworkClients must accept a uuid[]-bound array of ids that don't
// exist yet (nothing to match), and must not error or panic on the
// []server.Id -> uuid[] cast.
func TestRemoveNetworkClientsUUIDArrayBinding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		// random ids with no matching rows
		clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}

		args := &RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}

		result, err := RemoveNetworkClients(args, sess)
		assert.Equal(t, err, nil)
		assert.NotEqual(t, result, nil)
	})
}

// The empty-ids case must be a no-op that returns cleanly without opening a
// transaction (an empty `ANY($1)` array matches nothing, but there's no
// reason to pay for the round trip).
func TestRemoveNetworkClientsEmptyIdsNoop(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		deviceId := server.NewId()
		clientId := server.NewId()

		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{},
		}, sess)
		assert.Equal(t, err, nil)
		assert.NotEqual(t, result, nil)

		// the existing client must be untouched
		assert.NotEqual(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// The bulk path must actually deactivate the targeted clients (mirroring the
// single-client RemoveNetworkClient behavior) while leaving other clients on
// the same network alone.
func TestRemoveNetworkClientsDeactivatesTargetedClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		deviceIdA := server.NewId()
		clientIdA := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceIdA, clientIdA, "test-a", "test")

		deviceIdB := server.NewId()
		clientIdB := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceIdB, clientIdB, "test-b", "test")

		deviceIdC := server.NewId()
		clientIdC := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceIdC, clientIdC, "test-c", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		var beforeCall time.Time
		server.Db(ctx, func(conn server.PgConn) {
			if err := conn.QueryRow(
				ctx,
				`SELECT clock_timestamp() AT TIME ZONE 'UTC'`,
			).Scan(&beforeCall); err != nil {
				t.Fatal(err)
			}
		})
		_, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{clientIdA, clientIdB},
		}, sess)
		assert.Equal(t, err, nil)

		// targeted clients are deactivated
		assert.Equal(t, GetNetworkClient(ctx, clientIdA), nil)
		assert.Equal(t, GetNetworkClient(ctx, clientIdB), nil)

		// the untargeted client on the same network is untouched
		assert.NotEqual(t, GetNetworkClient(ctx, clientIdC), nil)

		// deactivate_time must be stamped, matching the single-client path,
		// so the reap job (`COALESCE(deactivate_time, create_time)`) applies
		// the grace period from the actual deactivation instead of falling
		// back to create_time
		var deactivateTime *time.Time
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT deactivate_time FROM network_client WHERE client_id = $1`,
				clientIdA,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&deactivateTime))
				}
			})
		})
		if deactivateTime == nil {
			t.Fatal("deactivate_time was not set")
		}
		if deactivateTime.Before(beforeCall) {
			t.Fatal("deactivate_time predates the database-clock control")
		}
	})
}

// A request at or under the batch size must be applied synchronously: the
// caller gets a definite "done" (Scheduled == false) and the clients are
// already deactivated by the time the call returns.
func TestRemoveNetworkClientsSmallRequestIsSynchronous(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		deviceId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{clientId},
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, false)

		// already deactivated, not just enqueued
		assert.Equal(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// A request over the batch size must be handed off to the background task
// instead of run inline: the caller gets Scheduled == true and the clients
// are NOT yet deactivated when the call returns (only the task is enqueued;
// RemoveNetworkClientsTask is what actually applies it, tested separately
// below).
func TestRemoveNetworkClientsLargeRequestIsScheduled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		deviceId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
		clientIds[0] = clientId
		for i := 1; i < len(clientIds); i++ {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, true)
		assert.Equal(t, result.AlreadyInProgress, false)

		// not yet applied: this call only enqueued the background task
		assert.NotEqual(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// A second large request for the same network, made while the first is
// still pending, must be rejected outright (AlreadyInProgress == true, not
// Scheduled) rather than silently merged into the first task -- merging
// would drop the second call's client_ids, since ScheduleTask's run_once
// conflict path only updates timing/priority, not args.
func TestRemoveNetworkClientsRejectsDuplicateInProgress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		firstDeviceId := server.NewId()
		firstClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, firstDeviceId, firstClientId, "first", "test")

		secondDeviceId := server.NewId()
		secondClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, secondDeviceId, secondClientId, "second", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		largeClientIds := func(first server.Id) []server.Id {
			clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
			clientIds[0] = first
			for i := 1; i < len(clientIds); i++ {
				clientIds[i] = server.NewId()
			}
			return clientIds
		}

		firstResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: largeClientIds(firstClientId),
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, firstResult.Scheduled, true)
		assert.Equal(t, firstResult.AlreadyInProgress, false)

		// a second large request for the same network, while the first is
		// still pending (unclaimed), must be rejected, not scheduled
		secondResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: largeClientIds(secondClientId),
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, secondResult.Scheduled, false)
		assert.Equal(t, secondResult.AlreadyInProgress, true)

		// neither client is deactivated yet: the first task hasn't run
		// (only enqueued), and the second call was never scheduled at all
		assert.NotEqual(t, GetNetworkClient(ctx, firstClientId), nil)
		assert.NotEqual(t, GetNetworkClient(ctx, secondClientId), nil)

		// the rejected (AlreadyInProgress) second call must not have burned
		// any of the current bucket's budget -- only the admitted first
		// call's count should have been charged. Probe by reserving exactly
		// the remainder of the current bucket's ceiling: this only lands in
		// the CURRENT bucket if nothing beyond the first call's charge was
		// recorded there.
		_, bucketStart, err := ReserveBulkClientRemovalSlot(
			ctx,
			server.NewId(),
			MaxBulkClientRemovalsPerBucket-len(largeClientIds(firstClientId)),
		)
		assert.Equal(t, err, nil)
		assert.Equal(t, bucketStart, bulkClientRemovalBucketStart(server.NowUtc()))
	})
}

// A large request for a DIFFERENT network must not be blocked by an
// in-progress run on another network: the run_once key is scoped per network.
func TestRemoveNetworkClientsInProgressIsScopedPerNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkIdA := server.NewId()
		networkIdB := server.NewId()

		deviceIdA := server.NewId()
		clientIdA := server.NewId()
		Testing_CreateDevice(ctx, networkIdA, deviceIdA, clientIdA, "a", "test")

		deviceIdB := server.NewId()
		clientIdB := server.NewId()
		Testing_CreateDevice(ctx, networkIdB, deviceIdB, clientIdB, "b", "test")

		largeClientIds := func(first server.Id) []server.Id {
			clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
			clientIds[0] = first
			for i := 1; i < len(clientIds); i++ {
				clientIds[i] = server.NewId()
			}
			return clientIds
		}

		sessA := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkIdA},
		}
		sessB := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkIdB},
		}

		resultA, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: largeClientIds(clientIdA),
		}, sessA)
		assert.Equal(t, err, nil)
		assert.Equal(t, resultA.Scheduled, true)

		resultB, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: largeClientIds(clientIdB),
		}, sessB)
		assert.Equal(t, err, nil)
		assert.Equal(t, resultB.Scheduled, true)
		assert.Equal(t, resultB.AlreadyInProgress, false)
	})
}

// A request over the outer sanity cap must be rejected outright, before any
// scheduling or database work -- this is a payload-size guard, not a
// realistic operating limit (known real-world usage is far below it).
func TestRemoveNetworkClientsRejectsOversizedRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		// distinct ids are required here: RemoveNetworkClients deduplicates
		// before checking the length cap, so identical (e.g. zero-value)
		// ids would collapse to a single entry and never exercise the cap.
		clientIds := make([]server.Id, MaxRemoveNetworkClientsCount+1)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		_, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		// a 400, declared so the router answers its text
		assert.NotEqual(t, err, nil)
		assert.Equal(t, err.Error(), fmt.Sprintf("400 Too many client ids (max %d).", MaxRemoveNetworkClientsCount))
	})
}

// End-to-end through a real task.TaskWorker (not calling RemoveNetworkClientsTask
// directly): a request large enough to require more than one invocation
// (RemoveNetworkClientsTaskBatchLimit batches) must fully deactivate every
// client across the self-rescheduled chain; a duplicate large request for the
// same network must be rejected while any part of the chain is still
// in-flight; and once the whole chain completes, the run_once key must be
// free again for a new request. This is the scenario the AlreadyInProgress
// flag depends on, and it isn't exercised by calling RemoveNetworkClientsTask
// directly (that only tests one invocation's batching, not the pending_task
// lifecycle across a real claim/run/post/reschedule cycle).
func TestRemoveNetworkClientsTaskLifecycleThroughRealWorker(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		// exceed one invocation's batch limit so the task must self-reschedule
		// at least once
		targetCount := RemoveNetworkClientsTaskBatchLimit*RemoveNetworkClientsBatchCount + 5000
		var clientIds []server.Id
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id, active, create_time, auth_time)
					SELECT gen_random_uuid(), $1, true, now(), now()
					FROM generate_series(1, $2) g
					RETURNING client_id
				`,
				networkId,
				targetCount,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					server.Raise(result.Scan(&clientId))
					clientIds = append(clientIds, clientId)
				}
			})
		})

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, true)

		// while the run is in flight, a second large request for the same
		// network must be rejected, not merged or double-scheduled
		dupResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds[:RemoveNetworkClientsBatchCount+1],
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, dupResult.Scheduled, false)
		assert.Equal(t, dupResult.AlreadyInProgress, true)

		taskWorker := task.NewTaskWorkerWithDefaults(ctx)
		taskWorker.AddTargets(task.NewTaskTargetWithPost(RemoveNetworkClientsTask, RemoveNetworkClientsTaskPost))

		// drive the worker until no pending work remains for this run; bounded
		// so a stuck run fails the test instead of hanging it. A pass that
		// finds nothing runnable while work is still pending WAITS before the
		// next pass: a task's available_block is quantized to the second
		// AFTER its run_at (1 + epoch(run_at), see the pending_task
		// migration), so a just-scheduled continuation is takeable only at
		// the next whole-second boundary — a busy-spin here burns every pass
		// before the continuation ever becomes available.
		for i := 0; i < 50; i++ {
			finishedTaskIds, rescheduledTaskIds, postRescheduledTaskIds, err := taskWorker.EvalTasks(10)
			assert.Equal(t, err, nil)
			if len(finishedTaskIds)+len(rescheduledTaskIds)+len(postRescheduledTaskIds) == 0 {
				if len(task.ListPendingTasks(ctx)) == 0 {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
		}
		if 0 < len(task.ListPendingTasks(ctx)) {
			t.Fatal("run did not complete within the bounded number of eval passes")
		}

		var remainingActive int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT COUNT(*) FROM network_client WHERE network_id = $1 AND active = true`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&remainingActive))
				}
			})
		})
		assert.Equal(t, remainingActive, 0)

		// deactivate_time must be stamped across the whole async chain, not
		// just the first invocation -- this is the only test exercising
		// multiple RemoveNetworkClientsTask invocations, so it's the one
		// that would catch a continuation batch losing the stamp
		var missingDeactivateTime int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT COUNT(*) FROM network_client WHERE network_id = $1 AND active = false AND deactivate_time IS NULL`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&missingDeactivateTime))
				}
			})
		})
		assert.Equal(t, missingDeactivateTime, 0)

		// the run_once key must be free again now that the full chain
		// finished, so a new large request for this network succeeds
		afterResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds[:RemoveNetworkClientsBatchCount+1],
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, afterResult.Scheduled, true)
	})
}

// RemoveNetworkClientsTask (the background counterpart RemoveNetworkClients
// hands large requests off to) must deactivate every targeted client across
// multiple internal batches, and must not touch a client on a different
// network that happens to fall in the same id range. Called directly here
// (not through the task queue) to test its batching logic deterministically
// without a running taskworker.
func TestRemoveNetworkClientsTaskSpansMultipleBatches(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		otherNetworkId := server.NewId()

		// seed more than 2x the batch size for the target network, plus one
		// client on a different network, via a bulk insert (matches the
		// generate_series seeding pattern used elsewhere in this package)
		targetCount := 2*RemoveNetworkClientsBatchCount + 5000
		var clientIds []server.Id
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id, active, create_time, auth_time)
					SELECT gen_random_uuid(), $1, true, now(), now()
					FROM generate_series(1, $2) g
					RETURNING client_id
				`,
				networkId,
				targetCount,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					server.Raise(result.Scan(&clientId))
					clientIds = append(clientIds, clientId)
				}
			})
		})

		otherDeviceId := server.NewId()
		otherClientId := server.NewId()
		Testing_CreateDevice(ctx, otherNetworkId, otherDeviceId, otherClientId, "other", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		_, err := RemoveNetworkClientsTask(&RemoveNetworkClientsTaskArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)

		var remainingActive int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT COUNT(*) FROM network_client WHERE network_id = $1 AND active = true`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&remainingActive))
				}
			})
		})
		assert.Equal(t, remainingActive, 0)

		// a client on a different network is untouched
		assert.NotEqual(t, GetNetworkClient(ctx, otherClientId), nil)
	})
}

// If a task worker retries RemoveNetworkClientsTask (e.g. after a crash or a
// MaxTime timeout mid-run), re-running it with the same args must be a safe
// no-op the second time: `active = false` on an already-inactive row doesn't
// error, and deactivate_time just advances rather than corrupting state.
func TestRemoveNetworkClientsTaskIsIdempotentOnRetry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		deviceId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		args := &RemoveNetworkClientsTaskArgs{
			ClientIds: []server.Id{clientId},
		}

		_, err := RemoveNetworkClientsTask(args, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, GetNetworkClient(ctx, clientId), nil)

		// simulate a retry of the same task with the same args
		_, err = RemoveNetworkClientsTask(args, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// RemoveNetworkClientsTask must fail loudly (not panic on a nil dereference
// inside a MaintenanceTx) if it's ever run with a session that has no
// ByJwt -- unreachable in the normal flow (always scheduled from an
// authenticated handler), but the task can outlive the request that
// scheduled it, so this guards against a corrupted/reconstructed session.
func TestRemoveNetworkClientsTaskRejectsNilByJwt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: nil,
		}

		_, err := RemoveNetworkClientsTask(&RemoveNetworkClientsTaskArgs{
			ClientIds: []server.Id{server.NewId()},
		}, sess)
		assert.NotEqual(t, err, nil)
	})
}

// A request of exactly RemoveNetworkClientsBatchCount ids must still take
// the synchronous path (the boundary is "<=", not "<").
func TestRemoveNetworkClientsExactlyAtBatchCountIsSynchronous(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		deviceId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount)
		clientIds[0] = clientId
		for i := 1; i < len(clientIds); i++ {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, false)

		// already applied synchronously, not enqueued
		assert.Equal(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// A request of exactly MaxRemoveNetworkClientsCount ids must be accepted
// (the boundary is "> max is rejected", not ">="). This only exercises
// scheduling (one INSERT), not actually running the task, since processing
// 2M ids isn't practical inside a unit test.
func TestRemoveNetworkClientsExactlyAtCapIsAccepted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		// distinct ids are required here too: identical ids would dedup
		// below the cap and this test would no longer be "exactly at cap".
		clientIds := make([]server.Id, MaxRemoveNetworkClientsCount)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, true)
	})
}

// The deployment-wide concurrency cap must reject a new network's async
// bulk-delete once MaxConcurrentBulkClientRemovalRuns other networks already
// have one pending. Occupying the cap via direct task scheduling (rather
// than MaxConcurrentBulkClientRemovalRuns full RemoveNetworkClients calls)
// keeps the test to the mechanism under test -- the pending_task count -- and
// avoids needing real per-network client rows for slots that are never
// actually drained here.
func TestRemoveNetworkClientsRejectsWhenConcurrencyCapReached(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for i := 0; i < MaxConcurrentBulkClientRemovalRuns; i++ {
			occupyingNetworkId := server.NewId()
			occupyingSess := &session.ClientSession{
				Ctx:   ctx,
				ByJwt: &session.ByJwt{NetworkId: occupyingNetworkId},
			}
			scheduled, _ := task.ScheduleTaskIfAbsent(
				RemoveNetworkClientsTask,
				&RemoveNetworkClientsTaskArgs{ClientIds: []server.Id{server.NewId()}},
				occupyingSess,
				runNetworkClientsTaskKey(occupyingNetworkId),
			)
			assert.Equal(t, scheduled, true)
		}

		networkId := server.NewId()
		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkId},
		}

		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, false)
		assert.Equal(t, result.TooManyConcurrentRuns, true)

		// a TooManyConcurrentRuns rejection must not have burned any budget
		// for the rejected request's id count -- the reservation made just
		// before the concurrency check must have been released, so the
		// current bucket's whole ceiling is still available.
		_, bucketStart, err := ReserveBulkClientRemovalSlot(ctx, server.NewId(), MaxBulkClientRemovalsPerBucket)
		assert.Equal(t, err, nil)
		assert.Equal(t, bucketStart, bulkClientRemovalBucketStart(server.NowUtc()))
	})
}

// The concurrency cap must only gate work that actually goes through the
// background task system -- a small request that fits the current hour's
// budget runs synchronously and was never subject to it, even when the cap
// is fully occupied by unrelated networks' background runs.
func TestRemoveNetworkClientsSyncPathBypassesConcurrencyCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for i := 0; i < MaxConcurrentBulkClientRemovalRuns; i++ {
			occupyingNetworkId := server.NewId()
			occupyingSess := &session.ClientSession{
				Ctx:   ctx,
				ByJwt: &session.ByJwt{NetworkId: occupyingNetworkId},
			}
			scheduled, _ := task.ScheduleTaskIfAbsent(
				RemoveNetworkClientsTask,
				&RemoveNetworkClientsTaskArgs{ClientIds: []server.Id{server.NewId()}},
				occupyingSess,
				runNetworkClientsTaskKey(occupyingNetworkId),
			)
			assert.Equal(t, scheduled, true)
		}

		networkId := server.NewId()
		deviceId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")

		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkId},
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{clientId},
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.TooManyConcurrentRuns, false)
		assert.Equal(t, GetNetworkClient(ctx, clientId), nil)
	})
}

// A request large enough to need the background task, whose reserved slot
// is the current hour (room available now, not deferred), must report
// ScheduledFor as the current bucket -- not just the deferred path.
func TestRemoveNetworkClientsSetsScheduledForOnImmediateAsyncRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		currentBucket := bulkClientRemovalBucketStart(server.NowUtc())

		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkId},
		}

		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.Scheduled, true)
		assert.NotEqual(t, result.ScheduledFor, nil)
		assert.Equal(t, *result.ScheduledFor, currentBucket)
	})
}

// The per-network single-flight lock must stay held for the whole
// queued-and-waiting duration of a deferred request, not just while it's
// actually running -- a second request for the same network arriving before
// the first's deferred bucket time is reached must be AlreadyInProgress.
// Unlike TestRemoveNetworkClientsCancelsReservationOnAlreadyInProgress
// (which fakes an in-progress run via a directly-scheduled run_at=now
// task), this drives the actual deferral path end to end: the first
// request's task genuinely has a future run_at, so
// CountAvailableByFunctionName correctly does not count it as "in flight",
// yet the run_once key it holds must still block a second request for the
// same network.
func TestRemoveNetworkClientsLocksNetworkWhileDeferredRequestIsQueued(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// fill the current bucket so the next reservation defers to the
		// next hour
		_, _, err := ReserveBulkClientRemovalSlot(ctx, server.NewId(), MaxBulkClientRemovalsPerBucket)
		assert.Equal(t, err, nil)

		networkId := server.NewId()
		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkId},
		}

		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		firstResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, firstResult.Scheduled, true)
		assert.NotEqual(t, firstResult.ScheduledFor, nil)
		assert.NotEqual(t, *firstResult.ScheduledFor, bulkClientRemovalBucketStart(server.NowUtc()))

		// the deferred task isn't runnable yet, so it doesn't count against
		// the concurrency cap -- but it must still hold the run_once key
		secondResult, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{server.NewId()},
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, secondResult.AlreadyInProgress, true)
	})
}

// Deferred requests must actually be spread across their target hour, not
// merely eligible to be (which the range check in
// TestRemoveNetworkClientsQueuesSmallRequestWhenCurrentHourIsFull would pass
// even if the jitter were removed and every request landed on the exact
// hour boundary). Several distinct networks, all deferred to the same next
// hour, must not all land on the identical instant.
func TestRemoveNetworkClientsSpreadsDeferredRequestsAcrossTheHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// fill the current bucket so every request below defers to the
		// next hour
		_, _, err := ReserveBulkClientRemovalSlot(ctx, server.NewId(), MaxBulkClientRemovalsPerBucket)
		assert.Equal(t, err, nil)

		scheduledFors := map[time.Time]bool{}
		for i := 0; i < 5; i++ {
			sess := &session.ClientSession{
				Ctx:   ctx,
				ByJwt: &session.ByJwt{NetworkId: server.NewId()},
			}
			clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
			for j := range clientIds {
				clientIds[j] = server.NewId()
			}

			result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
				ClientIds: clientIds,
			}, sess)
			assert.Equal(t, err, nil)
			assert.Equal(t, result.Scheduled, true)
			scheduledFors[*result.ScheduledFor] = true
		}

		// with 5 independently jittered samples across a full hour, landing
		// on the exact same instant every time is not a realistic outcome
		// of a correctly-jittered scheduler -- this fails if jitter is
		// removed (every sample would land on the same hour boundary)
		assert.Equal(t, 1 < len(scheduledFors), true)
	})
}

// A quota rejection on the async path must cancel the task it just
// scheduled (the bucket has to be known before scheduling, since it becomes
// the task's RunAt, so reservation always happens before the run_once
// admission check, not after). Without the cancellation, the reservation
// would sit charged against a bucket for a request that never actually ran,
// eating into the shared budget for nothing.
func TestRemoveNetworkClientsCancelsReservationOnAlreadyInProgress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		currentBucket := bulkClientRemovalBucketStart(server.NowUtc())

		sess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: networkId},
		}

		// occupy this network's run_once key directly, simulating a run
		// already in progress
		scheduled, _ := task.ScheduleTaskIfAbsent(
			RemoveNetworkClientsTask,
			&RemoveNetworkClientsTaskArgs{ClientIds: []server.Id{server.NewId()}},
			sess,
			runNetworkClientsTaskKey(networkId),
		)
		assert.Equal(t, scheduled, true)

		// large enough to take the async path
		clientIds := make([]server.Id, RemoveNetworkClientsBatchCount+1)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}

		result, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: clientIds,
		}, sess)
		assert.Equal(t, err, nil)
		assert.Equal(t, result.AlreadyInProgress, true)

		// the reservation made just before the run_once check must have
		// been released -- the current bucket's full ceiling must still be
		// available to a fresh request
		_, bucketStart, err := ReserveBulkClientRemovalSlot(ctx, server.NewId(), MaxBulkClientRemovalsPerBucket)
		assert.Equal(t, err, nil)
		assert.Equal(t, bucketStart, currentBucket)
	})
}

// RemoveNetworkClientsTaskPost, tested directly and in isolation (not
// through a full task.TaskWorker run, which the slow real-worker lifecycle
// test above already covers end-to-end): a non-empty RemainingClientIds must
// result in exactly one new pending task, scheduled under the same run_once
// key as the original request; an empty RemainingClientIds must schedule
// nothing at all.
func TestRemoveNetworkClientsTaskPostReschedulesRemainder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()

		sess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: networkId,
			},
		}

		remainingClientIds := []server.Id{server.NewId(), server.NewId()}

		server.Tx(ctx, func(tx server.PgTx) {
			err := RemoveNetworkClientsTaskPost(
				&RemoveNetworkClientsTaskArgs{ClientIds: remainingClientIds},
				&RemoveNetworkClientsTaskResult{RemainingClientIds: remainingClientIds},
				sess,
				tx,
			)
			assert.Equal(t, err, nil)
		})

		// the reschedule must be blocked by the run_once key (same key the
		// original request would have used), proving the continuation was
		// scheduled under it
		scheduledAgain, _ := task.ScheduleTaskIfAbsent(
			RemoveNetworkClientsTask,
			&RemoveNetworkClientsTaskArgs{ClientIds: []server.Id{server.NewId()}},
			sess,
			runNetworkClientsTaskKey(networkId),
		)
		assert.Equal(t, scheduledAgain, false)

		// a DIFFERENT network's key must be unaffected
		otherNetworkId := server.NewId()
		otherSess := &session.ClientSession{
			Ctx:   ctx,
			ByJwt: &session.ByJwt{NetworkId: otherNetworkId},
		}
		scheduledOther, _ := task.ScheduleTaskIfAbsent(
			RemoveNetworkClientsTask,
			&RemoveNetworkClientsTaskArgs{ClientIds: []server.Id{server.NewId()}},
			otherSess,
			runNetworkClientsTaskKey(otherNetworkId),
		)
		assert.Equal(t, scheduledOther, true)
	})
}

// A caller must not be able to deactivate another network's clients by
// passing their ids in the request body: `network_id = $2` in the query
// must be enforced server-side from the session, not trusted from input.
func TestRemoveNetworkClientsEnforcesNetworkScoping(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		victimNetworkId := server.NewId()
		victimDeviceId := server.NewId()
		victimClientId := server.NewId()
		Testing_CreateDevice(ctx, victimNetworkId, victimDeviceId, victimClientId, "victim", "test")

		attackerNetworkId := server.NewId()
		attackerSess := &session.ClientSession{
			Ctx: ctx,
			ByJwt: &session.ByJwt{
				NetworkId: attackerNetworkId,
			},
		}

		_, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{
			ClientIds: []server.Id{victimClientId},
		}, attackerSess)
		assert.Equal(t, err, nil)

		// the victim's client must still be active
		assert.NotEqual(t, GetNetworkClient(ctx, victimClientId), nil)
	})
}

// GetProvideModes / GetProvideSecretKey must fall back to postgres when the
// redis cache is cold (data written before the redis layer existed, or evicted).
// Regression: a redis miss used to leak a non-nil error even though the db
// fallback found the data, which callers treat as "no permission".
func TestGetProvideFallsBackToDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()
		secretKey := make([]byte, 32)
		cryptorand.Read(secretKey)
		secretKeys := map[ProvideMode][]byte{
			ProvideModePublic: secretKey,
		}

		SetProvide(ctx, clientId, secretKeys)

		// drop the cache so the reads are forced through the db fallback
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, provideModesKey(clientId))
			r.Del(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic))
		})

		provideModes, err := GetProvideModes(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic: true,
		})

		k, err := GetProvideSecretKey(ctx, clientId, ProvideModePublic)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, k, secretKey)
	})
}

func TestGetProvideModesNotSet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()

		// a client that never provided returns an empty set and no error
		provideModes, err := GetProvideModes(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{})

		// the secret key for a never-provided client is an error
		_, err = GetProvideSecretKey(ctx, clientId, ProvideModePublic)
		connect.AssertNotEqual(t, err, nil)
	})
}

// Re-providing with fewer modes must drop the removed mode's secret key from
// both postgres and redis. Exercises the multi-mode json round-trip and the
// removedProvideModes cleanup, neither of which the single-mode TestSetProvide
// covers.
func TestSetProvideRemovesStaleModes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientId := server.NewId()
		key := func() []byte {
			k := make([]byte, 32)
			cryptorand.Read(k)
			return k
		}

		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic:  key(),
			ProvideModeNetwork: key(),
		})

		provideModes, err := GetProvideModes(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic:  true,
			ProvideModeNetwork: true,
		})

		publicKey := key()
		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic: publicKey,
		})

		provideModes, err = GetProvideModes(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
			ProvideModePublic: true,
		})

		// the dropped mode is gone from the api and from redis
		_, err = GetProvideSecretKey(ctx, clientId, ProvideModeNetwork)
		connect.AssertNotEqual(t, err, nil)
		server.Redis(ctx, func(r server.RedisClient) {
			v, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModeNetwork)).Result()
			connect.AssertEqual(t, v, "")
		})

		k, err := GetProvideSecretKey(ctx, clientId, ProvideModePublic)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, k, publicKey)
	})
}

// The orphan safety-net sweep reaps location/latency/speed rows whose
// connection is gone, tls certificates and devices whose network_client is
// gone — while leaving rows with live parents in place.
func TestSweepOrphanConnectionAndClientData(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		location := &Location{
			LocationType: LocationTypeCity,
			City:         "foo",
			Region:       "bar",
			Country:      "United States",
			CountryCode:  "us",
		}
		CreateLocation(ctx, location)

		// a connection with location/latency/speed rows
		newConnectionData := func(clientId server.Id, clientAddress string) server.Id {
			connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, clientAddress, server.NewId())
			connect.AssertEqual(t, err, nil)
			err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{})
			connect.AssertEqual(t, err, nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					INSERT INTO network_client_latency (connection_id, latency_ms)
					VALUES ($1, $2)
					`,
					connectionId,
					42,
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					INSERT INTO network_client_speed (connection_id, bytes_per_second)
					VALUES ($1, $2)
					`,
					connectionId,
					1024,
				))
			})
			return connectionId
		}

		liveClientId := server.NewId()
		liveDeviceId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), liveDeviceId, liveClientId, "test", "test")
		liveConnectionId := newConnectionData(liveClientId, "192.0.2.1:20000")
		SetClientTlsCertificateWithSignature(ctx, liveClientId, []byte("live-pem"), nil)

		// orphan the dependent rows: delete the connection row directly,
		// simulating a deletion path that did not cascade
		orphanConnectionId := newConnectionData(server.NewId(), "192.0.2.17:20000")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM network_client_connection WHERE connection_id = $1`,
				orphanConnectionId,
			))
		})

		// a tls certificate and a device with no network_client
		orphanClientId := server.NewId()
		SetClientTlsCertificateWithSignature(ctx, orphanClientId, []byte("orphan-pem"), nil)
		orphanDeviceId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO device (device_id, network_id, device_name, device_spec, create_time)
				VALUES ($1, $2, $3, $4, now())
				`,
				orphanDeviceId,
				server.NewId(),
				"test",
				"test",
			))
		})

		SweepOrphanNetworkClientData(ctx, 1000)

		server.Db(ctx, func(conn server.PgConn) {
			countByConnection := func(table string, connectionId server.Id) int {
				c := 0
				result, err := conn.Query(
					ctx,
					`SELECT COUNT(*) FROM `+table+` WHERE connection_id = $1`,
					connectionId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&c))
					}
				})
				return c
			}
			for _, table := range []string{
				"network_client_location",
				"network_client_latency",
				"network_client_speed",
			} {
				connect.AssertEqual(t, countByConnection(table, orphanConnectionId), 0)
				connect.AssertEqual(t, countByConnection(table, liveConnectionId), 1)
			}

			deviceCount := func(deviceId server.Id) int {
				c := 0
				result, err := conn.Query(
					ctx,
					`SELECT COUNT(*) FROM device WHERE device_id = $1`,
					deviceId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&c))
					}
				})
				return c
			}
			connect.AssertEqual(t, deviceCount(orphanDeviceId), 0)
			connect.AssertEqual(t, deviceCount(liveDeviceId), 1)
		})

		orphanPem, _, err := GetClientTlsCertificateAndSignature(ctx, orphanClientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(orphanPem), 0)
		livePem, _, err := GetClientTlsCertificateAndSignature(ctx, liveClientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, string(livePem), "live-pem")
	})
}

// The bounded cursor sweep must page the network-client dependent tables across
// many slices without skipping rows at slice boundaries. With more orphan + live
// rows than one slice, every orphan is removed and every live row survives,
// however the random keys interleave in primary-key order. This covers three key
// shapes at once: the generic single-uuid path (device) and the two bespoke
// inline cursor loops that carry pagination on a UNION sentinel row
// (proxy_device_config, single-uuid; provide_key, composite (client_id,
// provide_mode)). sliceSize=2 forces each table across several slices.
func TestSweepOrphanNetworkClientDataMultiSlice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		newSecretKey := func() []byte {
			k := make([]byte, 32)
			cryptorand.Read(k)
			return k
		}

		// live rows: each shares a client_id with a real network_client (created by
		// Testing_CreateDevice), so device/provide_key/proxy_device_config all have a
		// live parent and must survive.
		liveCount := 4
		liveDeviceIds := []server.Id{}
		liveProvideClientIds := []server.Id{}
		liveProxyIds := []server.Id{}
		for range liveCount {
			deviceId := server.NewId()
			clientId := server.NewId()
			Testing_CreateDevice(ctx, server.NewId(), deviceId, clientId, "test", "test")
			SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: newSecretKey()})
			pdc := &ProxyDeviceConfig{}
			pdc.ClientId = clientId
			err := CreateProxyDeviceConfig(ctx, pdc)
			connect.AssertEqual(t, err, nil)
			liveDeviceIds = append(liveDeviceIds, deviceId)
			liveProvideClientIds = append(liveProvideClientIds, clientId)
			liveProxyIds = append(liveProxyIds, pdc.ProxyId)
		}

		// orphan rows: no network_client references them
		orphanCount := 5
		orphanDeviceIds := []server.Id{}
		orphanProvideClientIds := []server.Id{}
		orphanProxyIds := []server.Id{}
		for range orphanCount {
			deviceId := server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO device (device_id, network_id, device_name, device_spec, create_time) VALUES ($1, $2, $3, $4, now())`,
					deviceId,
					server.NewId(),
					"test",
					"test",
				))
			})
			orphanDeviceIds = append(orphanDeviceIds, deviceId)

			provideClientId := server.NewId()
			SetProvide(ctx, provideClientId, map[ProvideMode][]byte{ProvideModePublic: newSecretKey()})
			orphanProvideClientIds = append(orphanProvideClientIds, provideClientId)

			pdc := &ProxyDeviceConfig{}
			pdc.ClientId = server.NewId()
			err := CreateProxyDeviceConfig(ctx, pdc)
			connect.AssertEqual(t, err, nil)
			orphanProxyIds = append(orphanProxyIds, pdc.ProxyId)
		}

		SweepOrphanNetworkClientData(ctx, 2)

		server.Db(ctx, func(conn server.PgConn) {
			exists := func(sql string, id server.Id) bool {
				found := false
				result, err := conn.Query(ctx, sql, id)
				server.WithPgResult(result, err, func() {
					found = result.Next()
				})
				return found
			}
			// every orphan row is gone
			for _, id := range orphanDeviceIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM device WHERE device_id = $1`, id), false)
			}
			for _, id := range orphanProvideClientIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM provide_key WHERE client_id = $1`, id), false)
			}
			for _, id := range orphanProxyIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM proxy_device_config WHERE proxy_id = $1`, id), false)
			}
			// every live row survives
			for _, id := range liveDeviceIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM device WHERE device_id = $1`, id), true)
			}
			for _, id := range liveProvideClientIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM provide_key WHERE client_id = $1`, id), true)
			}
			for _, id := range liveProxyIds {
				connect.AssertEqual(t, exists(`SELECT 1 FROM proxy_device_config WHERE proxy_id = $1`, id), true)
			}
		})
	})
}

// The orphan safety-net sweep reaps provide_key rows whose network_client is
// gone; it must clear the redis entries too, not just postgres.
func TestSweepOrphanClearsProvideRedis(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// a client_id with no backing network_client row
		clientId := server.NewId()
		secretKey := make([]byte, 32)
		cryptorand.Read(secretKey)
		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic: secretKey,
		})

		server.Redis(ctx, func(r server.RedisClient) {
			v, _ := r.Get(ctx, provideModesKey(clientId)).Result()
			connect.AssertNotEqual(t, v, "")
		})

		SweepOrphanNetworkClientData(ctx, 1000)

		server.Redis(ctx, func(r server.RedisClient) {
			pm, _ := r.Get(ctx, provideModesKey(clientId)).Result()
			connect.AssertEqual(t, pm, "")
			sk, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic)).Result()
			connect.AssertEqual(t, sk, "")
		})
	})
}

// The reap cascades the dependent rows of exactly the reaped clients: the
// client's device, provide keys (+ redis mirrors), tls certificate, and proxy
// device config chain must all be removed together with the network_client
// row, while another network_client sharing the device keeps the device alive.
func TestRemoveDisconnectedCascadesReapedClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		deviceId := server.NewId()
		clientId := server.NewId()
		sharedDeviceId := server.NewId()
		sharedClientId := server.NewId()
		liveClientId := server.NewId()

		// the reaped client, with a device of its own
		Testing_CreateDevice(ctx, networkId, deviceId, clientId, "test", "test")
		// a reaped client that shares a device with a live client
		Testing_CreateDevice(ctx, networkId, sharedDeviceId, sharedClientId, "test", "test")
		server.Tx(ctx, func(tx server.PgTx) {
			// a second network_client on the same device (the device row
			// already exists)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_client (
					client_id,
					network_id,
					device_id,
					description,
					create_time,
					auth_time
				)
				VALUES ($1, $2, $3, $4, now(), now())
				`,
				liveClientId,
				networkId,
				sharedDeviceId,
				"test",
			))
		})

		secretKey := make([]byte, 32)
		cryptorand.Read(secretKey)
		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic: secretKey,
		})

		SetClientTlsCertificateWithSignature(ctx, clientId, []byte("test-pem"), []byte("test-sig"))

		proxyDeviceConfig := &ProxyDeviceConfig{}
		proxyDeviceConfig.ClientId = clientId
		err := CreateProxyDeviceConfig(ctx, proxyDeviceConfig)
		connect.AssertEqual(t, err, nil)
		proxyClient, err := CreateProxyClient(
			ctx,
			proxyDeviceConfig.ProxyId,
			proxyDeviceConfig.ClientId,
			proxyDeviceConfig.InstanceId,
			CreateProxyClientOptions{},
		)
		connect.AssertEqual(t, err, nil)

		// a disconnected connection with location/latency/speed rows, which
		// must be cascaded with the connection delete
		connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.9:20000", server.NewId())
		connect.AssertEqual(t, err, nil)
		location := &Location{
			LocationType: LocationTypeCity,
			City:         "foo",
			Region:       "bar",
			Country:      "United States",
			CountryCode:  "us",
		}
		CreateLocation(ctx, location)
		err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{})
		connect.AssertEqual(t, err, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_client_latency (connection_id, latency_ms)
				VALUES ($1, $2)
				`,
				connectionId,
				42,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_client_speed (connection_id, bytes_per_second)
				VALUES ($1, $2)
				`,
				connectionId,
				1024,
			))
		})
		err = DisconnectNetworkClient(ctx, connectionId)
		connect.AssertEqual(t, err, nil)

		// make clientId and sharedClientId reapable: created in the past and
		// inactive. liveClientId stays active.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE network_client
				SET active = false
				WHERE client_id = ANY($1::uuid[])
				`,
				[]string{clientId.String(), sharedClientId.String()},
			))
		})

		RemoveDisconnectedNetworkClients(ctx, server.NowUtc().Add(time.Minute), server.NowUtc().Add(time.Minute), time.Time{})
		// the disconnect left the connection's location, latency and speed
		// rows to the closed-connection sweep (owner decision 65)
		SweepClosedConnectionDependents(ctx, ClosedConnectionDependentsCursor{}, DefaultClosedConnectionDependentsSweepSettings(), server.NowUtc)

		// the connection and its location/latency/speed rows are gone
		server.Db(ctx, func(conn server.PgConn) {
			for _, table := range []string{
				"network_client_connection",
				"network_client_location",
				"network_client_latency",
				"network_client_speed",
			} {
				result, err := conn.Query(
					ctx,
					`SELECT COUNT(*) FROM `+table+` WHERE connection_id = $1`,
					connectionId,
				)
				server.WithPgResult(result, err, func() {
					connect.AssertEqual(t, result.Next(), true)
					var c int
					server.Raise(result.Scan(&c))
					connect.AssertEqual(t, c, 0)
				})
			}
		})

		// the reaped client's tls certificate is gone
		tlsCertificatePem, _, err := GetClientTlsCertificateAndSignature(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(tlsCertificatePem), 0)

		// the reaped client's provide keys and redis mirrors are gone. Read the
		// mirror before any lookup: a lookup that misses refills it from
		// postgres, which mirrors the reaped client as providing nothing, the
		// empty list. A client is never reactivated and its id is never reused,
		// so that list stays correct until it expires.
		server.Redis(ctx, func(r server.RedisClient) {
			pm, _ := r.Get(ctx, provideModesKey(clientId)).Result()
			connect.AssertEqual(t, pm, "")
			sk, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic)).Result()
			connect.AssertEqual(t, sk, "")
		})
		provideModes, err := GetProvideModes(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(provideModes), 0)
		server.Redis(ctx, func(r server.RedisClient) {
			pm, _ := r.Get(ctx, provideModesKey(clientId)).Result()
			connect.AssertEqual(t, pm, "[]")
			sk, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic)).Result()
			connect.AssertEqual(t, sk, "")
		})

		// the proxy config chain is gone
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyDeviceConfig.ProxyId) == nil, true)
		proxyClients, _, err := GetProxyClientsSince(ctx, proxyClient.ProxyHost, proxyClient.Block, 0)
		connect.AssertEqual(t, err, nil)
		_, ok := proxyClients[proxyClient.ProxyId]
		connect.AssertEqual(t, ok, false)

		// the reaped client's own device is gone; the shared device survives
		// because the live client still references it
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT device_id FROM device
				WHERE device_id = ANY($1::uuid[])
				`,
				[]string{deviceId.String(), sharedDeviceId.String()},
			)
			remainingDeviceIds := map[server.Id]bool{}
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var remainingDeviceId server.Id
					server.Raise(result.Scan(&remainingDeviceId))
					remainingDeviceIds[remainingDeviceId] = true
				}
			})
			connect.AssertEqual(t, remainingDeviceIds[deviceId], false)
			connect.AssertEqual(t, remainingDeviceIds[sharedDeviceId], true)
		})
	})
}

// MigrateProvideMode backfills redis for clients whose provide_key rows predate
// the redis layer. Seed via SetProvide (which writes both stores), drop the
// redis keys to simulate the pre-redis state, then assert the migration rebuilds
// them from the db. Two modes exercise the provideModesKey json-list round-trip.
func TestMigrateProvideMode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		key := func() []byte {
			k := make([]byte, 32)
			cryptorand.Read(k)
			return k
		}

		clientId := server.NewId()
		publicKey := key()
		networkKey := key()
		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModePublic:  publicKey,
			ProvideModeNetwork: networkKey,
		})

		// drop the redis keys, leaving only the db rows for the migration to read
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, provideModesKey(clientId))
			r.Del(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic))
			r.Del(ctx, provideModeSecretKeyKey(clientId, ProvideModeNetwork))
		})

		MigrateProvideMode(ctx, 50000)

		server.Redis(ctx, func(r server.RedisClient) {
			provideModesListJson, err := r.Get(ctx, provideModesKey(clientId)).Result()
			connect.AssertEqual(t, err, nil)
			var provideModesList []ProvideMode
			err = json.Unmarshal([]byte(provideModesListJson), &provideModesList)
			connect.AssertEqual(t, err, nil)
			provideModes := map[ProvideMode]bool{}
			for _, provideMode := range provideModesList {
				provideModes[provideMode] = true
			}
			connect.AssertEqual(t, provideModes, map[ProvideMode]bool{
				ProvideModePublic:  true,
				ProvideModeNetwork: true,
			})

			publicSk, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModePublic)).Result()
			connect.AssertEqual(t, []byte(publicSk), publicKey)
			networkSk, _ := r.Get(ctx, provideModeSecretKeyKey(clientId, ProvideModeNetwork)).Result()
			connect.AssertEqual(t, []byte(networkSk), networkKey)
		})
	})
}

// the jwt refresh path rejects removed (inactive) and deleted clients via
// FindActiveClientNetwork, so the app logs out instead of refreshing a dead
// client. FindClientNetwork keeps existence-only semantics for other callers.
func TestFindActiveClientNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")

		foundNetworkId, err := FindActiveClientNetwork(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, foundNetworkId, networkId)

		// removed (inactive) client: existence-only lookup still resolves,
		// the active lookup does not
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET active = false WHERE client_id = $1`,
				clientId,
			))
		})
		_, err = FindClientNetwork(ctx, clientId)
		connect.AssertEqual(t, err, nil)
		_, err = FindActiveClientNetwork(ctx, clientId)
		connect.AssertNotEqual(t, err, nil)
		connect.AssertEqual(t, errors.Is(err, ErrActiveClientNotFound), true)

		// deleted client
		_, err = FindActiveClientNetwork(ctx, server.NewId())
		connect.AssertNotEqual(t, err, nil)
		connect.AssertEqual(t, errors.Is(err, ErrActiveClientNotFound), true)
	})
}

// Abandoned top-level clients (no auth/connect for TopLevelClientIdleExpiration,
// no live connection) are marked inactive — which makes the jwt refresh fail so
// the app logs out — and hard deleted NetworkClientReapAfterDeactivate after
// deactivation. Connected or recently seen clients, and child clients, are
// never marked by this pass.
func TestRemoveDisconnectedNetworkClientsTopLevelReap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()

		newClient := func() server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
			return clientId
		}
		setAuthTime := func(clientId server.Id, authTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_client SET auth_time = $2 WHERE client_id = $1`,
					clientId,
					authTime,
				))
			})
		}
		clientState := func(clientId server.Id) (exists bool, active bool, deactivateTime *time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(
					ctx,
					`SELECT active, deactivate_time FROM network_client WHERE client_id = $1`,
					clientId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						exists = true
						server.Raise(result.Scan(&active, &deactivateTime))
					}
				})
			})
			return
		}

		now := server.NowUtc()
		idleAuthTime := now.Add(-TopLevelClientIdleExpiration - 24*time.Hour)

		// abandoned: idle past the expiration, no connection
		idleClientId := newClient()
		setAuthTime(idleClientId, idleAuthTime)

		// stale auth time but currently connected: must not be marked
		connectedClientId := newClient()
		_, _, _, _, err := ConnectNetworkClient(ctx, connectedClientId, "192.0.2.1:20000", server.NewId())
		connect.AssertEqual(t, err, nil)
		setAuthTime(connectedClientId, idleAuthTime)

		// recently seen
		freshClientId := newClient()

		// idle child client: handled by the child reap, not the marker
		childClientId := newClient()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`,
				childClientId,
				freshClientId,
			))
		})
		setAuthTime(childClientId, idleAuthTime)

		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)

		// only the abandoned top-level client is marked
		exists, active, deactivateTime := clientState(idleClientId)
		connect.AssertEqual(t, exists, true)
		connect.AssertEqual(t, active, false)
		connect.AssertNotEqual(t, deactivateTime, nil)

		// marking makes the refresh lookup fail (the app logs out on this)
		_, err = FindActiveClientNetwork(ctx, idleClientId)
		connect.AssertNotEqual(t, err, nil)

		_, active, _ = clientState(connectedClientId)
		connect.AssertEqual(t, active, true)
		_, active, _ = clientState(freshClientId)
		connect.AssertEqual(t, active, true)

		// the idle child client was reaped by the child pass (auth_time based),
		// not marked inactive
		exists, _, _ = clientState(childClientId)
		connect.AssertEqual(t, exists, false)

		// within the grace window the marked client is retained
		exists, _, _ = clientState(idleClientId)
		connect.AssertEqual(t, exists, true)

		// after the grace window it is hard deleted
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET deactivate_time = $2 WHERE client_id = $1`,
				idleClientId,
				now.Add(-NetworkClientReapAfterDeactivate-24*time.Hour),
			))
		})
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		exists, _, _ = clientState(idleClientId)
		connect.AssertEqual(t, exists, false)

		// user removal stamps deactivate_time, so removed clients also reap 30
		// days after removal
		removedClientId := newClient()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &removedClientId,
		})
		removeResult, err := RemoveNetworkClient(&RemoveNetworkClientArgs{
			ClientId: removedClientId,
		}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removeResult.Error, nil)
		exists, active, deactivateTime = clientState(removedClientId)
		connect.AssertEqual(t, exists, true)
		connect.AssertEqual(t, active, false)
		connect.AssertNotEqual(t, deactivateTime, nil)
	})
}

// The client's auth_time, as an idle client would hold it.
func reapTestSetAuthTime(ctx context.Context, clientId server.Id, authTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, clientId, authTime))
	})
}

// The client's deactivate_time, as a client deactivated then would hold it.
func reapTestSetDeactivateTime(ctx context.Context, clientId server.Id, deactivateTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET deactivate_time = $2 WHERE client_id = $1`, clientId, deactivateTime))
	})
}

// Whether the client's row is there, and what it holds.
func reapTestClientState(ctx context.Context, clientId server.Id) (exists bool, active bool, deactivateTime *time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT active, deactivate_time FROM network_client WHERE client_id = $1`, clientId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				exists = true
				server.Raise(result.Scan(&active, &deactivateTime))
			}
		})
	})
	return
}

// An edge slot that no process has held for TopLevelClientIdleExpiration can
// still be deployed into (owner decision 591, QD-1059): the idle marker leaves
// the clients of sidecar.yml's urnetwork_edge active, and MintEdgeClient
// answers each of them again, a jwt whose state holds, while an ordinary
// top-level client idle as long is still marked and then reaped. The idle edge
// clients are older than the ordinary one and a batch marks one client, so a
// skip taken after the candidates' LIMIT, which would fill the batch with edge
// clients and end the pass, fails here.
func TestRemoveDisconnectedNetworkClientsLeavesEdgeClientsActive(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		edgeNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, edgeNetworkId, "urnetwork-edge-reap-test", server.NewId())
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  urnetwork_edge: " + edgeNetworkId.String() + "\n"))

		// slot 3's clients, which no process has held since their first deploy
		edgeKeys := []*EdgeClientKey{
			{Environment: "test", Block: "tlsedge", Host: "lb-a.example", Slot: 3, Index: 0},
			{Environment: "test", Block: "tlsedge", Host: "lb-a.example", Slot: 3, Index: 1},
		}
		edgeClientIds := []server.Id{}
		for i, key := range edgeKeys {
			mint, err := MintEdgeClient(ctx, edgeNetworkId, key, nil)
			if err != nil {
				t.Fatal(err)
			}
			edgeClientIds = append(edgeClientIds, mint.ClientId)
			reapTestSetAuthTime(ctx, mint.ClientId, now.Add(-TopLevelClientIdleExpiration-time.Duration(3+i)*24*time.Hour))
		}

		// an ordinary top-level client of another network, idle past the expiration
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "ordinary-reap-test", server.NewId())
		idleClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), idleClientId, "synthetic", "synthetic")
		reapTestSetAuthTime(ctx, idleClientId, now.Add(-TopLevelClientIdleExpiration-24*time.Hour))

		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)
		settings := DefaultRemoveDisconnectedNetworkClientsSettings()
		settings.MarkTopLevelBatchCount = 1
		RemoveDisconnectedNetworkClientsWithSettings(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime, settings)

		// the ordinary client is marked, from behind the older edge clients
		exists, active, deactivateTime := reapTestClientState(ctx, idleClientId)
		if !exists || active || deactivateTime == nil {
			t.Fatalf("the idle ordinary client: exists %t, active %t, deactivate_time %v", exists, active, deactivateTime)
		}

		// each edge client stays active, and the next deploy into its slot is minted for it
		for i, key := range edgeKeys {
			exists, active, deactivateTime := reapTestClientState(ctx, edgeClientIds[i])
			if !exists || !active || deactivateTime != nil {
				t.Fatalf("idle edge client %d: exists %t, active %t, deactivate_time %v", i, exists, active, deactivateTime)
			}
			mint, err := MintEdgeClient(ctx, edgeNetworkId, key, nil)
			if err != nil {
				t.Fatalf("idle edge client %d is not minted after the reap: %v", i, err)
			}
			if mint.ClientId != edgeClientIds[i] {
				t.Fatalf("idle edge client %d minted as %s, want %s", i, mint.ClientId, edgeClientIds[i])
			}
			byJwt, err := session.ParseByJwtForAudience(ctx, mint.ByClientJwt, session.ByJwtAudienceConnect)
			if err != nil {
				t.Fatal(err)
			}
			if err := session.ValidateByJwtState(ctx, byJwt, true); err != nil {
				t.Fatalf("idle edge client %d's jwt after the reap: %v", i, err)
			}
		}

		// past the reap window the marked client is hard deleted, and the edge
		// clients, whose mint refreshed no auth_time, are still left alone
		reapTestSetDeactivateTime(ctx, idleClientId, now.Add(-NetworkClientReapAfterDeactivate-24*time.Hour))
		RemoveDisconnectedNetworkClientsWithSettings(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime, settings)
		if exists, _, _ := reapTestClientState(ctx, idleClientId); exists {
			t.Fatal("the marked ordinary client outlived the reap window")
		}
		for i, edgeClientId := range edgeClientIds {
			if exists, active, _ := reapTestClientState(ctx, edgeClientId); !exists || !active {
				t.Fatalf("idle edge client %d after the second reap: exists %t, active %t", i, exists, active)
			}
		}
	})
}

// An operator's removal still ends an edge client (owner decision 591): the
// removal marks it inactive and its mint is refused, and the inactive reap
// hard deletes it NetworkClientReapAfterDeactivate later, though sidecar.yml
// names its network as urnetwork_edge, while its idle sibling stays active.
func TestRemoveDisconnectedNetworkClientsReapsRemovedEdgeClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		edgeNetworkId := server.NewId()
		adminUserId := server.NewId()
		Testing_CreateNetwork(ctx, edgeNetworkId, "urnetwork-edge-removal-test", adminUserId)
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  urnetwork_edge: " + edgeNetworkId.String() + "\n"))
		edgeSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: edgeNetworkId, UserId: adminUserId, NetworkName: "urnetwork-edge-removal-test"})

		removedKey := &EdgeClientKey{Environment: "test", Block: "smtpedge", Host: "lb-a.example", Slot: 2, Index: 0}
		keptKey := &EdgeClientKey{Environment: "test", Block: "smtpedge", Host: "lb-a.example", Slot: 2, Index: 1}
		removed, err := MintEdgeClient(ctx, edgeNetworkId, removedKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := MintEdgeClient(ctx, edgeNetworkId, keptKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		idleAuthTime := now.Add(-TopLevelClientIdleExpiration - 24*time.Hour)
		reapTestSetAuthTime(ctx, removed.ClientId, idleAuthTime)
		reapTestSetAuthTime(ctx, kept.ClientId, idleAuthTime)

		removeResult, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: removed.ClientId}, edgeSession)
		if err != nil || removeResult.Error != nil {
			t.Fatalf("remove: %v %+v", err, removeResult)
		}
		if _, err := MintEdgeClient(ctx, edgeNetworkId, removedKey, nil); !errors.Is(err, ErrEdgeClientRetired) {
			t.Fatalf("a removed edge client was minted for: %v", err)
		}

		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)

		// within the reap window the removed client is kept, inactive
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		if exists, active, deactivateTime := reapTestClientState(ctx, removed.ClientId); !exists || active || deactivateTime == nil {
			t.Fatalf("the removed edge client within the window: exists %t, active %t, deactivate_time %v", exists, active, deactivateTime)
		}

		// past it the removed client is hard deleted, and its idle sibling stays
		reapTestSetDeactivateTime(ctx, removed.ClientId, now.Add(-NetworkClientReapAfterDeactivate-24*time.Hour))
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		if exists, _, _ := reapTestClientState(ctx, removed.ClientId); exists {
			t.Fatal("the removed edge client outlived the reap window")
		}
		if exists, active, deactivateTime := reapTestClientState(ctx, kept.ClientId); !exists || !active || deactivateTime != nil {
			t.Fatalf("the idle edge client: exists %t, active %t, deactivate_time %v", exists, active, deactivateTime)
		}
	})
}

// The skip keys on sidecar.yml: with urnetwork_edge naming another network, or
// with none named, the edge network's idle clients are top-level clients like
// any other, marked inactive, and the mint then refuses the next deploy into
// their slot, which is the refusal QD-1059 fixed.
func TestRemoveDisconnectedNetworkClientsMarksEdgeClientsSidecarYmlDoesNotName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		edgeNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, edgeNetworkId, "urnetwork-edge-unnamed-test", server.NewId())

		otherNamedKey := &EdgeClientKey{Environment: "test", Block: "mxedge", Host: "lb-a.example", Slot: 3, Index: 0}
		noneNamedKey := &EdgeClientKey{Environment: "test", Block: "mxedge", Host: "lb-a.example", Slot: 3, Index: 1}
		otherNamed, err := MintEdgeClient(ctx, edgeNetworkId, otherNamedKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		noneNamed, err := MintEdgeClient(ctx, edgeNetworkId, noneNamedKey, nil)
		if err != nil {
			t.Fatal(err)
		}

		idleAuthTime := now.Add(-TopLevelClientIdleExpiration - 24*time.Hour)
		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)
		requireMarked := func(name string, clientId server.Id, key *EdgeClientKey) {
			t.Helper()
			if exists, active, deactivateTime := reapTestClientState(ctx, clientId); !exists || active || deactivateTime == nil {
				t.Fatalf("%s: exists %t, active %t, deactivate_time %v", name, exists, active, deactivateTime)
			}
			if _, err := MintEdgeClient(ctx, edgeNetworkId, key, nil); !errors.Is(err, ErrEdgeClientRetired) {
				t.Fatalf("%s: a marked client was minted for: %v", name, err)
			}
		}

		// urnetwork_edge naming another network
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  urnetwork_edge: " + server.NewId().String() + "\n"))
		reapTestSetAuthTime(ctx, otherNamed.ClientId, idleAuthTime)
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		requireMarked("with another network named", otherNamed.ClientId, otherNamedKey)
		if _, active, _ := reapTestClientState(ctx, noneNamed.ClientId); !active {
			t.Fatal("a client seen at its mint was marked")
		}

		// no urnetwork_edge at all: the pass leaves out no network
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  sockets: {enabled: false}\n"))
		if _, ok := server.CurrentSidecarConfig().UrnetworkEdge(); ok {
			t.Fatal("the pushed sidecar.yml names an urnetwork_edge")
		}
		reapTestSetAuthTime(ctx, noneNamed.ClientId, idleAuthTime)
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		requireMarked("with none named", noneNamed.ClientId, noneNamedKey)
	})
}

// What the QD-1079 tests reap around: urnetwork-edge with one client whose slot
// no process has held for TopLevelClientIdleExpiration, an ordinary network's
// top-level client idle as long, and that network's inactive client past the
// reap window, which the inactive reap takes whatever sidecar.yml reads.
type reapHoldTestNetworks struct {
	edgeNetworkId    server.Id
	edgeKey          *EdgeClientKey
	edgeClientId     server.Id
	idleClientId     server.Id
	inactiveClientId server.Id
}

// The networks and clients, each idle or past its window as of now.
func newReapHoldTestNetworks(ctx context.Context, t testing.TB, now time.Time) *reapHoldTestNetworks {
	t.Helper()
	networks := &reapHoldTestNetworks{
		edgeNetworkId: server.NewId(),
		edgeKey:       &EdgeClientKey{Environment: "test", Block: "tlsedge", Host: "lb-a.example", Slot: 3, Index: 0},
	}
	idleAuthTime := now.Add(-TopLevelClientIdleExpiration - 24*time.Hour)

	Testing_CreateNetwork(ctx, networks.edgeNetworkId, "urnetwork-edge-hold-test", server.NewId())
	mint, err := MintEdgeClient(ctx, networks.edgeNetworkId, networks.edgeKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	networks.edgeClientId = mint.ClientId
	reapTestSetAuthTime(ctx, networks.edgeClientId, idleAuthTime)

	networkId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, "ordinary-hold-test", server.NewId())
	networks.idleClientId = server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), networks.idleClientId, "synthetic", "synthetic")
	reapTestSetAuthTime(ctx, networks.idleClientId, idleAuthTime)
	networks.inactiveClientId = server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), networks.inactiveClientId, "synthetic", "synthetic")
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, networks.inactiveClientId))
	})
	reapTestSetDeactivateTime(ctx, networks.inactiveClientId, now.Add(-NetworkClientReapAfterDeactivate-24*time.Hour))
	return networks
}

// Fails t unless the client is there and active, never deactivated.
func requireReapTestClientActive(ctx context.Context, t testing.TB, name string, clientId server.Id) {
	t.Helper()
	if exists, active, deactivateTime := reapTestClientState(ctx, clientId); !exists || !active || deactivateTime != nil {
		t.Fatalf("%s: exists %t, active %t, deactivate_time %v", name, exists, active, deactivateTime)
	}
}

// Fails t unless the client is there and marked inactive.
func requireReapTestClientMarked(ctx context.Context, t testing.TB, name string, clientId server.Id) {
	t.Helper()
	if exists, active, deactivateTime := reapTestClientState(ctx, clientId); !exists || active || deactivateTime == nil {
		t.Fatalf("%s: exists %t, active %t, deactivate_time %v", name, exists, active, deactivateTime)
	}
}

// A taskworker that starts while sidecar.yml is there but broken marks nothing
// (QD-1079): its first read names no urnetwork_edge, though the file's broken
// part comes after the key, so marking would retire the edge's idle slot and
// the mint would refuse its next deploy until the hard reap. The ordinary idle
// client waits too, run after run, while the other passes run: the inactive
// client past its window is reaped.
func TestRemoveDisconnectedNetworkClientsHoldsMarkingOnFailedFirstRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networks := newReapHoldTestNetworks(ctx, t, now)
		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)

		t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf(
			"sidecar:\n  urnetwork_edge: %q\n  evs: {enabled: true, percent: fifty}\n",
			networks.edgeNetworkId,
		)))
		for run := 0; run < 2; run += 1 {
			RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
			requireReapTestClientActive(ctx, t, fmt.Sprintf("run %d: the idle edge client", run), networks.edgeClientId)
			requireReapTestClientActive(ctx, t, fmt.Sprintf("run %d: the idle ordinary client", run), networks.idleClientId)
		}
		if config := server.CurrentSidecarConfig(); !config.FailedFirstRead() {
			t.Fatal("the runs' read is not the failed first read")
		}
		if exists, _, _ := reapTestClientState(ctx, networks.inactiveClientId); exists {
			t.Fatal("the inactive reap did not run beside the held marking")
		}
		mint, err := MintEdgeClient(ctx, networks.edgeNetworkId, networks.edgeKey, nil)
		if err != nil {
			t.Fatalf("the idle edge client is not minted after the held runs: %v", err)
		}
		if mint.ClientId != networks.edgeClientId {
			t.Fatalf("the idle edge client minted as %s, want %s", mint.ClientId, networks.edgeClientId)
		}
	})
}

// The first good read after a failed first read releases the marking
// (QD-1079): the run on it marks the ordinary idle client the held run left,
// and the edge client, whose network the good read names as urnetwork_edge,
// stays active and mints again.
func TestRemoveDisconnectedNetworkClientsFirstGoodReadReleasesMarking(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networks := newReapHoldTestNetworks(ctx, t, now)
		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)

		t.Cleanup(server.Testing_PushSidecarConfig("sidecar: [unterminated\n"))
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		requireReapTestClientActive(ctx, t, "held: the idle ordinary client", networks.idleClientId)
		requireReapTestClientActive(ctx, t, "held: the idle edge client", networks.edgeClientId)

		// the fixed push lands: the next run rereads the file, the failed read
		// as its previous
		t.Cleanup(server.Testing_RereadSidecarConfig(fmt.Sprintf("sidecar:\n  urnetwork_edge: %q\n", networks.edgeNetworkId)))
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		if config := server.CurrentSidecarConfig(); config.FailedFirstRead() {
			t.Fatal("the run's read is still the failed first read")
		}
		requireReapTestClientMarked(ctx, t, "released: the idle ordinary client", networks.idleClientId)
		requireReapTestClientActive(ctx, t, "released: the idle edge client", networks.edgeClientId)
		if _, err := MintEdgeClient(ctx, networks.edgeNetworkId, networks.edgeKey, nil); err != nil {
			t.Fatalf("the idle edge client is not minted after the release: %v", err)
		}
	})
}

// An absent sidecar.yml is no failed read (QD-1079), and the marking runs as
// before: the file names no urnetwork_edge, so the environment has no edge
// network to protect, and the edge network's idle client is marked like the
// ordinary one, its mint then refused.
func TestRemoveDisconnectedNetworkClientsMarksUnderAbsentSidecarYml(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networks := newReapHoldTestNetworks(ctx, t, now)
		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)

		// the test env's config home holds no sidecar.yml, and the run's read is
		// the process's first
		if _, err := server.Config.SimpleResource("sidecar.yml"); !errors.Is(err, server.ErrResourceNotFound) {
			t.Fatalf("the test env's sidecar.yml is not absent: %v", err)
		}
		server.Testing_ForgetSidecarConfig()
		t.Cleanup(server.Testing_ForgetSidecarConfig)

		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		config := server.CurrentSidecarConfig()
		if config.FailedFirstRead() {
			t.Fatal("the absent file's read is a failed first read")
		}
		if _, ok := config.UrnetworkEdge(); ok {
			t.Fatal("the absent file's read names an urnetwork_edge")
		}
		requireReapTestClientMarked(ctx, t, "the idle ordinary client", networks.idleClientId)
		requireReapTestClientMarked(ctx, t, "the edge network's idle client", networks.edgeClientId)
		if _, err := MintEdgeClient(ctx, networks.edgeNetworkId, networks.edgeKey, nil); !errors.Is(err, ErrEdgeClientRetired) {
			t.Fatalf("a marked edge client was minted for: %v", err)
		}
		if exists, _, _ := reapTestClientState(ctx, networks.inactiveClientId); exists {
			t.Fatal("the inactive client outlived its window")
		}
	})
}

// A failed read after a good one keeps the good read, as before QD-1079, so
// the marking runs and still leaves out the edge network that read names: the
// ordinary idle client is marked, and the edge client stays active and mints
// again.
func TestRemoveDisconnectedNetworkClientsFailedRereadKeepsTheGoodReadsEdge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networks := newReapHoldTestNetworks(ctx, t, now)
		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)

		t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  urnetwork_edge: %q\n", networks.edgeNetworkId)))
		goodRead := server.CurrentSidecarConfig()
		// a broken push lands under the running process: the run rereads it
		t.Cleanup(server.Testing_RereadSidecarConfig("sidecar: [unterminated\n"))
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		if config := server.CurrentSidecarConfig(); config != goodRead || config.FailedFirstRead() {
			t.Fatal("the failed reread did not keep the good read")
		}
		requireReapTestClientMarked(ctx, t, "the idle ordinary client", networks.idleClientId)
		requireReapTestClientActive(ctx, t, "the idle edge client", networks.edgeClientId)
		if _, err := MintEdgeClient(ctx, networks.edgeNetworkId, networks.edgeKey, nil); err != nil {
			t.Fatalf("the idle edge client is not minted after the run: %v", err)
		}
	})
}

// A pass whose batch bound is not positive is skipped rather than looping on
// LIMIT 0: under zeroed settings an idle top-level client stays active and an
// inactive client past the reap window stays, and under the defaults the one
// is marked and the other hard deleted.
func TestRemoveDisconnectedNetworkClientsSkipsPassesWithNoBatch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "reap-batch-test", server.NewId())
		idleClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), idleClientId, "synthetic", "synthetic")
		reapTestSetAuthTime(ctx, idleClientId, now.Add(-TopLevelClientIdleExpiration-24*time.Hour))
		inactiveClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), inactiveClientId, "synthetic", "synthetic")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, inactiveClientId))
		})
		reapTestSetDeactivateTime(ctx, inactiveClientId, now.Add(-NetworkClientReapAfterDeactivate-24*time.Hour))

		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)
		RemoveDisconnectedNetworkClientsWithSettings(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime, &RemoveDisconnectedNetworkClientsSettings{})
		if exists, active, _ := reapTestClientState(ctx, idleClientId); !exists || !active {
			t.Fatalf("zeroed settings marked the idle client: exists %t, active %t", exists, active)
		}
		if exists, _, _ := reapTestClientState(ctx, inactiveClientId); !exists {
			t.Fatal("zeroed settings reaped the inactive client")
		}

		RemoveDisconnectedNetworkClientsWithSettings(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime, DefaultRemoveDisconnectedNetworkClientsSettings())
		if exists, active, _ := reapTestClientState(ctx, idleClientId); !exists || active {
			t.Fatalf("the defaults left the idle client: exists %t, active %t", exists, active)
		}
		if exists, _, _ := reapTestClientState(ctx, inactiveClientId); exists {
			t.Fatal("the defaults left the inactive client past its window")
		}
	})
}

// `ConnectNetworkClient` refreshes `network_client.auth_time` at most once per
// `clientAuthTimeRefreshMinInterval`: auth_time keys the reap partial indexes,
// so every refresh is a non-HOT update that maintains all of the table's
// indexes, and its consumers are 30d/90d retention thresholds that do not
// need sub-hour freshness.
func TestConnectNetworkClientAuthTimeThrottle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")

		authTime := func() time.Time {
			var authTime time.Time
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(
					ctx,
					`SELECT auth_time FROM network_client WHERE client_id = $1`,
					clientId,
				)
				server.WithPgResult(result, err, func() {
					connect.AssertEqual(t, result.Next(), true)
					server.Raise(result.Scan(&authTime))
				})
			})
			return authTime
		}
		setAuthTime := func(authTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_client SET auth_time = $2 WHERE client_id = $1`,
					clientId,
					authTime,
				))
			})
		}

		initialAuthTime := authTime()

		// a fresh auth_time is not refreshed on connect, and the throttled
		// connect still succeeds
		_, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.1:20000", server.NewId())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, authTime().Equal(initialAuthTime), true)

		// a stale auth_time (older than `clientAuthTimeRefreshMinInterval`) is
		// refreshed to ~now on connect. Moving auth_time backward is something
		// only a test does, so the process forgets what the first connect saw.
		staleAuthTime := server.NowUtc().Add(-2 * clientAuthTimeRefreshMinInterval)
		setAuthTime(staleAuthTime)
		Testing_ResetClientAuthTimeGate()
		_, _, _, _, err = ConnectNetworkClient(ctx, clientId, "192.0.2.1:20001", server.NewId())
		connect.AssertEqual(t, err, nil)
		refreshedAuthTime := authTime()
		connect.AssertEqual(t, staleAuthTime.Before(refreshedAuthTime), true)
		age := server.NowUtc().Sub(refreshedAuthTime)
		connect.AssertEqual(t, 0 <= age && age < time.Minute, true)
	})
}

// the child reap's stale-auth_time band must not accumulate long-connected
// children: `RemoveDisconnectedNetworkClients` bumps a connected child's
// auth_time to now (removing it from the band for another
// `NetworkClientReapAfterDeactivate`) instead of LEFT-JOIN probing it on
// every run, while stale children without a connection are still reaped and
// fresh children are untouched.
func TestRemoveDisconnectedChildReapBumpsConnected(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()

		newClient := func(sourceClientId *server.Id) server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")
			if sourceClientId != nil {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`,
						clientId,
						sourceClientId,
					))
				})
			}
			return clientId
		}
		setAuthTime := func(clientId server.Id, authTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_client SET auth_time = $2 WHERE client_id = $1`,
					clientId,
					authTime,
				))
			})
		}
		clientAuthTime := func(clientId server.Id) (exists bool, authTime time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(
					ctx,
					`SELECT auth_time FROM network_client WHERE client_id = $1`,
					clientId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						exists = true
						server.Raise(result.Scan(&authTime))
					}
				})
			})
			return
		}

		parentClientId := newClient(nil)

		now := server.NowUtc()
		staleAuthTime := now.Add(-NetworkClientReapAfterDeactivate - 24*time.Hour)

		// stale child with a live connection: bumped out of the band, not reaped
		connectedChildId := newClient(&parentClientId)
		_, _, _, _, err := ConnectNetworkClient(ctx, connectedChildId, "192.0.2.2:20000", server.NewId())
		connect.AssertEqual(t, err, nil)
		setAuthTime(connectedChildId, staleAuthTime)

		// stale child without a connection: reaped
		staleChildId := newClient(&parentClientId)
		setAuthTime(staleChildId, staleAuthTime)

		// fresh child without a connection: untouched
		freshChildId := newClient(&parentClientId)
		_, freshAuthTimeBefore := clientAuthTime(freshChildId)

		minConnectionTime := now.Add(-8 * time.Hour)
		minClientTime := now.Add(-NetworkClientReapAfterDeactivate)
		minTopLevelAuthTime := now.Add(-TopLevelClientIdleExpiration)
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)

		// the connected child survives with auth_time bumped to ~now
		exists, bumpedAuthTime := clientAuthTime(connectedChildId)
		connect.AssertEqual(t, exists, true)
		connect.AssertEqual(t, minClientTime.Before(bumpedAuthTime), true)
		age := server.NowUtc().Sub(bumpedAuthTime)
		connect.AssertEqual(t, 0 <= age && age < time.Minute, true)

		// the stale disconnected child is reaped
		exists, _ = clientAuthTime(staleChildId)
		connect.AssertEqual(t, exists, false)

		// the fresh child is untouched
		exists, freshAuthTimeAfter := clientAuthTime(freshChildId)
		connect.AssertEqual(t, exists, true)
		connect.AssertEqual(t, freshAuthTimeAfter.Equal(freshAuthTimeBefore), true)

		// a second run is stable: the bumped child is out of the band and stays
		RemoveDisconnectedNetworkClients(ctx, minConnectionTime, minClientTime, minTopLevelAuthTime)
		exists, _ = clientAuthTime(connectedChildId)
		connect.AssertEqual(t, exists, true)
	})
}

// The device list holds only top-level devices: a child client (one with a
// source client) and a hosted proxy device (a client with a
// proxy_device_config row) are left out, and the proxy device is what the
// proxies list returns instead. Nothing here depends on provide mode.
func TestNetworkClientsListTopLevelDevicesOnly(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()

		Testing_CreateNetwork(ctx, networkId, "test", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    userId,
		})

		// a plain device
		deviceResult, err := AuthNetworkClient(
			&AuthNetworkClientArgs{
				Description: "phone",
				DeviceSpec:  "test spec",
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deviceResult.Error, nil)
		deviceClientId := *deviceResult.ClientId

		// a child of that device
		childResult, err := AuthNetworkClient(
			&AuthNetworkClientArgs{
				SourceClientId: &deviceClientId,
				Description:    "child",
				DeviceSpec:     "test spec",
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, childResult.Error, nil)

		// a hosted proxy device: a client that carries a proxy device config
		proxyResult, err := AuthNetworkClient(
			&AuthNetworkClientArgs{
				Description: "resident proxy",
				DeviceSpec:  "resident proxy",
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, proxyResult.Error, nil)
		proxyClientId := *proxyResult.ClientId
		proxyDeviceConfig := &ProxyDeviceConfig{}
		proxyDeviceConfig.ClientId = proxyClientId
		err = CreateProxyDeviceConfig(ctx, proxyDeviceConfig)
		connect.AssertEqual(t, err, nil)

		clientsResult, err := GetNetworkClients(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 1, len(clientsResult.Clients))
		connect.AssertEqual(t, deviceClientId, clientsResult.Clients[0].ClientId)
		connect.AssertEqual(t, true, clientsResult.Clients[0].ProxyClient == nil)

		proxiesResult, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 1, len(proxiesResult.Clients))
		connect.AssertEqual(t, proxyClientId, proxiesResult.Clients[0].ClientId)
	})
}

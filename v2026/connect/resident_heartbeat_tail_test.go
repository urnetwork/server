package connect

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// This control holds a real PostgreSQL relation lock while the production
// resident heartbeat owns a real Redis lease and attached route.
func TestResidentMetadataTailCannotStarveOwnerHeartbeat(t *testing.T) {
	runPrivateHeartbeat(t, testResidentMetadataTailCannotStarveOwnerHeartbeat)
}

func testResidentMetadataTailCannotStarveOwnerHeartbeat(t testing.TB, ctx context.Context, pg *pgx.Conn) {
	lock, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	if _, err := lock.Exec(ctx, "LOCK TABLE network_client IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	settings := DefaultExchangeSettingsWithBufferSize(4)
	settings.ExchangeResidentTtl = 2 * time.Second
	settings.EnableNetworkPeers = true
	residentCtx, residentCancel := context.WithCancel(ctx)
	defer residentCancel()
	resident := newResidentCallbackLifecycleFixture(t, residentCtx, settings)
	resident.residentId, resident.instanceId = server.NewId(), server.NewId()
	networkId := server.NewId()
	resident.peerNetworkId = &networkId
	resident.peerCategory = model.NetworkPeerCategoryClient
	send, receive, detach, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		detach()
		residentCancel()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer joinCancel()
		if err := resident.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		returnQueuedPooledMessages(send)
		returnQueuedPooledMessages(receive)
	}()
	nominee := &model.NetworkClientResident{ClientId: resident.clientId, InstanceId: resident.instanceId, ResidentId: resident.residentId, ResidentHost: "127.0.0.1", ResidentService: "connect", ResidentBlock: "private-heartbeat"}
	if !model.NominateResident(ctx, nil, nominee, settings.ExchangeResidentTtl) {
		t.Fatal("private resident nomination failed")
	}
	var completed atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for resident.exchange.refreshResidentRegistration(resident) {
			completed.Add(1)
			select {
			case <-residentCtx.Done():
				return
			case <-time.After(settings.ExchangeResidentTtl / 4):
			}
		}
	}()
	joined := false
	defer func() {
		residentCancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("resident heartbeat did not join before releasing the relation lock")
			}
		}
	}()
	// This connection owns the lock and can inspect the blocked peer query. A
	// transaction keeps the first pg_stat_activity it reads until it clears it.
	observed := false
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if _, err := lock.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			t.Fatal(err)
		}
		var blocked int
		if err := lock.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock' AND position('network_client.network_id' in query) > 0`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked > 0 {
			observed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !observed {
		t.Fatal("production peer profile query never reached the held relation lock")
	}
	// Routing reads remain passive throughout. Wait beyond the original lease
	// while leaving the metadata lock, resident lifetime, and route untouched.
	time.Sleep(2300 * time.Millisecond)
	current := model.GetResidentForClient(ctx, resident.clientId, 0)
	ownerAlive := !resident.IsDone() && resident.TransportCount() == 1
	leaseAlive := current != nil && current.ResidentId == resident.residentId
	iterations := completed.Load()
	t.Logf("held_real_pg_relation_lock=true scaled_ttl_ms=2000 poll_ms=500 optional_profile_query_observed_blocked=true owner_context_and_route_alive=%t lease_alive_after_original_expiry=%t completed_heartbeat_tails=%d routing_ttl=0", ownerAlive, leaseAlive, iterations)
	residentCancel()
	select {
	case <-done:
		joined = true
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat query did not join while metadata relation remained locked")
	}
	t.Log("heartbeat_joined_before_relation_unlock=true")
	if !ownerAlive || !leaseAlive || iterations < 2 {
		t.Fatal("optional peer metadata blocked the live resident's lease heartbeat")
	}
}

// A completed or expired metadata child must never become the resident's
// transport/SDK lifetime. A fresh metadata child must still restore peer state.
func TestResidentMetadataDeadlinePreservesHealthyPeerAndNativeACK(t *testing.T) {
	runPrivateHeartbeat(t, testResidentMetadataDeadlinePreservesHealthyPeerAndNativeACK)
}

func testResidentMetadataDeadlinePreservesHealthyPeerAndNativeACK(t testing.TB, ctx context.Context, pg *pgx.Conn) {
	settings := DefaultExchangeSettingsWithBufferSize(4)
	settings.ExchangeResidentTtl = 2 * time.Second
	settings.EnableNetworkPeers = true
	resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
	resident.residentId, resident.instanceId = server.NewId(), server.NewId()
	networkId := server.NewId()
	resident.peerNetworkId = &networkId
	resident.peerCategory = model.NetworkPeerCategoryClient
	if _, err := pg.Exec(ctx, `INSERT INTO network_client (client_id, network_id, principal, active, auth_time) VALUES ($1, $2, 'private-heartbeat', true, now())`, resident.clientId, networkId); err != nil {
		t.Fatal(err)
	}
	send, receive, detach, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}
	peerSettings := clientconnect.DefaultClientSettingsWithBufferSize(4)
	peerSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	peerSettings.ControlPingTimeout = 0
	peerSettings.Log = clientconnect.NewNoopLogger()
	peer := clientconnect.NewClient(ctx, clientconnect.Id(resident.clientId), clientconnect.NewNoContractClientOob(), peerSettings)
	peer.ContractManager().AddNoContractPeer(clientconnect.ControlId)
	resident.client.ContractManager().AddNoContractPeer(clientconnect.Id(resident.clientId))
	peerSendRoute, stopPeerSend := receive.peerSendRouteForTest()
	peerReceiveRoute, peerReceiveQueue := send.peerReceiveRouteForTest()
	peer.RouteManager().UpdateTransport(clientconnect.NewSendGatewayTransport(), []clientconnect.Route{peerSendRoute})
	peer.RouteManager().UpdateTransportWithProperties(clientconnect.NewReceiveGatewayTransport(), []clientconnect.Route{peerReceiveRoute}, clientconnect.TransferCarrierProperties{RouteQueue: peerReceiveQueue})
	defer func() {
		detach()
		resident.Cancel()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer joinCancel()
		if err := peer.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		if err := resident.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		stopPeerSend()
		returnQueuedPooledMessages(send)
		returnQueuedPooledMessages(receive)
	}()
	nominee := &model.NetworkClientResident{ClientId: resident.clientId, InstanceId: resident.instanceId, ResidentId: resident.residentId, ResidentHost: "127.0.0.1", ResidentService: "connect", ResidentBlock: "private-heartbeat"}
	if !model.NominateResident(ctx, nil, nominee, settings.ExchangeResidentTtl) {
		t.Fatal("private resident nomination failed")
	}
	for attempt := range 2 {
		if !resident.exchange.refreshResidentRegistration(resident) {
			t.Fatal("healthy metadata did not retain ownership")
		}
		member := model.GetNetworkPeerMember(ctx, networkId, resident.clientId)
		if member == nil || member.DisconnectTime != nil || member.Principal != "private-heartbeat" || model.GetNetworkConnectedCount(ctx, networkId) != 1 {
			t.Fatalf("healthy metadata registration missing: %+v", member)
		}
		// This exceeds the metadata child's entire budget while its resident
		// and route remain admitted. Removing the first registration makes
		// the next refresh exercise profile load and re-add with a new child.
		time.Sleep(650 * time.Millisecond)
		if attempt == 0 {
			model.RemoveNetworkPeer(ctx, networkId, resident.clientId, resident.residentId)
		}
	}
	if resident.IsDone() || resident.TransportCount() != 1 {
		t.Fatal("metadata child cancellation retired the resident transport")
	}
	delivered := make(chan struct{}, 1)
	peer.AddReceiveCallback(func(_ clientconnect.TransferPath, frames []*protocol.Frame, _ clientconnect.Peer) {
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_TestSimpleMessage {
				delivered <- struct{}{}
			}
		}
	})
	ack := make(chan error, 1)
	frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "healthy metadata handoff"})
	witness := retainResidentPoolWitness(frame.MessageBytes)
	if !resident.client.SendWithTimeout(frame, clientconnect.Id(resident.clientId), func(err error) { ack <- err }, time.Second) {
		clientconnect.MessagePoolReturn(frame.MessageBytes)
		t.Fatal("resident transport refused traffic after metadata child completed")
	}
	select {
	case err := <-ack:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("native transfer did not ACK after metadata child completed")
	}
	select {
	case <-delivered:
	case <-ctx.Done():
		t.Fatal("native transfer was not delivered")
	}
	requireResidentPoolOwnerReturned(t, witness, "healthy metadata child handoff")
	t.Log("healthy_profile_readd=true native_delivery_and_ACK_after_metadata_budget=true resident_transport_retained=true payload_owner_returned=true")
}

// Runs a test with a real Redis and a migrated PostgreSQL, and with a connection
// of its own that the application pool cannot take. PRIVATE_HEARTBEAT_REDIS and
// PRIVATE_HEARTBEAT_POSTGRES name disposable ones. Without them, the test runs in
// the package's test environment if that is on a throwaway pair of services, as
// the suite's is, and skips otherwise.
func runPrivateHeartbeat(t *testing.T, run func(t testing.TB, ctx context.Context, pg *pgx.Conn)) {
	runConnected := func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// This also opens the application pool before a test takes its lock, so
		// that the test measures the metadata query's wait and not a constructor.
		var pgConfig *pgx.ConnConfig
		server.Db(ctx, func(conn server.PgConn) { pgConfig = conn.Conn().Config().Copy() })
		pg, err := pgx.ConnectConfig(ctx, pgConfig)
		if err != nil {
			t.Fatal(err)
		}
		defer pg.Close(context.Background())
		run(t, ctx, pg)
	}
	named := os.Getenv("PRIVATE_HEARTBEAT_REDIS") != "" || os.Getenv("PRIVATE_HEARTBEAT_POSTGRES") != ""
	if !named && os.Getenv("WARP_TEST_ENV_THROWAWAY_SERVICES") != "" {
		server.DefaultTestEnv().Run(t, runConnected)
		return
	}
	usePrivateHeartbeatServices(t)
	runConnected(t)
}

func usePrivateHeartbeatServices(t *testing.T) {
	t.Helper()
	redisAddress, pgAddress := os.Getenv("PRIVATE_HEARTBEAT_REDIS"), os.Getenv("PRIVATE_HEARTBEAT_POSTGRES")
	if redisAddress == "" || pgAddress == "" {
		t.Skip("requires the privately owned heartbeat fixture runner")
	}
	for _, address := range []string{redisAddress, pgAddress} {
		host, portText, err := net.SplitHostPort(address)
		if err != nil || host != "127.0.0.1" || os.Getenv("WARP_ENV") != "local" {
			t.Fatal("heartbeat fixture must use exact local loopback resources")
		}
		// a production data tunnel forwards 5432, 6432 and 6379-6427 to loopback
		if port, err := strconv.ParseUint(portText, 10, 16); err != nil || server.Testing_LoopbackTunnelPort(uint16(port)) {
			t.Fatalf("heartbeat fixture %s is on a production data tunnel port; use a disposable resource on another port", address)
		}
	}
	server.RedisReset()
	server.PgReset()
	popRedis := server.Vault.PushSimpleResource("redis.yml", []byte(fmt.Sprintf("authority: %q\npassword: \"\"\ndb: 0\ncluster: false\n", redisAddress)))
	popRedisConfig := server.Config.PushSimpleResource("redis.yml", []byte("min_connections: 0\nmax_connections: 4\nmax_retries: -1\n"))
	pgResource := []byte(fmt.Sprintf("authority: %q\nuser: postgres\npassword: urnetwork-local-test\ndb: postgres\n", pgAddress))
	popPg := server.Vault.PushSimpleResource("pg.yml", pgResource)
	popMaintenancePg := server.Vault.PushSimpleResource(server.MaintenancePgVaultResourceName, pgResource)
	popPgConfig := server.Config.PushSimpleResource("db.yml", []byte("min_connections: 0\nmax_connections: 4\n"))
	t.Cleanup(func() {
		server.PgReset()
		server.RedisReset()
		popPgConfig()
		popMaintenancePg()
		popPg()
		popRedisConfig()
		popRedis()
	})
	migrateCtx, migrateCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer migrateCancel()
	server.ApplyDbMigrations(migrateCtx)
}

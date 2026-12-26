package connect

// Clients that are not providers leave no address data on the server (owner,
// 2026-12-10), through the announcement a transport runs: the connection of a
// client that does not provide keeps no address hash, port, latency or
// location, records no reliability stats, measurements or verify lease, and
// writes no location summary; a connection whose client starts providing is
// recorded, located and found without reconnecting, and cleared when it stops;
// a closed connection keeps no row; the price tier reads each device's latest
// eligibility, never a country; /my-ip-info is connected only for a
// provider's address; and the device list, the reaps and the extender relay
// work for a client that does not provide. Needs the test database.

import (
	"bytes"
	"context"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The tiers these tests price at: standard for the United States, regional for
// every other country.
func addressAnnounceTestTiers(t testing.TB) {
	t.Cleanup(model.Testing_SetProPriceTiers(
		model.Testing_ProPriceTier(model.PriceTierStandard, 5, 40, "US"),
		model.Testing_ProPriceTier("regional", 0.5, 4),
	))
}

// Places each address, and every other one is unknown geography.
func addressAnnounceTestPlaces(t *testing.T, places map[string]server.IpInfo) {
	server.UseIpDbFileForTest(t, "../local/testdata/config/local/mmdb/geolite2.mmdb")
	for ip, ipInfo := range places {
		server.UseIpOverrideForTest(t, netip.MustParseAddr(ip), ipInfo)
	}
}

var (
	addressTestIndia  = server.IpInfo{Country: "India", CountryCode: "in", Latitude: 19, Longitude: 73}
	addressTestBrazil = server.IpInfo{Country: "Brazil", CountryCode: "br", Latitude: -23, Longitude: -46}
	addressTestUs     = server.IpInfo{Country: "United States", CountryCode: "us", Latitude: 40, Longitude: -74}
	addressTestJapan  = server.IpInfo{City: "Tokyo", Region: "Tokyo", Regions: []string{"Tokyo"}, Country: "Japan", CountryCode: "jp", Latitude: 35.7, Longitude: 139.7}
)

// One device's announcement from an address, with a fast sync, fast passive
// samples and verification on. Its rounds, stats and registration are
// observed through the settings hooks.
type addressAnnounceFixture struct {
	ctx             context.Context
	networkId       server.Id
	clientId        server.Id
	ip              netip.Addr
	clientAddress   string
	settings        *ConnectionAnnounceSettings
	verifySettings  *model.VerifySettings
	transportCtx    context.Context
	transportCancel context.CancelFunc
	registered      chan server.Id
	syncRounds      atomic.Int64
	statsLock       sync.Mutex
	stats           []model.ClientReliabilityStats
	announce        *ConnectionAnnounce
}

func newAddressAnnounceFixture(ctx context.Context, networkId server.Id, ip string) *addressAnnounceFixture {
	clientId := server.NewId()
	model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
	verifySettings := model.DefaultVerifySettings()
	verifySettings.EgressHashKey = []byte("address-announce-egress-test")
	verifySettings.EgressRefreshInterval = 200 * time.Millisecond
	transportCtx, transportCancel := context.WithCancel(ctx)
	fixture := &addressAnnounceFixture{
		ctx:             ctx,
		networkId:       networkId,
		clientId:        clientId,
		ip:              netip.MustParseAddr(ip),
		clientAddress:   netip.AddrPortFrom(netip.MustParseAddr(ip), 40000).String(),
		settings:        DefaultConnectionAnnounceSettings(),
		verifySettings:  verifySettings,
		transportCtx:    transportCtx,
		transportCancel: transportCancel,
		registered:      make(chan server.Id, 1),
	}
	fixture.settings.SyncConnectionTimeout = 100 * time.Millisecond
	fixture.settings.SyncRetryMaxTimeout = 200 * time.Millisecond
	fixture.settings.LocationRetryTimeout = 50 * time.Millisecond
	fixture.settings.PassiveSpeedWindowDuration = 20 * time.Millisecond
	fixture.settings.PassiveSpeedMinByteCount = 1
	fixture.settings.verifySettingsForTest = func() (*model.VerifySettings, bool) {
		return fixture.verifySettings, true
	}
	fixture.settings.connectionRegisteredForTest = func(announce *ConnectionAnnounce) {
		fixture.registered <- *announce.ConnectionId()
	}
	fixture.settings.reliabilityStatsRecordedForTest = func(clientId server.Id, stats model.ClientReliabilityStats) {
		fixture.statsLock.Lock()
		defer fixture.statsLock.Unlock()
		fixture.stats = append(fixture.stats, stats)
	}
	fixture.settings.announceTimerFiredForTest = func(kind string) {
		if kind == announceTimerSync {
			fixture.syncRounds.Add(1)
		}
	}
	return fixture
}

// Announces the device at once.
func (self *addressAnnounceFixture) start() {
	self.announce = NewConnectionAnnounce(
		self.transportCtx, self.transportCancel, self.networkId, self.clientId, self.clientAddress,
		model.CreateNetworkClientHandler(self.ctx), 0, V0TestConfig(), self.settings,
	)
}

func (self *addressAnnounceFixture) awaitRegistered(t testing.TB, testCtx context.Context) server.Id {
	t.Helper()
	select {
	case connectionId := <-self.registered:
		return connectionId
	case <-self.announce.done:
		t.Fatal("the announcement ended before registering its connection")
	case <-testCtx.Done():
		t.Fatal("timed out waiting for the connection to register")
	}
	return server.Id{}
}

// Waits for n more sync rounds to have completed: a round starts at its
// timer's fire, and the fire after it means it completed.
func (self *addressAnnounceFixture) awaitSyncRounds(t testing.TB, testCtx context.Context, n int64) {
	t.Helper()
	target := self.syncRounds.Load() + n + 1
	for self.syncRounds.Load() < target {
		select {
		case <-testCtx.Done():
			t.Fatalf("timed out waiting for %d sync rounds", n)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (self *addressAnnounceFixture) statsRecorded() int {
	self.statsLock.Lock()
	defer self.statsLock.Unlock()
	return len(self.stats)
}

// Polls until done is true.
func awaitAddressAnnounceCondition(t testing.TB, testCtx context.Context, what string, done func() bool) {
	t.Helper()
	for !done() {
		select {
		case <-testCtx.Done():
			t.Fatalf("timed out waiting until %s", what)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// The address facts of a connection's row, read without naming a column this
// change adds.
type addressConnectionRowForTest struct {
	exists                bool
	addressHash           []byte
	port                  int
	expectedLatencyMillis int
	ipVersion             int
	extenderId            *server.Id
}

func readAddressConnectionRowForTest(ctx context.Context, connectionId server.Id) (row addressConnectionRowForTest) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT client_address_hash, client_address_port, expected_latency_ms, ip_version, extender_id
				FROM network_client_connection
				WHERE connection_id = $1
			`,
			connectionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row.exists = true
				server.Raise(result.Scan(&row.addressHash, &row.port, &row.expectedLatencyMillis, &row.ipVersion, &row.extenderId))
			}
		})
	})
	return
}

func addressCountForTest(ctx context.Context, sql string, args ...any) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

func TestAnnounceOfAClientThatDoesNotProvideLeavesNoAddressData(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{"198.51.100.91": addressTestIndia})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		addressAnnounceTestTiers(t)
		fixture := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.91")
		fixture.start()
		defer fixture.announce.CloseAndWait()
		connectionId := fixture.awaitRegistered(t, testCtx)
		// every client provides for its return traffic once connected, which
		// a round counts as a provide change
		model.SetProvide(ctx, fixture.clientId, map[model.ProvideMode][]byte{model.ProvideModeStream: make([]byte, 32)})

		// traffic for the passive speed windows
		for range 20 {
			fixture.announce.SendMessage(64 * 1024)
			fixture.announce.ReceiveMessage(64 * 1024)
			time.Sleep(5 * time.Millisecond)
		}
		fixture.awaitSyncRounds(t, testCtx, 3)

		row := readAddressConnectionRowForTest(ctx, connectionId)
		if !row.exists {
			t.Fatal("the live connection has no row")
		}
		if row.addressHash != nil {
			t.Fatal("the connection of a client that does not provide keeps its address hash")
		}
		if row.port != 0 || row.expectedLatencyMillis != 0 || row.ipVersion != 0 {
			t.Fatalf("the connection keeps port %d, expected latency %d ms and ip version %d", row.port, row.expectedLatencyMillis, row.ipVersion)
		}
		for _, table := range []string{"network_client_location", "network_client_latency", "network_client_speed"} {
			if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM `+table+` WHERE connection_id = $1`, connectionId); count != 0 {
				t.Fatalf("the connection has %d rows of %s", count, table)
			}
		}
		if count := fixture.statsRecorded(); count != 0 {
			t.Fatalf("the connection recorded %d rounds of reliability stats", count)
		}
		if resolved := model.ResolveVerifyEgress(ctx, fixture.ip, fixture.verifySettings); resolved != nil {
			t.Fatalf("the address is a verify egress candidate of %s", *resolved)
		}
		now := server.NowUtc()
		model.UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location_reliability WHERE client_id = $1`, fixture.clientId); count != 0 {
			t.Fatal("the client has a location summary row")
		}

		// the device keeps the tier its connection qualified for, never the
		// country
		var priceTier *string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT price_tier FROM network_client WHERE client_id = $1`, fixture.clientId).Scan(&priceTier))
		})
		if priceTier == nil || *priceTier != "regional" {
			t.Fatalf("the device keeps price tier %v, want regional", priceTier)
		}

		// and a closed connection keeps no row
		fixture.announce.CloseAndWait()
		if readAddressConnectionRowForTest(ctx, connectionId).exists {
			t.Fatal("the closed connection kept its row")
		}
	})
}

func TestAnnouncedConnectionThatStartsProvidingIsRecordedAndFound(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{"198.51.100.92": addressTestJapan})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 90*time.Second)
		defer testCancel()
		fixture := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.92")
		fixture.start()
		defer fixture.announce.CloseAndWait()
		connectionId := fixture.awaitRegistered(t, testCtx)
		fixture.awaitSyncRounds(t, testCtx, 2)
		if row := readAddressConnectionRowForTest(ctx, connectionId); row.addressHash != nil {
			t.Fatal("the connection keeps its address hash before its client provides")
		}
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId); count != 0 {
			t.Fatal("the connection is located before its client provides")
		}

		// the client starts providing on its live connection
		model.SetProvide(ctx, fixture.clientId, map[model.ProvideMode][]byte{
			model.ProvideModePublic:  bytes.Repeat([]byte{1}, 32),
			model.ProvideModeNetwork: bytes.Repeat([]byte{2}, 32),
			model.ProvideModeStream:  bytes.Repeat([]byte{3}, 32),
		})
		wantHash, _ := server.ClientIpHash("198.51.100.92")
		awaitAddressAnnounceCondition(t, testCtx, "the connection is recorded and located", func() bool {
			row := readAddressConnectionRowForTest(ctx, connectionId)
			located := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId)
			return bytes.Equal(row.addressHash, wantHash[:]) && row.ipVersion == 4 && located == 1
		})
		awaitAddressAnnounceCondition(t, testCtx, "the address is a verify egress candidate", func() bool {
			resolved := model.ResolveVerifyEgress(ctx, fixture.ip, fixture.verifySettings)
			return resolved != nil && *resolved == fixture.clientId
		})

		// and is found without reconnecting
		var locationId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT city_location_id FROM network_client_location WHERE connection_id = $1`, connectionId).Scan(&locationId))
		})
		now := server.NowUtc()
		model.UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		if err := model.UpdateClientScores(ctx, time.Hour, 1); err != nil {
			t.Fatal(err)
		}
		if err := model.UpdateClientLocations(ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		searchSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "address-find", false, false))
		searchSession.ClientAddress = "192.0.2.1:0"
		found := false
		for _, rankMode := range []model.RankMode{model.RankModeQuality, model.RankModeSpeed} {
			result, err := model.FindProviders2(&model.FindProviders2Args{
				Specs:      []*model.ProviderSpec{{LocationId: &locationId}},
				Count:      10,
				ForceCount: true,
				RankMode:   rankMode,
			}, searchSession)
			if err != nil {
				t.Fatal(err)
			}
			for _, provider := range result.Providers {
				found = found || provider.ClientId == fixture.clientId
			}
		}
		if !found {
			t.Fatal("the new provider is not found at its location")
		}
		if fixture.announce.ctx.Err() != nil {
			t.Fatal("the connection ended")
		}
	})
}

func TestAnnouncedConnectionThatStopsProvidingIsCleared(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{"198.51.100.93": addressTestJapan})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		fixture := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.93")
		model.SetProvide(ctx, fixture.clientId, map[model.ProvideMode][]byte{
			model.ProvideModePublic: bytes.Repeat([]byte{1}, 32),
			model.ProvideModeStream: bytes.Repeat([]byte{3}, 32),
		})
		fixture.start()
		defer fixture.announce.CloseAndWait()
		connectionId := fixture.awaitRegistered(t, testCtx)
		wantHash, _ := server.ClientIpHash("198.51.100.93")
		awaitAddressAnnounceCondition(t, testCtx, "the provider's connection is recorded and located", func() bool {
			row := readAddressConnectionRowForTest(ctx, connectionId)
			located := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId)
			resolved := model.ResolveVerifyEgress(ctx, fixture.ip, fixture.verifySettings)
			return bytes.Equal(row.addressHash, wantHash[:]) && located == 1 && resolved != nil && *resolved == fixture.clientId
		})

		// the client stops providing
		model.SetProvide(ctx, fixture.clientId, map[model.ProvideMode][]byte{
			model.ProvideModeStream: bytes.Repeat([]byte{3}, 32),
		})
		awaitAddressAnnounceCondition(t, testCtx, "the connection's address facts, location and lease are cleared", func() bool {
			row := readAddressConnectionRowForTest(ctx, connectionId)
			located := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, connectionId)
			resolved := model.ResolveVerifyEgress(ctx, fixture.ip, fixture.verifySettings)
			return row.exists && row.addressHash == nil && row.ipVersion == 0 && row.expectedLatencyMillis == 0 && located == 0 && resolved == nil
		})
		if fixture.announce.ctx.Err() != nil {
			t.Fatal("the connection ended")
		}
	})
}

// The price tier reads the eligibility each device's latest connection had,
// kept on the device and never as a country: a network whose devices all
// connected from regional countries gets the regional price, one device in a
// standard country blocks it, and the eligibility outlives the connections.
func TestPriceTierReadsTheEligibilityOfTheNetworksDevices(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{
		"198.51.100.94":  addressTestIndia,
		"198.51.100.95":  addressTestBrazil,
		"198.51.100.96":  addressTestIndia,
		"198.51.100.120": addressTestUs,
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		addressAnnounceTestTiers(t)
		networkId := server.NewId()
		announced := func(ip string) (*addressAnnounceFixture, server.Id) {
			fixture := newAddressAnnounceFixture(ctx, networkId, ip)
			fixture.start()
			return fixture, fixture.awaitRegistered(t, testCtx)
		}
		purchaseSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, server.NewId(), "address-price", false, false))
		purchaseSession.ClientAddress = "198.51.100.96:443"
		connectionSignals := func(tier *controller.ResolvedPriceTier) []controller.PriceTierSignal {
			signals := []controller.PriceTierSignal{}
			for _, signal := range tier.Evidence.Signals {
				if signal.Kind == controller.PriceTierSignalConnection {
					signals = append(signals, *signal)
				}
			}
			return signals
		}

		india, indiaConnectionId := announced("198.51.100.94")
		defer india.announce.CloseAndWait()
		brazil, brazilConnectionId := announced("198.51.100.95")
		defer brazil.announce.CloseAndWait()

		tier := controller.ResolvePurchasePriceTier(purchaseSession, "")
		if got := connectionSignals(tier); !slices.Equal(got, []controller.PriceTierSignal{{Kind: controller.PriceTierSignalConnection, Tier: "regional"}}) {
			t.Fatalf("the connection signals are %v, want one regional with no country", got)
		}
		if tier.Tier.Name != "regional" {
			t.Fatalf("a network whose devices all connected from regional countries is priced %s", tier.Tier.Name)
		}

		// one device in a standard country blocks it
		us, usConnectionId := announced("198.51.100.120")
		tier = controller.ResolvePurchasePriceTier(purchaseSession, "")
		if tier.Tier.Name != model.PriceTierStandard {
			t.Fatalf("a device in a standard country left the network priced %s", tier.Tier.Name)
		}

		// no row keeps a country for these clients, which do not provide
		clientIds := []server.Id{india.clientId, brazil.clientId, us.clientId}
		connectionIds := []server.Id{indiaConnectionId, brazilConnectionId, usConnectionId}
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = ANY($1)`, connectionIds); count != 0 {
			t.Fatalf("%d location rows for the connections", count)
		}
		now := server.NowUtc()
		model.UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_location_reliability WHERE client_id = ANY($1)`, clientIds); count != 0 {
			t.Fatalf("%d location summary rows for the clients", count)
		}

		// the eligibility outlives the connections, whose rows go as they close
		us.announce.CloseAndWait()
		india.announce.CloseAndWait()
		brazil.announce.CloseAndWait()
		if count := addressCountForTest(ctx, `SELECT COUNT(*) FROM network_client_connection WHERE connection_id = ANY($1)`, connectionIds); count != 0 {
			t.Fatalf("%d rows of closed connections remain", count)
		}
		tier = controller.ResolvePurchasePriceTier(purchaseSession, "")
		if tier.Tier.Name != model.PriceTierStandard {
			t.Fatalf("after the connections closed the network is priced %s", tier.Tier.Name)
		}
		if got := connectionSignals(tier); !slices.Equal(got, []controller.PriceTierSignal{
			{Kind: controller.PriceTierSignalConnection, Tier: "regional"},
			{Kind: controller.PriceTierSignalConnection, Tier: model.PriceTierStandard},
		}) {
			t.Fatalf("after the connections closed the connection signals are %v", got)
		}
	})
}

// /my-ip-info's connected is true only for an address a provider connects
// from.
func TestMyIpInfoIsConnectedOnlyForAProvidersAddress(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{
		"198.51.100.98":  addressTestIndia,
		"198.51.100.106": addressTestIndia,
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		consumer := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.98")
		consumer.start()
		defer consumer.announce.CloseAndWait()
		consumer.awaitRegistered(t, testCtx)
		provider := newAddressAnnounceFixture(ctx, server.NewId(), "198.51.100.106")
		model.SetProvide(ctx, provider.clientId, map[model.ProvideMode][]byte{model.ProvideModePublic: bytes.Repeat([]byte{1}, 32)})
		provider.start()
		defer provider.announce.CloseAndWait()
		provider.awaitRegistered(t, testCtx)

		myIpInfo := func(clientAddress string) bool {
			clientSession := session.Testing_CreateClientSession(ctx, nil)
			clientSession.ClientAddress = clientAddress
			result, err := controller.GetMyIpInfo(clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result.ConnectedToNetwork
		}
		if myIpInfo("198.51.100.98:5000") {
			t.Fatal("the address of a client that does not provide is connected")
		}
		if !myIpInfo("198.51.100.106:5000") {
			t.Fatal("a provider's address is not connected")
		}
	})
}

// The connection of a client that does not provide still serves the device
// list, the idle reap and the extender relay: its row keeps the client, the
// handler, the times and the extender, and nothing of the address.
func TestConnectionOfAClientThatDoesNotProvideServesTheDeviceListReapsAndExtenderRelay(t *testing.T) {
	addressAnnounceTestPlaces(t, map[string]server.IpInfo{"198.51.100.99": addressTestIndia})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()

		// the device list
		networkId := server.NewId()
		fixture := newAddressAnnounceFixture(ctx, networkId, "198.51.100.99")
		fixture.start()
		defer fixture.announce.CloseAndWait()
		connectionId := fixture.awaitRegistered(t, testCtx)
		if row := readAddressConnectionRowForTest(ctx, connectionId); row.addressHash != nil {
			t.Fatal("the connection keeps its address hash")
		}
		listSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, server.NewId(), "address-devices", false, false))
		listed := func() []server.Id {
			result, err := model.GetNetworkClients(listSession)
			if err != nil {
				t.Fatal(err)
			}
			connectionIds := []server.Id{}
			for _, client := range result.Clients {
				if client.ClientId == fixture.clientId {
					for _, connection := range client.Connections {
						connectionIds = append(connectionIds, connection.ConnectionId)
					}
				}
			}
			return connectionIds
		}
		if got := listed(); !slices.Equal(got, []server.Id{connectionId}) {
			t.Fatalf("the device list shows connections %v, want %s", got, connectionId)
		}

		// the idle reap keeps a connected device and marks one gone idle
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET auth_time = $2 WHERE client_id = $1`,
				fixture.clientId,
				server.NowUtc().Add(-model.TopLevelClientIdleExpiration-24*time.Hour),
			))
		})
		reap := func() {
			now := server.NowUtc()
			model.RemoveDisconnectedNetworkClients(ctx, now, now.Add(-model.NetworkClientReapAfterDeactivate), now.Add(-model.TopLevelClientIdleExpiration))
		}
		active := func() (active bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, fixture.clientId).Scan(&active))
			})
			return
		}
		reap()
		if !active() {
			t.Fatal("the idle reap marked a connected device inactive")
		}
		fixture.announce.CloseAndWait()
		if readAddressConnectionRowForTest(ctx, connectionId).exists {
			t.Fatal("the closed connection kept its row")
		}
		if got := listed(); len(got) != 0 {
			t.Fatalf("the device list shows closed connections %v", got)
		}
		reap()
		if active() {
			t.Fatal("the idle reap kept a device that went idle")
		}

		// the extender relay: a connection through an extender names it on
		// the contract, as the relay payout reads it
		extenderNetworkId := server.NewId()
		extenderClientId := server.NewId()
		extenderIp := netip.MustParseAddr("203.0.113.50")
		extender := &model.NetworkExtender{
			ExtenderId:  server.NewId(),
			NetworkId:   extenderNetworkId,
			ClientId:    extenderClientId,
			PublicKey:   []byte("address-announce-extender"),
			CreateTime:  server.NowUtc(),
			TcpPort:     443,
			UdpPort:     443,
			DnsPort:     53,
			DnsTld:      "example",
			CountryCode: "US",
			Active:      true,
		}
		model.Testing_CreateNetworkExtender(ctx, extender, []*model.NetworkExtenderAddress{{
			IpVersion:    4,
			Ip:           extenderIp,
			Carriers:     []string{"tcp"},
			ActivateTime: server.NowUtc(),
			Active:       true,
		}})
		model.Testing_RefreshExtenderAddressCache()
		relayed := newAddressAnnounceFixture(ctx, server.NewId(), extenderIp.String())
		relayed.start()
		defer relayed.announce.CloseAndWait()
		relayedConnectionId := relayed.awaitRegistered(t, testCtx)
		row := readAddressConnectionRowForTest(ctx, relayedConnectionId)
		if row.addressHash != nil || row.extenderId == nil || *row.extenderId != extender.ExtenderId {
			t.Fatalf("the relayed connection keeps hash %x and extender %v, want none and %s", row.addressHash, row.extenderId, extender.ExtenderId)
		}
		destinationNetworkId := server.NewId()
		destinationId := server.NewId()
		model.Testing_CreateDevice(ctx, destinationNetworkId, server.NewId(), destinationId, "", "")
		contractId, err := model.CreateContractNoEscrow(ctx, relayed.networkId, relayed.clientId, destinationNetworkId, destinationId, model.ByteCount(1024))
		if err != nil {
			t.Fatal(err)
		}
		if count := addressCountForTest(
			ctx,
			`SELECT COUNT(*) FROM contract_extender WHERE contract_id = $1 AND extender_id = $2 AND party = 'source'`,
			contractId,
			extender.ExtenderId,
		); count != 1 {
			t.Fatalf("the contract names the source's extender %d times, want once", count)
		}
	})
}

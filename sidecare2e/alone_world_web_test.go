//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_web_test.go -- the web for the agents of a person who has one app (alone_world_test.go): one site at an address
// outside, and one provider of the network through whom an app's way out leads there. The provider is found, met and paid as
// any other: the apps find it by the server's own search, and it reaches what the closed container has and nothing else.
//
// The provider starts with the first journey that asks for it, and what it lacks is that journey's fault alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A baker's site, where alone_world_mail_test.go has the services outside.
const aloneWebHost = "cakes.example"

// Under the time that a journey waits for the answer (sdk/cgo/alone world_test.go), so it hears what was waited for.
const aloneWebOpenTimeout = 100 * time.Second

type aloneWeb struct {
	ctx   context.Context
	world *World
	city  *model.Location
	// the services outside are answered for in a closed container, where the provider's way out leads to them alone
	isClosed bool

	open    sync.Once
	openErr error
	openEnd time.Time

	stateLock sync.Mutex
	heard     []string
	// the archive of each skill by its name (alone_world_skill_test.go)
	skills map[string][]byte
}

// Called before the world stands: a search for a provider asks where its caller is, and the tests' environment has no data for that.
func aloneWebAddresses(t testing.TB) {
	t.Helper()
	if !server.IpInfoDatabaseDeployed() {
		server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	}
}

// Called before anything reads which countries there are.
func newAloneWeb(ctx context.Context, world *World) *aloneWeb {
	self := &aloneWeb{ctx: ctx, world: world, city: &model.Location{LocationType: model.LocationTypeCity, City: "Journey City",
		Region: "Journey Region", Country: "United States", CountryCode: "us"}, skills: map[string][]byte{}}
	model.CreateLocation(ctx, self.city)
	return self
}

// The baker's site. It counts each address that was opened.
func (self *aloneWeb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.heard = append(self.heard, r.Method+" "+r.URL.RequestURI())
	}()
	switch r.URL.Path {
	case "/today":
		fmt.Fprint(w, alonePage("Today", "Today there is lemon cake. Everybody may have a piece."))
	case "/order":
		fmt.Fprint(w, alonePage("Your order", "Your cake is ordered. Its baker is Ida."))
	default:
		if !self.serveSkill(w, r) {
			http.NotFound(w, r)
		}
	}
}

func alonePage(title string, text string) string {
	return "<!DOCTYPE html><html lang=\"en\"><head><title>" + title + "</title></head><body><main><h1>" + title + "</h1><p>" + text + "</p></main></body></html>"
}

// See aloneControlled.
func (self *aloneWeb) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/web/open", func(ctx context.Context, value func(name string) string) (string, error) {
		if !self.isClosed {
			return "", errors.New("a provider runs in a closed container alone: here it would reach the internet")
		}
		self.open.Do(func() {
			self.openEnd = time.Now().Add(aloneWebOpenTimeout)
			if raised := server.HandleError(func() { self.openErr = self.start() }); raised != nil {
				self.openErr = fmt.Errorf("the provider didn't start: %v", raised)
			}
		})
		return "", self.openErr
	})
	of("/web/skill", self.putSkill)
	of("/web/heard", func(ctx context.Context, value func(name string) string) (string, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		encoded, err := json.Marshal(append([]string{}, self.heard...))
		return string(encoded), err
	})
}

// A provider with an account of its own, as a current app that provides runs, in the one country of the journeys.
func (self *aloneWeb) start() error {
	networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	name := "journeys-provider"
	model.Testing_CreateNetwork(self.ctx, networkId, name, userId)
	model.Testing_CreateDevice(self.ctx, networkId, deviceId, clientId, name, name)
	code, err := model.CreateBalanceCode(self.ctx, model.ByteCount(1<<40), 24*time.Hour, 0, name+networkId.String(), "", "")
	if err != nil {
		return err
	}
	redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{Secret: code.Secret, NetworkId: networkId}, self.ctx)
	if err != nil {
		return err
	}
	if redeemed.Error != nil {
		return fmt.Errorf("the provider's balance: %s", redeemed.Error.Message)
	}
	// what the network's own checks found out about it
	now := server.NowUtc()
	model.SetProviderEgressLocation(self.ctx, &model.ProviderEgressLocation{ClientId: clientId, LocationId: self.city.LocationId, CountryCode: "us", ObservedAt: now})
	if err := model.RecordProviderModernEvidence(self.ctx, clientId, model.ProviderModernEvidence{E2eNegotiated: true, KeyExchange: "X25519MLKEM768",
		PostQuantum: true, WindowAdvertised: true, MaxReceiveWindowByteCount: 4 << 20, ObservedAt: now}); err != nil {
		return err
	}
	if err := self.provide(clientId, session.NewByJwt(networkId, userId, name, false, false).Client(deviceId, clientId).Testing_Sign()); err != nil {
		return err
	}
	return self.list(clientId)
}

// Runs the provider until the world ends. Its way out is the container's own, which has loopback alone.
func (self *aloneWeb) provide(clientId server.Id, byJwt string) error {
	settings := connect.DefaultClientSettings()
	encryption := *settings.EncryptionSettings
	encryption.Mode = connect.EncryptionModeOpportunistic
	encryption.NewPeerClientPublicKeyFetcher = func(peerId connect.Id) func(context.Context) ([]byte, error) {
		return func(ctx context.Context) ([]byte, error) { return model.GetClientPublicKey(ctx, server.Id(peerId)) }
	}
	settings.EncryptionSettings = &encryption
	webRtc := *settings.WebRtcSettings
	webRtc.IceServerUrls, webRtc.IceServerPoolUrls, webRtc.UseLoopbackOnlyIceInterfaces = nil, nil, true
	settings.WebRtcSettings = &webRtc

	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategy := connect.NewClientStrategy(self.ctx, strategySettings)
	client := connect.NewClient(self.ctx, connect.Id(clientId), &itBridgeControl{ctx: self.ctx, clientId: clientId,
		contractManagerSettings: settings.ContractManagerSettings}, settings)
	transportSettings := connect.DefaultPlatformTransportSettings()
	transportSettings.DnsPort = 0
	transport := connect.NewPlatformTransportWithTargetMode(client.Ctx(), strategy, client.RouteManager(), self.world.T3().Exchange().PlatformUrl(),
		&connect.ClientAuth{ByJwt: byJwt, InstanceId: connect.NewId(), AppVersion: server.RequireVersion()}, connect.TransportModeH1, transportSettings)
	localNat := connect.NewLocalUserNatWithDefaults(client.Ctx(), clientId.String())
	nat := connect.NewRemoteUserNatProvider(client, localNat, connect.DefaultRemoteUserNatProviderSettings())
	context.AfterFunc(self.ctx, func() {
		nat.Close()
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		transport.CloseAndWait(closeCtx)
		localNat.CloseAndWait(closeCtx)
		client.CloseAndWait(closeCtx)
		strategy.Close()
	})
	client.ContractManager().SetProvideModesWithReturnTraffic(map[protocol.ProvideMode]bool{protocol.ProvideMode_Public: true, protocol.ProvideMode_Network: true})
	return self.until("its offer is known", func() bool {
		modes, err := model.GetProvideModes(self.ctx, clientId)
		return err == nil && 0 < len(modes)
	})
}

// Has the server place the provider and count it among those that a search answers with, by the jobs that do both.
func (self *aloneWeb) list(clientId server.Id) error {
	connectionId := server.Id{}
	if err := self.until("it is connected", func() bool {
		found := false
		server.Db(self.ctx, func(conn server.PgConn) {
			result, err := conn.Query(self.ctx, `SELECT connection_id FROM network_client_connection WHERE client_id = $1 AND connected = true`, clientId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					server.Raise(result.Scan(&connectionId))
					found = true
				}
			})
		})
		return found
	}); err != nil {
		return err
	}
	// the server writes a provider's address down at its next round after the offer, and places nobody before
	var placeErr error
	if err := self.until("its address is recorded", func() bool {
		placeErr = model.SetConnectionLocation(self.ctx, connectionId, self.city.LocationId, &model.ConnectionLocationScores{ArinQualityVerified: true})
		return !errors.Is(placeErr, model.ErrConnectionAddressNotRecorded)
	}); err != nil {
		return err
	}
	if placeErr != nil {
		return placeErr
	}
	// as an app's way out asks for one
	asking := session.Testing_CreateClientSession(self.ctx, session.NewByJwt(server.NewId(), server.NewId(), "journeys-search", false, false))
	asking.ClientAddress = "127.0.0.1:0"
	// the server's rounds come again and again, and so do these
	var roundErr error
	if err := self.until("a search finds it", func() bool {
		now := server.NowUtc()
		model.UpdateClientLocationReliabilities(self.ctx, now.Add(-time.Hour), now)
		if roundErr = errors.Join(model.UpdateClientScores(self.ctx, aloneWorldTimeout, 1), model.UpdateClientLocations(self.ctx, aloneWorldTimeout)); roundErr != nil {
			return false
		}
		answer, err := model.FindProviders2(&model.FindProviders2Args{Specs: []*model.ProviderSpec{{BestAvailable: true}}, Count: 1,
			RankMode: model.RankModeQuality, RequireModernProvider: true}, asking)
		roundErr = err
		return err == nil && slices.ContainsFunc(answer.Providers, func(provider *model.FindProvidersProvider) bool { return provider.ClientId == clientId })
	}); err != nil {
		return fmt.Errorf("%w, by the server: %s: %w", err, self.known(clientId), roundErr)
	}
	return nil
}

// What the server has written down of the provider, for a search that doesn't find it.
func (self *aloneWeb) known(clientId server.Id) (known string) {
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT json_build_object(
				'client', (SELECT json_agg(json_build_object('active', active, 'of another', source_client_id IS NOT NULL)) FROM network_client WHERE client_id = $1),
				'offers', (SELECT json_agg(provide_mode) FROM provide_key WHERE client_id = $1),
				'connections', (SELECT json_agg(json_build_object('connected', connected, 'address', client_address_hash IS NOT NULL,
					'handler', (SELECT heartbeat_time FROM network_client_handler WHERE network_client_handler.handler_id = network_client_connection.handler_id),
					'places', (SELECT count(*) FROM network_client_location WHERE network_client_location.connection_id = network_client_connection.connection_id)))
					FROM network_client_connection WHERE client_id = $1),
				'row', (SELECT json_agg(row_to_json(network_client_location_reliability)) FROM network_client_location_reliability WHERE client_id = $1))::text`, clientId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&known))
			}
		})
	})
	return known
}

func (self *aloneWeb) until(what string, is func() bool) error {
	for ; !is(); time.Sleep(200 * time.Millisecond) {
		if self.ctx.Err() != nil || !time.Now().Before(self.openEnd) {
			return fmt.Errorf("the journeys' provider waited until %s", what)
		}
	}
	return nil
}

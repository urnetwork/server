package proxy

import (
	"bytes"
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The device's loop on the real model: an auto proxy nobody used for a day
// has its exit's provider go offline, and the sweep parks it, drawing nothing.
// When the proxy is used again its device loads, still pinned to the parked
// exit, and its first poll asks for a new exit, repins to it and confirms it
// there. Before the fix the sweep drew the idle proxy a new exit at the
// failure, which its device, never loaded, never confirmed.
func TestUniqueExitDeviceMovesAParkedProxyAsItLoads(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		parkedProvider, nextProvider := server.NewId(), server.NewId()
		parkedIp, nextIp := netip.MustParseAddr("192.0.2.121"), netip.MustParseAddr("192.0.2.122")
		offline := map[server.Id]bool{}
		for _, restore := range []func(){
			model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32)),
			model.Testing_SetProxyClientCreatesPerMinute(0, 0),
			model.Testing_SetUniqueExitSweepClock(func() time.Time { return now }),
			model.Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *model.UniqueExitSettings) map[server.Id]bool {
				return map[server.Id]bool{}
			}),
			model.Testing_SetUniqueExitCandidateSource(func(clientSession *session.ClientSession, specs []*model.ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*model.FindProvidersProvider, error) {
				excluded := map[server.Id]bool{}
				for _, clientId := range excludeClientIds {
					excluded[clientId] = true
				}
				providers := []*model.FindProvidersProvider{}
				for _, clientId := range []server.Id{parkedProvider, nextProvider} {
					if !excluded[clientId] {
						providers = append(providers, &model.FindProvidersProvider{ClientId: clientId})
					}
				}
				return providers, nil
			}),
			model.Testing_SetUniqueExitProviderSignals(
				func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
					return offline, nil
				},
				func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
					return map[server.Id]bool{}, nil
				},
			),
		} {
			defer restore()
		}
		providerNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, providerNetworkId, "parkeddeviceprovider", server.NewId())
		for provider, ip := range map[server.Id]netip.Addr{parkedProvider: parkedIp, nextProvider: nextIp} {
			model.Testing_CreateDevice(ctx, providerNetworkId, server.NewId(), provider, "unique exit provider", "unique exit provider")
			model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
				ClientId:    provider,
				LocationId:  server.NewId(),
				CountryCode: "us",
				ObservedAt:  now,
			})
			model.SetProviderEgressKey(ctx, provider, ip, now.Add(-time.Minute))
		}

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "parkeddevice", userId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, model.ByteCount(1024*1024), now, now.Add(24*time.Hour)))
		})
		created, err := model.AuthNetworkClient(
			&model.AuthNetworkClientArgs{
				Description: "parked",
				DeviceSpec:  "parked",
				ProxyConfig: &model.ProxyConfig{
					UniqueExit: true,
					InitialDeviceState: &model.ExtendedProxyDeviceState{
						ProxyDeviceState: model.ProxyDeviceState{
							Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
						},
					},
				},
			},
			session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created.Error == nil, true)
		proxy := *created.ClientId

		// unused for a day and more: its exit's failure parks it
		settings := model.DefaultUniqueExitSettings()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, proxy, now.Add(-settings.IdleParkAfter-time.Hour)))
		})
		offline[parkedProvider] = true
		model.SweepProxyExits(ctx, now, settings, nil)
		connect.AssertEqual(t, model.SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil).ParkedCount, 1)
		connect.AssertEqual(t, model.GetProxyExitForDevice(ctx, proxy).Parked, true)

		// the device loads pinned to the parked exit, as its stored config says
		clock := &testUniqueExitClock{now: now.Add(time.Hour)}
		locations := []*sdk.ConnectLocation{}
		loop := &proxyUniqueExit{
			clientId: proxy,
			settings: settings,
			source:   modelProxyUniqueExitSource{},
			setLocation: func(location *sdk.ConnectLocation) {
				locations = append(locations, location)
			},
			echo:              func(ctx context.Context) (netip.Addr, error) { return nextIp, nil },
			share:             newUniqueExitShare(clock.Now),
			now:               clock.Now,
			initialProviderId: &parkedProvider,
		}
		loop.step(ctx)
		connect.AssertEqual(t, len(locations), 1)
		connect.AssertEqual(t, server.RequireIdFromBytes(locations[0].ConnectLocationId.ClientId.Bytes()), nextProvider)
		exit := model.GetProxyExitForDevice(ctx, proxy)
		connect.AssertEqual(t, exit.Parked, false)
		connect.AssertEqual(t, exit.ProviderClientId, nextProvider)
		connect.AssertEqual(t, exit.State, "active")
	})
}

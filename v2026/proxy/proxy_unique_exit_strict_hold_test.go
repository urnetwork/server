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

// The device's loop on the real model, and the sweep beside it: a strict proxy
// whose provider gets a bad verdict is held by the sweep, and its gate stays
// closed at every poll after, although its exit keeps answering from the pinned
// address. The first poll after the hold used to open it again, and the proxy
// carried traffic through the bad exit until the sweep came round to it again.
// It opens at the first poll after the verdict clears. Its provider is an
// active client of a network of its own, as a provider is: the sweep scrubs the
// key of a held exit whose provider is no active client, and a strict exit so
// scrubbed stays held until it is rotated.
func TestStrictUniqueExitDeviceStaysClosedWhileItsProviderHasABadVerdict(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		provider := server.NewId()
		exitIp := netip.MustParseAddr("192.0.2.77")
		badVerdict := false
		for _, restore := range []func(){
			model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32)),
			model.Testing_SetProxyClientCreatesPerMinute(0, 0),
			model.Testing_SetUniqueExitSweepClock(func() time.Time { return now }),
			model.Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *model.UniqueExitSettings) map[server.Id]bool {
				return map[server.Id]bool{}
			}),
			model.Testing_SetUniqueExitCandidateSource(func(clientSession *session.ClientSession, specs []*model.ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*model.FindProvidersProvider, error) {
				return []*model.FindProvidersProvider{{ClientId: provider}}, nil
			}),
			model.Testing_SetUniqueExitProviderSignals(
				func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
					return map[server.Id]bool{}, nil
				},
				func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
					return map[server.Id]bool{provider: badVerdict}, nil
				},
			),
		} {
			defer restore()
		}
		providerNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, providerNetworkId, "strictdeviceholdprovider", server.NewId())
		model.Testing_CreateDevice(ctx, providerNetworkId, server.NewId(), provider, "unique exit provider", "unique exit provider")
		model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
			ClientId:    provider,
			LocationId:  server.NewId(),
			CountryCode: "us",
			ObservedAt:  now,
		})
		model.SetProviderEgressKey(ctx, provider, exitIp, now.Add(-time.Minute))

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "strictdevicehold", userId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, model.ByteCount(1024*1024), now, now.Add(24*time.Hour)))
		})
		created, err := model.AuthNetworkClient(
			&model.AuthNetworkClientArgs{
				Description: "strict",
				DeviceSpec:  "strict",
				ProxyConfig: &model.ProxyConfig{
					UniqueExit:        true,
					UniqueExitReplace: model.UniqueExitReplaceStrict,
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

		clock := &testUniqueExitClock{now: now}
		gate := newUniqueExitGate()
		loop := &proxyUniqueExit{
			clientId:          *created.ClientId,
			settings:          model.DefaultUniqueExitSettings(),
			source:            modelProxyUniqueExitSource{},
			setLocation:       func(location *sdk.ConnectLocation) {},
			echo:              func(ctx context.Context) (netip.Addr, error) { return exitIp, nil },
			share:             newUniqueExitShare(clock.Now),
			now:               clock.Now,
			initialProviderId: &provider,
			gate:              gate,
		}
		poll := func() (open bool) {
			clock.Advance(loop.settings.AssignmentPollInterval)
			loop.step(ctx)
			return !gate.isClosed()
		}
		connect.AssertEqual(t, poll(), true)

		badVerdict = true
		connect.AssertEqual(t, model.SweepProxyExits(ctx, clock.Now(), loop.settings, nil).HeldCount, 1)
		for range 3 {
			connect.AssertEqual(t, poll(), false)
		}
		badVerdict = false
		connect.AssertEqual(t, poll(), true)
	})
}

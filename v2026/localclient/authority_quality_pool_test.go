package localclient

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A hosted proxy's discovery follows the plan of the network that owns the
// proxy (owner, 2026-12-09: "Yes, Pro proxies use Quality", and "non-pro users
// only get speed pool"): a device of a network on UR Pro takes the Quality
// native first for a quality request, then borrows the Speed native, then
// the Online member, as before; a device of any other network takes the
// Speed native first, then the Online members, the Quality native among them
// by its weight. Both in legacy mode and in selector mode, as the hosted
// windows ask (ipv4 and dualproto), through the authority's discovery and its
// local API post alike.
func TestHostedDiscoveryQualityPoolFollowsTheProxysNetworkPlan(t *testing.T) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture, restore := model.Testing_PublishQualityPoolFixture(ctx)
		defer restore()
		// an authority for a hosted proxy of a new network; network names are
		// unique, so each takes its own
		newOwner := func() (*Authority, server.Id) {
			network, user, device, client := server.NewId(), server.NewId(), server.NewId(), server.NewId()
			networkName := fmt.Sprintf("quality-pool-hosted-%s", network)
			model.Testing_CreateNetwork(ctx, network, networkName, user)
			model.Testing_CreateDevice(ctx, network, device, client, "test", "test")
			claims := session.NewByJwt(network, user, networkName, false, false).Client(device, client)
			owner, err := New(ctx, claims.Testing_Sign(), "https://control.example")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(owner.Close)
			return owner, network
		}

		// a hosted window asks for no exact count, so each answer holds all
		// three providers, in the order of the fill
		for _, c := range []struct {
			name string
			pro  bool
			want []server.Id
		}{
			{name: "free", pro: false, want: []server.Id{fixture.SpeedClientId, fixture.OnlineClientId, fixture.QualityClientId}},
			{name: "pro", pro: true, want: []server.Id{fixture.QualityClientId, fixture.SpeedClientId, fixture.OnlineClientId}},
		} {
			owner, networkId := newOwner()
			if c.pro {
				now := server.NowUtc()
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, 0, now.Add(-time.Hour), now.Add(24*time.Hour)))
				})
				if !model.UpdateProNetwork(ctx, networkId) {
					t.Fatal("the Pro fixture network does not read as Pro")
				}
			}
			locationId := connect.Id(fixture.LocationId)
			for _, selected := range []bool{false, true} {
				args := &connect.FindProviders2Args{
					Specs:    []*connect.ProviderSpec{{LocationId: &locationId}},
					RankMode: "quality",
					Count:    3,
				}
				if selected {
					args.Select = &connect.FindProvidersSelect{
						Ip:          connect.ProviderIpCapabilityIpv4,
						Protocol:    connect.ProviderProtocolCapabilityDualproto,
						TargetCount: 3,
					}
				}
				answered := func(providers []*connect.FindProvidersProvider) []server.Id {
					clientIds := []server.Id{}
					for _, provider := range providers {
						clientIds = append(clientIds, server.Id(provider.ClientId))
					}
					return clientIds
				}
				result, err := owner.FindProviders2(ctx, owner.token(), args)
				if err != nil {
					t.Fatal(err)
				}
				if clientIds := answered(result.Providers); !slices.Equal(clientIds, c.want) {
					t.Fatalf("%s select=%t: discovery answered %v, want %v (quality %s, speed %s, online %s)",
						c.name, selected, clientIds, c.want, fixture.QualityClientId, fixture.SpeedClientId, fixture.OnlineClientId)
				}

				body, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				answer, err := owner.Post(ctx, owner.apiUrl+"/network/find-providers2", body, owner.token())
				if err != nil {
					t.Fatal(err)
				}
				var posted connect.FindProviders2Result
				if err := json.Unmarshal(answer, &posted); err != nil {
					t.Fatal(err)
				}
				if clientIds := answered(posted.Providers); !slices.Equal(clientIds, c.want) {
					t.Fatalf("%s select=%t: the local API post answered %v, want %v", c.name, selected, clientIds, c.want)
				}
			}
		}
	})
}

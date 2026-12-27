package localclient

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A hosted proxy's discovery answers only modern providers, whatever its
// device's profile asks (owner, 2026-12-09: "apply the modern provider gates
// so that all providers support pq tls to the operator";
// model.FindProviders2ForLookup): the modern native and the modern Online
// member, and neither provider that is not modern, in legacy and selector
// mode, as the hosted windows ask (ipv4 and dualproto), through the
// authority's discovery and its local API post alike. A provider named by
// client id is answered only when modern, except a device of the network
// that owns the proxy, which is answered whatever its evidence (owner,
// 2026-11-24). Before the rule the providers that are not modern were
// answered after the modern ones.
func TestHostedDiscoveryAnswersOnlyModernProviders(t *testing.T) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := model.Testing_PublishModernRuleFixture(ctx)
		modern := map[server.Id]bool{}
		for _, clientId := range fixture.ModernClientIds() {
			modern[clientId] = true
		}

		network, user, device, client := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		networkName := fmt.Sprintf("modern-rule-hosted-%s", network)
		model.Testing_CreateNetwork(ctx, network, networkName, user)
		model.Testing_CreateDevice(ctx, network, device, client, "test", "test")
		claims := session.NewByJwt(network, user, networkName, false, false).Client(device, client)
		owner, err := New(ctx, claims.Testing_Sign(), "https://control.example")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(owner.Close)

		namedModern := model.Testing_CreateNamedProvider(ctx, server.NewId(), true)
		namedClassical := model.Testing_CreateNamedProvider(ctx, server.NewId(), false)
		ownClassical := model.Testing_CreateNamedProvider(ctx, network, false)

		// both ways a hosted device asks: in process, and the local API post
		find := func(args *connect.FindProviders2Args) []map[server.Id]bool {
			answered := func(providers []*connect.FindProvidersProvider) map[server.Id]bool {
				clientIds := map[server.Id]bool{}
				for _, provider := range providers {
					clientIds[server.Id(provider.ClientId)] = true
				}
				return clientIds
			}
			result, err := owner.FindProviders2(ctx, owner.token(), args)
			if err != nil {
				t.Fatal(err)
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
			return []map[server.Id]bool{answered(result.Providers), answered(posted.Providers)}
		}

		locationId := connect.Id(fixture.LocationId)
		for _, rankMode := range []string{"quality", "speed", "online"} {
			for _, selected := range []bool{false, true} {
				args := &connect.FindProviders2Args{
					Specs:    []*connect.ProviderSpec{{LocationId: &locationId}},
					RankMode: rankMode,
					Count:    3,
				}
				if selected {
					args.Select = &connect.FindProvidersSelect{
						Ip:          connect.ProviderIpCapabilityIpv4,
						Protocol:    connect.ProviderProtocolCapabilityDualproto,
						TargetCount: 3,
					}
				}
				for _, answered := range find(args) {
					if !maps.Equal(answered, modern) {
						t.Fatalf("%s select=%t: answered %v, want the modern providers %v (not modern: %v)",
							rankMode, selected, answered, fixture.ModernClientIds(), fixture.NonModernClientIds())
					}
				}
			}
		}

		want := map[server.Id]bool{namedModern: true, ownClassical: true}
		named := []*connect.ProviderSpec{}
		for _, clientId := range []server.Id{namedModern, namedClassical, ownClassical} {
			specClientId := connect.Id(clientId)
			named = append(named, &connect.ProviderSpec{ClientId: &specClientId})
		}
		for _, answered := range find(&connect.FindProviders2Args{Specs: named, RankMode: "speed", Count: 3}) {
			if !maps.Equal(answered, want) {
				t.Fatalf("named providers: answered %v, want the modern %s and the proxy network's own %s (classical %s)",
					answered, namedModern, ownClassical, namedClassical)
			}
		}
	})
}

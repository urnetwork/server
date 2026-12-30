// A caller is never answered its own client (findProviders2ExcludingCaller).
package model

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The caller's own device provides publicly and to its network, beside
// another device of the same network in the same city. A request from the
// device, named by client id or discovered at the city, in legacy and in
// selector mode, never answers the device itself and still answers the
// other one: a window to itself would ask for a contract that names one
// client as both parties. The request is not changed in place, and a caller
// whose jwt names no client is answered the device as before.
func TestFindProviders2NeverAnswersTheCaller(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Caller City", "Caller Region", "United States", "us")
		callerNetworkId := server.NewId()
		caller := egressTestConnectOn(ctx, t, callerNetworkId, city, egressTestFast, nil, nil).clientId
		sibling := egressTestConnectOn(ctx, t, callerNetworkId, city, egressTestFast, nil, nil).clientId
		egressTestPasses(ctx, t)

		networkByJwt := session.NewByJwt(callerNetworkId, server.NewId(), "caller", false, false)
		callerSession := testingCreateProviderSearchSession(ctx, networkByJwt.Client(server.NewId(), caller))
		networkSession := testingCreateProviderSearchSession(ctx, networkByJwt)
		for _, providerSelect := range []*FindProviders2Select{nil, capabilityTestSelect("ipv4", "any", 1, 0, 0, 0)} {
			for _, specs := range [][]*ProviderSpec{
				{{ClientId: &caller}, {ClientId: &sibling}},
				{{LocationId: &city.LocationId}},
			} {
				args := &FindProviders2Args{Specs: specs, Count: 10, RankMode: RankModeSpeed, Select: providerSelect}
				result, err := FindProviders2(args, callerSession)
				connect.AssertEqual(t, err, nil)
				if modernTestAnswered(result.Providers, caller) {
					t.Errorf("selector %t named %t: the caller was answered itself", providerSelect != nil, specs[0].ClientId != nil)
				}
				if !modernTestAnswered(result.Providers, sibling) {
					t.Errorf("selector %t named %t: the caller's other device was not answered", providerSelect != nil, specs[0].ClientId != nil)
				}
				if len(args.ExcludeClientIds) != 0 {
					t.Errorf("selector %t named %t: the request was changed in place", providerSelect != nil, specs[0].ClientId != nil)
				}
				if providerSelect == nil {
					result, err = FindProviders2(args, networkSession)
					connect.AssertEqual(t, err, nil)
					if !modernTestAnswered(result.Providers, caller) {
						t.Errorf("named %t: a caller without a client was not answered the device", specs[0].ClientId != nil)
					}
				}
			}
		}
	})
}

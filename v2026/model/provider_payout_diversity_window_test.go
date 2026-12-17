// The window the payout diversity rule counts is the request's window
// destinations, not its exclusions, however long the exclusions run. Every
// request here travels as json, as connect and localclient send it, so the
// window destinations are read by their wire name.
package model

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Asks FindProviders2 for the location with the exclusions and window
// destinations, as connect encodes them, and counts the answer's exits of
// partyClientIds.
func payoutWindowTestFind(
	ctx context.Context,
	t testing.TB,
	locationId server.Id,
	excludeDestinations [][]server.Id,
	windowDestinations [][]server.Id,
	partyClientIds map[server.Id]bool,
) (partyCount int, total int) {
	t.Helper()
	body := map[string]any{
		"specs": []map[string]any{{"location_id": locationId}},
	}
	if excludeDestinations != nil {
		body["exclude_destinations"] = excludeDestinations
	}
	if windowDestinations != nil {
		body["window_destinations"] = windowDestinations
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	args := &FindProviders2Args{}
	if err := json.Unmarshal(encoded, args); err != nil {
		t.Fatal(err)
	}
	clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-window-test", false, false))
	result, err := FindProviders2(args, clientSession)
	if err != nil || result == nil {
		t.Fatalf("find providers: %v", err)
	}
	assertEgressTestNoRepeats(t, result.Providers)
	for _, provider := range result.Providers {
		if partyClientIds[provider.ClientId] {
			partyCount += 1
		}
	}
	return partyCount, len(result.Providers)
}

// A fleet of three exits in one network and two exits of their own, and a
// fourth exit of the fleet's network outside the pool, which the caller's
// client holds or cools off. Returns the fleet's exits in the pool and the
// fourth.
func payoutWindowTestPool(ctx context.Context, t testing.TB, locationId server.Id) (map[server.Id]bool, server.Id) {
	t.Helper()
	fleetNetworkId := server.NewId()
	fleetClientIds := map[server.Id]bool{}
	scores := []*ClientScore{}
	for range 3 {
		score := payoutDiversityTestProvider(ctx, fleetNetworkId)
		fleetClientIds[score.ClientId] = true
		scores = append(scores, score)
	}
	for range 2 {
		scores = append(scores, payoutDiversityTestProvider(ctx, server.NewId()))
	}
	outsideScore := payoutDiversityTestProvider(ctx, fleetNetworkId)
	writePayoutDiversityTestPool(ctx, t, locationId, scores)
	return fleetClientIds, outsideScore.ClientId
}

// The root cause: every excluded destination counted as a window member, and
// connect also excludes the exits it cools off, avoids or has tried, so one
// failed exit in its five-minute cool-off withheld its operator's other exits.
// The fleet exit the request only excludes leaves the fleet one slot of the
// answer; the same exit as a window destination leaves it none.
func TestFindProviders2CountsWindowDestinationsNotExclusions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		fleetClientIds, coolOffClientId := payoutWindowTestPool(ctx, t, locationId)

		excludeDestinations := [][]server.Id{{coolOffClientId}}
		if fleetCount, total := payoutWindowTestFind(ctx, t, locationId, excludeDestinations, nil, fleetClientIds); fleetCount != 1 || total != 3 {
			t.Errorf("with the fleet's exit only excluded, the answer holds %d exits of the fleet of %d, want 1 of 3", fleetCount, total)
		}
		if fleetCount, total := payoutWindowTestFind(ctx, t, locationId, excludeDestinations, excludeDestinations, fleetClientIds); fleetCount != 0 || total != 2 {
			t.Errorf("with the fleet's exit in the window, the answer holds %d exits of the fleet of %d, want 0 of 2", fleetCount, total)
		}
	})
}

// The root cause: the window was read from the first excluded destinations up
// to the window cap, while connect sends its whole exclusion history in map
// order, so a window member past the cap went uncounted. The window's exit
// comes after a hundred cool-off exits here, and the window destinations name
// another window exit seventy times before it: each window exit counts once,
// so the fleet's exit is still within the cap and its party stays out.
func TestFindProviders2CountsWindowMembersPastLongExclusions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		fleetClientIds, windowClientId := payoutWindowTestPool(ctx, t, locationId)

		excludeDestinations := [][]server.Id{}
		for range 100 {
			excludeDestinations = append(excludeDestinations, []server.Id{server.NewId()})
		}
		otherWindowClientId := server.NewId()
		excludeDestinations = append(excludeDestinations, []server.Id{otherWindowClientId}, []server.Id{windowClientId})
		windowDestinations := [][]server.Id{}
		for range 70 {
			windowDestinations = append(windowDestinations, []server.Id{otherWindowClientId})
		}
		windowDestinations = append(windowDestinations, []server.Id{windowClientId})
		if fleetCount, total := payoutWindowTestFind(ctx, t, locationId, excludeDestinations, windowDestinations, fleetClientIds); fleetCount != 0 || total != 2 {
			t.Errorf("with the fleet's exit in the window past a long exclusion list, the answer holds %d exits of the fleet of %d, want 0 of 2", fleetCount, total)
		}
	})
}

// The root cause: a window exit the request also named was counted once as a
// window member and once as answered, so a limit above one withheld the next
// exit of its group. With a limit of two, the named window exit and one more
// exit of its network are answered, and a third is not.
func TestLimitProvidersPerPayoutGroupCountsANamedWindowExitOnce(t *testing.T) {
	networkId := server.NewId()
	clientPayoutGroups := map[server.Id]providerPayoutGroup{}
	member := func() server.Id {
		clientId := server.NewId()
		clientPayoutGroups[clientId] = providerPayoutGroup{
			networkId: networkId,
			keys:      []string{"network:" + networkId.String()},
		}
		return clientId
	}
	named, second, third := member(), member(), member()
	providers := []*FindProvidersProvider{{ClientId: named}, {ClientId: second}, {ClientId: third}}
	settings := DefaultEgressIndexSettings()
	settings.MaxProvidersPerPayoutGroup = 2
	kept, dropped := limitProvidersPerPayoutGroup(providers, map[server.Id]bool{named: true}, []server.Id{named}, server.NewId(), clientPayoutGroups, settings)
	if len(kept) != 2 || kept[0].ClientId != named || kept[1].ClientId != second || dropped != 1 {
		t.Errorf("kept %d exits and dropped %d, want the named window exit and one more, and one dropped", len(kept), dropped)
	}
}

// Whether FindProviders2 answers the exit a request names by client id, with
// the window destinations, as connect encodes them.
func payoutWindowTestFindNamed(
	ctx context.Context,
	t testing.TB,
	clientId server.Id,
	windowDestinations [][]server.Id,
) bool {
	t.Helper()
	body := map[string]any{
		"specs": []map[string]any{{"client_id": clientId}},
	}
	if windowDestinations != nil {
		body["window_destinations"] = windowDestinations
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	args := &FindProviders2Args{}
	if err := json.Unmarshal(encoded, args); err != nil {
		t.Fatal(err)
	}
	clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-window-test", false, false))
	result, err := FindProviders2(args, clientSession)
	if err != nil || result == nil {
		t.Fatalf("find providers: %v", err)
	}
	for _, provider := range result.Providers {
		if provider.ClientId == clientId {
			return true
		}
	}
	return false
}

// A window's remembered exits are asked for by client id, each with the window
// and the remembered exits before it as window destinations (connect
// ip_remote_multi_client_recent_exits.go). The rule holds such a request's
// named exit as it holds any exit: a remembered exit of the party the window
// already holds is not answered, and one of another party is. A sticky
// window's request, which sends no window, is answered the exit it names.
func TestFindProviders2PayoutRuleHoldsTheNamedExitsOfARequestWithAWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		fleetClientIds, rememberedClientId := payoutWindowTestPool(ctx, t, locationId)
		var windowClientId server.Id
		for clientId := range fleetClientIds {
			windowClientId = clientId
			break
		}
		otherClientId := payoutDiversityTestProvider(ctx, server.NewId()).ClientId
		window := [][]server.Id{{windowClientId}}

		if payoutWindowTestFindNamed(ctx, t, rememberedClientId, window) {
			t.Errorf("a remembered exit of the party the window holds was answered")
		}
		if !payoutWindowTestFindNamed(ctx, t, otherClientId, window) {
			t.Errorf("a remembered exit of another party was not answered")
		}
		// the exits remembered before it count as the window's
		if payoutWindowTestFindNamed(ctx, t, rememberedClientId, [][]server.Id{{otherClientId}, {windowClientId}}) {
			t.Errorf("a remembered exit of the party an earlier remembered exit holds was answered")
		}
		if !payoutWindowTestFindNamed(ctx, t, rememberedClientId, nil) {
			t.Errorf("a sticky window's named exit was not answered")
		}
	})
}

// A request that sends a child client (an app's window client) as its window
// and names an exit is answered the exit whatever network the child is of:
// the rule groups no child client. It used to group the child by its network
// and leave out a named exit of that network, so a request without sign-in
// could tell, by the answer alone, which exits share a network with any
// window client id it held.
func TestFindProviders2PayoutRuleGroupsNoChildClientOfTheWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		fleetClientIds, rememberedClientId := payoutWindowTestPool(ctx, t, locationId)
		var fleetNetworkId server.Id
		var sourceClientId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_id FROM network_client WHERE client_id = $1`, rememberedClientId).Scan(&fleetNetworkId))
		})
		for clientId := range fleetClientIds {
			sourceClientId = clientId
			break
		}
		// a window client of the fleet's network, and one of another network
		fleetChildClientId := server.NewId()
		otherChildClientId := server.NewId()
		otherSourceClientId := server.NewId()
		otherNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id) VALUES ($1, $2)`, otherSourceClientId, otherNetworkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id, source_client_id) VALUES ($1, $2, $3)`, fleetChildClientId, fleetNetworkId, sourceClientId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id, source_client_id) VALUES ($1, $2, $3)`, otherChildClientId, otherNetworkId, otherSourceClientId))
		})

		if !payoutWindowTestFindNamed(ctx, t, rememberedClientId, [][]server.Id{{fleetChildClientId}}) {
			t.Errorf("an exit named with a window client of its own network as the window was not answered")
		}
		if !payoutWindowTestFindNamed(ctx, t, rememberedClientId, [][]server.Id{{otherChildClientId}}) {
			t.Errorf("an exit named with a window client of another network as the window was not answered")
		}
		// a top-level exit of the network in the window still holds the party
		if payoutWindowTestFindNamed(ctx, t, rememberedClientId, [][]server.Id{{sourceClientId}}) {
			t.Errorf("an exit named with an exit of its own network as the window was answered")
		}
	})
}

// A find over http whose caller's credential verified names no caller, but
// hands the rule the caller's network (WithFindProviders2PayoutCaller): the
// caller's own exits are no other party, so all three are answered beside one
// exit of each other party. Without the verified caller its network is one
// party like any, and one of its exits is answered.
func TestFindProviders2PayoutRuleExemptsTheVerifiedCallersOwnExits(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		callerNetworkId := server.NewId()
		ownClientIds := map[server.Id]bool{}
		scores := []*ClientScore{}
		for range 3 {
			score := payoutDiversityTestProvider(ctx, callerNetworkId)
			ownClientIds[score.ClientId] = true
			scores = append(scores, score)
		}
		for range 3 {
			scores = append(scores, payoutDiversityTestProvider(ctx, server.NewId()))
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		find := func(verified bool) (ownCount int, total int) {
			t.Helper()
			args := &FindProviders2Args{Specs: []*ProviderSpec{{LocationId: &locationId}}}
			// the public route's find, which names no caller
			clientSession := testingCreateProviderSearchSession(ctx, nil)
			if verified {
				clientSession.Ctx = WithFindProviders2PayoutCaller(clientSession.Ctx, callerNetworkId)
			}
			result, err := FindProviders2(args, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			for _, provider := range result.Providers {
				if ownClientIds[provider.ClientId] {
					ownCount += 1
				}
			}
			return ownCount, len(result.Providers)
		}
		if ownCount, total := find(true); ownCount != 3 || total != 6 {
			t.Errorf("with the caller verified, the answer holds %d of its 3 own exits of %d, want 3 of 6", ownCount, total)
		}
		if ownCount, total := find(false); ownCount != 1 || total != 4 {
			t.Errorf("without the caller, the answer holds %d of its own exits of %d, want 1 of 4", ownCount, total)
		}
	})
}

// The caller the route verified is the payout rule's alone: the request
// filter, which answers a network's network-only exits to that network only,
// reads the session's caller, and a find over http names none. So the
// verified caller's network-only exits stay out of the answer, as they are out
// of any find that names no caller, while its public exits are no other party
// to the rule. The caller the session names, as in process, is answered both.
func TestFindProviders2PayoutCallerIsAnsweredNoNetworkOnlyExit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		callerNetworkId := server.NewId()
		networkOnlyClientIds := map[server.Id]bool{}
		scores := []*ClientScore{}
		for range 2 {
			score := payoutDiversityTestProvider(ctx, callerNetworkId)
			score.NetworkOnly = true
			networkOnlyClientIds[score.ClientId] = true
			scores = append(scores, score)
		}
		for range 2 {
			scores = append(scores, payoutDiversityTestProvider(ctx, callerNetworkId))
		}
		for range 2 {
			scores = append(scores, payoutDiversityTestProvider(ctx, server.NewId()))
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		find := func(clientSession *session.ClientSession) (networkOnlyCount int, total int) {
			t.Helper()
			args := &FindProviders2Args{Specs: []*ProviderSpec{{LocationId: &locationId}}}
			result, err := FindProviders2(args, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			for _, provider := range result.Providers {
				if networkOnlyClientIds[provider.ClientId] {
					networkOnlyCount += 1
				}
			}
			return networkOnlyCount, len(result.Providers)
		}
		// the public route's find, which names no caller
		verified := testingCreateProviderSearchSession(ctx, nil)
		verified.Ctx = WithFindProviders2PayoutCaller(verified.Ctx, callerNetworkId)
		if networkOnlyCount, total := find(verified); networkOnlyCount != 0 || total != 4 {
			t.Errorf("with the caller verified for the payout rule, the answer holds %d of its 2 network-only exits of %d, want 0 of 4", networkOnlyCount, total)
		}
		named := testingCreateProviderSearchSession(ctx, session.NewByJwt(callerNetworkId, server.NewId(), "payout-caller-network-only", false, false))
		if networkOnlyCount, total := find(named); networkOnlyCount != 2 || total != 6 {
			t.Errorf("with the caller named, the answer holds %d of its 2 network-only exits of %d, want 2 of 6", networkOnlyCount, total)
		}
	})
}

// Selector mode, which current connect windows send, knows the caller the
// route verified as legacy mode does. A window asks by client id for the exits
// it remembers, with its window destinations, so the rule holds those exits as
// it holds any (TestFindProviders2PayoutRuleHoldsTheNamedExitsOfARequestWithAWindow):
// three remembered exits of the caller's own network are each answered to the
// caller verified for the rule, as to the caller the session names, and only
// one of them to a find without a caller.
func TestFindProviders2SelectorModeExemptsTheVerifiedCallersNamedOwnExits(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		callerNetworkId := server.NewId()
		ownClientIds := map[server.Id]bool{}
		specs := []*ProviderSpec{}
		scores := []*ClientScore{}
		for range 3 {
			score := payoutDiversityTestProvider(ctx, callerNetworkId)
			ownClientIds[score.ClientId] = true
			specs = append(specs, &ProviderSpec{ClientId: &score.ClientId})
			scores = append(scores, score)
		}
		// the exit the window holds, of another party
		windowScore := payoutDiversityTestProvider(ctx, server.NewId())
		scores = append(scores, windowScore)
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		find := func(clientSession *session.ClientSession) (ownCount int) {
			t.Helper()
			args := &FindProviders2Args{
				Specs:              specs,
				WindowDestinations: [][]server.Id{{windowScore.ClientId}},
				Select:             capabilityTestSelect("ipv4", "any", 1, 0, 0, 0),
			}
			result, err := FindProviders2(args, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			for _, provider := range result.Providers {
				if ownClientIds[provider.ClientId] {
					ownCount += 1
				}
			}
			return ownCount
		}
		// the public route's find, which names no caller
		verified := testingCreateProviderSearchSession(ctx, nil)
		verified.Ctx = WithFindProviders2PayoutCaller(verified.Ctx, callerNetworkId)
		if ownCount := find(verified); ownCount != 3 {
			t.Errorf("with the caller verified for the payout rule, the selector-mode answer holds %d of the 3 own exits it names, want 3", ownCount)
		}
		named := testingCreateProviderSearchSession(ctx, session.NewByJwt(callerNetworkId, server.NewId(), "payout-caller-selector", false, false))
		if ownCount := find(named); ownCount != 3 {
			t.Errorf("with the caller named, the selector-mode answer holds %d of the 3 own exits it names, want 3", ownCount)
		}
		if ownCount := find(testingCreateProviderSearchSession(ctx, nil)); ownCount != 1 {
			t.Errorf("without the caller, the selector-mode answer holds %d of the 3 exits of its network it names, want 1", ownCount)
		}
	})
}

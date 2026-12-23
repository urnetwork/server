package handlers

// find-providers2's Quality pool over http, through the handlers the api
// serves, against the local test environment. The pool follows the plan of
// the network the request's credential names (owner, 2026-12-09: "The quality
// pool should not be allowed to be used by non-pro users. non-pro users only
// get speed pool. find providers 2 can enforce this in the api and just
// substitute speed for quality for non pro"): a quality request from a
// network on UR Pro, or on an Embed plan, takes the Quality native first, as
// before; one from any other network, or without a credential, takes the
// Speed native first.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A credential for a new client of a new network, the network on UR Pro or
// with Embed enabled as asked.
func qualityPoolRouteCredential(t testing.TB, ctx context.Context, pro bool, embed bool) string {
	t.Helper()
	network, user, device, client := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	// network names are unique
	networkName := fmt.Sprintf("quality-pool-route-%s", network)
	model.Testing_CreateNetwork(ctx, network, networkName, user)
	model.Testing_CreateDevice(ctx, network, device, client, "test", "test")
	if pro {
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddProTransferBalanceInTx(tx, ctx, network, 0, now.Add(-time.Hour), now.Add(24*time.Hour)))
		})
		if !model.UpdateProNetwork(ctx, network) {
			t.Fatal("the Pro fixture network does not read as Pro")
		}
	}
	if embed {
		model.Testing_EnableNetworkEmbed(ctx, network)
	}
	return "Bearer " + session.NewByJwt(network, user, networkName, false, false).Client(device, client).Testing_Sign()
}

// The client ids of a quality request for the fixture's location.
func qualityPoolRouteFind(t testing.TB, handler http.HandlerFunc, fixture *model.Testing_QualityPoolFixture, rankMode string, count int, authorization string) []server.Id {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler(recorder, findProviders2RouteRequest(
		fmt.Sprintf(`{"specs": [{"location_id": %q}], "rank_mode": %q, "count": %d, "force_count": true}`, fixture.LocationId.String(), rankMode, count),
		authorization,
	))
	if recorder.Code != http.StatusOK {
		t.Fatalf("find-providers2 answered %d: %q", recorder.Code, recorder.Body.String())
	}
	var result struct {
		Providers []struct {
			ClientId server.Id `json:"client_id"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("the answer is not the json result: %s (%q)", err, recorder.Body.String())
	}
	clientIds := []server.Id{}
	for _, provider := range result.Providers {
		clientIds = append(clientIds, provider.ClientId)
	}
	return clientIds
}

// A network without UR Pro gets Speed for quality, by name or by default; so
// does a request without a credential, or with one that does not verify, which
// is still answered, never refused. A network on UR Pro, or with Embed
// enabled, keeps Quality first.
func TestFindProviders2RouteQualityPoolFollowsThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture, restore := model.Testing_PublishQualityPoolFixture(ctx)
		defer restore()
		free := qualityPoolRouteCredential(t, ctx, false, false)
		pro := qualityPoolRouteCredential(t, ctx, true, false)
		embed := qualityPoolRouteCredential(t, ctx, false, true)

		for _, handler := range findProviders2RouteHandlers() {
			for _, c := range []struct {
				name          string
				authorization string
				rankMode      string
				want          server.Id
			}{
				{name: "free", authorization: free, rankMode: "quality", want: fixture.SpeedClientId},
				{name: "free, default rank mode", authorization: free, rankMode: "", want: fixture.SpeedClientId},
				{name: "no credential", authorization: "", rankMode: "quality", want: fixture.SpeedClientId},
				{name: "a credential that does not verify", authorization: "Bearer urn_not-a-key", rankMode: "quality", want: fixture.SpeedClientId},
				{name: "pro", authorization: pro, rankMode: "quality", want: fixture.QualityClientId},
				{name: "pro, default rank mode", authorization: pro, rankMode: "", want: fixture.QualityClientId},
				{name: "embed", authorization: embed, rankMode: "quality", want: fixture.QualityClientId},
			} {
				clientIds := qualityPoolRouteFind(t, handler, fixture, c.rankMode, 1, c.authorization)
				if len(clientIds) != 1 || clientIds[0] != c.want {
					t.Fatalf("%s: answered %v, want %s (quality %s, speed %s, online %s)",
						c.name, clientIds, c.want, fixture.QualityClientId, fixture.SpeedClientId, fixture.OnlineClientId)
				}
			}

			// a speed request without UR Pro borrows no Quality native: the
			// Online member comes before the Quality native, which is still an
			// online member; with UR Pro the Quality native is borrowed
			clientIds := qualityPoolRouteFind(t, handler, fixture, "speed", 3, free)
			if len(clientIds) != 3 || clientIds[0] != fixture.SpeedClientId || clientIds[1] != fixture.OnlineClientId || clientIds[2] != fixture.QualityClientId {
				t.Fatalf("free speed: answered %v, want speed, online, quality", clientIds)
			}
			clientIds = qualityPoolRouteFind(t, handler, fixture, "speed", 3, pro)
			if len(clientIds) != 3 || clientIds[0] != fixture.SpeedClientId || clientIds[1] != fixture.QualityClientId || clientIds[2] != fixture.OnlineClientId {
				t.Fatalf("pro speed: answered %v, want speed, quality, online", clientIds)
			}
		}
	})
}

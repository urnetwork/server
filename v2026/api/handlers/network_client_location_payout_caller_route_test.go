package handlers

// find-providers2's payout diversity rule over http, for a caller whose own
// network holds exits of the target: a request whose credential verifies hands
// the rule its network (model.WithFindProviders2PayoutCaller), so its own exits
// are no other party and all are answered; without a credential, or with one
// that does not verify, its network is one party like any.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Three exits of the caller's own network and three of others: all six are
// answered to the verified caller, and one of its own beside the three others
// without its credential.
func TestFindProviders2RouteExemptsTheVerifiedCallersOwnExits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network, user, device, client := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		networkName := fmt.Sprintf("payout-caller-route-%s", network)
		model.Testing_CreateNetwork(ctx, network, networkName, user)
		model.Testing_CreateDevice(ctx, network, device, client, "test", "test")
		authorization := "Bearer " + session.NewByJwt(network, user, networkName, false, false).Client(device, client).Testing_Sign()
		fixture := model.Testing_PublishOwnExitsFixture(ctx, network)
		own := map[server.Id]bool{}
		for _, clientId := range fixture.OwnClientIds {
			own[clientId] = true
		}

		for _, handler := range findProviders2RouteHandlers() {
			find := func(authorization string) (ownCount int, total int) {
				t.Helper()
				recorder := httptest.NewRecorder()
				handler(recorder, findProviders2RouteRequest(
					fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 6, "force_count": true}`, fixture.LocationId.String()),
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
				for _, provider := range result.Providers {
					if own[provider.ClientId] {
						ownCount += 1
					}
				}
				return ownCount, len(result.Providers)
			}
			if ownCount, total := find(authorization); ownCount != 3 || total != 6 {
				t.Fatalf("with its credential, the caller was answered %d of its 3 own exits of %d, want 3 of 6", ownCount, total)
			}
			for _, without := range []string{"", "Bearer urn_not-a-key"} {
				if ownCount, total := find(without); ownCount != 1 || total != 4 {
					t.Fatalf("with credential %q, the caller was answered %d of its own exits of %d, want 1 of 4", without, ownCount, total)
				}
			}
		}
	})
}

//go:build sidecar_pending

// The real route table with a sign-in minted before conversion and the
// membership token minted afterward. Only synthetic, unsubscribed accounts
// are used. No provider is contacted.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A legacy empty request stays a self request. The last Owner refusal must
// name the current Team, and the same person can leave once another owns it.
func TestConvertedTeamSelfDeletionThroughTheApi(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := router.Testing_WithIdempotencyPepper(t.Context(), []byte("synthetic-converted-team-deletion"))
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		networkId, userId := server.NewId(), server.NewId()
		name := "self-" + strings.ReplaceAll(networkId.String(), "-", "")[16:32]
		model.Testing_CreateNetwork(ctx, networkId, name, userId)
		earlier := session.NewByJwt(networkId, userId, name, false, false)
		legacy := "Bearer " + earlier.Testing_Sign()
		created, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, earlier))
		if err != nil || created == nil || created.Error != nil || created.MemberId == nil {
			t.Fatalf("convert: %+v %v", created, err)
		}
		reminted := "Bearer " + created.ByJwt
		apiRouter := router.NewRouter(ctx, Routes())
		for _, token := range []string{legacy, reminted} {
			w := serveScimTokenRoute(apiRouter, http.MethodPost, "/auth/network-delete", token, "")
			var response struct {
				DeletedNetworkId *server.Id `json:"deleted_network_id"`
				Error            *struct {
					Code            string    `json:"code"`
					TeamNetworkId   server.Id `json:"team_network_id"`
					TeamNetworkName string    `json:"team_network_name"`
				} `json:"error"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error == nil || response.DeletedNetworkId != nil ||
				response.Error.Code != "last_team_owner" || response.Error.TeamNetworkId != networkId || response.Error.TeamNetworkName != name {
				t.Fatalf("self request did not identify the current last Owner's Team: %d %s", w.Code, w.Body.String())
			}
			for _, request := range []struct{ method, path, body string }{
				{http.MethodGet, "/subscription/details?account_deletion=true", ""},
				{http.MethodPost, "/stripe/customer-portal?account_deletion=true", "{}"},
			} {
				w := serveScimTokenRoute(apiRouter, request.method, request.path, token, request.body)
				if w.Code != http.StatusForbidden {
					t.Fatalf("the account warning reached Team billing at %s: %d", request.path, w.Code)
				}
			}
		}
		otherId := server.NewId()
		model.Testing_CreateNetwork(ctx, server.NewId(), "second-"+otherId.String()[24:], otherId)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: networkId, UserId: otherId, Role: model.NetworkMemberRoleOwner})
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, *created.MemberId, model.NetworkMemberRoleMember))
		})
		confirmation, err := json.Marshal(map[string]any{"network_id": networkId, "network_name": name, "member_id": *created.MemberId})
		server.Raise(err)
		if w := serveScimTokenRoute(apiRouter, http.MethodPost, "/network/team-delete", reminted, string(confirmation)); w.Code != http.StatusForbidden {
			t.Fatalf("member Team deletion: %d %s", w.Code, w.Body.String())
		}
		if w := serveScimTokenRoute(apiRouter, http.MethodPost, "/auth/network-delete", legacy, string(confirmation)); w.Code != http.StatusBadRequest {
			t.Fatalf("self request accepted a Team target: %d %s", w.Code, w.Body.String())
		}
		if w := serveScimTokenRoute(apiRouter, http.MethodPost, "/auth/network-delete", legacy, "{}"); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatalf("member without a personal network could not delete their account: %d %s", w.Code, w.Body.String())
		}
		if model.IsNetworkDeleted(ctx, networkId) || model.GetNetworkTeam(ctx, networkId) == nil ||
			model.GetNetworkMemberOfUser(ctx, networkId, userId) != nil || model.GetNetworkMemberOfUser(ctx, networkId, otherId) == nil ||
			len(model.GetNetworkSignInsOfUser(ctx, userId, server.NowUtc())) != 0 {
			t.Fatal("self deletion changed the Team or created a replacement network for the deleted account")
		}
		// The surviving Owner separately confirms that same Team. The
		// Team deletion spares this person's own account and network.
		owner := model.ResolveNetworkSignIn(ctx, otherId, networkId, server.NowUtc())
		if owner == nil || owner.MemberId == nil {
			t.Fatal("the remaining Owner lost access")
		}
		token := "Bearer " + model.NewNetworkSignInByJwt(owner, false).Testing_Sign()
		body := map[string]any{"network_id": networkId, "network_name": name, "member_id": *owner.MemberId}
		key := server.NewId().String()
		submit := func() *httptest.ResponseRecorder {
			answer := httptest.NewRecorder()
			apiRouter.ServeHTTP(answer, idempotencyTestRequest(ctx, "/network/team-delete", token, key, body))
			return answer
		}
		if w := submit(); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatalf("confirmed Owner request failed: %d %s", w.Code, w.Body.String())
		}
		if !model.IsNetworkDeleted(ctx, networkId) || model.GetNetworkTeam(ctx, networkId) != nil ||
			len(model.GetNetworkSignInsOfUser(ctx, otherId, server.NowUtc())) != 1 {
			t.Fatal("the Owner's separate deletion missed the Team or removed the Owner")
		}
		if w := submit(); w.Code == http.StatusOK || w.Header().Get(router.IdempotentReplayedHeader) != "" {
			t.Fatal("a retired Team credential received a saved answer")
		}
	})
}

// A key shared by two different Team members remains two independent
// operations. In particular, the second person cannot see the first
// person's last Owner refusal, which may name a different Team.
func TestAccountDeletionKeysSeparateTeamMembers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := router.Testing_WithIdempotencyPepper(t.Context(), []byte("synthetic-member-deletion-retry"))
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		id, first, second := server.NewId(), server.NewId(), server.NewId()
		name := "isolation-" + id.String()[24:]
		model.Testing_CreateNetwork(ctx, id, name, first)
		model.Testing_CreateNetwork(ctx, server.NewId(), "second-"+second.String()[24:], second)
		created, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, session.NewByJwt(id, first, name, false, false)))
		if err != nil || created == nil || created.Error != nil {
			t.Fatalf("conversion: %+v %v", created, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: id, UserId: second, Role: model.NetworkMemberRoleOwner})
			server.Raise(err)
		})
		path := "/auth/network-delete"
		calls := 0
		handler := deletionTestRouter(t, path, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		})
		key := server.NewId().String()
		for _, userId := range []server.Id{first, second} {
			signIn := model.ResolveNetworkSignIn(ctx, userId, id, server.NowUtc())
			token := "Bearer " + model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()
			for i := range 2 {
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, idempotencyTestRequest(ctx, path, token, key, nil))
				replayed := answer.Header().Get(router.IdempotentReplayedHeader) == "true"
				if answer.Code != http.StatusOK || replayed != (i == 1) {
					t.Fatalf("member operation %d: status %d replayed %t", i, answer.Code, replayed)
				}
			}
		}
		if calls != 2 {
			t.Fatalf("expected one operation per member, got %d", calls)
		}
	})
}

//go:build sidecar_pending && sidecar_testhooks

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// The surviving Owner separately confirms that same Team. Its subscription
// search runs exactly once. Deleting the Team spares the Owner's own account.
func TestConfirmedTeamDeletionThroughTheApi(t *testing.T) {
	exerciseConvertedTeamSelfDeletion(t, func(t testing.TB, ctx context.Context, apiRouter http.Handler, owner *model.NetworkSignIn) {
		var searches atomic.Int32
		store := http.NewServeMux()
		store.HandleFunc("GET /v1/subscriptions/search", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("query") != "metadata['network_id']:'"+owner.NetworkId.String()+"'" {
				http.Error(w, "wrong network", http.StatusBadRequest)
				return
			}
			searches.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
		})
		restore := controller.Testing_UseStripeDeletionFixture(store)
		defer restore()
		token := "Bearer " + model.NewNetworkSignInByJwt(owner, false).Testing_Sign()
		body := map[string]any{"network_id": owner.NetworkId, "network_name": owner.NetworkName, "member_id": *owner.MemberId}
		key := server.NewId().String()
		submit := func() *httptest.ResponseRecorder {
			answer := httptest.NewRecorder()
			apiRouter.ServeHTTP(answer, idempotencyTestRequest(ctx, "/network/team-delete", token, key, body))
			return answer
		}
		if w := submit(); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatalf("confirmed Owner request failed: %d %s", w.Code, w.Body.String())
		}
		if !model.IsNetworkDeleted(ctx, owner.NetworkId) || model.GetNetworkTeam(ctx, owner.NetworkId) != nil ||
			len(model.GetNetworkSignInsOfUser(ctx, owner.UserId, server.NowUtc())) != 1 {
			t.Fatal("the Owner's separate deletion missed the Team or removed the Owner")
		}
		if w := submit(); w.Code == http.StatusOK || w.Header().Get(router.IdempotentReplayedHeader) != "" {
			t.Fatal("a retired Team credential received a saved answer")
		}
		if searches.Load() != 1 {
			t.Fatalf("expected one subscription search for the deleted Team, got %d", searches.Load())
		}
	})
}

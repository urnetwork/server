// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The route needs a personal network credential and an explicit boolean. The
// legacy guest claim is often absent, so also exercise a real guest account.
func TestTeamLaunchNoticeRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		const path = "/team-launch/notice"
		body := json.RawMessage(`{"notify":true}`)
		fixture.call(t, http.MethodPost, path, "", body, http.StatusUnauthorized, nil)
		fixture.call(t, http.MethodPost, path, fixture.key(), body, http.StatusForbidden, nil)
		_, client := fixture.mintClient(t, fixture.root(), nil)
		fixture.call(t, http.MethodPost, path, "Bearer "+client, body, http.StatusForbidden, nil)

		request := func(token string, notify bool, refusal string) {
			t.Helper()
			var result model.TeamLaunchNoticeResult
			fixture.call(t, http.MethodPost, path, token, model.TeamLaunchNoticeArgs{Notify: notify}, http.StatusOK, &result)
			if refusal == "" {
				if result.Error != nil || result.Notify == nil || *result.Notify != notify {
					t.Fatalf("request %t returned %+v, refusal %+v", notify, result.Notify, result.Error)
				}
			} else if result.Error == nil || result.Error.Code != refusal || result.Error.Message == "" || result.Notify != nil {
				t.Fatalf("expected %s, got %+v", refusal, result.Error)
			}
		}
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{})()
		request(fixture.root(), true, "off")
		request(fixture.root(), false, "")
		closeEnrollment := model.Testing_SetReengagementConfig(&model.ReengagementConfig{
			Outbound: model.ReengagementOutboundConfig{TeamLaunchNotice: "open"},
		})
		guest, user := server.NewId(), server.NewId()
		model.Testing_CreateGuestNetwork(ctx, guest, "guest-notice", user)
		guestToken := session.NewByJwt(guest, user, "guest-notice", false, false).Testing_Sign()
		request("Bearer "+guestToken, true, "guest")
		for _, bad := range []string{
			"null", "{}", "true", "[]", `{"notify":null}`, `{"Notify":true}`,
			`{"notify":0}`, `{"notify":"true"}`, `{"notify":true,"notify":false}`,
			`{"notify":false,"notify":true}`, `{"notify":true,"address":"do-not-echo"}`,
		} {
			response := fixture.serve(http.MethodPost, path, fixture.root(), json.RawMessage(bad))
			if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "do-not-echo") {
				t.Fatalf("invalid request returned %d %s", response.Code, response.Body.String())
			}
		}
		if got := model.CountAccountActionAttempts(ctx, fixture.networkId, model.AccountActionTeamLaunchNotice, time.Time{}, 1); got != 0 {
			t.Fatal("a refused or empty request consumed the budget")
		}
		request(fixture.root(), true, "")
		request(fixture.root(), true, "")
		closeEnrollment()
		request(fixture.root(), true, "off")
		request(fixture.root(), false, "")
	})
}

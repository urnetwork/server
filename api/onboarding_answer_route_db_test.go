package api

// The outbound answer page's routes end to end through the router the API
// serves, against the database: a launch link is read without saving, and the
// page's two buttons save on a POST with no sign-in
// (controller/reengagement_outbound_answer.go). ur.io's page is written to
// these answers, so each is compared whole.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/router"
)

func TestOnboardingAnswerRoutes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{Enabled: true})()
		apiRouter := router.NewRouter(ctx, Routes())

		now := server.NowUtc()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-answer-route-"+networkId.String(), server.NewId())
		if !model.StartNetworkReengagement(ctx, &model.NetworkReengagement{
			NetworkId: networkId, Stream: reengagement.StreamOutbound, StartedAt: now.Add(-time.Hour), NextStep: reengagement.StepTeamFollow,
		}, now, now) {
			t.Fatal("no Team episode")
		}
		tokenOf := func(flowStep string) string {
			token, err := onboarding.NewToken(&onboarding.TokenClaims{NetworkId: networkId, Step: onboarding.SlugFeedback, FlowStep: flowStep, ExpiresAt: now.Add(time.Hour).Unix()})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		token := tokenOf(onboarding.StepTm1)
		serve := func(method string, path string, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "198.51.100.43:4000"
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			apiRouter.ServeHTTP(w, r)
			return w
		}
		require := func(method string, path string, body string, want string) {
			t.Helper()
			if w := serve(method, path, body); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
				t.Errorf("%s %s %s: %d %s, want %s", method, strings.ReplaceAll(path, token, "<token>"), strings.ReplaceAll(body, token, "<token>"), w.Code, w.Body.String(), want)
			}
		}
		requireSaved := func(what string, answer string) {
			t.Helper()
			if row := model.GetNetworkReengagement(ctx, networkId); row == nil || row.Reason != answer {
				t.Errorf("%s: %+v, want the answer %q", what, row, answer)
			}
		}
		link := "/onboarding/feedback/" + token + "?job=agents"
		answerBody := `{"token":"` + token + `","answer":"agents"}`
		callBody := `{"token":"` + token + `"}`

		// a scanner: it opens the link again and again, and follows what else a
		// GET can reach
		for range 2 {
			require(http.MethodGet, link, "", `{"ok":true,"step":"feedback","answer":"agents","follow_up":"product"}`)
		}
		for _, path := range []string{"/onboarding/answer", "/onboarding/answer/call"} {
			if w := serve(http.MethodGet, path+"?token="+token+"&answer=agents", ""); w.Code == http.StatusOK {
				t.Errorf("GET %s answered %s", path, w.Body.String())
			}
			for _, body := range []string{"", "null", "{", `"agents"`} {
				if w := serve(http.MethodPost, path, body); w.Code != http.StatusBadRequest {
					t.Errorf("POST %s with body %q: %d", path, body, w.Code)
				}
			}
			require(http.MethodPost, path, "{}", `{"ok":false,"error":"invalid"}`)
		}
		requireSaved("a scanner", "")

		require(http.MethodPost, "/onboarding/answer", answerBody, `{"ok":true,"answer":"agents","follow_up":"product","call_available":true}`)
		requireSaved("a press", "agents")
		require(http.MethodGet, link, "", `{"ok":true,"step":"feedback","answer":"agents","follow_up":"product","answer_saved":true}`)
		for range 2 {
			require(http.MethodPost, "/onboarding/answer/call", callBody, `{"ok":true}`)
		}
		if asked := model.CountOnboardingEvents(ctx, networkId, model.EventReengageOutboundCallAsked); asked != 1 {
			t.Errorf("%d call events", asked)
		}

		// The second launch contract is deliberately stricter. The browser
		// shows the signed locale and must echo the saved choice separately.
		current, err := onboarding.NewToken(&onboarding.TokenClaims{
			NetworkId: networkId, Step: onboarding.SlugFeedback, FlowStep: onboarding.StepTm1,
			ExpiresAt: now.Add(time.Hour).Unix(), AnswerVersion: onboarding.TeamAnswerVersion,
			AnswerLocale: "ar", TeamEpisode: model.GetNetworkReengagement(ctx, networkId).Episode,
		})
		server.Raise(err)
		token = current
		currentBody := `{"token":"` + current + `","answer":"bill"}`
		require(http.MethodGet, "/onboarding/feedback/"+current+"?job=bill", "",
			`{"ok":true,"step":"feedback","answer":"bill","follow_up":"general","answer_saved":true,"answer_version":"team-2","locale":"ar"}`)
		require(http.MethodPost, "/onboarding/answer/call", currentBody, `{"ok":false,"error":"invalid"}`)
		require(http.MethodPost, "/onboarding/answer/call", `{"token":"`+current+`"}`, `{"ok":false,"error":"invalid"}`)
		require(http.MethodPost, "/onboarding/answer", `{"token":"`+current+`","answer":"files"}`, `{"ok":false,"error":"invalid"}`)
		requireSaved("wrong version or mismatched consent", "agents")
		require(http.MethodPost, "/onboarding/answer", currentBody, `{"ok":true,"answer":"bill","follow_up":"general","call_available":true}`)
		require(http.MethodPost, "/onboarding/answer/call", currentBody, `{"ok":true}`)
		requireSaved("versioned press", "bill")

		model.ExitNetworkReengagement(ctx, networkId, reengagement.ExitDone, now)
		require(http.MethodPost, "/onboarding/answer", strings.Replace(answerBody, "agents", "files", 1), `{"ok":false,"error":"ended"}`)
		require(http.MethodPost, "/onboarding/answer/call", callBody, `{"ok":false,"error":"ended"}`)
		requireSaved("a press after the end", "bill")

		// past the address's budget each POST answers 429 and says when to retry
		spent := `{"token":"` + tokenOf(onboarding.StepR2) + `","answer":"agents"}`
		for range model.OnboardingTokenAddressLimit {
			serve(http.MethodPost, "/onboarding/answer", spent)
		}
		for _, path := range []string{"/onboarding/answer", "/onboarding/answer/call"} {
			if w := serve(http.MethodPost, path, answerBody); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
				t.Errorf("POST %s past the budget: %d, Retry-After %q", path, w.Code, w.Header().Get("Retry-After"))
			}
		}
	})
}

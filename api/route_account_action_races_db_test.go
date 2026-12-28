package api

// Integrity lives in the model, not the key (CODESTYLE.md, "Idempotent API
// requests"): two requests sent together that each spend one attempt of a
// budget with room for one leave the budget at its limit, however they
// arrive. Each of the routes these tests send read its budget in a
// transaction or a check of its own and recorded its attempt in another, or
// in the same one with no lock, so two requests sent together both read room
// for one and both passed (idempotency decisions, item 50). Now each spend
// takes the budget's lock before it reads the budget, and the second reads
// what the first recorded. Here, and in route_sign_in_budget_races_db_test.go
// and route_device_add_races_db_test.go.
//
// The requests are parked where they record their attempt, on a lock the
// test holds (accountActionRaceTestServeTogether): without the budget's lock
// both have read the budget and park there; with it the first parks there
// holding the budget's lock, and the second waits behind it, in the database
// or, for a budget with a process lock too, in this process. These go
// through the real router and the existing seams, so they also run against
// the server before the change, where both requests pass.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The words of a refusal by an account action budget
// (model.maxAccountActionAttemptsError).
const accountActionRaceTestRefusal = "maximum number of attempts for "

// Serves each request in its own goroutine, all parked at their inserts into
// table together, and returns their answers in order. A request that waits on
// an account action budget's process lock counts as parked
// (model.Testing_AccountActionBudgetsLockWait).
func accountActionRaceTestServeTogether(
	t testing.TB,
	ctx context.Context,
	table string,
	requests []func() *httptest.ResponseRecorder,
) []*httptest.ResponseRecorder {
	t.Helper()
	var processWaits atomic.Int64
	model.Testing_AccountActionBudgetsLockWait = func() {
		processWaits.Add(1)
	}
	defer func() {
		model.Testing_AccountActionBudgetsLockWait = nil
	}()
	answers := make([]*httptest.ResponseRecorder, len(requests))
	served := []func(){}
	for i, request := range requests {
		served = append(served, func() {
			answers[i] = request()
		})
	}
	defer idempotencyMessageTestPauseInserts(t, ctx, table)()
	idempotencyMessageTestRunTogetherWaitingInProcess(
		t,
		ctx,
		idempotencyMessageTestHoldInserts(ctx),
		served,
		func() int {
			return int(processWaits.Load())
		},
	)
	return answers
}

// A client of the fixture's network, and its token.
func (self *routeAccessDbFixture) accountActionRaceTestClient(t testing.TB) (server.Id, string) {
	t.Helper()
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(self.ctx, self.networkId, deviceId, clientId, "reporter", "reporter")
	clientJwt := session.NewByJwt(self.networkId, self.userId, self.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
	return clientId, "Bearer " + clientJwt
}

// Two copies of each request that spends a budget of
// model.CheckAndRecordAccountActionRateLimit, sent together with one attempt
// left: one passes the budget, the other is refused by it, and the budget
// holds its limit. Each copy used to count the attempts in a snapshot taken
// before the other recorded, and both passed. The budgets: the account's
// block reports, the reporting client's ping reports, the account's latency
// reports, and the account's store purchase verifies, which the verify routes
// spend first (controller.CheckVerifyPurchaseRateLimit; past it each calls its
// store, so the check is sent here as those routes make it).
func TestRateLimitedRequestsSentTogetherKeepTheirBudgets(t *testing.T) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		// a block report is placed by its caller's address, and the test config has no database of its own
		server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
		publicKey, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		// answers the refusal, "" for a request that passed the budget
		reportRefusal := func(route string) func(answer *httptest.ResponseRecorder) string {
			return func(answer *httptest.ResponseRecorder) string {
				result := decodeIdempotencyTestAnswer[struct {
					Error string `json:"error"`
				}](t, route, answer)
				return result.Error
			}
		}
		cases := []struct {
			name string
			// the budget's id: the account, or the reporting client
			clientBudget bool
			action       string
			limit        int
			send         func(fixture *routeAccessDbFixture, clientAuthorization string) *httptest.ResponseRecorder
			refusal      func(answer *httptest.ResponseRecorder) string
		}{
			{
				name:   "block report",
				action: model.AccountActionExtenderBlockReport,
				limit:  controller.ExtenderBlockReportRateLimit,
				send: func(fixture *routeAccessDbFixture, clientAuthorization string) *httptest.ResponseRecorder {
					return fixture.serve(http.MethodPost, "/network/extender-block-report", clientAuthorization, map[string]any{
						"public_key_hex": hex.EncodeToString(publicKey),
					})
				},
				refusal: reportRefusal("/network/extender-block-report"),
			},
			{
				name:         "ping report",
				clientBudget: true,
				action:       model.AccountActionExtenderPingReport,
				limit:        controller.DefaultExtenderPingReportSettings().RateLimit,
				send: func(fixture *routeAccessDbFixture, clientAuthorization string) *httptest.ResponseRecorder {
					return fixture.serve(http.MethodPost, "/network/ping-report", clientAuthorization, map[string]any{
						"pings": []map[string]any{{"pinger_kind": "provider"}},
					})
				},
				refusal: reportRefusal("/network/ping-report"),
			},
			{
				name:   "latency report",
				action: model.AccountActionExtenderLatencyReport,
				limit:  controller.DefaultExtenderLatencyReportSettings().RateLimit,
				send: func(fixture *routeAccessDbFixture, clientAuthorization string) *httptest.ResponseRecorder {
					return fixture.serve(http.MethodPost, "/network/extender-latency", clientAuthorization, map[string]any{
						"attestations": []map[string]any{{"extender_public_key_hex": hex.EncodeToString(publicKey)}},
					})
				},
				refusal: reportRefusal("/network/extender-latency"),
			},
			{
				name:   "store purchase verify",
				action: model.AccountActionVerifyStorePurchase,
				limit:  model.AccountActionVerifyStorePurchaseWindowLimit,
				send: func(fixture *routeAccessDbFixture, clientAuthorization string) *httptest.ResponseRecorder {
					clientSession := session.NewLocalClientSession(ctx, "198.51.100.42:4000", session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false))
					defer clientSession.Cancel()
					answer := httptest.NewRecorder()
					if err := controller.CheckVerifyPurchaseRateLimit(clientSession); err != nil {
						answer.WriteString(err.Error())
					}
					return answer
				},
				refusal: func(answer *httptest.ResponseRecorder) string {
					return answer.Body.String()
				},
			},
		}
		for _, c := range cases {
			fixture := newRouteAccessDbFixture(t, ctx)
			clientId, clientAuthorization := fixture.accountActionRaceTestClient(t)
			budgetId := fixture.userId
			if c.clientBudget {
				budgetId = clientId
			}
			idempotencyMessageTestSpend(ctx, budgetId, c.action, c.limit-1)

			answers := accountActionRaceTestServeTogether(t, ctx, "network_user_action_attempt", []func() *httptest.ResponseRecorder{
				func() *httptest.ResponseRecorder {
					return c.send(fixture, clientAuthorization)
				},
				func() *httptest.ResponseRecorder {
					return c.send(fixture, clientAuthorization)
				},
			})

			passed := 0
			refused := 0
			for _, answer := range answers {
				switch refusal := c.refusal(answer); {
				case refusal == "":
					passed += 1
				case strings.Contains(refusal, accountActionRaceTestRefusal):
					refused += 1
				default:
					t.Fatalf("%s: a copy was answered %d %s", c.name, answer.Code, answer.Body.String())
				}
			}
			attempts := idempotencyMessageTestAttempts(ctx, budgetId, c.action)
			// every budget's case runs and reports
			if passed != 1 || refused != 1 || attempts != c.limit {
				t.Errorf(
					"%s: two copies sent together with one attempt left: %d passed the budget, %d refused by it, %d attempts, want 1, 1 and the limit %d",
					c.name,
					passed,
					refused,
					attempts,
					c.limit,
				)
			}
		}
	})
}

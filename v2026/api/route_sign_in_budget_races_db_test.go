package api

// Two changes of an account's sign-in methods sent together, with one change
// left of the day's budget, spend it once (idempotency decisions, item 50;
// route_account_action_races_db_test.go says how the requests are parked).
// Each add and removal read the budget in a check of its own and recorded its
// attempt in another transaction, so both read room for one and both passed.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// Two sign-ins added together, an email and a phone, with one add left of the
// account's day: one is added, the other refused by the budget, and the day
// holds its five adds. Each add used to read the budget before either
// recorded, and both were added, a sixth add in the day.
func TestAddAuthsSentTogetherKeepTheDayBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		// the account signs in with a wallet, so an email and a phone are
		// both new to it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, fixture.userId))
		})
		model.Testing_AddWalletAuth(ctx, fixture.userId, model.SOL.String(), "race-wallet-sol-"+fixture.networkId.String())
		idempotencyMessageTestSpend(ctx, fixture.userId, model.AccountActionAddAuth, model.AccountActionAddAuthDailyLimit-1)

		bodies := []map[string]any{
			{"user_auth": fmt.Sprintf("added-%s@example.com", fixture.networkId), "password": "race-test-password-1"},
			{"user_auth": "+1 609 555 0142", "password": "race-test-password-2"},
		}
		requests := []func() *httptest.ResponseRecorder{}
		for _, body := range bodies {
			requests = append(requests, func() *httptest.ResponseRecorder {
				return fixture.serve(http.MethodPost, "/auth/add-auth", fixture.root(), body)
			})
		}
		answers := accountActionRaceTestServeTogether(t, ctx, "network_user_action_attempt", requests)

		added := 0
		refused := 0
		for _, answer := range answers {
			result := decodeIdempotencyTestAnswer[model.AddAuthMethodResult](t, "/auth/add-auth", answer)
			switch {
			case result.Error == nil:
				added += 1
			case strings.Contains(result.Error.Message, accountActionRaceTestRefusal+"adding a sign-in method"):
				refused += 1
			default:
				t.Fatalf("an add was refused for another reason: %s", answer.Body.String())
			}
		}
		attempts := idempotencyMessageTestAttempts(ctx, fixture.userId, model.AccountActionAddAuth)
		stored := idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_auth_password WHERE user_id = $1`, fixture.userId)
		if added != 1 || refused != 1 || attempts != model.AccountActionAddAuthDailyLimit || stored != 1 {
			t.Fatalf(
				"two adds sent together with one add left: %d added, %d refused by the budget, %d attempts, %d sign-ins stored, want 1, 1, %d and 1",
				added,
				refused,
				attempts,
				stored,
				model.AccountActionAddAuthDailyLimit,
			)
		}
	})
}

// Two sign-ins removed together, the account's two wallets, with one removal
// left of the account's day: one is removed, the other refused by the budget,
// and the day holds its five removals. Each removal used to read the budget
// before either recorded, and both were removed, a sixth removal in the day.
func TestRemoveAuthsSentTogetherKeepTheDayBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		// the email and two wallets: either wallet can go, and both can
		model.Testing_AddWalletAuth(ctx, fixture.userId, model.SOL.String(), "race-wallet-sol-"+fixture.networkId.String())
		model.Testing_AddWalletAuth(ctx, fixture.userId, model.TAO.String(), "race-wallet-tao-"+fixture.networkId.String())
		idempotencyMessageTestSpend(ctx, fixture.userId, model.AccountActionRemoveAuth, model.AccountActionRemoveAuthDailyLimit-1)

		requests := []func() *httptest.ResponseRecorder{}
		for _, authType := range []string{model.AuthTypeSolana, model.AuthTypeBittensor} {
			requests = append(requests, func() *httptest.ResponseRecorder {
				return fixture.serve(http.MethodPost, "/auth/remove-auth", fixture.root(), map[string]any{"auth_type": authType})
			})
		}
		answers := accountActionRaceTestServeTogether(t, ctx, "network_user_action_attempt", requests)

		removed := 0
		refused := 0
		for _, answer := range answers {
			result := decodeIdempotencyTestAnswer[controller.RemoveAuthResult](t, "/auth/remove-auth", answer)
			switch {
			case result.Error == nil:
				removed += 1
			case strings.Contains(result.Error.Message, accountActionRaceTestRefusal+"removing a sign-in method"):
				refused += 1
			default:
				t.Fatalf("a removal was refused for another reason: %s", answer.Body.String())
			}
		}
		attempts := idempotencyMessageTestAttempts(ctx, fixture.userId, model.AccountActionRemoveAuth)
		wallets := idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_auth_wallet WHERE user_id = $1`, fixture.userId)
		if removed != 1 || refused != 1 || attempts != model.AccountActionRemoveAuthDailyLimit || wallets != 1 {
			t.Fatalf(
				"two removals sent together with one removal left: %d removed, %d refused by the budget, %d attempts, %d wallets left, want 1, 1, %d and 1",
				removed,
				refused,
				attempts,
				wallets,
				model.AccountActionRemoveAuthDailyLimit,
			)
		}
	})
}

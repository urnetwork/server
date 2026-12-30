package api

import (
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// An API key acts as the network but is not its owner: it removes no sign-in
// method, and its refusal spends nothing of the owner's day. The network's own
// sign-in then removes the same method.
func TestRemoveAuthRefusesAnApiKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		// the email and a wallet: either can go
		model.Testing_AddWalletAuth(ctx, fixture.userId, model.SOL.String(), "key-wallet-sol-"+fixture.networkId.String())
		requireSignIns := func(when string, passwords int, wallets int) {
			t.Helper()
			storedPasswords := idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_auth_password WHERE user_id = $1`, fixture.userId)
			storedWallets := idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_auth_wallet WHERE user_id = $1`, fixture.userId)
			if storedPasswords != passwords || storedWallets != wallets {
				t.Fatalf("%s: %d email and %d wallet sign-ins, want %d and %d", when, storedPasswords, storedWallets, passwords, wallets)
			}
		}

		for _, authType := range []string{model.AuthTypeSolana, "email"} {
			var refused controller.RemoveAuthResult
			fixture.call(t, http.MethodPost, "/auth/remove-auth", fixture.key(), map[string]any{"auth_type": authType}, http.StatusOK, &refused)
			if refused.Error == nil || refused.Error.Message != "Only the network's own sign-in can remove a sign-in method." {
				t.Fatalf("an api key's removal of %s = %+v", authType, refused.Error)
			}
			requireSignIns("after an api key's removal of "+authType, 1, 1)
		}
		if attempts := idempotencyMessageTestAttempts(ctx, fixture.userId, model.AccountActionRemoveAuth); attempts != 0 {
			t.Fatalf("an api key's removals spent %d of the owner's day", attempts)
		}

		var removed controller.RemoveAuthResult
		fixture.call(t, http.MethodPost, "/auth/remove-auth", fixture.root(), map[string]any{"auth_type": model.AuthTypeSolana}, http.StatusOK, &removed)
		if removed.Error != nil {
			t.Fatalf("the owner's removal = %+v", removed.Error)
		}
		requireSignIns("after the owner's removal", 1, 0)
	})
}

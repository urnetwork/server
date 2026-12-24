package model

// Root-cause tests for testing addresses through the signed-in routes that
// refuse an address another account holds (auth_address_lookup.go), and the
// helpers the other lookup tests share.
//
// Adding an email sign-in refused an address another account holds, and
// recorded its budget only for a success, so one signed-in account could ask
// about any number of addresses. This runs that pattern through AddAuth with
// the production limits, using only what AddAuth had before the fix, so it
// fails there: every address answers that another account holds it.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Addresses held by other accounts that one account names in a run: more than
// twice the account's budget.
const addressLookupTestRun = 12

// A signed-in session of the account at a documentation address.
func addressLookupTestSession(ctx context.Context, clientAddress string, networkId server.Id, userId server.Id) *session.ClientSession {
	return session.NewLocalClientSession(ctx, clientAddress, &session.ByJwt{NetworkId: networkId, UserId: userId})
}

// The email of a new account with a verified email sign-in: an address
// another account holds.
func addressLookupTestHeldEmail(t testing.TB, ctx context.Context) string {
	t.Helper()
	_, _, userAuth := emailChangeTestNetwork(t, ctx)
	return userAuth
}

// Adds an email sign-in for an address and reports whether the account's
// lookup budget refused it. Any answer other than that another account holds
// the address fails the test.
func addAuthLookupRefused(t testing.TB, clientSession *session.ClientSession, userAuth string) bool {
	t.Helper()
	password := "add-auth-lookup-password"
	result, err := AddAuth(AddAuthMethod{UserAuth: &userAuth, Password: &password}, clientSession)
	if err != nil || result == nil || result.Error == nil {
		t.Fatalf("adding %s: %+v %v, want a refusal", userAuth, result, err)
	}
	switch message := result.Error.Message; {
	case strings.Contains(message, "already exists for a different user"):
		return false
	case strings.HasPrefix(message, "This account has named too many"):
		return true
	default:
		t.Fatalf("adding %s: %q, want the in-use answer or the account's lookup refusal", userAuth, message)
		return false
	}
}

// One account adds one address after another that other accounts hold as
// email sign-ins. AddAuth answers that each belongs to a different user for
// the account's budget of them, then refuses every one with the account's
// lookup refusal. Before, every address answered.
func TestAddAuthLookupsOfManyAddressesAreRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId, _ := emailChangeTestNetwork(t, ctx)
		clientSession := addressLookupTestSession(ctx, "198.51.100.40:40001", networkId, userId)
		defer clientSession.Cancel()

		firstRefused := 0
		for i := 1; i <= addressLookupTestRun; i += 1 {
			refused := addAuthLookupRefused(t, clientSession, addressLookupTestHeldEmail(t, ctx))
			switch {
			case refused && firstRefused == 0:
				firstRefused = i
			case !refused && firstRefused != 0:
				t.Fatalf("address %d answered after address %d was refused", i, firstRefused)
			}
		}
		if firstRefused == 0 {
			t.Fatalf("all %d addresses that other accounts hold answered that a different user holds them", addressLookupTestRun)
		}
		if firstRefused == 1 {
			t.Fatal("the account's first address was refused")
		}
	})
}

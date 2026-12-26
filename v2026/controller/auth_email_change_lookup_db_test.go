package controller

// The root cause through the email change route (model/auth_address_lookup.go):
// POST /auth/email-change answered email_in_use for an address another account
// signs in with before it spent any budget, so one signed-in account could
// test any number of addresses. This runs that pattern through the route with
// the production settings, using only what the route had before the fix, so it
// fails there: every address answers email_in_use.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Addresses held by other accounts that one account names: more than twice
// the account's budget.
const authEmailChangeLookupTestRun = 12

// One account names one address after another that other accounts sign in
// with. The route answers email_in_use for the account's budget of them, then
// rate_limited with a Retry-After for every later one, and the same for a free
// address, so past the budget the answer tells nothing. No code is sent.
func TestAuthEmailChangeLookupsOfManyAddressesAreRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "emaillookup-"+networkId.String(), userId)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
		clientSession.ClientAddress = "198.51.100.60:40001"
		settings := model.DefaultEmailChangeSettings()
		sender := &emailChangeTestSender{}
		change := func(newEmail string) *AuthEmailChangeError {
			t.Helper()
			result, err := authEmailChange(&AuthEmailChangeArgs{NewEmail: newEmail}, clientSession, settings, sender)
			if err != nil || result == nil || result.Error == nil {
				t.Fatalf("the change to %s: %+v %v, want a refusal", newEmail, result, err)
			}
			return result.Error
		}
		uniqueEmail := func(prefix string) string {
			id := strings.ReplaceAll(server.NewId().String(), "-", "")
			return prefix + "-" + id[len(id)-16:] + "@example.com"
		}
		heldEmail := func() string {
			heldNetworkId := server.NewId()
			return model.Testing_CreateNetwork(ctx, heldNetworkId, "emailheld-"+heldNetworkId.String(), server.NewId())
		}

		firstRefused := 0
		var lastRefusal *AuthEmailChangeError
		for i := 1; i <= authEmailChangeLookupTestRun; i += 1 {
			refusal := change(heldEmail())
			switch {
			case refusal.Code == AuthEmailChangeErrorCodeEmailInUse && firstRefused == 0:
			case refusal.Code == AuthEmailChangeErrorCodeRateLimited && 0 < refusal.RetryAfterSeconds:
				if firstRefused == 0 {
					firstRefused = i
				}
				lastRefusal = refusal
			default:
				t.Fatalf("address %d: %+v, want email_in_use until the budget is spent, then rate_limited with a wait", i, refusal)
			}
		}
		if firstRefused == 0 {
			t.Fatalf("all %d addresses that other accounts sign in with answered email_in_use", authEmailChangeLookupTestRun)
		}
		if firstRefused == 1 {
			t.Fatal("the account's first address was refused")
		}

		if refusal := change(uniqueEmail("free")); *refusal != *lastRefusal {
			t.Fatalf("a free address past the budget: %+v, want the same refusal as a held one %+v", refusal, lastRefusal)
		}
		if len(sender.sends) != 0 {
			t.Fatalf("%d codes sent, want none", len(sender.sends))
		}
	})
}

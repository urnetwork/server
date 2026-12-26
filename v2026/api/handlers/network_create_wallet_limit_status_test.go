package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A wallet sign-up over its address budget is refused as a seed-phrase sign-up
// over it is, on the wire: HTTP 429 with the same plain-text body and a
// Retry-After, also for a request with `result_errors`, which the apps send
// on every wallet sign-up. Every app already shows this refusal on its
// sign-up screens, so wallet sign-ups need no new client to read it.
//
// WITNESS: fails before wallet sign-ups spend the address budget (HTTP 200,
// the account is made).
func TestWalletSignupOverItsAddressBudgetAnswersAsSeedphraseSignup(t *testing.T) {
	for _, chain := range handlerWalletChains {
		t.Run(chain.name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := context.Background()

				// spend the address bucket's budget from another address of it
				primer := session.NewLocalClientSession(ctx, statusTestSameBucketAddress, nil)
				defer primer.Cancel()
				for i := 0; i < model.NetworkCreateDailyLimit; i += 1 {
					if err := model.CheckNetworkCreateRateLimit(ctx, primer); err != nil {
						t.Fatalf("priming create attempt %d was refused: %v", i+1, err)
					}
				}

				seedphrase := httptest.NewRecorder()
				NetworkCreate(seedphrase, networkCreateRequest(t, statusTestClientAddress, model.NetworkCreateArgs{
					Terms: true,
				}))
				if seedphrase.Code != http.StatusTooManyRequests {
					t.Fatalf("seed-phrase signup over the address budget: HTTP %d (%q), want 429", seedphrase.Code, strings.TrimSpace(seedphrase.Body.String()))
				}

				wallet := httptest.NewRecorder()
				NetworkCreate(wallet, networkCreateRequest(t, statusTestClientAddress, model.NetworkCreateArgs{
					NetworkName:  "walletbudget-" + chain.name,
					Terms:        true,
					WalletAuth:   freshWalletAuth(t, ctx, chain.newSigner(t)),
					ResultErrors: true,
				}))
				body := strings.TrimSpace(wallet.Body.String())
				if wallet.Code != http.StatusTooManyRequests {
					t.Fatalf("%s wallet signup over the address budget: HTTP %d (%q), want the seed-phrase signup's 429", chain.name, wallet.Code, body)
				}
				assertRateLimitBody(t, wallet, "wallet")
				if want := strings.TrimSpace(seedphrase.Body.String()); body != want {
					t.Fatalf("%s wallet signup refusal body = %q, want the seed-phrase signup's %q", chain.name, body, want)
				}
				if got, want := wallet.Header().Get("Content-Type"), seedphrase.Header().Get("Content-Type"); got != want {
					t.Fatalf("%s wallet signup refusal Content-Type = %q, want the seed-phrase signup's %q", chain.name, got, want)
				}
			})
		})
	}
}

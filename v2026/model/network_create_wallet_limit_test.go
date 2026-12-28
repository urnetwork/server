// Pins the source budgets of a wallet sign-up (CheckWalletNetworkCreateRateLimit):
// the address budget and the source network budget a seed-phrase sign-up
// spends, shared with it.
package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A unique network name for the i-th wallet sign-up of a test, from the
// random tail of a new id: a name one edit from a taken one is not available
// (checkNetworkNameAvailability), and ids made together share their head.
func walletSignupNetworkName(i int) string {
	id := strings.ReplaceAll(server.NewId().String(), "-", "")
	return fmt.Sprintf("walletsignup%d-%s", i, id[len(id)-16:])
}

// A wallet sign-up from clientSession with signer's wallet, over a freshly
// issued and signed challenge, the i-th of a test.
func walletSignupCreate(
	t testing.TB,
	ctx context.Context,
	clientSession *session.ClientSession,
	signer acceptanceWalletSigner,
	i int,
) (*NetworkCreateResult, error) {
	t.Helper()
	return NetworkCreate(NetworkCreateArgs{
		NetworkName: walletSignupNetworkName(i),
		Terms:       true,
		WalletAuth:  signedAcceptanceWalletChallenge(t, ctx, signer),
	}, clientSession)
}

func mustWalletSignupCreate(
	t testing.TB,
	ctx context.Context,
	clientSession *session.ClientSession,
	signer acceptanceWalletSigner,
	i int,
	what string,
) {
	t.Helper()
	result, err := walletSignupCreate(t, ctx, clientSession, signer, i)
	if err != nil {
		t.Fatalf("%s was refused: %v", what, err)
	}
	if result.Error != nil {
		t.Fatalf("%s failed: %s", what, result.Error.Message)
	}
	if result.Network == nil || result.Network.ByJwt == nil {
		t.Fatalf("%s returned %+v, want a signed-in network", what, result)
	}
}

func networkRowCount(t testing.TB, ctx context.Context) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT COUNT(*) FROM network`)
		server.WithPgResult(result, err, func() {
			if !result.Next() {
				t.Fatal("network count returned no row")
			}
			server.Raise(result.Scan(&count))
		})
	})
	return
}

func requireWalletUnbound(t testing.TB, ctx context.Context, signer acceptanceWalletSigner, what string) {
	t.Helper()
	walletAuths, err := getWalletAuthsByAddress(ctx, signer.address)
	if err != nil {
		t.Fatal(err)
	}
	if len(walletAuths) != 0 {
		t.Fatalf("%s bound its wallet to an account", what)
	}
}

// TestWalletSignupOverItsAddressBudgetIsRefused is the root cause of the
// 2026-12-11 fix: the source budgets held seed-phrase and password sign-ups,
// and a wallet sign-up met only the auth attempt limit, whose history each
// created account clears, so a sign-up farm made free accounts from one
// address without limit, a new wallet each. Now an address bucket (ipv4 /29)
// makes NetworkCreateDailyLimit wallet sign-ups a day, as it makes seed-phrase
// ones. The next, from another address of the bucket and with another new
// wallet, is refused with the address budget's 429 and its retry hint, before
// any account is made. The budget is shared: a seed-phrase sign-up from the
// bucket is refused too. Both wallet chains, each from a /24 of its own.
func TestWalletSignupOverItsAddressBudgetIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sourceNetworks := []string{"203.0.113", "198.51.100"}
		for c, chain := range walletChains {
			sourceNetwork := sourceNetworks[c]
			for i := 0; i < NetworkCreateDailyLimit; i += 1 {
				clientSession := regressionSession(ctx, fmt.Sprintf("%s.%d:%d", sourceNetwork, 1+i, 45000+i))
				mustWalletSignupCreate(t, ctx, clientSession, chain.newSigner(t), i, fmt.Sprintf("%s wallet signup %d of the address bucket's %d", chain.name, i+1, NetworkCreateDailyLimit))
				clientSession.Cancel()
			}

			networksBefore := networkRowCount(t, ctx)
			over := regressionSession(ctx, fmt.Sprintf("%s.6:46000", sourceNetwork))
			overSigner := chain.newSigner(t)
			_, err := walletSignupCreate(t, ctx, over, overSigner, NetworkCreateDailyLimit)
			if err == nil || !strings.HasPrefix(err.Error(), "429 ") || !strings.Contains(err.Error(), "from your network address") {
				t.Fatalf("%s wallet signup %d from the address bucket: err = %v, want the address budget's 429", chain.name, NetworkCreateDailyLimit+1, err)
			}
			var retryAfter interface{ RetryAfterSeconds() int }
			if !errors.As(err, &retryAfter) || retryAfter.RetryAfterSeconds() < 1 {
				t.Fatalf("the address budget's refusal %q carries no retry hint", err)
			}
			if networks := networkRowCount(t, ctx); networks != networksBefore {
				t.Fatalf("the refused %s wallet signup made %d networks, want none", chain.name, networks-networksBefore)
			}
			requireWalletUnbound(t, ctx, overSigner, fmt.Sprintf("the refused %s wallet signup", chain.name))
			over.Cancel()

			// the address budget is the seed-phrase sign-up's
			seedphrase := regressionSession(ctx, fmt.Sprintf("%s.7:47000", sourceNetwork))
			_, err = seedphraseCreate(seedphrase)
			if err == nil || !strings.HasPrefix(err.Error(), "429 ") || !strings.Contains(err.Error(), "from your network address") {
				t.Fatalf("a seed-phrase signup from the address bucket %s wallet signups spent: err = %v, want the address budget's 429", chain.name, err)
			}
			seedphrase.Cancel()
		}
	})
}

// TestWalletSignupOverItsSourceNetworkHourlyBudgetIsRefused: a farm rotating
// through the address buckets of a /24 makes the /24's hourly budget of wallet
// sign-ups, one from each bucket; the next, from a bucket that has not signed
// up, is refused with the source network's 429, which records nothing in that
// bucket's address budget.
func TestWalletSignupOverItsSourceNetworkHourlyBudgetIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		limit := DefaultNetworkCreateSourceLimitSettings().ShortLimit

		for i := 0; i < limit; i += 1 {
			clientSession := regressionSession(ctx, sourceNetworkV4Address(i, 41000+i))
			mustWalletSignupCreate(t, ctx, clientSession, newSolanaAcceptanceWalletSigner(t), i, fmt.Sprintf("wallet signup %d of the source network's %d", i+1, limit))
			clientSession.Cancel()
		}

		over := regressionSession(ctx, sourceNetworkV4Address(limit, 42000))
		defer over.Cancel()
		overSigner := newSolanaAcceptanceWalletSigner(t)
		_, err := walletSignupCreate(t, ctx, over, overSigner, limit)
		retryAfterSeconds := requireSourceNetworkRefusal(t, err, fmt.Sprintf("wallet signup %d from a fresh address bucket of the same /24", limit+1))
		if retryAfterSeconds < 1 || 3600 < retryAfterSeconds {
			t.Fatalf("the hourly refusal says retry after %d seconds, want 1 to 3600", retryAfterSeconds)
		}
		requireWalletUnbound(t, ctx, overSigner, "the refused wallet signup")
		if count := networkCreateAttemptRowCount(t, ctx); count != limit {
			t.Fatalf("network_create_attempt holds %d rows after %d sign-ups and 1 refusal, want %d", count, limit, limit)
		}
	})
}

// TestWalletSignupSignatureMistakeSpendsNoBudget: the budgets are checked once
// the wallet's challenge is proven, so a signature by another account, which
// makes no account, records nothing in either budget.
func TestWalletSignupSignatureMistakeSpendsNoBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		address := sourceNetworkV4Address(0, 41000)
		clientSession := regressionSession(ctx, address)
		defer clientSession.Cancel()

		for _, chain := range walletChains {
			walletAuth := signedAcceptanceWalletChallenge(t, ctx, chain.newSigner(t))
			walletAuth.Signature = signedByAnotherAccount(t, chain, walletAuth.Message)
			result, err := NetworkCreate(NetworkCreateArgs{
				NetworkName: walletSignupNetworkName(0),
				Terms:       true,
				WalletAuth:  walletAuth,
			}, clientSession)
			if err != nil || result == nil || result.Error == nil || result.Error.Code != WalletAuthErrorCodeSignatureMismatch {
				t.Fatalf("%s: another account's signature = %+v, %v, want the coded refusal", chain.name, result, err)
			}
		}
		if count := networkCreateAttemptRowCount(t, ctx); count != 0 {
			t.Fatalf("network_create_attempt holds %d rows after signature mistakes, want 0", count)
		}
		if count := sourceNetworkShortCount(t, ctx, address, server.NowUtc()); count != 0 {
			t.Fatalf("the source network counts %d sign-ups after signature mistakes, want 0", count)
		}
	})
}

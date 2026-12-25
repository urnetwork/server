package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A wallet sign-in add (POST /auth/add-auth with wallet_auth) takes only a
// challenge issued to the caller's network for adding a sign-in:
// POST /auth/wallet-challenge with purpose "add" and the network's bearer.
// Before, the add took any sign-in challenge, which anyone can ask for their
// own wallet, so a wallet signed for someone else could be added as a way into
// this account. Each test goes through the real handlers, with their
// authentication.
//
// INTEGRATION: needs the local postgres/redis stack (WARP_ENV=local).

// the purpose an add challenge request names, as the apps and ur.io send it
// (model.WalletAuthChallengePurposeAddSignIn)
const addWalletChallengeTestPurpose = "add"

// POST /auth/add-auth with the wallet, with the network's bearer.
func addWalletRequest(
	t testing.TB,
	network snWalletChallengeTestNetwork,
	signer handlerWalletSigner,
	message string,
	signature string,
) *model.AddAuthMethodResult {
	t.Helper()
	w := httptest.NewRecorder()
	AuthAdd(w, authedRequest(t, http.MethodPost, "/auth/add-auth", network.networkId, network.userId, network.networkName, map[string]any{
		"wallet_auth": model.WalletAuthArgs{
			PublicKey:  signer.address,
			Signature:  signature,
			Message:    message,
			Blockchain: signer.blockchain,
		},
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /auth/add-auth answered HTTP %d: %s", w.Code, w.Body.String())
	}
	var result model.AddAuthMethodResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("add body %q: %s", w.Body.String(), err)
	}
	return &result
}

// POST /auth/login with the wallet, signed out. Whether it signed in or was
// told to create a network: either way the challenge was taken for a sign-in.
func walletLoginTakesChallenge(
	t testing.TB,
	signer handlerWalletSigner,
	message string,
	signature string,
) bool {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"wallet_auth": model.WalletAuthArgs{
			PublicKey:  signer.address,
			Signature:  signature,
			Message:    message,
			Blockchain: signer.blockchain,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(body))
	req.RemoteAddr = statusTestClientAddress
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	AuthLogin(w, req)
	if w.Code != http.StatusOK {
		return false
	}
	var login model.AuthLoginResult
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
		t.Fatalf("login body %q: %s", w.Body.String(), err)
	}
	return login.Error == nil
}

func addWalletSignInCount(t testing.TB, ctx context.Context, network snWalletChallengeTestNetwork) int {
	t.Helper()
	networkUser := model.GetNetworkUser(ctx, network.userId)
	if networkUser == nil {
		t.Fatal("the network's user is gone")
	}
	return len(networkUser.WalletAuths)
}

// A sign-in challenge, which anyone can ask for their own wallet, never adds
// that wallet as a sign-in to another account, whether it was asked for signed
// out or with the account's own bearer, and neither does the account's own
// payout wallet challenge. The refusal says to update the app.
func TestAddAuthRefusesSignInChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for _, chain := range handlerWalletChains {
			network := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-signin-"+chain.name)
			signer := chain.newSigner(t)

			requests := []struct {
				name    string
				network *snWalletChallengeTestNetwork
				purpose string
			}{
				{name: "signed out, no purpose", network: nil, purpose: ""},
				{name: "signed out, login", network: nil, purpose: "login"},
				{name: "the network's bearer, no purpose", network: &network, purpose: ""},
				{name: "the network's bearer, connect", network: &network, purpose: snWalletChallengeTestPurpose},
			}
			for _, request := range requests {
				code, challenge := snWalletChallengeRequestFor(t, request.network, signer, request.purpose)
				if challenge == nil {
					t.Fatalf("%s %s: the challenge was refused with HTTP %d", chain.name, request.name, code)
				}
				result := addWalletRequest(t, network, signer, challenge.MessageTemplate, snWalletChallengeSign(t, signer, challenge.MessageTemplate))
				if result.Error == nil {
					t.Fatalf("%s %s: the challenge added the wallet as a sign-in", chain.name, request.name)
				}
				if !strings.Contains(result.Error.Message, "Update the app to add a wallet sign-in") {
					t.Fatalf("%s %s: the refusal %q does not say to update the app", chain.name, request.name, result.Error.Message)
				}
				if count := addWalletSignInCount(t, ctx, network); count != 0 {
					t.Fatalf("%s %s: the challenge added %d wallet sign-ins", chain.name, request.name, count)
				}
			}
		}
	})
}

// An add challenge issued to network B never adds a sign-in to network A's
// account, and the refusal leaves it for B, whose own add it still makes.
func TestAddAuthRefusesAnotherNetworksChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkA := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-a")
		networkB := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-b")
		signer := newHandlerBittensorSigner(t)

		code, challenge := snWalletChallengeRequestFor(t, &networkB, signer, addWalletChallengeTestPurpose)
		if challenge == nil {
			t.Fatalf("network B's add challenge was refused with HTTP %d", code)
		}
		signature := snWalletChallengeSign(t, signer, challenge.MessageTemplate)

		result := addWalletRequest(t, networkA, signer, challenge.MessageTemplate, signature)
		if result.Error == nil {
			t.Fatal("network B's add challenge added a sign-in to network A")
		}
		if count := addWalletSignInCount(t, ctx, networkA); count != 0 {
			t.Fatalf("network B's add challenge added %d sign-ins to network A", count)
		}

		result = addWalletRequest(t, networkB, signer, challenge.MessageTemplate, signature)
		if result.Error != nil {
			t.Fatalf("network B's own add: %+v", result.Error)
		}
		if count := addWalletSignInCount(t, ctx, networkB); count != 1 {
			t.Fatalf("network B has %d wallet sign-ins, want 1", count)
		}
	})
}

// An add challenge and its signature are used once, for the add only: a
// signature captured on its way to the add signs no one in, and once the add
// has used it, it adds nothing again, to this account or another.
func TestAddAuthChallengeReplayIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-replay")
		other := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-replay-other")
		signer := newHandlerSolanaSigner(t)

		code, challenge := snWalletChallengeRequestFor(t, &network, signer, addWalletChallengeTestPurpose)
		if challenge == nil {
			t.Fatalf("the add challenge was refused with HTTP %d", code)
		}
		signature := snWalletChallengeSign(t, signer, challenge.MessageTemplate)

		if walletLoginTakesChallenge(t, signer, challenge.MessageTemplate, signature) {
			t.Fatal("an add challenge's signature was taken for a sign-in")
		}

		result := addWalletRequest(t, network, signer, challenge.MessageTemplate, signature)
		if result.Error != nil {
			t.Fatalf("the add after the refused sign-in: %+v", result.Error)
		}

		if replay := addWalletRequest(t, network, signer, challenge.MessageTemplate, signature); replay.Error == nil {
			t.Fatal("a used add challenge added the wallet again")
		}
		if replay := addWalletRequest(t, other, signer, challenge.MessageTemplate, signature); replay.Error == nil {
			t.Fatal("a used add challenge added the wallet to another account")
		}
		if count := addWalletSignInCount(t, ctx, other); count != 0 {
			t.Fatalf("the replay added %d sign-ins to another account", count)
		}
	})
}

// The valid path: an add challenge is issued only with the network's bearer,
// and the network's own challenge, signed by the wallet, adds it as a sign-in.
func TestAddAuthWithItsNetworksChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for _, chain := range handlerWalletChains {
			network := newSnWalletChallengeTestNetwork(t, ctx, "addwallet-valid-"+chain.name)
			signer := chain.newSigner(t)

			if code, challenge := snWalletChallengeRequestFor(t, nil, signer, addWalletChallengeTestPurpose); challenge != nil || code == http.StatusUnauthorized {
				t.Fatalf("%s: a signed-out add challenge request answered HTTP %d with %+v, want a refusal that is not a 401", chain.name, code, challenge)
			}

			code, challenge := snWalletChallengeRequestFor(t, &network, signer, addWalletChallengeTestPurpose)
			if challenge == nil {
				t.Fatalf("%s: the add challenge was refused with HTTP %d", chain.name, code)
			}
			result := addWalletRequest(t, network, signer, challenge.MessageTemplate, snWalletChallengeSign(t, signer, challenge.MessageTemplate))
			if result.Error != nil {
				t.Fatalf("%s: the network's own add challenge: %+v", chain.name, result.Error)
			}
			networkUser := model.GetNetworkUser(ctx, network.userId)
			if networkUser == nil || len(networkUser.WalletAuths) != 1 || networkUser.WalletAuths[0].WalletAddress == nil || *networkUser.WalletAuths[0].WalletAddress != signer.address {
				t.Fatalf("%s: the account's wallet sign-ins are %+v, want the one added", chain.name, networkUser)
			}
		}
	})
}

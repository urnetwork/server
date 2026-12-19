package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// A subnet payout wallet set (POST /sn/wallet) takes only a challenge issued
// to the caller's network for a payout wallet: POST /auth/wallet-challenge with
// purpose "connect" and the network's bearer. Before, the set took any
// sign-in challenge, which anyone can ask for their own coldkey, so a
// signature over a challenge issued to someone else could set this network's
// wallet. Each test goes through the real handlers, with their
// authentication.
//
// INTEGRATION: needs the local postgres/redis stack (WARP_ENV=local).

// the purpose a payout wallet challenge request names, as the apps, ur.io and
// the miner send it (model.WalletAuthChallengePurposeSnWallet)
const snWalletChallengeTestPurpose = "connect"

// a network the tests sign requests for
type snWalletChallengeTestNetwork struct {
	networkId   server.Id
	userId      server.Id
	networkName string
}

func newSnWalletChallengeTestNetwork(t testing.TB, ctx context.Context, label string) snWalletChallengeTestNetwork {
	t.Helper()
	networkId, userId, networkName := handlerTestAccount(t, ctx, label)
	return snWalletChallengeTestNetwork{networkId: networkId, userId: userId, networkName: networkName}
}

// POST /auth/wallet-challenge for the coldkey, with the network's bearer when
// one is given, and the request's purpose when one is given.
func snWalletChallengeRequest(
	t testing.TB,
	network *snWalletChallengeTestNetwork,
	coldkeySs58 string,
	purpose string,
) (int, *controller.AuthWalletChallengeResult) {
	t.Helper()
	return walletChallengeRequest(t, network, model.TAO.String(), coldkeySs58, purpose)
}

// The same for any signer's chain.
func snWalletChallengeRequestFor(
	t testing.TB,
	network *snWalletChallengeTestNetwork,
	signer handlerWalletSigner,
	purpose string,
) (int, *controller.AuthWalletChallengeResult) {
	t.Helper()
	return walletChallengeRequest(t, network, signer.blockchain, signer.address, purpose)
}

func walletChallengeRequest(
	t testing.TB,
	network *snWalletChallengeTestNetwork,
	blockchain string,
	walletAddress string,
	purpose string,
) (int, *controller.AuthWalletChallengeResult) {
	t.Helper()
	// the wire body, as the clients send it
	args := map[string]any{
		"wallet_address": walletAddress,
		"blockchain":     blockchain,
	}
	if purpose != "" {
		args["purpose"] = purpose
	}
	var req *http.Request
	if network != nil {
		req = authedRequest(t, http.MethodPost, "/auth/wallet-challenge", network.networkId, network.userId, network.networkName, args)
	} else {
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(http.MethodPost, "/auth/wallet-challenge", bytes.NewReader(body))
		req.RemoteAddr = statusTestClientAddress
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	AuthWalletChallenge(w, req)
	if w.Code != http.StatusOK {
		return w.Code, nil
	}
	var result controller.AuthWalletChallengeResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("challenge body %q: %s", w.Body.String(), err)
	}
	if result.MessageTemplate == "" {
		t.Fatalf("challenge body %q carries no message", w.Body.String())
	}
	return w.Code, &result
}

// POST /sn/wallet with the network's bearer.
func snWalletSetRequest(
	t testing.TB,
	network snWalletChallengeTestNetwork,
	coldkeySs58 string,
	message string,
	signature string,
) *controller.SnSetWalletResult {
	t.Helper()
	w := httptest.NewRecorder()
	SnSetWallet(w, authedRequest(t, http.MethodPost, "/sn/wallet", network.networkId, network.userId, network.networkName, controller.SnSetWalletArgs{
		ColdkeySs58: coldkeySs58,
		Message:     message,
		Signature:   signature,
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /sn/wallet answered HTTP %d: %s", w.Code, w.Body.String())
	}
	var result controller.SnSetWalletResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("set body %q: %s", w.Body.String(), err)
	}
	return &result
}

func snWalletChallengeSign(t testing.TB, signer handlerWalletSigner, message string) string {
	t.Helper()
	signature, err := signer.sign(message)
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

func snWalletChallengeNoticeCount(t testing.TB, ctx context.Context, networkId server.Id) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`,
			networkId,
			model.SecurityPayoutWalletTemplateName,
		).Scan(&count))
	})
	return
}

// A sign-in challenge, which anyone can ask for their own coldkey, never sets
// a payout wallet, whether it was asked for signed out or with the network's
// own bearer, and neither does the network's own challenge for adding a
// sign-in.
func TestSnWalletSetRefusesSignInChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newSnWalletChallengeTestNetwork(t, ctx, "snwallet-signin")
		signer := newHandlerBittensorSigner(t)

		requests := []struct {
			name    string
			network *snWalletChallengeTestNetwork
			purpose string
		}{
			{name: "signed out, no purpose", network: nil, purpose: ""},
			{name: "signed out, login", network: nil, purpose: "login"},
			{name: "the network's bearer, login", network: &network, purpose: "login"},
			{name: "the network's bearer, add", network: &network, purpose: "add"},
		}
		for _, request := range requests {
			code, challenge := snWalletChallengeRequest(t, request.network, signer.address, request.purpose)
			if challenge == nil {
				t.Fatalf("%s: the sign-in challenge was refused with HTTP %d", request.name, code)
			}
			result := snWalletSetRequest(t, network, signer.address, challenge.MessageTemplate, snWalletChallengeSign(t, signer, challenge.MessageTemplate))
			if result.Error == nil {
				t.Fatalf("%s: a sign-in challenge set the payout wallet", request.name)
			}
			if wallet := model.GetStWallet(ctx, network.networkId); wallet != nil {
				t.Fatalf("%s: a sign-in challenge set the payout wallet %s", request.name, wallet.ColdkeySs58)
			}
		}
	})
}

// A payout wallet challenge issued to network B never sets network A's
// wallet, and the refusal leaves it for B, whose own set it still makes.
func TestSnWalletSetRefusesAnotherNetworksChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkA := newSnWalletChallengeTestNetwork(t, ctx, "snwallet-a")
		networkB := newSnWalletChallengeTestNetwork(t, ctx, "snwallet-b")
		signer := newHandlerBittensorSigner(t)

		code, challenge := snWalletChallengeRequest(t, &networkB, signer.address, snWalletChallengeTestPurpose)
		if challenge == nil {
			t.Fatalf("network B's payout wallet challenge was refused with HTTP %d", code)
		}
		signature := snWalletChallengeSign(t, signer, challenge.MessageTemplate)

		result := snWalletSetRequest(t, networkA, signer.address, challenge.MessageTemplate, signature)
		if result.Error == nil {
			t.Fatal("network B's challenge set network A's payout wallet")
		}
		if wallet := model.GetStWallet(ctx, networkA.networkId); wallet != nil {
			t.Fatalf("network B's challenge set network A's payout wallet %s", wallet.ColdkeySs58)
		}

		result = snWalletSetRequest(t, networkB, signer.address, challenge.MessageTemplate, signature)
		if result.Error != nil {
			t.Fatalf("network B's own set: %+v", result.Error)
		}
		if wallet := model.GetStWallet(ctx, networkB.networkId); wallet == nil || wallet.ColdkeySs58 != signer.address {
			t.Fatalf("network B's wallet is %+v", wallet)
		}
	})
}

// A payout wallet challenge and its signature are used once, for the payout
// wallet only: a signature captured on its way to the set signs no one in, and
// once the set has used it, it sets nothing again.
func TestSnWalletChallengeReplayIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newSnWalletChallengeTestNetwork(t, ctx, "snwallet-replay")
		signer := newHandlerBittensorSigner(t)
		otherSigner := newHandlerBittensorSigner(t)

		code, challenge := snWalletChallengeRequest(t, &network, signer.address, snWalletChallengeTestPurpose)
		if challenge == nil {
			t.Fatalf("the payout wallet challenge was refused with HTTP %d", code)
		}
		signature := snWalletChallengeSign(t, signer, challenge.MessageTemplate)

		// the captured signature, sent as a wallet sign-in
		loginBody, err := json.Marshal(map[string]any{
			"wallet_auth": model.WalletAuthArgs{
				PublicKey:  signer.address,
				Signature:  signature,
				Message:    challenge.MessageTemplate,
				Blockchain: signer.blockchain,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		loginRequest := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(loginBody))
		loginRequest.RemoteAddr = statusTestClientAddress
		loginRequest.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		AuthLogin(w, loginRequest)
		if w.Code == http.StatusOK {
			var login model.AuthLoginResult
			if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
				t.Fatalf("login body %q: %s", w.Body.String(), err)
			}
			if login.Error == nil {
				t.Fatalf("a payout wallet challenge's signature signed in: %s", w.Body.String())
			}
		}

		result := snWalletSetRequest(t, network, signer.address, challenge.MessageTemplate, signature)
		if result.Error != nil {
			t.Fatalf("the set after the refused sign-in: %+v", result.Error)
		}

		// the same set again, and the same challenge signed by another coldkey
		replay := snWalletSetRequest(t, network, signer.address, challenge.MessageTemplate, signature)
		if replay.Error == nil {
			t.Fatal("a used payout wallet challenge set the wallet again")
		}
		other := snWalletSetRequest(t, network, otherSigner.address, challenge.MessageTemplate, snWalletChallengeSign(t, otherSigner, challenge.MessageTemplate))
		if other.Error == nil {
			t.Fatal("a used payout wallet challenge set another coldkey")
		}
		if wallet := model.GetStWallet(ctx, network.networkId); wallet == nil || wallet.ColdkeySs58 != signer.address {
			t.Fatalf("the wallet is %+v after the replays, want the one set", wallet)
		}
	})
}

// The valid path: a payout wallet challenge is issued only with the network's
// bearer, and the network's own challenge, signed by the coldkey, sets its
// wallet and owes the payout wallet notice.
func TestSnWalletSetWithItsNetworksChallenge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newSnWalletChallengeTestNetwork(t, ctx, "snwallet-valid")
		signer := newHandlerBittensorSigner(t)

		if code, challenge := snWalletChallengeRequest(t, nil, signer.address, snWalletChallengeTestPurpose); challenge != nil || code == http.StatusUnauthorized {
			t.Fatalf("a signed-out payout wallet challenge request answered HTTP %d with %+v, want a refusal that is not a 401", code, challenge)
		}

		code, challenge := snWalletChallengeRequest(t, &network, signer.address, snWalletChallengeTestPurpose)
		if challenge == nil {
			t.Fatalf("the payout wallet challenge was refused with HTTP %d", code)
		}
		noticesBefore := snWalletChallengeNoticeCount(t, ctx, network.networkId)

		result := snWalletSetRequest(t, network, signer.address, challenge.MessageTemplate, snWalletChallengeSign(t, signer, challenge.MessageTemplate))
		if result.Error != nil {
			t.Fatalf("the network's own challenge: %+v", result.Error)
		}
		if wallet := model.GetStWallet(ctx, network.networkId); wallet == nil || wallet.ColdkeySs58 != signer.address {
			t.Fatalf("the wallet is %+v, want the one set", wallet)
		}
		if notices := snWalletChallengeNoticeCount(t, ctx, network.networkId); notices != noticesBefore+1 {
			t.Fatalf("the set owed %d payout wallet notices, want 1", notices-noticesBefore)
		}
	})
}

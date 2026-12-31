package controller

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A Seeker verify with a challenge issued to the network for that purpose is
// used once, by that network. The form from before challenges is still
// accepted and counted (owner 2026-12-18, "Clients first, bind later").
//
// INTEGRATION: needs the local postgres/redis stack (WARP_ENV=local).

type seekerChallengeTest struct {
	privateKey ed25519.PrivateKey
	address    string
	marks      int
}

func newSeekerChallengeTest(t testing.TB) *seekerChallengeTest {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &seekerChallengeTest{
		privateKey: privateKey,
		address:    solana.PublicKeyFromBytes(privateKey.Public().(ed25519.PublicKey)).String(),
	}
}

// A Seeker challenge issued to networkId, signed.
func (self *seekerChallengeTest) challenge(t testing.TB, ctx context.Context, networkId server.Id) *VerifySeekerNftHolderArgs {
	t.Helper()
	blockchain := model.SOL.String()
	purpose := model.WalletAuthChallengePurposeSeeker
	challenge := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
		WalletAddress: &self.address,
		Blockchain:    &blockchain,
		Purpose:       &purpose,
		NetworkId:     &networkId,
	}, ctx)
	if challenge.Error != nil {
		t.Fatalf("challenge: %s", challenge.Error.Message)
	}
	return self.signed(challenge.MessageTemplate)
}

func (self *seekerChallengeTest) signed(message string) *VerifySeekerNftHolderArgs {
	return &VerifySeekerNftHolderArgs{
		PublicKey: self.address,
		Message:   message,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(self.privateKey, []byte(message))),
	}
}

// The holder lookup answers the recorded Seeker Genesis holder; the mark is
// counted.
func (self *seekerChallengeTest) verify(t testing.TB, ctx context.Context, networkId server.Id, verify *VerifySeekerNftHolderArgs) *VerifySeekerNftHolderResult {
	t.Helper()
	assetBytes, err := os.ReadFile(filepath.Join("testdata", "seeker_genesis_holder.json"))
	if err != nil {
		t.Fatal(err)
	}
	var holderAssets []HeliusAsset
	if err := json.Unmarshal(assetBytes, &holderAssets); err != nil {
		t.Fatal(err)
	}
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
	result, err := verifySeekerNftHolder(verify, clientSession, seekerHolderLookup{
		searchAssets: func(context.Context, string) ([]HeliusAsset, error) {
			return holderAssets, nil
		},
		searchSagaAssets: func(context.Context, string) ([]HeliusAsset, error) {
			return nil, nil
		},
		markHolder: func(string, *session.ClientSession) error {
			self.marks += 1
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// The network's own Seeker challenge verifies the holder.
func TestSeekerVerifyWithItsNetworksChallenge(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		test := newSeekerChallengeTest(t)

		result := test.verify(t, ctx, networkId, test.challenge(t, ctx, networkId))
		if !result.Success || result.Error != nil || test.marks != 1 {
			t.Fatalf("the network's own challenge = %+v, marks %d", result.Error, test.marks)
		}
	})
}

// A used Seeker challenge verifies nothing again, for this network or another,
// and another network's challenge verifies nothing here.
func TestSeekerVerifyChallengeReplayIsRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		otherNetworkId := server.NewId()
		test := newSeekerChallengeTest(t)

		signed := test.challenge(t, ctx, networkId)
		if result := test.verify(t, ctx, networkId, signed); !result.Success {
			t.Fatalf("the first verify: %+v", result.Error)
		}
		for _, replayNetworkId := range []server.Id{networkId, otherNetworkId} {
			result := test.verify(t, ctx, replayNetworkId, signed)
			if result.Success || result.Error == nil || result.Error.Code != VerifySeekerNftHolderErrorCodeChallengeRefused {
				t.Fatalf("a replayed challenge = %+v", result)
			}
		}

		other := test.challenge(t, ctx, otherNetworkId)
		if result := test.verify(t, ctx, networkId, other); result.Success || result.Error == nil || result.Error.Code != VerifySeekerNftHolderErrorCodeChallengeRefused {
			t.Fatalf("another network's challenge = %+v", result)
		}
		if test.marks != 1 {
			t.Fatalf("%d holder marks, want the first verify's only", test.marks)
		}
	})
}

// The form from before challenges is still accepted, and counted. This test
// flips when only the challenge form is taken (about 2027-01-02, with the
// owner's go).
func TestSeekerVerifyUnboundFormIsStillAccepted(t *testing.T) {
	test := newSeekerChallengeTest(t)
	before := testutil.ToFloat64(seekerVerifyUnboundCounter.WithLabelValues(server.AppVersionLabel("", server.NowUtc()), "other"))

	result := test.verify(t, context.Background(), server.NewId(), test.signed("Verify Seeker Token Holder - 1797600000"))
	if !result.Success || test.marks != 1 {
		t.Fatalf("the unbound form = %+v, marks %d", result.Error, test.marks)
	}
	after := testutil.ToFloat64(seekerVerifyUnboundCounter.WithLabelValues(server.AppVersionLabel("", server.NowUtc()), "other"))
	if after != before+1 {
		t.Fatalf("unbound verifies counted %v, want 1", after-before)
	}
}

package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A signed-in sign-up queues the product-updates sync only for an account with
// an email login, the only login the sync mirrors to the lists. A wallet-only
// or seed-phrase account has nothing to mirror, so a sign-up farm's accounts
// each queued a sync that did nothing.
//
// WITNESS: fails before the sync is skipped for an account without an email
// login (the wallet sign-up queued one).
func TestNetworkCreateQueuesProductUpdatesSyncOnlyForAnEmailLogin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// an email on this domain signs in at once, with no account message
		t.Cleanup(server.Vault.PushSimpleResource("tests.yml", []byte("version: 1\nemail_verification:\n  bypass_domains: [signup-test.example]\n  suppress_account_messages: true\n")))
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)

		signedInUserId := func(what string, result *model.NetworkCreateResult, err error) server.Id {
			t.Helper()
			if err != nil || result == nil || result.Error != nil || result.Network == nil || result.Network.ByJwt == nil {
				t.Fatalf("%s = %+v, %v, want a signed-in network", what, result, err)
			}
			byJwt, err := session.ParseByJwt(ctx, *result.Network.ByJwt)
			if err != nil {
				t.Fatal(err)
			}
			return byJwt.UserId
		}
		syncQueued := func(userId server.Id) bool {
			return pendingProductUpdatesSyncs(ctx)[task.RunOnce("sync_product_updates_for_user", userId).String()] != nil
		}

		walletSession := session.NewLocalClientSession(ctx, "203.0.113.9:41001", nil)
		defer walletSession.Cancel()
		address, sign := testSnColdkey(t)
		blockchain := model.TAO.String()
		challenge := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
			WalletAddress: &address,
			Blockchain:    &blockchain,
		}, ctx)
		if challenge.Error != nil {
			t.Fatalf("challenge: %s", challenge.Error.Message)
		}
		walletResult, err := NetworkCreate(model.NetworkCreateArgs{
			NetworkName: "walletonly-signup",
			Terms:       true,
			WalletAuth: &model.WalletAuthArgs{
				PublicKey:  address,
				Signature:  sign(challenge.MessageTemplate),
				Message:    challenge.MessageTemplate,
				Blockchain: blockchain,
			},
		}, walletSession)
		if syncQueued(signedInUserId("the wallet sign-up", walletResult, err)) {
			t.Fatal("a wallet-only sign-up queued a product-updates sync; it has no email login to mirror")
		}

		seedphraseSession := session.NewLocalClientSession(ctx, "198.51.100.20:41002", nil)
		defer seedphraseSession.Cancel()
		seedphraseResult, err := NetworkCreate(model.NetworkCreateArgs{Terms: true}, seedphraseSession)
		if syncQueued(signedInUserId("the seed-phrase sign-up", seedphraseResult, err)) {
			t.Fatal("a seed-phrase sign-up queued a product-updates sync; it has no email login to mirror")
		}

		emailSession := session.NewLocalClientSession(ctx, "192.0.2.30:41003", nil)
		defer emailSession.Cancel()
		userAuth := "product-updates@signup-test.example"
		password := "bar123456789Foo!"
		emailResult, err := NetworkCreate(model.NetworkCreateArgs{
			UserAuth:    &userAuth,
			Password:    &password,
			NetworkName: "emailsignup-net",
			Terms:       true,
		}, emailSession)
		if !syncQueued(signedInUserId("the email sign-up", emailResult, err)) {
			t.Fatal("an email sign-up queued no product-updates sync")
		}
	})
}

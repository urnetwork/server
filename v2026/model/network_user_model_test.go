package model

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-playground/assert/v2"
	"github.com/urnetwork/server/v2026"
)

func TestNetworkUser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()

		networkName := "hello_world"

		Testing_CreateNetwork(ctx, networkId, networkName, userId)

		networkUser := GetNetworkUser(ctx, userId)

		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, networkUser.UserId, userId)
		assert.Equal(t, networkUser.UserAuth, fmt.Sprintf("%s@bringyour.com", networkId))
		assert.Equal(t, networkUser.Verified, true)
		assert.Equal(t, networkUser.AuthType, AuthTypePassword)
		assert.Equal(t, networkUser.NetworkName, networkName)

		// test for invalid user id
		userId = server.NewId()
		networkUser = GetNetworkUser(ctx, userId)
		assert.Equal(t, networkUser, nil)

		// a second, independent network+user via the same helper
		secondNetworkId := server.NewId()
		secondUserId := server.NewId()
		secondNetworkName := "second_hello_world"

		Testing_CreateNetwork(ctx, secondNetworkId, secondNetworkName, secondUserId)

		networkUser = GetNetworkUser(ctx, secondUserId)

		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, networkUser.UserId, secondUserId)
		assert.Equal(t, networkUser.UserAuth, fmt.Sprintf("%s@bringyour.com", secondNetworkId))
		assert.Equal(t, networkUser.Verified, true)
		assert.Equal(t, networkUser.AuthType, AuthTypePassword)
		assert.Equal(t, networkUser.NetworkName, secondNetworkName)

	})
}

func TestAddUserAuthPassword(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()
		// clientId := server.NewId()
		networkName := "abcdef"

		Testing_CreateNetwork(ctx, networkId, networkName, userId)

		// userAuth := "hello@ur.io"

		password := "abcdefg1234567"
		passwordSalt := createPasswordSalt()
		passwordHash := computePasswordHashV1([]byte(password), passwordSalt)

		/**
		 * Testing_CreateNetwork creates a user auth
		 * Trying to add another email to the same user should fail
		 */
		userAuth := "hello@ur.io"

		err := addUserAuth(
			&AddUserAuthArgs{
				UserId:       userId,
				UserAuth:     &userAuth,
				PasswordHash: passwordHash,
				PasswordSalt: passwordSalt,
			},
			ctx,
		)
		assert.NotEqual(t, err, nil)

		networkUser := GetNetworkUser(ctx, userId)
		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, len(networkUser.UserAuths), 1)
		assert.Equal(t, networkUser.UserAuths[0].AuthType, UserAuthTypeEmail)

		/**
		 * But adding a phone number should work
		 */
		userAuth = "1234567890"

		err = addUserAuth(
			&AddUserAuthArgs{
				UserId:       userId,
				UserAuth:     &userAuth,
				PasswordHash: passwordHash,
				PasswordSalt: passwordSalt,
			},
			ctx,
		)
		assert.Equal(t, err, nil)

		networkUser = GetNetworkUser(ctx, userId)
		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, len(networkUser.UserAuths), 2)
		assert.Equal(t, strings.Contains(networkUser.UserAuths[1].UserAuth, userAuth), true) // adds "+1" to phone number, so doing a string check
		assert.Equal(t, networkUser.UserAuths[1].AuthType, UserAuthTypePhone)

	})
}

func TestAddUserAuthWallet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()
		networkName := "abcdef"

		Testing_CreateNetwork(ctx, networkId, networkName, userId)

		signer := newSolanaAcceptanceWalletSigner(t)
		walletAuth := signedAddWalletChallengeForTest(
			t,
			ctx,
			signer,
			networkId,
		)

		err := addWalletAuth(
			&AddWalletAuthArgs{
				WalletAuth: walletAuth,
				UserId:     userId,
				NetworkId:  networkId,
			},
			ctx,
		)
		assert.Equal(t, err, nil)

		/**
		 * Make sure it's being populated whe we fetch the network user
		 */
		networkUser := GetNetworkUser(ctx, userId)
		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, len(networkUser.WalletAuths), 1)
		assert.Equal(t, networkUser.WalletAuths[0].WalletAddress, walletAuth.PublicKey)

		/**
		 * A DIFFERENT wallet of the same chain on an account that already has
		 * one is refused.
		 *
		 * This case used to assert the opposite -- that the second wallet
		 * silently overwrote the first. That was the behaviour before
		 * addWalletAuthInTx grew its bound-wallet check. The refusal is the
		 * correct behaviour: an overwrite discards the only credential that
		 * could still sign a wallet-only user in.
		 *
		 * Both chains' form of the same rule, and the reason the refusal names
		 * generating a seedphrase, are in
		 * TestAddWalletAuthRefusesASecondWalletOfTheSameChain; a wallet of the
		 * other chain is accepted (TestAddWalletAuthAcceptsOneWalletPerChain).
		 */
		firstWalletAddress := walletAuth.PublicKey
		signer = newSolanaAcceptanceWalletSigner(t)
		walletAuth = signedAddWalletChallengeForTest(
			t,
			ctx,
			signer,
			networkId,
		)
		assert.NotEqual(t, walletAuth.PublicKey, firstWalletAddress)

		err = addWalletAuth(
			&AddWalletAuthArgs{
				WalletAuth: walletAuth,
				UserId:     userId,
				NetworkId:  networkId,
			},
			ctx,
		)
		if err == nil {
			t.Fatal("a second wallet replaced the account's bound wallet")
		}
		if !strings.Contains(err.Error(), "A different wallet is already linked") {
			t.Fatalf("refusal = %q", err)
		}

		// the original binding survived
		networkUser = GetNetworkUser(ctx, userId)
		assert.NotEqual(t, networkUser, nil)
		assert.Equal(t, len(networkUser.WalletAuths), 1)
		assert.Equal(t, networkUser.WalletAuths[0].WalletAddress, firstWalletAddress)

	})
}

func TestFindNetworkIdByWalletAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		userId := server.NewId()
		networkName := "wallet_lookup"
		publicKey := "6UJtwDRMv2CCfVCKm6hgMDAGrFzv7z8WKEHut2u8dV8s"
		signature := "KEpagxVwv1FmPt3KIMdVZz4YsDxgD7J23+f6aafejwdnBy3WJgkE4qteYMwucNoH+9RaPU70YV2Bf+xI+Nd7Cw=="
		message := "Welcome to URnetwork"

		Testing_CreateNetworkByWallet(
			ctx,
			networkId,
			networkName,
			userId,
			publicKey,
			signature,
			message,
		)

		retrievedNetworkId, err := FindNetworkIdByWalletAddress(ctx, publicKey)
		assert.Equal(t, err, nil)
		assert.Equal(t, *retrievedNetworkId, networkId)

		/**
		 * Test not found
		 */

		retrievedNetworkId, err = FindNetworkIdByWalletAddress(ctx, "unknown_wallet_address")
		assert.Equal(t, err, nil)
		assert.Equal(t, retrievedNetworkId, nil)

	})
}

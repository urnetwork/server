package model

// A name in its reclaim cooldown (network_name_reclaim, which a rename writes
// for the name it releases) is held from every write of a network name, not
// only from renames: network create refuses it on each of its paths, a
// seedphrase sign-up draws another name, and an X sign-up's name passes over
// it. Only the rename routes used to check the cooldown, so a new account could
// take a name its owner had just released. Each call runs under
// forcedFailureCallTimeout (see forced_statement_failure_test.go).

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/session"
)

// Puts the name in its reclaim cooldown, as a rename that releases it does.
func holdNetworkNameInReclaimCooldown(ctx context.Context, networkName string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_name_reclaim (old_name, cool_down_until)
				VALUES ($1, $2)
			`,
			networkName,
			server.NowUtc().Add(24*time.Hour),
		))
	})
}

// Network create refuses a name in its reclaim cooldown: its check before the
// limiter, its email sign-up end to end, and each create path's check in its
// own transaction. None of them writes a user or a network. Each case has a
// name of its own, so no case is refused for a name an earlier one took.
func TestNetworkCreateRefusesNameInReclaimCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// the request's text, which validates to the name in its cooldown
		signUpName := "signup-reclaimed-name"
		holdNetworkNameInReclaimCooldown(ctx, signUpName)
		signUpRequestName := "Signup Reclaimed Name"

		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{})
		defer clientSession.Cancel()
		if err := checkNetworkNameAvailability(signUpRequestName, clientSession); err == nil || err.Error() != networkNameNotAvailableMessage {
			t.Errorf("the check before the limiter answered %v, want the name refusal", err)
		}

		signUpUserAuth := "create-reclaimed-sign-up@example.com"
		signUpPassword := "synthetic-password-1"
		created, err := NetworkCreate(
			NetworkCreateArgs{
				UserName:    "create-reclaimed",
				UserAuth:    &signUpUserAuth,
				Password:    &signUpPassword,
				NetworkName: signUpRequestName,
				Terms:       true,
			},
			clientSession,
		)
		if err != nil || created == nil || created.Error == nil || created.Error.Message != networkNameNotAvailableMessage || created.Error.Error() != "409 "+networkNameNotAvailableMessage {
			t.Errorf("an email sign-up for the name answered %+v, %v, want the 409 name refusal", created, err)
		}
		if count := countRows(ctx, `SELECT COUNT(*) FROM network_user WHERE user_auth = $1`, signUpUserAuth); count != 0 {
			t.Errorf("the refused email sign-up wrote %d user rows", count)
		}

		password := "synthetic-password-1"
		passwordUserAuth := "create-reclaimed-password@example.com"
		signInUserAuth := "create-reclaimed-sign-in@example.com"
		authJwt := "synthetic-jwt"
		authJwtType := SsoAuthTypeGoogle
		signer := newSolanaAcceptanceWalletSigner(t)
		walletAuth := signedAcceptanceWalletChallenge(t, ctx, signer)

		for _, c := range []struct {
			name string
			// the name in its cooldown, as network create validated it
			reclaimedName string
			create        func(callCtx context.Context, reclaimedName string) networkCreateResult
			// counts the user rows the create would have written
			writtenSql string
			writtenArg string
		}{
			{
				name:          "password",
				reclaimedName: "password-reclaimed-name",
				create: func(callCtx context.Context, reclaimedName string) networkCreateResult {
					return networkCreateUserAuth(
						callCtx,
						&NetworkCreateArgs{
							UserName:    "create-reclaimed",
							UserAuth:    &passwordUserAuth,
							Password:    &password,
							NetworkName: reclaimedName,
							Terms:       true,
						},
						&passwordUserAuth,
						reclaimedName,
						false,
						false,
					)
				},
				writtenSql: `SELECT COUNT(*) FROM network_user WHERE user_auth = $1`,
				writtenArg: passwordUserAuth,
			},
			{
				name:          "sign-in",
				reclaimedName: "sign-in-reclaimed-name",
				create: func(callCtx context.Context, reclaimedName string) networkCreateResult {
					return networkCreateAuthJwt(
						callCtx,
						&NetworkCreateArgs{
							UserName:    "create-reclaimed",
							AuthJwt:     &authJwt,
							AuthJwtType: &authJwtType,
							NetworkName: reclaimedName,
							Terms:       true,
						},
						false,
						AuthJwt{
							AuthType: AuthTypeGoogle,
							UserAuth: signInUserAuth,
							UserName: "create-reclaimed",
						},
						reclaimedName,
						signInUserAuth,
					)
				},
				writtenSql: `SELECT COUNT(*) FROM network_user WHERE user_auth = $1`,
				writtenArg: signInUserAuth,
			},
			{
				name:          "wallet",
				reclaimedName: "wallet-reclaimed-name",
				create: func(callCtx context.Context, reclaimedName string) networkCreateResult {
					result, err := networkCreateWalletAuth(
						callCtx,
						&NetworkCreateArgs{
							UserName:    "create-reclaimed",
							WalletAuth:  walletAuth,
							NetworkName: reclaimedName,
							Terms:       true,
						},
						reclaimedName,
						false,
					)
					if err != nil {
						t.Errorf("wallet: the wallet auth was refused: %v", err)
					}
					return result
				},
				writtenSql: `SELECT COUNT(*) FROM network_user WHERE wallet_address = $1`,
				writtenArg: signer.address,
			},
		} {
			holdNetworkNameInReclaimCooldown(ctx, c.reclaimedName)
			var result networkCreateResult
			panicValue := callWithForcedFailure(ctx, func(callCtx context.Context) {
				result = c.create(callCtx, c.reclaimedName)
			})
			if panicValue != nil {
				t.Errorf("%s: a name in its cooldown ended with %v, want the refusal", c.name, panicValue)
				continue
			}
			if result.Created || result.refusalStatus != http.StatusConflict || result.refusalMessage != networkNameNotAvailableMessage {
				t.Errorf(
					"%s: a name in its cooldown answered created %t, status %d, message %q, want the 409 name refusal",
					c.name,
					result.Created,
					result.refusalStatus,
					result.refusalMessage,
				)
			}
			if count := countRows(ctx, c.writtenSql, c.writtenArg); count != 0 {
				t.Errorf("%s: the refused create wrote %d user rows", c.name, count)
			}
			if count := countRows(ctx, `SELECT COUNT(*) FROM network WHERE network_name = $1`, c.reclaimedName); count != 0 {
				t.Errorf("%s: %d networks hold the name in its cooldown, want none", c.name, count)
			}
		}
		if count := countRows(ctx, `SELECT COUNT(*) FROM network WHERE network_name = $1`, signUpName); count != 0 {
			t.Errorf("%d networks hold the sign-up's name in its cooldown, want none", count)
		}
	})
}

// A seedphrase sign-up that draws a name in its reclaim cooldown draws again,
// as it does for a name another network holds, and is created under the next
// name.
func TestNetworkCreateSeedphraseDrawsAgainForNameInReclaimCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		reclaimedName := "reclaimed-drawn-name"
		holdNetworkNameInReclaimCooldown(ctx, reclaimedName)
		nextName := "next-drawn-name"

		drawnNames := []string{reclaimedName, nextName}
		drawCount := 0
		settings := &NetworkCreateSeedphraseSettings{
			GenerateName: func() (string, error) {
				drawnName := drawnNames[min(drawCount, len(drawnNames)-1)]
				drawCount += 1
				return drawnName, nil
			},
			NameAttempts: 8,
		}

		var result networkCreateResult
		var err error
		panicValue := callWithForcedFailure(ctx, func(callCtx context.Context) {
			result, err = networkCreateSeedphrase(callCtx, &NetworkCreateArgs{Terms: true}, settings)
		})
		if panicValue != nil || err != nil || !result.Created {
			t.Fatalf("the sign-up answered created %t, %v (panic %v)", result.Created, err, panicValue)
		}
		if result.NetworkName != nextName || drawCount != 2 {
			t.Fatalf("the sign-up was created as %q after %d draws, want %q after 2", result.NetworkName, drawCount, nextName)
		}
		if networkName := networkNameOf(ctx, result.NetworkId); networkName != nextName {
			t.Fatalf("the network is named %q, want %q", networkName, nextName)
		}
		if count := countRows(ctx, `SELECT COUNT(*) FROM network WHERE network_name = $1`, reclaimedName); count != 0 {
			t.Fatalf("%d networks hold the name in its cooldown, want none", count)
		}
	})
}

// An X sign-up's name passes over a handle name in its reclaim cooldown, both
// as the login's suggestion and as the name a create resolves, as it passes
// over a name another network holds: the next suffix is free.
func TestXNetworkNamePassesOverNameInReclaimCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// the search knows no name, so the database decides
		_, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		holdNetworkNameInReclaimCooldown(ctx, "reclaimed-handle")

		if !networkNameTaken(ctx, "reclaimed-handle") {
			t.Errorf("a handle name in its cooldown is free to an X sign-up")
		}
		if networkNameTaken(ctx, "reclaimed-handle-1") {
			t.Errorf("a free handle name is taken")
		}
		if networkName := suggestXNetworkName(ctx, "reclaimed_handle"); networkName != "reclaimed-handle-1" {
			t.Errorf("the handle's suggestion is %q, want %q", networkName, "reclaimed-handle-1")
		}
	})
}

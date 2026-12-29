package main

// `bringyourctl wallets disconnect` (wallets_disconnect.go) and the dry run
// and --expect of `bringyourctl network remove` (network_remove.go). Every
// network and key is synthetic.

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var walletsDisconnectCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

var networkRemoveExpectLine = regexp.MustCompile(`--expect=([0-9a-f]{16})\n`)

func walletsDisconnectTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = walletsDisconnectCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// The newest account-history key of the client, and its address.
func walletsDisconnectTestNewest(t testing.TB, ctx context.Context, clientId server.Id) (key [32]byte, ss58 string) {
	server.Db(ctx, func(conn server.PgConn) {
		var pubkey []byte
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT coldkey_pubkey, coldkey_ss58 FROM st_provider_wallet_history
				WHERE client_id = $1
				ORDER BY set_time DESC, wallet_version DESC
				LIMIT 1
			`,
			clientId,
		).Scan(&pubkey, &ss58))
		copy(key[:], pubkey)
	})
	return
}

// A network whose subnet claim wallet and provider's account-history wallet
// are a key no one may use: the dry run prints both and writes nothing; the
// commit removes the side copy and appends the disconnect row (an empty
// address and the zero key) as the owner's disconnect does, so the provider's
// newest wallet is no key; another network's wallets are untouched; and the
// same commit again is refused, with nothing left to disconnect. A commit
// whose digest is not the network's now (a second provider set to the key
// after the dry run) disconnects nothing.
func TestWalletsDisconnectWritesTheOwnersDisconnect(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := walletsRemoveRefusedKeyTestRefusedKey(t, 4)
		otherKey := walletsRemoveRefusedKeyTestKey(t)

		networkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "disconnect")
		model.SetStWallet(ctx, networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		clientId := server.NewId()
		model.SetStProviderWallet(ctx, clientId, networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)

		otherNetworkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "disconnect-other")
		model.SetStWallet(ctx, otherNetworkId, walletsRemoveRefusedKeyTestSs58(t, otherKey), otherKey)
		otherClientId := server.NewId()
		model.SetStProviderWallet(ctx, otherClientId, otherNetworkId, walletsRemoveRefusedKeyTestSs58(t, otherKey), otherKey)

		args := []string{"wallets", "disconnect", "--network_id=" + networkId.String()}
		exit, stdout, stderr := walletsDisconnectTestRun(t, args)
		match := walletsDisconnectCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"wallets disconnect: dry run (read only) at ",
			fmt.Sprintf("remove the side copy (st_wallet) %s (%x)\n", walletsRemoveRefusedKeyTestSs58(t, key), key[:]),
			fmt.Sprintf("disconnect provider %s from %s (%x): a disconnect row in st_provider_wallet_history\n", clientId, walletsRemoveRefusedKeyTestSs58(t, key), key[:]),
			"state disconnect\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if newest, _ := walletsDisconnectTestNewest(t, ctx, clientId); newest != key || walletsRemoveRefusedKeyTestRowsOf(t, ctx, key).StWallet != 1 {
			t.Fatal("the dry run wrote")
		}

		// a second provider of the network set to the key after the dry run
		secondClientId := server.NewId()
		model.SetStProviderWallet(ctx, secondClientId, networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		exit, _, stderr = walletsDisconnectTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+match[1]))
		if exit != 1 || !strings.Contains(stderr, errWalletsDisconnectDigestMismatch.Error()) {
			t.Fatal("a commit after a change", exit, stderr)
		}
		if newest, _ := walletsDisconnectTestNewest(t, ctx, clientId); newest != key || walletsRemoveRefusedKeyTestRowsOf(t, ctx, key).StWallet != 1 {
			t.Fatal("a refused commit wrote")
		}

		exit, stdout, stderr = walletsDisconnectTestRun(t, args)
		match = walletsDisconnectCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		exit, stdout, stderr = walletsDisconnectTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+match[1]))
		if exit != 0 || stderr != "" || !strings.Contains(stdout, fmt.Sprintf("audit wallets_disconnect network_id=%s network_wallet=true provider_wallets=2 digest=%s\n", networkId, match[1])) {
			t.Fatal("commit", exit, stdout, stderr)
		}
		for _, id := range []server.Id{clientId, secondClientId} {
			if newest, ss58 := walletsDisconnectTestNewest(t, ctx, id); newest != ([32]byte{}) || ss58 != "" {
				t.Fatal("the provider is still mapped", id, newest, ss58)
			}
		}
		if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key); rows.StWallet != 0 || rows.ProviderWalletHistory != 2 {
			t.Fatal("after the commit", rows)
		}
		// the other network keeps its wallets
		if newest, _ := walletsDisconnectTestNewest(t, ctx, otherClientId); newest != otherKey || walletsRemoveRefusedKeyTestRowsOf(t, ctx, otherKey).StWallet != 1 {
			t.Fatal("another network's wallets changed")
		}

		// nothing left to disconnect
		exit, stdout, stderr = walletsDisconnectTestRun(t, args)
		if exit != 1 || !strings.Contains(stdout, "refused: the network has no wallet to disconnect") || walletsDisconnectCommitLine.MatchString(stdout) {
			t.Fatal("a dry run after the commit", exit, stdout, stderr)
		}

		// an id that is not a network
		exit, stdout, _ = walletsDisconnectTestRun(t, []string{"wallets", "disconnect", "--network_id=" + server.NewId().String()})
		if exit != 1 || !strings.Contains(stdout, "state refused") {
			t.Fatal("not a network", exit, stdout)
		}
	})
}

// `network remove --dry-run` removes nothing and prints the digest; --expect
// removes the network when nothing changed, and nothing when something did
// (a renewal recorded after the dry run); the dry run of a network with an
// active Stripe renewal is refused.
func TestNetworkRemoveDryRunAndExpect(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		dryRun := func(networkId server.Id, userId server.Id) (int, string, string) {
			t.Cleanup(server.Testing_ReleasePgReadOnly)
			server.RequirePgReadOnly()
			var out, errOut bytes.Buffer
			exit := runNetworkRemoveDryRun(ctx, &out, &errOut, networkId, userId)
			server.Testing_ReleasePgReadOnly()
			return exit, out.String(), errOut.String()
		}
		expect := func(networkId server.Id, userId server.Id, digest string) (int, string, string) {
			var out, errOut bytes.Buffer
			exit := runNetworkRemoveExpect(ctx, &out, &errOut, networkId, userId, digest)
			return exit, out.String(), errOut.String()
		}

		networkId, userId := walletsRemoveRefusedKeyTestNetwork(ctx, "remove-plan")
		exit, stdout, stderr := dryRun(networkId, userId)
		match := networkRemoveExpectLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			fmt.Sprintf("admin %s (password): sign-ins password 1, sso 0, wallet [], seedphrase 0\n", userId),
			"active renewals: []\n",
			"purchase records left behind: renewals 0, subscription payments 0, payout payments 0, crypto intents 0, paid balances 0, founder rows 0\n",
			"state remove\n",
			fmt.Sprintf("to remove exactly this: bringyourctl network remove --network_id=%s --user_id=%s --expect=%s\n", networkId, userId, match[1]),
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if !model.NetworkExists(ctx, networkId) {
			t.Fatal("the dry run removed the network")
		}

		// a renewal recorded after the dry run (ended, so no refusal)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-48 * time.Hour),
			EndTime:            now.Add(-24 * time.Hour),
			SubscriptionMarket: model.SubscriptionMarketStripe,
			TransactionId:      "in_synthetic_remove_plan",
		}); err != nil {
			t.Fatal(err)
		}
		exit, _, stderr = expect(networkId, userId, match[1])
		if exit != 1 || !strings.Contains(stderr, errNetworkRemoveDigestMismatch.Error()) || !model.NetworkExists(ctx, networkId) {
			t.Fatal("an expect after a change", exit, stderr)
		}

		exit, stdout, stderr = dryRun(networkId, userId)
		match = networkRemoveExpectLine.FindStringSubmatch(stdout)
		if exit != 0 || match == nil || !strings.Contains(stdout, "purchase records left behind: renewals 1, ") {
			t.Fatal("a second dry run", exit, stdout, stderr)
		}
		exit, stdout, stderr = expect(networkId, userId, match[1])
		if exit != 0 || stderr != "" || !strings.Contains(stdout, fmt.Sprintf("audit network_remove network_id=%s user_id=%s brevo_addresses=1 digest=%s\n", networkId, userId, match[1])) {
			t.Fatal("expect", exit, stdout, stderr)
		}
		if model.NetworkExists(ctx, networkId) {
			t.Fatal("the network was not removed")
		}

		// an active Stripe renewal: the dry run is refused
		refusedNetworkId, refusedUserId := walletsRemoveRefusedKeyTestNetwork(ctx, "remove-plan-refused")
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          refusedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-time.Hour),
			EndTime:            now.Add(24 * time.Hour),
			SubscriptionMarket: model.SubscriptionMarketStripe,
			TransactionId:      "in_synthetic_remove_plan_refused",
		}); err != nil {
			t.Fatal(err)
		}
		exit, stdout, stderr = dryRun(refusedNetworkId, refusedUserId)
		if exit != 1 || !strings.Contains(stdout, "refused: an active stripe renewal") || networkRemoveExpectLine.MatchString(stdout) {
			t.Fatal("a refused dry run", exit, stdout, stderr)
		}
		// the wrong admin
		exit, stdout, _ = dryRun(refusedNetworkId, server.NewId())
		if exit != 1 || !strings.Contains(stdout, "refused: --user_id is not the network's admin") {
			t.Fatal("the wrong admin", exit, stdout)
		}
	})
}

// The command lines parse; network remove takes --dry-run or --expect, not
// both; wallets disconnect --commit needs --expect.
func TestWalletsDisconnectAndNetworkRemoveCommandLines(t *testing.T) {
	networkId := server.NewId().String()
	userId := server.NewId().String()
	for _, args := range [][]string{
		{"wallets", "disconnect", "--network_id=" + networkId},
		{"wallets", "disconnect", "--network_id=" + networkId, "--commit", "--expect=0123456789abcdef"},
		{"network", "remove", "--network_id=" + networkId, "--user_id=" + userId},
		{"network", "remove", "--network_id=" + networkId, "--user_id=" + userId, "--dry-run"},
		{"network", "remove", "--network_id=" + networkId, "--user_id=" + userId, "--expect=0123456789abcdef"},
	} {
		if _, err := parseUpgradePlanArgs(args); err != nil {
			t.Fatal(args, err)
		}
	}
	for _, args := range [][]string{
		{"wallets", "disconnect", "--network_id=" + networkId, "--commit"},
		{"wallets", "disconnect"},
		{"network", "remove", "--network_id=" + networkId, "--user_id=" + userId, "--dry-run", "--expect=0123456789abcdef"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

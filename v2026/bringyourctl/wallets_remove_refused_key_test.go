package main

// `bringyourctl wallets remove-refused-key` (wallets_remove_refused_key.go):
// the dry run, the digest-bound commit that removes the rows of a key the
// wallet checks refuse, and its refusals. Every network is synthetic, and
// every key is made here: the refused keys are non-canonical encodings
// (y >= p), the others come from ed25519.GenerateKey.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urfoundation/sn/v2026/ss58"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var walletsRemoveRefusedKeyCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

// A key the wallet checks refuse: y = p + n, a non-canonical encoding, with
// the sign bit set or not. n picks one of the 19 such y values, so the keys of
// one test differ.
func walletsRemoveRefusedKeyTestRefusedKey(t testing.TB, n int) [32]byte {
	if n < 0 || 18 < n {
		t.Fatal("n", n)
	}
	var key [32]byte
	// p = 2^255 - 19, little-endian, plus n
	key[0] = byte(0xed + n)
	for i := 1; i < 31; i += 1 {
		key[i] = 0xff
	}
	key[31] = 0x7f
	var sign [1]byte
	if _, err := rand.Read(sign[:]); err != nil {
		t.Fatal(err)
	}
	key[31] |= sign[0] & 0x80
	if protocol.CheckEd25519PublicKey(key[:]) == nil {
		t.Fatal("the check accepts the refused test key", key)
	}
	return key
}

// A key the wallet checks accept.
func walletsRemoveRefusedKeyTestKey(t testing.TB) [32]byte {
	publicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.CheckEd25519PublicKey(publicKey); err != nil {
		t.Fatal(err)
	}
	return [32]byte(publicKey)
}

func walletsRemoveRefusedKeyTestSolana(key [32]byte) string {
	return base58.Encode(key[:])
}

func walletsRemoveRefusedKeyTestSs58(t testing.TB, key [32]byte) string {
	address, err := ss58.Encode(key, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func walletsRemoveRefusedKeyTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = walletsRemoveRefusedKeyCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

func walletsRemoveRefusedKeyTestArgs(key [32]byte) []string {
	return []string{"wallets", "remove-refused-key", fmt.Sprintf("--key=%x", key[:])}
}

func walletsRemoveRefusedKeyTestNetwork(ctx context.Context, name string) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String()[24:], userId)
	return
}

// Makes the network's admin an account that signs in with the wallet.
func walletsRemoveRefusedKeyTestWalletUser(ctx context.Context, userId server.Id, authType model.AuthType, address string, blockchain string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user SET auth_type = $2, wallet_address = $3, wallet_blockchain = $4 WHERE user_id = $1`,
			userId,
			authType,
			address,
			blockchain,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user_auth_wallet (user_id, wallet_address, blockchain) VALUES ($1, $2, $3)`,
			userId,
			address,
			blockchain,
		))
	})
}

// A payout wallet, selected when selected.
func walletsRemoveRefusedKeyTestAccountWallet(ctx context.Context, networkId server.Id, address string, selected bool) (walletId server.Id) {
	walletId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO account_wallet (wallet_id, network_id, wallet_type, blockchain, wallet_address, active, default_token_type)
				VALUES ($1, $2, 'external', 'SOL', $3, true, 'USDC')
			`,
			walletId,
			networkId,
			address,
		))
		if selected {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO payout_wallet (network_id, wallet_id) VALUES ($1, $2)`,
				networkId,
				walletId,
			))
		}
	})
	return
}

func walletsRemoveRefusedKeyTestChallenge(ctx context.Context, address string, blockchain string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO wallet_auth_challenge (challenge_id, challenge_value, wallet_address, blockchain, expire_time)
				VALUES ($1, $2, $3, $4, $5)
			`,
			server.NewId(),
			"synthetic-"+server.NewId().String(),
			address,
			blockchain,
			server.NowUtc().Add(5*time.Minute),
		))
	})
}

func walletsRemoveRefusedKeyTestCount(ctx context.Context, sql string, args ...any) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// The rows a key names, by table.
type walletsRemoveRefusedKeyTestRows struct {
	AccountWallet          int
	StWallet               int
	Challenge              int
	NetworkUser            int
	NetworkUserAuthWallet  int
	ProviderWalletHistory  int
	PayoutWalletOfNetworks int
}

func walletsRemoveRefusedKeyTestRowsOf(t testing.TB, ctx context.Context, key [32]byte, payoutNetworkIds ...server.Id) walletsRemoveRefusedKeyTestRows {
	addresses := []string{walletsRemoveRefusedKeyTestSolana(key), walletsRemoveRefusedKeyTestSs58(t, key)}
	if payoutNetworkIds == nil {
		payoutNetworkIds = []server.Id{}
	}
	return walletsRemoveRefusedKeyTestRows{
		AccountWallet:          walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM account_wallet WHERE wallet_address = ANY($1)`, addresses),
		StWallet:               walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM st_wallet WHERE coldkey_pubkey = $1`, key[:]),
		Challenge:              walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM wallet_auth_challenge WHERE wallet_address = ANY($1)`, addresses),
		NetworkUser:            walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM network_user WHERE wallet_address = ANY($1)`, addresses),
		NetworkUserAuthWallet:  walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM network_user_auth_wallet WHERE wallet_address = ANY($1)`, addresses),
		ProviderWalletHistory:  walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM st_provider_wallet_history WHERE coldkey_pubkey = $1`, key[:]),
		PayoutWalletOfNetworks: walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM payout_wallet WHERE network_id = ANY($1)`, payoutNetworkIds),
	}
}

// A refused key's rows, as a proof of concept leaves them: an account signed
// in by its Solana address with that payout wallet selected, an account signed
// in by its ss58 address, another network's subnet claim wallet and a
// provider's wallet history, and sign-in challenges. Another refused key and an
// ordinary key hold the same kinds of rows. The dry run prints what a commit
// removes and keeps and writes nothing; the commit removes exactly the payout
// wallet and its selection, the subnet claim wallet and the challenges of the
// key; it keeps the accounts (each administers a network), their sign-ins and
// the append-only history; it touches no row of the other keys; and the same
// commit again is refused, with nothing left to remove.
func TestWalletsRemoveRefusedKeyRemovesExactlyTheKeysRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := walletsRemoveRefusedKeyTestRefusedKey(t, 3)
		otherRefusedKey := walletsRemoveRefusedKeyTestRefusedKey(t, 7)
		ordinaryKey := walletsRemoveRefusedKeyTestKey(t)

		// the key's rows
		solanaNetworkId, solanaUserId := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-solana")
		walletsRemoveRefusedKeyTestWalletUser(ctx, solanaUserId, model.AuthTypeSolana, walletsRemoveRefusedKeyTestSolana(key), "SOL")
		payoutWalletId := walletsRemoveRefusedKeyTestAccountWallet(ctx, solanaNetworkId, walletsRemoveRefusedKeyTestSolana(key), true)
		bittensorNetworkId, bittensorUserId := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-bittensor")
		walletsRemoveRefusedKeyTestWalletUser(ctx, bittensorUserId, model.AuthTypeBittensor, walletsRemoveRefusedKeyTestSs58(t, key), "TAO")
		subnetNetworkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-subnet")
		model.SetStWallet(ctx, subnetNetworkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		providerClientId := server.NewId()
		model.SetStProviderWallet(ctx, providerClientId, subnetNetworkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSolana(key), "SOL")
		walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSolana(key), "SOL")
		walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSs58(t, key), "TAO")

		// the same kinds of rows for another refused key and an ordinary key
		otherNetworkIds := []server.Id{}
		for _, otherKey := range [][32]byte{otherRefusedKey, ordinaryKey} {
			networkId, userId := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-other")
			walletsRemoveRefusedKeyTestWalletUser(ctx, userId, model.AuthTypeSolana, walletsRemoveRefusedKeyTestSolana(otherKey), "SOL")
			walletsRemoveRefusedKeyTestAccountWallet(ctx, networkId, walletsRemoveRefusedKeyTestSolana(otherKey), true)
			model.SetStWallet(ctx, networkId, walletsRemoveRefusedKeyTestSs58(t, otherKey), otherKey)
			model.SetStProviderWallet(ctx, server.NewId(), networkId, walletsRemoveRefusedKeyTestSs58(t, otherKey), otherKey)
			walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSolana(otherKey), "SOL")
			otherNetworkIds = append(otherNetworkIds, networkId)
		}
		otherRows := walletsRemoveRefusedKeyTestRows{
			AccountWallet:          1,
			StWallet:               1,
			Challenge:              1,
			NetworkUser:            1,
			NetworkUserAuthWallet:  1,
			ProviderWalletHistory:  1,
			PayoutWalletOfNetworks: 1,
		}
		keyRows := walletsRemoveRefusedKeyTestRows{
			AccountWallet:          1,
			StWallet:               1,
			Challenge:              3,
			NetworkUser:            2,
			NetworkUserAuthWallet:  2,
			ProviderWalletHistory:  1,
			PayoutWalletOfNetworks: 1,
		}
		checkRows := func(when string, want walletsRemoveRefusedKeyTestRows) {
			if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key, solanaNetworkId); rows != want {
				t.Fatalf("%s: the key's rows %+v, want %+v", when, rows, want)
			}
			for i, otherKey := range [][32]byte{otherRefusedKey, ordinaryKey} {
				if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, otherKey, otherNetworkIds[i]); rows != otherRows {
					t.Fatalf("%s: other key %d's rows %+v, want %+v", when, i, rows, otherRows)
				}
			}
		}
		checkRows("before", keyRows)

		args := walletsRemoveRefusedKeyTestArgs(key)
		exit, stdout, stderr := walletsRemoveRefusedKeyTestRun(t, args)
		match := walletsRemoveRefusedKeyCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"wallets remove-refused-key: dry run (read only) at ",
			fmt.Sprintf("key %x (the wallet checks refuse it: %s)\n", key[:], protocol.ErrEd25519PublicKeyNonCanonical),
			"  solana " + walletsRemoveRefusedKeyTestSolana(key) + "\n",
			"  ss58 " + walletsRemoveRefusedKeyTestSs58(t, key) + "\n",
			fmt.Sprintf("remove account_wallet %s: network %s, SOL, active true, created ", payoutWalletId, solanaNetworkId),
			fmt.Sprintf("remove payout_wallet of network %s: it selects the wallet above\n", solanaNetworkId),
			fmt.Sprintf("remove st_wallet of network %s: the subnet claim wallet, set ", subnetNetworkId),
			"remove wallet_auth_challenge 3 (used 0; SOL,TAO; created ",
			fmt.Sprintf("keep network_user %s (solana): it administers network %s, which removing it would leave without its admin\n", solanaUserId, solanaNetworkId),
			fmt.Sprintf("keep network_user %s (bittensor): it administers network %s, which removing it would leave without its admin\n", bittensorUserId, bittensorNetworkId),
			fmt.Sprintf("keep network_user_auth_wallet %s SOL: an account's sign-in, kept with its account\n", solanaUserId),
			fmt.Sprintf("keep network_user_auth_wallet %s TAO: an account's sign-in, kept with its account\n", bittensorUserId),
			fmt.Sprintf("client %s, network %s, set ", providerClientId, subnetNetworkId),
			"append-only; still its client's newest row: the release settlement maps the provider to the key until a later row\n",
			"rows: remove account_wallet 1, payout_wallet 1, st_wallet 1, wallet_auth_challenge 3; keep network_user 2, network_user_auth_wallet 2, st_provider_wallet_history 1, records 0\n",
			"state remove\n",
			fmt.Sprintf("to remove exactly this: bringyourctl wallets remove-refused-key --key=%x --commit --expect=%s\n", key[:], match[1]),
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		checkRows("after the dry run", keyRows)

		commitArgs := append(append([]string{}, args...), "--commit", "--expect="+match[1])
		exit, stdout, stderr = walletsRemoveRefusedKeyTestRun(t, commitArgs)
		wantAudit := fmt.Sprintf(
			"audit wallets_remove_refused_key key=%x account_wallet=1 payout_wallet=1 st_wallet=1 wallet_auth_challenge=3 kept_network_user=2 kept_network_user_auth_wallet=2 kept_st_provider_wallet_history=1 digest=%s\n",
			key[:],
			match[1],
		)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, wantAudit) {
			t.Fatal("commit", exit, stdout, stderr)
		}
		checkRows("after the commit", walletsRemoveRefusedKeyTestRows{
			AccountWallet:          0,
			StWallet:               0,
			Challenge:              0,
			NetworkUser:            2,
			NetworkUserAuthWallet:  2,
			ProviderWalletHistory:  1,
			PayoutWalletOfNetworks: 0,
		})
		// the networks keep their admins
		if count := walletsRemoveRefusedKeyTestCount(ctx, `SELECT COUNT(*) FROM network JOIN network_user ON network_user.user_id = network.admin_user_id WHERE network.network_id = ANY($1)`, []server.Id{solanaNetworkId, bittensorNetworkId, subnetNetworkId}); count != 3 {
			t.Fatal("networks with their admin", count)
		}

		// the same commit again: nothing is left to remove
		exit, stdout, stderr = walletsRemoveRefusedKeyTestRun(t, commitArgs)
		if exit != 1 || !strings.Contains(stdout, "refused: nothing to remove\n") || !strings.Contains(stderr, errWalletsRemoveRefusedKeyRefused.Error()) {
			t.Fatal("a repeated commit", exit, stdout, stderr)
		}
		exit, stdout, stderr = walletsRemoveRefusedKeyTestRun(t, args)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "state none\n") || walletsRemoveRefusedKeyCommitLine.MatchString(stdout) {
			t.Fatal("a dry run after the commit", exit, stdout, stderr)
		}
	})
}

// The digest binds every row the dry run prints but the challenges. A commit
// whose digest no longer matches (a new subnet wallet set to the key, or a
// provider history row appended) removes nothing; a fresh dry run's digest
// commits; a challenge asked for between that dry run and its commit does not
// change the digest, and the commit removes it.
func TestWalletsRemoveRefusedKeyRefusesWhenTheRowsChanged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := walletsRemoveRefusedKeyTestRefusedKey(t, 11)
		args := walletsRemoveRefusedKeyTestArgs(key)

		networkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-changed")
		walletsRemoveRefusedKeyTestAccountWallet(ctx, networkId, walletsRemoveRefusedKeyTestSolana(key), false)
		model.SetStWallet(ctx, networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)

		dryRun := func() string {
			exit, stdout, stderr := walletsRemoveRefusedKeyTestRun(t, args)
			match := walletsRemoveRefusedKeyCommitLine.FindStringSubmatch(stdout)
			if exit != 0 || stderr != "" || match == nil {
				t.Fatal("dry run", exit, stdout, stderr)
			}
			return match[1]
		}
		commit := func(digest string) (int, string, string) {
			return walletsRemoveRefusedKeyTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+digest))
		}

		digest := dryRun()

		// a new row the dry run did not see
		newNetworkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-changed-new")
		model.SetStWallet(ctx, newNetworkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		exit, _, stderr := commit(digest)
		if exit != 1 || !strings.Contains(stderr, errWalletsRemoveRefusedKeyDigestMismatch.Error()) {
			t.Fatal("a commit after a new row", exit, stderr)
		}
		if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key); rows.AccountWallet != 1 || rows.StWallet != 2 {
			t.Fatal("a refused commit removed", rows)
		}

		// a kept row the dry run did not see
		digest = dryRun()
		model.SetStProviderWallet(ctx, server.NewId(), networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		exit, _, stderr = commit(digest)
		if exit != 1 || !strings.Contains(stderr, errWalletsRemoveRefusedKeyDigestMismatch.Error()) {
			t.Fatal("a commit after a new history row", exit, stderr)
		}
		if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key); rows.AccountWallet != 1 || rows.StWallet != 2 || rows.ProviderWalletHistory != 1 {
			t.Fatal("a refused commit removed", rows)
		}

		// a challenge does not change the digest, and the commit removes it
		digest = dryRun()
		walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSolana(key), "SOL")
		exit, stdout, stderr := commit(digest)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, " account_wallet=1 payout_wallet=0 st_wallet=2 wallet_auth_challenge=1 ") {
			t.Fatal("the commit", exit, stdout, stderr)
		}
		if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key); rows.AccountWallet != 0 || rows.StWallet != 0 || rows.Challenge != 0 || rows.ProviderWalletHistory != 1 {
			t.Fatal("after the commit", rows)
		}
	})
}

// Refused, writing nothing: a key the wallet checks accept (it can be anyone's
// wallet), the zero key (the disconnect marker) and a payout wallet that a
// payment names. A key with no rows is a dry run with nothing to remove, and
// its commit is refused. A key that does not parse exits 2.
func TestWalletsRemoveRefusedKeyRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// an ordinary key
		ordinaryKey := walletsRemoveRefusedKeyTestKey(t)
		ordinaryNetworkId, ordinaryUserId := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-ordinary")
		walletsRemoveRefusedKeyTestWalletUser(ctx, ordinaryUserId, model.AuthTypeSolana, walletsRemoveRefusedKeyTestSolana(ordinaryKey), "SOL")
		walletsRemoveRefusedKeyTestAccountWallet(ctx, ordinaryNetworkId, walletsRemoveRefusedKeyTestSolana(ordinaryKey), true)
		model.SetStWallet(ctx, ordinaryNetworkId, walletsRemoveRefusedKeyTestSs58(t, ordinaryKey), ordinaryKey)
		walletsRemoveRefusedKeyTestChallenge(ctx, walletsRemoveRefusedKeyTestSolana(ordinaryKey), "SOL")
		ordinaryRows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, ordinaryKey, ordinaryNetworkId)
		for _, extra := range [][]string{nil, {"--commit", "--expect=0123456789abcdef"}} {
			exit, stdout, stderr := walletsRemoveRefusedKeyTestRun(t, append(walletsRemoveRefusedKeyTestArgs(ordinaryKey), extra...))
			if exit != 1 || !strings.Contains(stdout, "refused: the wallet checks accept this key") || !strings.Contains(stderr, errWalletsRemoveRefusedKeyRefused.Error()) {
				t.Fatal("an ordinary key", extra, exit, stdout, stderr)
			}
			if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, ordinaryKey, ordinaryNetworkId); rows != ordinaryRows {
				t.Fatal("an ordinary key's rows changed", rows, ordinaryRows)
			}
		}

		// the zero key
		exit, stdout, stderr := walletsRemoveRefusedKeyTestRun(t, []string{"wallets", "remove-refused-key", "--key=" + strings.Repeat("0", 64)})
		if exit != 1 || !strings.Contains(stdout, "refused: the zero key is the wallet disconnect's marker") || !strings.Contains(stderr, errWalletsRemoveRefusedKeyRefused.Error()) {
			t.Fatal("the zero key", exit, stdout, stderr)
		}

		// a payout wallet a payment names
		key := walletsRemoveRefusedKeyTestRefusedKey(t, 15)
		networkId, _ := walletsRemoveRefusedKeyTestNetwork(ctx, "refused-key-paid")
		walletId := walletsRemoveRefusedKeyTestAccountWallet(ctx, networkId, walletsRemoveRefusedKeyTestSolana(key), true)
		model.SetStWallet(ctx, networkId, walletsRemoveRefusedKeyTestSs58(t, key), key)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO account_payment (payment_id, payment_plan_id, network_id, wallet_id, payout_byte_count, payout_nano_cents, min_sweep_time)
					VALUES ($1, $2, $3, $4, 100, 100, $5)
				`,
				server.NewId(),
				server.NewId(),
				networkId,
				walletId,
				server.NowUtc(),
			))
		})
		paidRows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key, networkId)
		for _, extra := range [][]string{nil, {"--commit", "--expect=0123456789abcdef"}} {
			exit, stdout, stderr := walletsRemoveRefusedKeyTestRun(t, append(walletsRemoveRefusedKeyTestArgs(key), extra...))
			if exit != 1 || !strings.Contains(stdout, fmt.Sprintf("refused: payout wallet %s (network %s): 1 payment(s) name it, and a payment keeps its wallet\n", walletId, networkId)) || !strings.Contains(stderr, errWalletsRemoveRefusedKeyRefused.Error()) {
				t.Fatal("a paid wallet", extra, exit, stdout, stderr)
			}
			if rows := walletsRemoveRefusedKeyTestRowsOf(t, ctx, key, networkId); rows != paidRows {
				t.Fatal("a paid wallet's rows changed", rows, paidRows)
			}
		}

		// a refused key with no rows
		emptyKey := walletsRemoveRefusedKeyTestRefusedKey(t, 18)
		exit, stdout, stderr = walletsRemoveRefusedKeyTestRun(t, walletsRemoveRefusedKeyTestArgs(emptyKey))
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "state none\n") || walletsRemoveRefusedKeyCommitLine.MatchString(stdout) {
			t.Fatal("a key with no rows", exit, stdout, stderr)
		}
		exit, stdout, stderr = walletsRemoveRefusedKeyTestRun(t, append(walletsRemoveRefusedKeyTestArgs(emptyKey), "--commit", "--expect=0123456789abcdef"))
		if exit != 1 || !strings.Contains(stdout, "refused: nothing to remove\n") {
			t.Fatal("a commit with no rows", exit, stdout, stderr)
		}

		// a key that does not parse
		exit, _, stderr = walletsRemoveRefusedKeyTestRun(t, []string{"wallets", "remove-refused-key", "--key=not-a-key"})
		if exit != 2 || !strings.Contains(stderr, "--key \"not-a-key\"") {
			t.Fatal("an unparsed key", exit, stderr)
		}
	})
}

// The command parses as a dry run and with a commit; --commit needs --expect.
// The key parses from hex (with or without 0x), its Solana address and its
// ss58 address to the same bytes.
func TestWalletsRemoveRefusedKeyCommandLine(t *testing.T) {
	key := walletsRemoveRefusedKeyTestRefusedKey(t, 5)
	keyHex := fmt.Sprintf("%x", key[:])
	for _, args := range [][]string{
		{"wallets", "remove-refused-key", "--key=" + keyHex},
		{"wallets", "remove-refused-key", "--key=" + keyHex, "--commit", "--expect=0123456789abcdef"},
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		removeRefusedKey, _ := opts.Bool("remove-refused-key")
		parsedKey, _ := opts.String("--key")
		if !removeRefusedKey || parsedKey != keyHex {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"wallets", "remove-refused-key", "--key=" + keyHex, "--commit"},
		{"wallets", "remove-refused-key", "--key=" + keyHex, "--expect=0123456789abcdef"},
		{"wallets", "remove-refused-key"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}

	for _, value := range []string{keyHex, "0x" + keyHex, walletsRemoveRefusedKeyTestSolana(key), walletsRemoveRefusedKeyTestSs58(t, key)} {
		parsed, err := parseWalletsRemoveRefusedKey(value)
		if err != nil || parsed != key {
			t.Fatal("key", value, parsed, err)
		}
	}
	for _, value := range []string{"", "not-a-key", keyHex[:62]} {
		if _, err := parseWalletsRemoveRefusedKey(value); err == nil {
			t.Fatal("an invalid key parsed", value)
		}
	}
}

// The digest names every removed and kept row and no challenge.
func TestWalletsRemoveRefusedKeyDigestBindsEveryRowButTheChallenges(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	newPlan := func() *walletsRemoveRefusedKeyPlan {
		return &walletsRemoveRefusedKeyPlan{
			Key: [32]byte{0xee},
			AccountWallets: []*walletsRemoveRefusedKeyAccountWallet{
				{WalletId: server.RequireIdFromBytes(make([]byte, 16)), NetworkId: server.RequireIdFromBytes(make([]byte, 16)), Blockchain: "SOL", Active: true, CreateTime: now, PayoutNetworkIds: []server.Id{}},
			},
			StWallets:       []*walletsRemoveRefusedKeyStWallet{{SetTime: now}},
			Users:           []*walletsRemoveRefusedKeyUser{{AuthType: "solana", NetworkIds: []server.Id{}}},
			AuthWallets:     []*walletsRemoveRefusedKeyAuthWallet{{Blockchain: "SOL"}},
			ProviderWallets: []*walletsRemoveRefusedKeyProviderWallet{{WalletVersion: 1, SetTime: now, Newest: true}},
			References:      []*walletsRemoveRefusedKeyReference{{Table: "st_payout_leaf", Column: "coldkey"}},
		}
	}
	digestOf := walletsRemoveRefusedKeyDigest
	want := digestOf(newPlan())

	challenges := newPlan()
	challenges.Challenges = walletsRemoveRefusedKeyChallenges{Count: 5, UsedCount: 1, Blockchains: []string{"SOL"}, FirstCreateTime: now, LastCreateTime: now}
	if digestOf(challenges) != want {
		t.Fatal("the challenges changed the digest")
	}

	for name, change := range map[string]func(*walletsRemoveRefusedKeyPlan){
		"payment": func(plan *walletsRemoveRefusedKeyPlan) { plan.AccountWallets[0].PaymentCount = 1 },
		"payout": func(plan *walletsRemoveRefusedKeyPlan) {
			plan.AccountWallets[0].PayoutNetworkIds = []server.Id{server.NewId()}
		},
		"st wallet": func(plan *walletsRemoveRefusedKeyPlan) {
			plan.StWallets = append(plan.StWallets, &walletsRemoveRefusedKeyStWallet{})
		},
		"user network":    func(plan *walletsRemoveRefusedKeyPlan) { plan.Users[0].NetworkIds = []server.Id{server.NewId()} },
		"auth wallet":     func(plan *walletsRemoveRefusedKeyPlan) { plan.AuthWallets[0].Blockchain = "TAO" },
		"history newest":  func(plan *walletsRemoveRefusedKeyPlan) { plan.ProviderWallets[0].Newest = false },
		"record":          func(plan *walletsRemoveRefusedKeyPlan) { plan.References[0].Count = 1 },
		"account wallet":  func(plan *walletsRemoveRefusedKeyPlan) { plan.AccountWallets = nil },
		"history version": func(plan *walletsRemoveRefusedKeyPlan) { plan.ProviderWallets[0].WalletVersion = 2 },
		"key":             func(plan *walletsRemoveRefusedKeyPlan) { plan.Key[0] = 0xef },
	} {
		plan := newPlan()
		change(plan)
		if digestOf(plan) == want {
			t.Fatal("the digest does not bind", name)
		}
	}
}

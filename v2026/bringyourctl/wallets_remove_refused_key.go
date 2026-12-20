// `bringyourctl wallets remove-refused-key --key=<key>` removes the rows that
// name an ed25519 key the wallet checks refuse (connect
// protocol.CheckEd25519PublicKey): a small-order or non-canonically encoded
// key. No one holds such a key's private key, so an account, payout wallet or
// subnet wallet set to it belongs to no one, and a payout to it is lost. The
// checks refuse every such key now; this command clears the rows a key left
// before them.
//
// It finds the key's rows by its exact bytes and its two address forms, the
// Solana base58 and the Bittensor ss58 (prefix 42), and sorts them:
//
// Removed by a commit:
//   - a payout wallet (account_wallet) and a payout selection that names it
//     (payout_wallet), as removing a wallet in the app does;
//   - a network's subnet claim wallet (st_wallet), the side copy the wallet
//     disconnect removes (model/st_wallet_disconnect.go);
//   - wallet sign-in challenges (wallet_auth_challenge).
//
// Kept, and printed with the reason:
//   - an account signed in by the key (network_user) and its wallet sign-in
//     (network_user_auth_wallet): the user administers a network, which would
//     be left without its admin; removing an account is the network removal's
//     work, never this command's;
//   - a provider's wallet history (st_provider_wallet_history), which is
//     append-only (a trigger refuses a delete) so that no past epoch's payout
//     owner is rewritten; the dry run says whether the row is still its
//     provider's newest;
//   - settled or consented records that name the key: payout wallet
//     resolutions, ledger accounts and amounts, payout leaves, wallet and
//     hotkey consents, census members, extender keys.
//
// Refused, writing nothing:
//   - a key the check accepts: it can be anyone's real wallet;
//   - the zero key: it is the wallet disconnect's marker in the provider
//     wallet history, and the Solana System Program's address;
//   - a payout wallet that a payment names, pending, paid or canceled: a
//     payment keeps its wallet;
//   - nothing to remove.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints every row, what a
// commit does with it and why, and the digest a commit must name. The digest
// binds every row it prints but the challenges: the taskworker removes a
// challenge a day after it expires, and anyone can ask for a new one at any
// time, so they come and go on their own. A commit removes the challenges
// there are then; none of them can ever be answered, because no signature
// verifies under the key.
//
// A commit locks the rows it removes, reads everything again in its
// transaction, refuses unless the digest is the expected one, removes the
// rows by their keys, checks each count, and prints the audit line, also in
// the process log.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"
	"github.com/mr-tron/base58"

	"github.com/urfoundation/sn/v2026/ss58"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// a commit can remove the rows
	walletsRemoveRefusedKeyStateRemove = "remove"
	// nothing to remove; a commit is refused
	walletsRemoveRefusedKeyStateNone = "none"
	// a check failed; nothing will be written
	walletsRemoveRefusedKeyStateRefused = "refused"
)

var errWalletsRemoveRefusedKeyRefused = errors.New("wallets remove-refused-key: refused; nothing was written")

var errWalletsRemoveRefusedKeyDigestMismatch = errors.New("wallets remove-refused-key: --expect is not the digest of the key's rows now; nothing was written; run the dry run again")

var errWalletsRemoveRefusedKeyCountChanged = errors.New("wallets remove-refused-key: a row changed during the commit; nothing was written; run the dry run again")

// A payout wallet whose address is the key.
type walletsRemoveRefusedKeyAccountWallet struct {
	WalletId   server.Id
	NetworkId  server.Id
	Blockchain string
	Active     bool
	CreateTime time.Time
	// payments that name the wallet, in any state
	PaymentCount int
	// networks whose payout selection names the wallet
	PayoutNetworkIds []server.Id
}

// A network's subnet claim wallet that is the key.
type walletsRemoveRefusedKeyStWallet struct {
	NetworkId server.Id
	SetTime   time.Time
}

// An account whose sign-in wallet is the key.
type walletsRemoveRefusedKeyUser struct {
	UserId   server.Id
	AuthType string
	// the networks the user administers
	NetworkIds []server.Id
}

// A wallet sign-in whose address is the key.
type walletsRemoveRefusedKeyAuthWallet struct {
	UserId     server.Id
	Blockchain string
}

// A provider's wallet history row that names the key.
type walletsRemoveRefusedKeyProviderWallet struct {
	WalletVersion int64
	ClientId      server.Id
	NetworkId     server.Id
	SetTime       time.Time
	// no later row for the client: the release settlement maps the provider
	// to the key
	Newest bool
}

// Rows of a settled or consented record that name the key.
type walletsRemoveRefusedKeyReference struct {
	Table  string
	Column string
	Count  int
}

// The records that may name the key and are never removed here, read by the
// key's bytes.
var walletsRemoveRefusedKeyReferenceColumns = []struct {
	table  string
	column string
}{
	{"st_payout_wallet_resolution", "coldkey"},
	{"st_ledger_v2_account", "coldkey"},
	{"st_ledger_v2_amount", "coldkey"},
	{"st_payout_leaf", "coldkey"},
	{"st_verified_wallet_consent", "wallet"},
	{"st_verified_wallet_consent", "prospective_signer"},
	{"hotkey_wallet_mapping_consent", "hotkey"},
	{"ctf_census_member", "coldkey"},
	{"network_extender", "public_key"},
}

type walletsRemoveRefusedKeyChallenges struct {
	Count       int
	UsedCount   int
	Blockchains []string
	// the first and last create time; zero when there are none
	FirstCreateTime time.Time
	LastCreateTime  time.Time
}

type walletsRemoveRefusedKeyPlan struct {
	Time  time.Time
	Key   [32]byte
	State string
	// why the commit is refused; empty unless the state is refused
	Refusals []string
	// why the wallet checks refuse the key
	KeyRefusal string
	Solana     string
	Ss58       string

	// removed by a commit
	AccountWallets []*walletsRemoveRefusedKeyAccountWallet
	StWallets      []*walletsRemoveRefusedKeyStWallet
	// removed by a commit, not in the digest
	Challenges walletsRemoveRefusedKeyChallenges

	// kept
	Users           []*walletsRemoveRefusedKeyUser
	AuthWallets     []*walletsRemoveRefusedKeyAuthWallet
	ProviderWallets []*walletsRemoveRefusedKeyProviderWallet
	References      []*walletsRemoveRefusedKeyReference

	// set when the state is remove
	Digest string

	// a commit: what it removed
	Removed *walletsRemoveRefusedKeyRemoved
}

type walletsRemoveRefusedKeyRemoved struct {
	AccountWalletCount int
	PayoutWalletCount  int
	StWalletCount      int
	ChallengeCount     int
}

func (self *walletsRemoveRefusedKeyPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func (self *walletsRemoveRefusedKeyPlan) addresses() []string {
	return []string{self.Solana, self.Ss58}
}

func (self *walletsRemoveRefusedKeyPlan) payoutSelectionCount() int {
	count := 0
	for _, wallet := range self.AccountWallets {
		count += len(wallet.PayoutNetworkIds)
	}
	return count
}

func walletsRemoveRefusedKeyCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	keyValue, _ := opts.String("--key")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runWalletsRemoveRefusedKey(context.Background(), stdout, stderr, keyValue, commit, expect)
}

// The key as 64 hex digits (an optional 0x), a Solana base58 address or a
// Bittensor ss58 address.
func parseWalletsRemoveRefusedKey(value string) ([32]byte, error) {
	var key [32]byte
	value = strings.TrimSpace(value)
	hexValue := strings.TrimPrefix(strings.TrimPrefix(value, "0x"), "0X")
	if len(hexValue) == 64 {
		if b, err := hex.DecodeString(hexValue); err == nil {
			copy(key[:], b)
			return key, nil
		}
	}
	if b, err := base58.Decode(value); err == nil && len(b) == 32 {
		copy(key[:], b)
		return key, nil
	}
	if b, err := model.DecodeBittensorAddress(value); err == nil {
		return b, nil
	}
	return key, fmt.Errorf("not 64 hex digits, a Solana address or a Bittensor ss58 address")
}

// Prints the plan and returns the exit code: 0 for a dry run that can remove
// or finds nothing, and for a commit that removed; 1 for a refusal or a
// failure, which write nothing; 2 for an argument that does not parse. A dry
// run that can remove ends with the command that removes exactly what it
// printed.
func runWalletsRemoveRefusedKey(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	keyValue string,
	commit bool,
	expect string,
) int {
	key, err := parseWalletsRemoveRefusedKey(keyValue)
	if err != nil {
		fmt.Fprintf(stderr, "wallets remove-refused-key: --key %q: %s\n", keyValue, err)
		return 2
	}

	var plan *walletsRemoveRefusedKeyPlan
	if commit {
		plan, err = commitWalletsRemoveRefusedKey(ctx, key, strings.TrimSpace(expect))
	} else {
		plan, err = planWalletsRemoveRefusedKey(ctx, key)
	}
	if plan != nil {
		fmt.Fprint(stdout, walletsRemoveRefusedKeyText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "wallets remove-refused-key: no plan; nothing was written\n")
		return 1
	}
	if plan.State == walletsRemoveRefusedKeyStateRefused {
		fmt.Fprintf(stderr, "%s\n", errWalletsRemoveRefusedKeyRefused)
		return 1
	}
	if commit {
		if plan.Removed == nil {
			fmt.Fprintf(stderr, "wallets remove-refused-key: the commit reported nothing removed\n")
			return 1
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit wallets_remove_refused_key key=%x account_wallet=%d payout_wallet=%d st_wallet=%d wallet_auth_challenge=%d kept_network_user=%d kept_network_user_auth_wallet=%d kept_st_provider_wallet_history=%d digest=%s",
			plan.Key[:],
			plan.Removed.AccountWalletCount,
			plan.Removed.PayoutWalletCount,
			plan.Removed.StWalletCount,
			plan.Removed.ChallengeCount,
			len(plan.Users),
			len(plan.AuthWallets),
			len(plan.ProviderWallets),
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[wallets-remove-refused-key]%s\n", line)
		return 0
	}
	if plan.State == walletsRemoveRefusedKeyStateRemove {
		fmt.Fprintf(
			stdout,
			"to remove exactly this: bringyourctl wallets remove-refused-key --key=%x --commit --expect=%s\n",
			plan.Key[:],
			plan.Digest,
		)
	}
	return 0
}

// The dry run: the plan in one read-only transaction.
func planWalletsRemoveRefusedKey(ctx context.Context, key [32]byte) (plan *walletsRemoveRefusedKeyPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readWalletsRemoveRefusedKey(ctx, tx, key, server.NowUtc(), false)
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Removes the rows when their digest is expect. Returns the plan it read under
// the locks, and an error when it refuses or fails, in which case nothing was
// written.
func commitWalletsRemoveRefusedKey(ctx context.Context, key [32]byte, expect string) (plan *walletsRemoveRefusedKeyPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitWalletsRemoveRefusedKeyInTx(ctx, tx, key, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Removed = nil
		}
		returnErr = err
	})
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the first write; a count that differs from the plan
// after a write raises, which rolls the transaction back.
func commitWalletsRemoveRefusedKeyInTx(
	ctx context.Context,
	tx server.PgTx,
	key [32]byte,
	expect string,
	now time.Time,
) (*walletsRemoveRefusedKeyPlan, error) {
	plan := readWalletsRemoveRefusedKey(ctx, tx, key, now, true)
	if plan.State == walletsRemoveRefusedKeyStateRefused {
		return plan, errWalletsRemoveRefusedKeyRefused
	}
	if plan.State != walletsRemoveRefusedKeyStateRemove {
		plan.refuse("nothing to remove")
		plan.State = walletsRemoveRefusedKeyStateRefused
		return plan, errWalletsRemoveRefusedKeyRefused
	}
	if plan.Digest != expect {
		return plan, errWalletsRemoveRefusedKeyDigestMismatch
	}

	removed := &walletsRemoveRefusedKeyRemoved{}
	expectCount := func(table string, want int, got int64) {
		if int64(want) != got {
			panic(fmt.Errorf("%w (%s: %d rows, the plan has %d)", errWalletsRemoveRefusedKeyCountChanged, table, got, want))
		}
	}

	walletIds := []server.Id{}
	for _, wallet := range plan.AccountWallets {
		walletIds = append(walletIds, wallet.WalletId)
		for _, networkId := range wallet.PayoutNetworkIds {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM payout_wallet WHERE network_id = $1 AND wallet_id = $2`,
				networkId,
				wallet.WalletId,
			))
			expectCount("payout_wallet", 1, tag.RowsAffected())
			removed.PayoutWalletCount += 1
		}
	}
	if 0 < len(walletIds) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM account_wallet WHERE wallet_id = ANY($1) AND wallet_address = ANY($2)`,
			walletIds,
			plan.addresses(),
		))
		expectCount("account_wallet", len(walletIds), tag.RowsAffected())
		removed.AccountWalletCount = len(walletIds)
	}

	if 0 < len(plan.StWallets) {
		networkIds := []server.Id{}
		for _, wallet := range plan.StWallets {
			networkIds = append(networkIds, wallet.NetworkId)
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM st_wallet
				WHERE network_id = ANY($1) AND (coldkey_pubkey = $2 OR coldkey_ss58 = ANY($3))
			`,
			networkIds,
			key[:],
			plan.addresses(),
		))
		expectCount("st_wallet", len(networkIds), tag.RowsAffected())
		removed.StWalletCount = len(networkIds)
	}

	// the challenges there are now; not in the digest
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM wallet_auth_challenge WHERE wallet_address = ANY($1)`,
		plan.addresses(),
	))
	removed.ChallengeCount = int(tag.RowsAffected())

	plan.Removed = removed
	return plan, nil
}

// Reads every row that names the key and decides the state. A commit reads
// the rows it removes for update.
func readWalletsRemoveRefusedKey(ctx context.Context, tx server.PgTx, key [32]byte, now time.Time, forUpdate bool) *walletsRemoveRefusedKeyPlan {
	plan := &walletsRemoveRefusedKeyPlan{
		Time:            now,
		Key:             key,
		State:           walletsRemoveRefusedKeyStateRefused,
		AccountWallets:  []*walletsRemoveRefusedKeyAccountWallet{},
		StWallets:       []*walletsRemoveRefusedKeyStWallet{},
		Users:           []*walletsRemoveRefusedKeyUser{},
		AuthWallets:     []*walletsRemoveRefusedKeyAuthWallet{},
		ProviderWallets: []*walletsRemoveRefusedKeyProviderWallet{},
		References:      []*walletsRemoveRefusedKeyReference{},
	}

	keyErr := protocol.CheckEd25519PublicKey(key[:])
	if keyErr == nil {
		plan.refuse("the wallet checks accept this key (protocol.CheckEd25519PublicKey): it can be anyone's wallet")
		return plan
	}
	plan.KeyRefusal = keyErr.Error()
	if key == ([32]byte{}) {
		plan.refuse("the zero key is the wallet disconnect's marker in the provider wallet history and the Solana System Program's address, never a wallet anyone set")
		return plan
	}
	plan.Solana = base58.Encode(key[:])
	ss58Address, err := ss58.Encode(key, ss58.BittensorPrefix)
	server.Raise(err)
	plan.Ss58 = ss58Address
	addresses := plan.addresses()

	lock := ""
	if forUpdate {
		lock = "FOR UPDATE"
	}

	// payout wallets
	result, err := tx.Query(
		ctx,
		`
			SELECT wallet_id, network_id, blockchain, active, create_time
			FROM account_wallet
			WHERE wallet_address = ANY($1)
			ORDER BY wallet_id
		`+lock,
		addresses,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			wallet := &walletsRemoveRefusedKeyAccountWallet{PayoutNetworkIds: []server.Id{}}
			server.Raise(result.Scan(&wallet.WalletId, &wallet.NetworkId, &wallet.Blockchain, &wallet.Active, &wallet.CreateTime))
			plan.AccountWallets = append(plan.AccountWallets, wallet)
		}
	})
	for _, wallet := range plan.AccountWallets {
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM account_payment WHERE wallet_id = $1`,
			wallet.WalletId,
		).Scan(&wallet.PaymentCount))
		result, err := tx.Query(
			ctx,
			`
				SELECT network_id FROM payout_wallet
				WHERE wallet_id = $1
				ORDER BY network_id
			`+lock,
			wallet.WalletId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				wallet.PayoutNetworkIds = append(wallet.PayoutNetworkIds, networkId)
			}
		})
		if 0 < wallet.PaymentCount {
			plan.refuse("payout wallet %s (network %s): %d payment(s) name it, and a payment keeps its wallet", wallet.WalletId, wallet.NetworkId, wallet.PaymentCount)
		}
	}

	// subnet claim wallets
	result, err = tx.Query(
		ctx,
		`
			SELECT network_id, set_time
			FROM st_wallet
			WHERE coldkey_pubkey = $1 OR coldkey_ss58 = ANY($2)
			ORDER BY network_id
		`+lock,
		key[:],
		addresses,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			wallet := &walletsRemoveRefusedKeyStWallet{}
			server.Raise(result.Scan(&wallet.NetworkId, &wallet.SetTime))
			plan.StWallets = append(plan.StWallets, wallet)
		}
	})

	// sign-in challenges
	result, err = tx.Query(
		ctx,
		`
			SELECT
				COUNT(*),
				COUNT(*) FILTER (WHERE used),
				COALESCE(array_agg(DISTINCT COALESCE(blockchain, '')), '{}'),
				MIN(create_time),
				MAX(create_time)
			FROM wallet_auth_challenge
			WHERE wallet_address = ANY($1)
		`,
		addresses,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var firstCreateTime, lastCreateTime *time.Time
			server.Raise(result.Scan(
				&plan.Challenges.Count,
				&plan.Challenges.UsedCount,
				&plan.Challenges.Blockchains,
				&firstCreateTime,
				&lastCreateTime,
			))
			if firstCreateTime != nil {
				plan.Challenges.FirstCreateTime = *firstCreateTime
			}
			if lastCreateTime != nil {
				plan.Challenges.LastCreateTime = *lastCreateTime
			}
		}
	})
	sort.Strings(plan.Challenges.Blockchains)

	// accounts signed in by the key, and the networks they administer
	result, err = tx.Query(
		ctx,
		`
			SELECT user_id, auth_type::text
			FROM network_user
			WHERE wallet_address = ANY($1)
			ORDER BY user_id
		`,
		addresses,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			user := &walletsRemoveRefusedKeyUser{NetworkIds: []server.Id{}}
			server.Raise(result.Scan(&user.UserId, &user.AuthType))
			plan.Users = append(plan.Users, user)
		}
	})
	for _, user := range plan.Users {
		result, err := tx.Query(
			ctx,
			`SELECT network_id FROM network WHERE admin_user_id = $1 ORDER BY network_id`,
			user.UserId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				user.NetworkIds = append(user.NetworkIds, networkId)
			}
		})
	}
	result, err = tx.Query(
		ctx,
		`
			SELECT user_id, blockchain
			FROM network_user_auth_wallet
			WHERE wallet_address = ANY($1)
			ORDER BY user_id, blockchain
		`,
		addresses,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			wallet := &walletsRemoveRefusedKeyAuthWallet{}
			server.Raise(result.Scan(&wallet.UserId, &wallet.Blockchain))
			plan.AuthWallets = append(plan.AuthWallets, wallet)
		}
	})

	// provider wallet history (append-only)
	result, err = tx.Query(
		ctx,
		`
			SELECT
				history.wallet_version,
				history.client_id,
				history.network_id,
				history.set_time,
				NOT EXISTS (
					SELECT 1 FROM st_provider_wallet_history later
					WHERE
						later.client_id = history.client_id AND
						(later.set_time, later.wallet_version) > (history.set_time, history.wallet_version)
				)
			FROM st_provider_wallet_history history
			WHERE history.coldkey_pubkey = $1 OR history.coldkey_ss58 = ANY($2)
			ORDER BY history.wallet_version
		`,
		key[:],
		addresses,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			wallet := &walletsRemoveRefusedKeyProviderWallet{}
			server.Raise(result.Scan(&wallet.WalletVersion, &wallet.ClientId, &wallet.NetworkId, &wallet.SetTime, &wallet.Newest))
			plan.ProviderWallets = append(plan.ProviderWallets, wallet)
		}
	})

	// settled or consented records
	for _, column := range walletsRemoveRefusedKeyReferenceColumns {
		reference := &walletsRemoveRefusedKeyReference{Table: column.table, Column: column.column}
		server.Raise(tx.QueryRow(
			ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s = $1`, column.table, column.column),
			key[:],
		).Scan(&reference.Count))
		plan.References = append(plan.References, reference)
	}

	if 0 < len(plan.Refusals) {
		return plan
	}
	if len(plan.AccountWallets) == 0 && len(plan.StWallets) == 0 && plan.Challenges.Count == 0 {
		plan.State = walletsRemoveRefusedKeyStateNone
		return plan
	}
	plan.State = walletsRemoveRefusedKeyStateRemove
	plan.Digest = walletsRemoveRefusedKeyDigest(plan)
	return plan
}

// The sha256, in hex, of the plan's canonical text: the key and one line per
// row it removes or keeps, but not the challenges.
func walletsRemoveRefusedKeyDigest(plan *walletsRemoveRefusedKeyPlan) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	lines := []string{
		"urnetwork wallets remove-refused-key v1",
		fmt.Sprintf("key %x", plan.Key[:]),
	}
	for _, wallet := range plan.AccountWallets {
		lines = append(lines, fmt.Sprintf(
			"remove account_wallet %s %s %s %t %s payments %d",
			wallet.WalletId, wallet.NetworkId, wallet.Blockchain, wallet.Active, formatTime(wallet.CreateTime), wallet.PaymentCount,
		))
		for _, networkId := range wallet.PayoutNetworkIds {
			lines = append(lines, fmt.Sprintf("remove payout_wallet %s %s", networkId, wallet.WalletId))
		}
	}
	for _, wallet := range plan.StWallets {
		lines = append(lines, fmt.Sprintf("remove st_wallet %s %s", wallet.NetworkId, formatTime(wallet.SetTime)))
	}
	for _, user := range plan.Users {
		networkIds := []string{}
		for _, networkId := range user.NetworkIds {
			networkIds = append(networkIds, networkId.String())
		}
		lines = append(lines, fmt.Sprintf("keep network_user %s %s networks %s", user.UserId, user.AuthType, strings.Join(networkIds, ",")))
	}
	for _, wallet := range plan.AuthWallets {
		lines = append(lines, fmt.Sprintf("keep network_user_auth_wallet %s %s", wallet.UserId, wallet.Blockchain))
	}
	for _, wallet := range plan.ProviderWallets {
		lines = append(lines, fmt.Sprintf(
			"keep st_provider_wallet_history %d %s %s %s newest %t",
			wallet.WalletVersion, wallet.ClientId, wallet.NetworkId, formatTime(wallet.SetTime), wallet.Newest,
		))
	}
	for _, reference := range plan.References {
		lines = append(lines, fmt.Sprintf("keep %s.%s %d", reference.Table, reference.Column, reference.Count))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func walletsRemoveRefusedKeyText(plan *walletsRemoveRefusedKeyPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "wallets remove-refused-key: %s at %s\n", mode, formatTime(plan.Time))
	fmt.Fprintf(b, "key %x", plan.Key[:])
	if plan.KeyRefusal != "" {
		fmt.Fprintf(b, " (the wallet checks refuse it: %s)", plan.KeyRefusal)
	}
	fmt.Fprintf(b, "\n")
	if plan.Solana != "" {
		fmt.Fprintf(b, "  solana %s\n  ss58 %s\n", plan.Solana, plan.Ss58)
	}

	for _, wallet := range plan.AccountWallets {
		fmt.Fprintf(
			b,
			"remove account_wallet %s: network %s, %s, active %t, created %s; payments %d\n",
			wallet.WalletId, wallet.NetworkId, wallet.Blockchain, wallet.Active, formatTime(wallet.CreateTime), wallet.PaymentCount,
		)
		for _, networkId := range wallet.PayoutNetworkIds {
			fmt.Fprintf(b, "remove payout_wallet of network %s: it selects the wallet above\n", networkId)
		}
	}
	for _, wallet := range plan.StWallets {
		fmt.Fprintf(b, "remove st_wallet of network %s: the subnet claim wallet, set %s\n", wallet.NetworkId, formatTime(wallet.SetTime))
	}
	if 0 < plan.Challenges.Count {
		fmt.Fprintf(
			b,
			"remove wallet_auth_challenge %d (used %d; %s; created %s to %s): not in the digest, they expire and are swept on their own\n",
			plan.Challenges.Count,
			plan.Challenges.UsedCount,
			strings.Join(plan.Challenges.Blockchains, ","),
			formatTime(plan.Challenges.FirstCreateTime),
			formatTime(plan.Challenges.LastCreateTime),
		)
	} else {
		fmt.Fprintf(b, "remove wallet_auth_challenge 0\n")
	}

	for _, user := range plan.Users {
		networkIds := []string{}
		for _, networkId := range user.NetworkIds {
			networkIds = append(networkIds, networkId.String())
		}
		if 0 < len(networkIds) {
			fmt.Fprintf(b, "keep network_user %s (%s): it administers network %s, which removing it would leave without its admin\n", user.UserId, user.AuthType, strings.Join(networkIds, ", "))
		} else {
			fmt.Fprintf(b, "keep network_user %s (%s): an account is removed with its network, never here\n", user.UserId, user.AuthType)
		}
	}
	for _, wallet := range plan.AuthWallets {
		fmt.Fprintf(b, "keep network_user_auth_wallet %s %s: an account's sign-in, kept with its account\n", wallet.UserId, wallet.Blockchain)
	}
	for _, wallet := range plan.ProviderWallets {
		current := "superseded by a later row for its client"
		if wallet.Newest {
			current = "still its client's newest row: the release settlement maps the provider to the key until a later row"
		}
		fmt.Fprintf(
			b,
			"keep st_provider_wallet_history %d: client %s, network %s, set %s; append-only; %s\n",
			wallet.WalletVersion, wallet.ClientId, wallet.NetworkId, formatTime(wallet.SetTime), current,
		)
	}
	referenceCount := 0
	for _, reference := range plan.References {
		referenceCount += reference.Count
		if 0 < reference.Count {
			fmt.Fprintf(b, "keep %s.%s %d: a settled or consented record\n", reference.Table, reference.Column, reference.Count)
		}
	}

	fmt.Fprintf(
		b,
		"rows: remove account_wallet %d, payout_wallet %d, st_wallet %d, wallet_auth_challenge %d; keep network_user %d, network_user_auth_wallet %d, st_provider_wallet_history %d, records %d\n",
		len(plan.AccountWallets),
		plan.payoutSelectionCount(),
		len(plan.StWallets),
		plan.Challenges.Count,
		len(plan.Users),
		len(plan.AuthWallets),
		len(plan.ProviderWallets),
		referenceCount,
	)
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	return b.String()
}

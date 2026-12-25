package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	bip39 "github.com/tyler-smith/go-bip39"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

type SeedphraseLoginResult struct {
	ByJwt string
}

func normalizeSeedphrase(seedphrase string) string {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(seedphrase)))
	return strings.Join(words, " ")
}

func computeSeedphraseLookup(normalized string) []byte {
	h := sha256.Sum256([]byte(normalized))
	return h[:]
}

func CreateSeedphraseAuthInTx(
	tx server.PgTx,
	ctx context.Context,
	userId server.Id,
	seedphrase string,
) error {
	normalized := normalizeSeedphrase(seedphrase)
	lookup := computeSeedphraseLookup(normalized)
	salt := createSeedphraseSalt()
	hash := computeSeedphraseHash([]byte(normalized), salt)

	_, err := tx.Exec(
		ctx,
		`INSERT INTO network_user_auth_seedphrase
		 (user_id, seedphrase_lookup, seedphrase_hash, seedphrase_salt)
		 VALUES ($1, $2, $3, $4)`,
		userId, lookup, hash, salt,
	)
	if err != nil {
		return err
	}
	lockSignInUserInTx(ctx, tx, userId)
	return nil
}

func LoginWithSeedphrase(
	ctx context.Context,
	seedphrase string,
) (*SeedphraseLoginResult, error) {
	normalized := normalizeSeedphrase(seedphrase)
	lookup := computeSeedphraseLookup(normalized)

	var userId server.Id
	var hash []byte
	var salt []byte

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT user_id, seedphrase_hash, seedphrase_salt
			 FROM network_user_auth_seedphrase
			 WHERE seedphrase_lookup = $1`,
			lookup,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&userId, &hash, &salt))
			}
		})
	})

	if userId == (server.Id{}) {
		return nil, errors.New("unknown seedphrase")
	}

	expectedHash := computeSeedphraseHash([]byte(normalized), salt)
	if !bytes.Equal(hash, expectedHash) {
		return nil, errors.New("unknown seedphrase")
	}

	var networkId server.Id
	var networkName string

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT n.network_id, n.network_name
			 FROM network_user nu
			 INNER JOIN network n ON n.network_id = `+NetworkOfOwnSignInSql("nu.user_id")+`
			 WHERE nu.user_id = $1`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId, &networkName))
			}
		})
	})

	if networkId == (server.Id{}) {
		// The seedphrase auth row outlived its network_user (e.g. the
		// network was deleted but the auth row wasn't cleaned up by some
		// other path). session.NewByJwt panics on a zero network id, so fail
		// cleanly here instead of turning an orphaned-row edge case into
		// a 500.
		return nil, errors.New("unknown seedphrase")
	}

	isPro := IsPro(ctx, &networkId)

	byJwt := session.NewByJwt(networkId, userId, networkName, false, isPro)
	signed, err := session.MintNetworkSession(ctx, byJwt, "seedphrase")
	if err != nil {
		return nil, err
	}
	return &SeedphraseLoginResult{ByJwt: signed}, nil
}

// The user has no seedphrase sign-in to regenerate.
var ErrSeedphraseAuthNotFound = errors.New("no seedphrase auth for user")

// A regeneration refused by its limit: the seedphrase is unchanged, and no
// attempt was recorded. The message is the refusal the user reads.
type SeedphraseRegenerateLimitError struct {
	Window time.Duration
}

func (self *SeedphraseRegenerateLimitError) Error() string {
	return maxAccountActionAttemptsError(AccountActionRegenerateSeedphrase, self.Window).Error()
}

// Replaces the user's seedphrase, within `limit` regenerations
// (AccountActionRegenerateSeedphrase) in the trailing `window`. One
// transaction locks the user's seedphrase first, then checks the limit,
// replaces the phrase and records the attempt, so regenerations sent together
// are counted one after another: a second, under another idempotency key or
// none, spends an attempt of its own or is refused, and never passes a check
// the first spends. A replacement that does not commit records no attempt.
// Returns ErrSeedphraseAuthNotFound when the user has no seedphrase, and
// *SeedphraseRegenerateLimitError when the limit is spent.
func RegenerateSeedphrase(ctx context.Context, userId server.Id, limit int, window time.Duration) (string, error) {
	entropy, err := bip39.NewEntropy(256)
	if err != nil {
		return "", err
	}
	newSeedphrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		return "", err
	}

	normalized := normalizeSeedphrase(newSeedphrase)
	lookup := computeSeedphraseLookup(normalized)
	salt := createSeedphraseSalt()
	hash := computeSeedphraseHash([]byte(normalized), salt)

	found := false
	limited := false
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		found = false
		limited = false
		// a regeneration sent beside this one waits here, and counts the
		// attempt this one records
		result, err := tx.Query(
			ctx,
			`SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1 FOR UPDATE`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			found = result.Next()
		})
		if !found {
			return
		}
		if limit <= countAccountActionAttemptsSince(ctx, tx, userId, AccountActionRegenerateSeedphrase, server.NowUtc().Add(-window)) {
			limited = true
			return
		}
		watch := watchSignInMethodsInTx(ctx, tx, userId)
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user_auth_seedphrase
			 SET seedphrase_lookup = $2, seedphrase_hash = $3, seedphrase_salt = $4
			 WHERE user_id = $1`,
			userId, lookup, hash, salt,
		))
		// the old seedphrase no longer signs in: a sign-in method replaced
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInReplaced, SecuritySignInMethodSeedphrase, ""))
		recordAccountActionAttemptInTx(ctx, tx, userId, AccountActionRegenerateSeedphrase)
	})
	if !found {
		return "", ErrSeedphraseAuthNotFound
	}
	if limited {
		return "", &SeedphraseRegenerateLimitError{Window: window}
	}

	return newSeedphrase, nil
}

// The user already has a seedphrase auth: a concurrent generate won.
var ErrSeedphraseAuthExists = errors.New("seedphrase auth already exists for user")

// A generation refused by the day's limit: no seedphrase was made, and no
// attempt was recorded. The message is the refusal the user reads.
type SeedphraseGenerateLimitError struct {
	Window time.Duration
}

func (self *SeedphraseGenerateLimitError) Error() string {
	return maxAccountActionAttemptsError(AccountActionGenerateSeedphrase, self.Window).Error()
}

// Makes the user's seedphrase, when it has none, within the day's
// generations (AccountActionGenerateSeedphraseDailyLimit in
// AccountActionDailyWindow). One read committed transaction takes the lock of
// the user's generate budget first, then reads whether the user has a
// seedphrase, reads the budget, makes the phrase and records the attempt, so
// the generations of a user run one after another, each reading the phrase
// and the attempts the one before it left. A generation used to check the
// budget, make the phrase and record its attempt in three steps, so another
// generation and a removal of its phrase could run between one generation's
// check and its record, and the day's five passed by one. A refusal records
// nothing. The lock is the first the transaction takes, and nothing takes it
// after another lock; its wait is bounded by the main pool's lock bound
// (server.PgLockTimeout, 2 s), past which the generation raises with nothing
// written. Returns ErrSeedphraseAuthExists when the user has a seedphrase, and
// *SeedphraseGenerateLimitError when the day's generations are spent.
func GenerateSeedphrase(ctx context.Context, userId server.Id) (string, error) {
	entropy, err := bip39.NewEntropy(256)
	if err != nil {
		return "", err
	}
	seedphrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		return "", err
	}

	// The user_id primary key makes a second phrase a unique violation, which
	// must come back as the clean "already exists" answer rather than a 500.
	// The generations of a user take turns on the budget's lock, and a phrase
	// made another way meets the key, which server.Tx reruns. Check inside the
	// tx: a SELECT keeps the tx healthy for the early return, where reading the
	// insert's unique-violation error would leave the tx aborted and fail the
	// commit.
	alreadyExists := false
	limited := false
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		alreadyExists = false
		limited = false
		now := server.NowUtc()
		lockAccountActionBudgetsInTx(ctx, tx, accountActionBudgetLockKeys([]AccountActionBudget{{
			Id:     userId,
			Action: AccountActionGenerateSeedphrase,
		}}))
		result, err := tx.Query(
			ctx,
			`SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1 FOR UPDATE`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			alreadyExists = result.Next()
		})
		if alreadyExists {
			return
		}
		if allow, _ := readAccountActionBudgetInTx(
			ctx,
			tx,
			userId,
			AccountActionGenerateSeedphrase,
			AccountActionGenerateSeedphraseDailyLimit,
			AccountActionDailyWindow,
			now,
		); !allow {
			limited = true
			return
		}
		watch := watchSignInMethodsInTx(ctx, tx, userId)
		server.Raise(CreateSeedphraseAuthInTx(tx, ctx, userId, seedphrase))
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInAdded, SecuritySignInMethodSeedphrase, ""))
		insertAccountActionAttemptInTx(ctx, tx, userId, AccountActionGenerateSeedphrase, now)
	}, server.TxReadCommitted)
	if alreadyExists {
		return "", ErrSeedphraseAuthExists
	}
	if limited {
		return "", &SeedphraseGenerateLimitError{Window: AccountActionDailyWindow}
	}

	return seedphrase, nil
}

func HasSeedphraseAuth(ctx context.Context, userId server.Id) (bool, error) {
	exists := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			exists = result.Next()
		})
	})
	return exists, nil
}

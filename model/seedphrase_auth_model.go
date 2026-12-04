package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"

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
	return err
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

func RegenerateSeedphrase(ctx context.Context, userId server.Id) (string, error) {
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

	server.Tx(ctx, func(tx server.PgTx) {
		watch := watchSignInMethodsInTx(ctx, tx, userId)
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user_auth_seedphrase
			 SET seedphrase_lookup = $2, seedphrase_hash = $3, seedphrase_salt = $4
			 WHERE user_id = $1`,
			userId, lookup, hash, salt,
		))
		// the old seedphrase no longer signs in: a sign-in method replaced
		if tag.RowsAffected() == 1 {
			watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInReplaced, SecuritySignInMethodSeedphrase, ""))
		}
	})

	return newSeedphrase, nil
}

// The user already has a seedphrase auth: a concurrent generate won.
var ErrSeedphraseAuthExists = errors.New("seedphrase auth already exists for user")

func GenerateSeedphrase(ctx context.Context, userId server.Id) (string, error) {
	entropy, err := bip39.NewEntropy(256)
	if err != nil {
		return "", err
	}
	seedphrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		return "", err
	}

	// The user_id primary key makes a second generate a unique violation.
	// That case must come back as an ERROR, not a panic: the controller
	// pre-checks HasSeedphraseAuth, but the check-then-insert races with a
	// concurrent generate for the same user, and the losing request must
	// produce the same clean result as the pre-check
	// ("already exists") rather than a 500. Check inside the tx: a SELECT
	// keeps the tx healthy for the early return, where reading the insert's
	// unique-violation error would leave the tx aborted and fail the commit.
	alreadyExists := false
	server.Tx(ctx, func(tx server.PgTx) {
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
		watch := watchSignInMethodsInTx(ctx, tx, userId)
		server.Raise(CreateSeedphraseAuthInTx(tx, ctx, userId, seedphrase))
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInAdded, SecuritySignInMethodSeedphrase, ""))
	})
	if alreadyExists {
		return "", ErrSeedphraseAuthExists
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

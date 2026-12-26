package model

// What the sign-in rows keep of a provider's identity token.
//
// network_user.auth_jwt and network_user_auth_sso.auth_jwt held the token as
// Google, Apple, Microsoft or X gave it: the person's name, from Google the
// address of their picture, and a signature with which an unexpired token still
// signs in. What the server reads of the two columns is the email, in
// MigrateNetworkUserChildAuths (`bringyourctl migrate-user-auth`), and whether
// there is one, in the unreachable guests' pass. So a row now gets the token's
// stored form, its subject and its email (session.StoredSsoJwt), and
// `bringyourctl db scrub-sign-in-tokens` runs ScrubStoredSsoTokens, which
// rewrites the rows written before to the same form.
//
// The scrub runs once every api runs a release that writes the stored form: an
// earlier one goes on writing whole tokens. Those releases read the stored form
// as they read a whole token, so a rollback needs nothing; after it the scrub
// runs again.
//
// # The scrub
//
// A run walks each table by user id, in ranges of at most BatchSize rows, with
// one short read committed transaction for each range under the settings' lock
// and statement timeouts, and a pause after it. An apply writes a range's rows
// with one statement, each only while it still holds the token that was read. A
// failed range is tried again after the pause, up to MaxBatchAttempts attempts;
// then the run stops. A rewritten row has nothing left to rewrite, so a stopped
// run is begun again from the start and passes over what it did.
//
// A row stays as it is, and is counted, when
//   - its token does not read as its provider's, or its stored form would not
//     read as the same email: the sign-in matters more than the name in it;
//   - it belongs to the owner or a member of a network under a live legal hold
//     (§21.9): a sweep leaves the rows of api's accounts and identities of such a
//     network as they are (HeldNetworkIds). The hold's own copies never hold a
//     token (holdDeletionTables). A run after the hold's end rewrites them.
//
// A run never prints, logs or returns a token or anything read from one, only
// counts.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// storedSsoAuthJwt is what a sign-in row keeps of the token authJwt, which read
// as parsed. A token that does not read again is not kept: the row gets the
// parsed subject and email.
func storedSsoAuthJwt(authJwt string, parsed AuthJwt) string {
	if stored, err := session.StoredSsoJwt(authJwt); err == nil {
		return stored
	}
	stored, err := session.NewStoredSsoJwt(ssoProviderSub(parsed.Subject), parsed.UserAuth)
	server.Raise(err)
	return stored
}

// The tables that hold tokens, in the order a run walks them. Both have
// user_id, auth_type and auth_jwt.
var storedSsoTokenTables = []string{
	"network_user_auth_sso",
	"network_user",
}

// The pace and bounds of a run: ranges of 500 rows, each read and written in
// well under a second, with a half second pause.
func DefaultStoredSsoTokenScrubSettings() *NetworkCreateAuditScrubSettings {
	return &NetworkCreateAuditScrubSettings{
		BatchSize:        500,
		BatchPause:       500 * time.Millisecond,
		StatementTimeout: 30 * time.Second,
		LockTimeout:      2 * time.Second,
		MaxBatchAttempts: 5,
	}
}

// One table's rows of one provider that hold a token.
type StoredSsoTokenCount struct {
	Table    string
	AuthType string
	// rows that hold more than the stored form: the rows a dry run would
	// rewrite, or an apply rewrote
	Rewrite int
	// rows that hold the stored form already, or an empty token
	Stored int
	// rows left as they are: under a legal hold, or not readable
	Held       int
	Unreadable int
	// rows whose token was changed or removed between an apply's read and its
	// write; a sign-in added since has the stored form already
	Changed int
}

type StoredSsoTokenScrubResult struct {
	// by table in the order of the walk, then by provider
	Counts []*StoredSsoTokenCount
	// network_user rows whose user_name is the name in their whole token: apps
	// once sent the provider's name back at the sign-up. A column of its own,
	// which a run leaves as it is.
	UserNameCount int
}

func (self *StoredSsoTokenScrubResult) count(table string, authType string) *StoredSsoTokenCount {
	for _, count := range self.Counts {
		if count.Table == table && count.AuthType == authType {
			return count
		}
	}
	count := &StoredSsoTokenCount{Table: table, AuthType: authType}
	self.Counts = append(self.Counts, count)
	slices.SortStableFunc(self.Counts, func(a *StoredSsoTokenCount, b *StoredSsoTokenCount) int {
		if a.Table != b.Table {
			return slices.Index(storedSsoTokenTables, a.Table) - slices.Index(storedSsoTokenTables, b.Table)
		}
		return strings.Compare(a.AuthType, b.AuthType)
	})
	return count
}

// add takes a range's counts into the run's.
func (self *StoredSsoTokenScrubResult) add(rangeResult *StoredSsoTokenScrubResult) {
	for _, rangeCount := range rangeResult.Counts {
		count := self.count(rangeCount.Table, rangeCount.AuthType)
		count.Rewrite += rangeCount.Rewrite
		count.Stored += rangeCount.Stored
		count.Held += rangeCount.Held
		count.Unreadable += rangeCount.Unreadable
		count.Changed += rangeCount.Changed
	}
	self.UserNameCount += rangeResult.UserNameCount
}

// Total is the sum of the counts.
func (self *StoredSsoTokenScrubResult) Total() StoredSsoTokenCount {
	total := StoredSsoTokenCount{}
	for _, count := range self.Counts {
		total.Rewrite += count.Rewrite
		total.Stored += count.Stored
		total.Held += count.Held
		total.Unreadable += count.Unreadable
		total.Changed += count.Changed
	}
	return total
}

// storedFormOfRow is the stored form of a row's token, and the name in the
// token. Not readable when the token does not read as its provider's, or its
// stored form does not read as the same email.
func storedFormOfRow(authType string, authJwt string) (stored string, userName string, readable bool) {
	parsed, err := ParseAuthJwtUnverified(authJwt, AuthType(authType))
	if err != nil {
		return "", "", false
	}
	stored, err = session.StoredSsoJwt(authJwt)
	if err != nil {
		return "", "", false
	}
	reparsed, err := ParseAuthJwtUnverified(stored, AuthType(authType))
	if err != nil || reparsed.UserAuth != parsed.UserAuth {
		return "", "", false
	}
	return stored, parsed.UserName, true
}

// ScrubStoredSsoTokens rewrites the whole tokens of the sign-in rows to their
// stored form, or without apply only counts them. See the file comment. An error
// comes with what the ranges before it did.
func ScrubStoredSsoTokens(
	ctx context.Context,
	apply bool,
	settings *NetworkCreateAuditScrubSettings,
	progress func(table string, result *StoredSsoTokenScrubResult),
) (*StoredSsoTokenScrubResult, error) {
	result := &StoredSsoTokenScrubResult{}
	if settings.BatchSize <= 0 {
		return result, fmt.Errorf("db scrub-sign-in-tokens: the batch size must be positive, not %d", settings.BatchSize)
	}
	for _, table := range storedSsoTokenTables {
		// the zero id precedes every user id
		cursor := server.Id{}
		for more := true; more; {
			var rangeResult *StoredSsoTokenScrubResult
			var rangeEnd server.Id
			for attempt := 1; ; attempt += 1 {
				err := runNetworkCreateAuditScrubTx(ctx, settings, func(tx server.PgTx) {
					rangeResult, rangeEnd, more = scrubStoredSsoTokenRangeInTx(ctx, tx, table, cursor, apply, settings.BatchSize)
				}, server.TxReadCommitted)
				if err == nil {
					break
				}
				if max(1, settings.MaxBatchAttempts) <= attempt {
					return result, fmt.Errorf("db scrub-sign-in-tokens: stopped in %s after %d attempts of a batch: %w", table, attempt, err)
				}
				if err := networkCreateAuditScrubPause(ctx, settings); err != nil {
					return result, err
				}
			}
			result.add(rangeResult)
			cursor = rangeEnd
			if progress != nil {
				progress(table, result)
			}
			if err := networkCreateAuditScrubPause(ctx, settings); err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

// scrubStoredSsoTokenRangeInTx reads the rows of the next batchSize user ids
// after cursor, and with apply rewrites them. rangeEnd is the last user id it
// read; more is false when the table ends before it.
func scrubStoredSsoTokenRangeInTx(
	ctx context.Context,
	tx server.PgTx,
	table string,
	cursor server.Id,
	apply bool,
	batchSize int,
) (rangeResult *StoredSsoTokenScrubResult, rangeEnd server.Id, more bool) {
	rangeResult = &StoredSsoTokenScrubResult{}

	// the range goes by user ids, so it never parts one user's rows
	result, err := tx.Query(
		ctx,
		`SELECT user_id FROM `+table+` WHERE $1 < user_id ORDER BY user_id OFFSET $2 LIMIT 1`,
		cursor,
		batchSize-1,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&rangeEnd))
			more = true
		}
	})

	userNameSql := `NULL::text`
	if table == "network_user" {
		userNameSql = `user_name`
	}
	type tokenRow struct {
		userId   server.Id
		authType string
		authJwt  string
		userName *string
	}
	rows := []tokenRow{}
	result, err = tx.Query(
		ctx,
		`
			SELECT user_id, auth_type::text, auth_jwt, `+userNameSql+`
			FROM `+table+`
			WHERE $1 < user_id AND (NOT $2::boolean OR user_id <= $3) AND auth_jwt IS NOT NULL
			ORDER BY user_id
		`,
		cursor,
		more,
		rangeEnd,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var row tokenRow
			server.Raise(result.Scan(&row.userId, &row.authType, &row.authJwt, &row.userName))
			rows = append(rows, row)
		}
	})

	rewrites := []tokenRow{}
	storedForms := []string{}
	for _, row := range rows {
		count := rangeResult.count(table, row.authType)
		if row.authJwt == "" {
			count.Stored += 1
			continue
		}
		stored, userName, readable := storedFormOfRow(row.authType, row.authJwt)
		if !readable {
			count.Unreadable += 1
			continue
		}
		if stored == row.authJwt {
			count.Stored += 1
			continue
		}
		if row.userName != nil && userName != "" && strings.TrimSpace(*row.userName) == strings.TrimSpace(userName) {
			rangeResult.UserNameCount += 1
		}
		rewrites = append(rewrites, row)
		storedForms = append(storedForms, stored)
	}
	if len(rewrites) == 0 {
		return
	}

	rewriteUserIds := []server.Id{}
	for _, row := range rewrites {
		rewriteUserIds = append(rewriteUserIds, row.userId)
	}
	heldUserIds := legalHoldUserIdsInTx(ctx, tx, rewriteUserIds, server.NowUtc())

	userIds := []server.Id{}
	authTypes := []string{}
	authJwts := []string{}
	newAuthJwts := []string{}
	for i, row := range rewrites {
		count := rangeResult.count(table, row.authType)
		if heldUserIds[row.userId] {
			count.Held += 1
			continue
		}
		if !apply {
			count.Rewrite += 1
			continue
		}
		// until the write below answers it
		count.Changed += 1
		userIds = append(userIds, row.userId)
		authTypes = append(authTypes, row.authType)
		authJwts = append(authJwts, row.authJwt)
		newAuthJwts = append(newAuthJwts, storedForms[i])
	}
	if len(userIds) == 0 {
		return
	}
	result, err = tx.Query(
		ctx,
		`
			UPDATE `+table+` AS sign_in
			SET auth_jwt = scrubbed.new_auth_jwt
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[]) AS scrubbed(user_id, auth_type, auth_jwt, new_auth_jwt)
			WHERE
				sign_in.user_id = scrubbed.user_id AND
				sign_in.auth_type = scrubbed.auth_type AND
				sign_in.auth_jwt = scrubbed.auth_jwt
			RETURNING sign_in.auth_type::text
		`,
		userIds,
		authTypes,
		authJwts,
		newAuthJwts,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var authType string
			server.Raise(result.Scan(&authType))
			count := rangeResult.count(table, authType)
			count.Rewrite += 1
			count.Changed -= 1
		}
	})
	return
}

// legalHoldUserIdsInTx is which of the users are the owner or a member of a
// network under a live legal hold, as HeldNetworkIds reads one. It asks the
// database for the tables and not the binary for its groups: a tool built
// without them must still see a hold.
func legalHoldUserIdsInTx(ctx context.Context, tx server.PgTx, userIds []server.Id, now time.Time) (heldUserIds map[server.Id]bool) {
	heldUserIds = map[server.Id]bool{}
	var holdTable, memberTable bool
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT to_regclass('abuse_legal_hold') IS NOT NULL, to_regclass('network_member') IS NOT NULL`,
	).Scan(&holdTable, &memberTable))
	if !holdTable {
		return
	}
	membersSql := ``
	if memberTable {
		membersSql = `
			UNION
			SELECT network_member.user_id
			FROM network_member
			INNER JOIN held ON held.network_id = network_member.network_id
			WHERE network_member.user_id = ANY($1::uuid[])
		`
	}
	result, err := tx.Query(
		ctx,
		`
			WITH held AS (
				SELECT DISTINCT network_id
				FROM abuse_legal_hold
				WHERE part = 0 AND (expire_time IS NULL OR $2 < expire_time)
			)
			SELECT network.admin_user_id
			FROM network
			INNER JOIN held ON held.network_id = network.network_id
			WHERE network.admin_user_id = ANY($1::uuid[])
		`+membersSql,
		userIds,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var userId server.Id
			server.Raise(result.Scan(&userId))
			heldUserIds[userId] = true
		}
	})
	return
}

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
// network_user.user_name can hold the same name: Android apps of 2024 and the
// website since August 2026 sent the name that login read from the token back at
// the sign-up. A sign-up no longer keeps it (NetworkCreate), and the scrub
// empties it where it is the name in one of the user's tokens. A name the person
// typed stays.
//
// The scrub runs once every api runs a release that writes the stored form: an
// earlier one goes on writing whole tokens. Those releases read the stored form
// as they read a whole token, so a rollback needs nothing; after it the scrub
// runs again.
//
// # The scrub
//
// A run walks the users by id, in ranges of at most BatchSize, with one short
// read committed transaction for each range under the settings' lock and
// statement timeouts, and a pause after it. The transaction holds every token of
// its users, of both tables, and their names: once a token is rewritten, nothing
// says any more whether a name came from it. So a user's name and tokens are
// written together or not at all, and where a run stops, each user is either
// done or as before.
//
// A write goes through only while the row still holds what was read. A failed
// range is tried again after the pause, up to MaxBatchAttempts attempts; then the
// run stops. A rewritten row has nothing left to rewrite, so a stopped run is
// begun again from the start and passes over what it did.
//
// A row stays as it is, and is counted, when
//   - its token does not read as its provider's, or its stored form would not
//     read as the same email: the sign-in matters more than the name in it. Such
//     a token says nothing about user_name either;
//   - it belongs to the owner or a member of a network under a live legal hold
//     (§21.9): a sweep leaves the rows of api's accounts and identities of such a
//     network as they are (HeldNetworkIds). The hold's own copies never hold a
//     token, but do hold user_name (holdDeletionTables). A run after the hold's
//     end rewrites them.
//
// A run never prints, logs or returns a token, a name or anything read from
// them, only counts.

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

// The tables that hold tokens, in the order of the counts.
const (
	storedSsoTokenSignInTable = "network_user_auth_sso"
	storedSsoTokenUserTable   = "network_user"
)

// The pace and bounds of a run: ranges of 500 users, each read and written in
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
	// rows that somebody else changed or removed between an apply's read and its
	// write, and the sign-ins of a user whose own row was: left for the next run
	Changed int
}

// The network_user rows whose user_name is the name in one of the user's whole
// tokens, of either table.
type StoredSsoUserNameCount struct {
	// the names a dry run would empty, or an apply emptied
	Empty int
	// left as they are: under a legal hold, or changed meanwhile
	Held    int
	Changed int
}

type StoredSsoTokenScrubResult struct {
	// by table, then by provider
	Counts    []*StoredSsoTokenCount
	UserNames StoredSsoUserNameCount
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
			if a.Table == storedSsoTokenSignInTable {
				return -1
			}
			return 1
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
	self.UserNames.Empty += rangeResult.UserNames.Empty
	self.UserNames.Held += rangeResult.UserNames.Held
	self.UserNames.Changed += rangeResult.UserNames.Changed
}

// Total is the sum of the tokens' counts.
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
// stored form and empties the names that came from them, or without apply only
// counts both. See the file comment. An error comes with what the ranges before
// it did.
func ScrubStoredSsoTokens(
	ctx context.Context,
	apply bool,
	settings *NetworkCreateAuditScrubSettings,
	progress func(result *StoredSsoTokenScrubResult),
) (*StoredSsoTokenScrubResult, error) {
	result := &StoredSsoTokenScrubResult{}
	if settings.BatchSize <= 0 {
		return result, fmt.Errorf("db scrub-sign-in-tokens: the batch size must be positive, not %d", settings.BatchSize)
	}
	// the zero id precedes every user id
	cursor := server.Id{}
	for more := true; more; {
		var rangeResult *StoredSsoTokenScrubResult
		var rangeEnd server.Id
		for attempt := 1; ; attempt += 1 {
			err := runNetworkCreateAuditScrubTx(ctx, settings, func(tx server.PgTx) {
				rangeResult, rangeEnd, more = scrubStoredSsoTokenRangeInTx(ctx, tx, cursor, apply, settings.BatchSize)
			}, server.TxReadCommitted)
			if err == nil {
				break
			}
			if max(1, settings.MaxBatchAttempts) <= attempt {
				return result, fmt.Errorf("db scrub-sign-in-tokens: stopped after %d attempts of a batch: %w", attempt, err)
			}
			if err := networkCreateAuditScrubPause(ctx, settings); err != nil {
				return result, err
			}
		}
		result.add(rangeResult)
		cursor = rangeEnd
		if progress != nil {
			progress(result)
		}
		if err := networkCreateAuditScrubPause(ctx, settings); err != nil {
			return result, err
		}
	}
	return result, nil
}

// A sign-in row of a range, and the stored form it gets.
type storedSsoTokenSignIn struct {
	userId   server.Id
	authType string
	authJwt  string
	stored   string
}

// A network_user row of a range: its token (nil for none) and name, and what
// each becomes.
type storedSsoTokenUser struct {
	userId      server.Id
	authType    string
	authJwt     *string
	userName    string
	rewrite     bool
	newAuthJwt  *string
	newUserName string
}

// scrubStoredSsoTokenRangeInTx reads the next batchSize users after cursor, with
// every token of theirs, and with apply rewrites them. rangeEnd is the last user
// id it read; more is false when the users end before it.
func scrubStoredSsoTokenRangeInTx(
	ctx context.Context,
	tx server.PgTx,
	cursor server.Id,
	apply bool,
	batchSize int,
) (rangeResult *StoredSsoTokenScrubResult, rangeEnd server.Id, more bool) {
	rangeResult = &StoredSsoTokenScrubResult{}

	// a sign-in row without a user row is in the walk too
	result, err := tx.Query(
		ctx,
		`
			SELECT user_id FROM (
				(SELECT user_id FROM network_user WHERE $1 < user_id ORDER BY user_id LIMIT $2)
				UNION
				(SELECT DISTINCT user_id FROM network_user_auth_sso WHERE $1 < user_id ORDER BY user_id LIMIT $2)
			) AS next_user
			ORDER BY user_id
			OFFSET $3 LIMIT 1
		`,
		cursor,
		batchSize,
		batchSize-1,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&rangeEnd))
			more = true
		}
	})

	signIns := []*storedSsoTokenSignIn{}
	result, err = tx.Query(
		ctx,
		`
			SELECT user_id, auth_type::text, auth_jwt
			FROM network_user_auth_sso
			WHERE $1 < user_id AND (NOT $2::boolean OR user_id <= $3)
			ORDER BY user_id, auth_type
		`,
		cursor,
		more,
		rangeEnd,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			signIn := &storedSsoTokenSignIn{}
			server.Raise(result.Scan(&signIn.userId, &signIn.authType, &signIn.authJwt))
			signIns = append(signIns, signIn)
		}
	})
	users := []*storedSsoTokenUser{}
	result, err = tx.Query(
		ctx,
		`
			SELECT user_id, auth_type::text, auth_jwt, user_name
			FROM network_user
			WHERE $1 < user_id AND (NOT $2::boolean OR user_id <= $3)
			ORDER BY user_id
		`,
		cursor,
		more,
		rangeEnd,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			user := &storedSsoTokenUser{}
			server.Raise(result.Scan(&user.userId, &user.authType, &user.authJwt, &user.userName))
			users = append(users, user)
		}
	})

	// the names in each user's whole tokens
	tokenNames := map[server.Id][]string{}
	rewriteUserIds := []server.Id{}
	storedFormOf := func(table string, userId server.Id, authType string, authJwt string) (stored string, rewrite bool) {
		count := rangeResult.count(table, authType)
		if authJwt == "" {
			count.Stored += 1
			return "", false
		}
		stored, userName, readable := storedFormOfRow(authType, authJwt)
		if !readable {
			count.Unreadable += 1
			return "", false
		}
		if stored == authJwt {
			count.Stored += 1
			return "", false
		}
		tokenNames[userId] = append(tokenNames[userId], strings.TrimSpace(userName))
		rewriteUserIds = append(rewriteUserIds, userId)
		return stored, true
	}
	rewriteSignIns := []*storedSsoTokenSignIn{}
	for _, signIn := range signIns {
		stored, rewrite := storedFormOf(storedSsoTokenSignInTable, signIn.userId, signIn.authType, signIn.authJwt)
		if rewrite {
			signIn.stored = stored
			rewriteSignIns = append(rewriteSignIns, signIn)
		}
	}
	for _, user := range users {
		user.newAuthJwt, user.newUserName = user.authJwt, user.userName
		if user.authJwt == nil {
			continue
		}
		stored, rewrite := storedFormOf(storedSsoTokenUserTable, user.userId, user.authType, *user.authJwt)
		if rewrite {
			user.newAuthJwt = &stored
			user.rewrite = true
		}
	}
	if len(rewriteUserIds) == 0 {
		return
	}

	heldUserIds := legalHoldUserIdsInTx(ctx, tx, rewriteUserIds, server.NowUtc())

	changeUsers := []*storedSsoTokenUser{}
	writeUsers := []*storedSsoTokenUser{}
	for _, user := range users {
		userName := strings.TrimSpace(user.userName)
		if userName != "" && slices.Contains(tokenNames[user.userId], userName) {
			user.newUserName = ""
		}
		if user.rewrite || user.newUserName != user.userName {
			changeUsers = append(changeUsers, user)
			if apply && !heldUserIds[user.userId] {
				writeUsers = append(writeUsers, user)
			}
		}
	}
	// The users' rows first, then their sign-ins, the order in which a sign-in is
	// added.
	missedUserIds := writeStoredSsoTokenUsersInTx(ctx, tx, writeUsers)
	for _, user := range changeUsers {
		token, name := 0, 0
		// a user without a token of its own has no line in the counts
		count := &StoredSsoTokenCount{}
		if user.rewrite {
			token = 1
			count = rangeResult.count(storedSsoTokenUserTable, user.authType)
		}
		if user.newUserName != user.userName {
			name = 1
		}
		switch {
		case heldUserIds[user.userId]:
			count.Held += token
			rangeResult.UserNames.Held += name
		case missedUserIds[user.userId]:
			count.Changed += token
			rangeResult.UserNames.Changed += name
		default:
			count.Rewrite += token
			rangeResult.UserNames.Empty += name
		}
	}

	writeSignIns := []*storedSsoTokenSignIn{}
	for _, signIn := range rewriteSignIns {
		count := rangeResult.count(storedSsoTokenSignInTable, signIn.authType)
		switch {
		case heldUserIds[signIn.userId]:
			count.Held += 1
		case !apply:
			count.Rewrite += 1
		case missedUserIds[signIn.userId]:
			// the name was not written, so the tokens that tell it stay
			count.Changed += 1
		default:
			// until the write answers it
			count.Changed += 1
			writeSignIns = append(writeSignIns, signIn)
		}
	}
	for _, authType := range writeStoredSsoTokenSignInsInTx(ctx, tx, writeSignIns) {
		count := rangeResult.count(storedSsoTokenSignInTable, authType)
		count.Rewrite += 1
		count.Changed -= 1
	}
	return
}

// writeStoredSsoTokenUsersInTx writes the token and the name of each row that
// still holds what was read, and answers the users whose row did not.
func writeStoredSsoTokenUsersInTx(ctx context.Context, tx server.PgTx, users []*storedSsoTokenUser) (missedUserIds map[server.Id]bool) {
	missedUserIds = map[server.Id]bool{}
	if len(users) == 0 {
		return
	}
	userIds := []server.Id{}
	authJwts := []*string{}
	userNames := []string{}
	newAuthJwts := []*string{}
	newUserNames := []string{}
	for _, user := range users {
		missedUserIds[user.userId] = true
		userIds = append(userIds, user.userId)
		authJwts = append(authJwts, user.authJwt)
		userNames = append(userNames, user.userName)
		newAuthJwts = append(newAuthJwts, user.newAuthJwt)
		newUserNames = append(newUserNames, user.newUserName)
	}
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_user
			SET auth_jwt = scrubbed.new_auth_jwt, user_name = scrubbed.new_user_name
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[], $5::text[])
				AS scrubbed(user_id, auth_jwt, user_name, new_auth_jwt, new_user_name)
			WHERE
				network_user.user_id = scrubbed.user_id AND
				network_user.auth_jwt IS NOT DISTINCT FROM scrubbed.auth_jwt AND
				network_user.user_name = scrubbed.user_name
			RETURNING network_user.user_id
		`,
		userIds,
		authJwts,
		userNames,
		newAuthJwts,
		newUserNames,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var userId server.Id
			server.Raise(result.Scan(&userId))
			delete(missedUserIds, userId)
		}
	})
	return
}

// writeStoredSsoTokenSignInsInTx writes the stored form of each row that still
// holds the token that was read, and answers the provider of each it wrote.
func writeStoredSsoTokenSignInsInTx(ctx context.Context, tx server.PgTx, signIns []*storedSsoTokenSignIn) (writtenAuthTypes []string) {
	if len(signIns) == 0 {
		return
	}
	userIds := []server.Id{}
	authTypes := []string{}
	authJwts := []string{}
	newAuthJwts := []string{}
	for _, signIn := range signIns {
		userIds = append(userIds, signIn.userId)
		authTypes = append(authTypes, signIn.authType)
		authJwts = append(authJwts, signIn.authJwt)
		newAuthJwts = append(newAuthJwts, signIn.stored)
	}
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_user_auth_sso
			SET auth_jwt = scrubbed.new_auth_jwt
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[]) AS scrubbed(user_id, auth_type, auth_jwt, new_auth_jwt)
			WHERE
				network_user_auth_sso.user_id = scrubbed.user_id AND
				network_user_auth_sso.auth_type = scrubbed.auth_type AND
				network_user_auth_sso.auth_jwt = scrubbed.auth_jwt
			RETURNING network_user_auth_sso.auth_type::text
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
			writtenAuthTypes = append(writtenAuthTypes, authType)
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

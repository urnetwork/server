package model

// The product-updates email of a network with no email login (owner
// 2026-11-30; server/product_updates_email_schema.go): the address the account
// Settings tick was turned on with, its consent evidence, and its double
// opt-in. The campaigns mail an address only once it is confirmed and while
// its row is live (GetNetworkMailAddress, ProductUpdatesEmailMailableSql).

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// Why a row ended (network_product_updates_email.end_reason).
const (
	// a newer consent took its place
	ProductUpdatesEmailEndReplaced = "replaced"
	// the Settings tick was turned off
	ProductUpdatesEmailEndSettings = "settings"
	// an unsubscribe link or a mailbox's one-click unsubscribe
	ProductUpdatesEmailEndUnsubscribe = "unsubscribe"
)

// What a confirmation link found (ConfirmProductUpdatesEmail).
const (
	ProductUpdatesEmailConfirmConfirmed = "confirmed"
	// the row ended, a newer link replaced this one, or the link is too old
	ProductUpdatesEmailConfirmExpired = "expired"
	ProductUpdatesEmailConfirmInvalid = "invalid"
)

// The longest address (RFC 5321's path limit, less the brackets) and the
// longest local part, as the sdk's ProductUpdatesEmailProblem.
const (
	productUpdatesEmailMaxLength      = 254
	productUpdatesEmailMaxLocalLength = 64
)

// NormalizeProductUpdatesEmail is the address as it is kept: without
// surrounding space, the domain in lower case (sdk
// NormalizeProductUpdatesEmail).
func NormalizeProductUpdatesEmail(email string) string {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return email
	}
	return email[:at] + "@" + strings.ToLower(email[at+1:])
}

// ProductUpdatesEmailProblem is the sdk's rule (sdk ProductUpdatesEmailProblem):
// "empty", "invalid", or "" for an address that can be used.
func ProductUpdatesEmailProblem(email string) string {
	email = NormalizeProductUpdatesEmail(email)
	if email == "" {
		return "empty"
	}
	if productUpdatesEmailMaxLength < len(email) {
		return "invalid"
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "invalid"
		}
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || productUpdatesEmailMaxLocalLength < len(local) || strings.Contains(domain, "@") {
		return "invalid"
	}
	if strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return "invalid"
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "invalid"
	}
	for _, label := range labels {
		if label == "" || 63 < len(label) || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "invalid"
		}
		for _, r := range label {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-') {
				return "invalid"
			}
		}
	}
	return ""
}

// ProductUpdatesEmail is one consent: the address, its evidence and its
// double opt-in.
type ProductUpdatesEmail struct {
	ConsentId          server.Id
	NetworkId          server.Id
	Email              string
	ConsentTime        time.Time
	ConsentTextVersion string
	ConsentPlatform    string
	ConsentAppVersion  string
	ConsentLocale      string
	ConsentSurface     string
	// whether the opt-in's address was in a country that gets no marketing
	// (onboarding.MailPolicy.NoMarketing): its confirmation is refused, and
	// the evidence keeps the bit in place of the country (owner, 2026-12-10:
	// "Rule outcomes only"). An unknown country is not one.
	ConsentNoMarketing bool
	ConfirmSentTime    *time.Time
	ConfirmSendCount   int
	ConfirmTime        *time.Time
	EndTime            *time.Time
	EndReason          string
}

// Live reports whether the consent still holds.
func (self *ProductUpdatesEmail) Live() bool {
	return self.EndTime == nil
}

// Mailable reports whether the campaigns may mail the address: live and
// confirmed.
func (self *ProductUpdatesEmail) Mailable() bool {
	return self.EndTime == nil && self.ConfirmTime != nil
}

// The row's columns. consent_ip_country is read only for a row the release
// before wrote, which keeps it with no consent_no_marketing; this release
// writes none.
const productUpdatesEmailColumns = `
	consent_id, network_id, email, consent_time, consent_text_version,
	consent_platform, consent_app_version, consent_locale, consent_surface,
	consent_no_marketing, consent_ip_country,
	confirm_sent_time, confirm_send_count, confirm_time, end_time, end_reason
`

func scanProductUpdatesEmail(result pgx.Rows) *ProductUpdatesEmail {
	row := &ProductUpdatesEmail{}
	var consentNoMarketing *bool
	var legacyCountry string
	server.Raise(result.Scan(
		&row.ConsentId,
		&row.NetworkId,
		&row.Email,
		&row.ConsentTime,
		&row.ConsentTextVersion,
		&row.ConsentPlatform,
		&row.ConsentAppVersion,
		&row.ConsentLocale,
		&row.ConsentSurface,
		&consentNoMarketing,
		&legacyCountry,
		&row.ConfirmSentTime,
		&row.ConfirmSendCount,
		&row.ConfirmTime,
		&row.EndTime,
		&row.EndReason,
	))
	if consentNoMarketing != nil {
		row.ConsentNoMarketing = *consentNoMarketing
	} else {
		outcomes, _ := MailOutcomesForCountry(legacyCountry)
		row.ConsentNoMarketing = Onboarding().MailPolicy().NoMarketing(outcomes)
	}
	return row
}

// The campaigns' test that a network's product-updates email may be mailed,
// for a query whose network is `candidate.network_id`: a live, confirmed row.
const ProductUpdatesEmailMailableSql = `
	EXISTS (
		SELECT 1 FROM network_product_updates_email
		WHERE
			network_product_updates_email.network_id = candidate.network_id AND
			network_product_updates_email.end_time IS NULL AND
			network_product_updates_email.confirm_time IS NOT NULL
	)
`

// The network's newest consent ($1), live or ended.
const productUpdatesEmailLatestSql = `
	SELECT ` + productUpdatesEmailColumns + `
	FROM network_product_updates_email
	WHERE network_id = $1
	ORDER BY consent_time DESC, consent_id
	LIMIT 1
`

// GetLatestProductUpdatesEmail is the network's newest consent, live or
// ended, or nil.
func GetLatestProductUpdatesEmail(ctx context.Context, networkId server.Id) (row *ProductUpdatesEmail) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, productUpdatesEmailLatestSql, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row = scanProductUpdatesEmail(result)
			}
		})
	})
	return
}

// GetLatestProductUpdatesEmailInTx is GetLatestProductUpdatesEmail in the
// caller's transaction.
func GetLatestProductUpdatesEmailInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (row *ProductUpdatesEmail) {
	result, err := tx.Query(ctx, productUpdatesEmailLatestSql, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			row = scanProductUpdatesEmail(result)
		}
	})
	return
}

// LockNetworkProductUpdatesEmailInTx takes the lock of the network's
// product-updates address until the caller's transaction ends, so the
// network's changes of its address take turns and each reads the consent the
// one before it recorded: two copies of one change sent together used to read
// the consents before either recorded one, and both recorded theirs. That
// takes read committed isolation: a repeatable read transaction keeps the
// snapshot of its first statement, which precedes the wait.
func LockNetworkProductUpdatesEmailInTx(tx server.PgTx, ctx context.Context, networkId server.Id) {
	var isolation string
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT current_setting('transaction_isolation') FROM pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"product-updates-email/v1:"+networkId.String(),
	).Scan(&isolation))
	if isolation != "read committed" {
		panic(fmt.Errorf("the product-updates address lock requires read committed isolation, not %s", isolation))
	}
}

// GetProductUpdatesEmail is one consent, or nil.
func GetProductUpdatesEmail(ctx context.Context, consentId server.Id) (row *ProductUpdatesEmail) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+productUpdatesEmailColumns+`
				FROM network_product_updates_email
				WHERE consent_id = $1
			`,
			consentId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row = scanProductUpdatesEmail(result)
			}
		})
	})
	return
}

// NetworkHasEmailLogin reports whether the network's admin signs in with an
// email address: the address the campaigns mail, so no product-updates email
// is asked for.
func NetworkHasEmailLogin(ctx context.Context, networkId server.Id) bool {
	_, ok := GetNetworkEmailLogin(ctx, networkId)
	return ok
}

// GetNetworkEmailLogin is the network admin's email login. ok is false for a
// network whose admin signs in with a seed phrase, a wallet, a phone or as a
// guest, and for a network that does not exist.
func GetNetworkEmailLogin(ctx context.Context, networkId server.Id) (address string, ok bool) {
	_, userAuth, exists := GetNetworkAdminUserAuth(ctx, networkId)
	if !exists || !strings.Contains(userAuth, "@") {
		return "", false
	}
	return userAuth, true
}

// GetNetworkMailAddress is the address the campaigns mail for the network:
// its admin's email login, else its live, confirmed product-updates email.
// ok is false when there is neither.
func GetNetworkMailAddress(ctx context.Context, networkId server.Id) (address string, ok bool) {
	_, userAuth, exists := GetNetworkAdminUserAuth(ctx, networkId)
	if !exists {
		return "", false
	}
	if strings.Contains(userAuth, "@") {
		return userAuth, true
	}
	if row := GetLatestProductUpdatesEmail(ctx, networkId); row != nil && row.Mailable() {
		return row.Email, true
	}
	return "", false
}

// ProductUpdatesEmailAddressSuppressed reports whether the address belongs to
// a network whose marketing is suppressed (SuppressNetworkMarketingInTx: a
// bounce, a complaint, a "switched" answer or an operator's suppression): a
// network whose admin signs in with the address, or one that gave it for
// product updates, live or ended. A confirmation email to it would be mail
// that suppression stopped, asked for from another network.
func ProductUpdatesEmailAddressSuppressed(ctx context.Context, email string) (suppressed bool) {
	email = NormalizeProductUpdatesEmail(email)
	if email == "" {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM account_preferences
					WHERE
						account_preferences.marketing_suppressed_at IS NOT NULL AND
						account_preferences.network_id IN (
							SELECT network.network_id
							FROM network_user
							INNER JOIN network ON network.admin_user_id = network_user.user_id
							WHERE network_user.user_auth = lower($1)

							UNION

							SELECT network_product_updates_email.network_id
							FROM network_product_updates_email
							WHERE lower(network_product_updates_email.email) = lower($1)
						)
				)
			`,
			email,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&suppressed))
			}
		})
	})
	return
}

// RecordProductUpdatesEmailConsentInTx records a consent: the live row, if
// any, ends as replaced, the new row starts unconfirmed, and the network's
// product updates turn on with the opt-in as their source (the campaigns'
// consent evidence, onboarding.ConsentSourceOptIn).
func RecordProductUpdatesEmailConsentInTx(tx server.PgTx, ctx context.Context, row *ProductUpdatesEmail) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_product_updates_email
			SET end_time = $2, end_reason = $3
			WHERE network_id = $1 AND end_time IS NULL
		`,
		row.NetworkId,
		row.ConsentTime,
		ProductUpdatesEmailEndReplaced,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_product_updates_email (
				consent_id, network_id, email, consent_time, consent_text_version,
				consent_platform, consent_app_version, consent_locale, consent_surface, consent_no_marketing
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`,
		row.ConsentId,
		row.NetworkId,
		row.Email,
		row.ConsentTime,
		row.ConsentTextVersion,
		row.ConsentPlatform,
		row.ConsentAppVersion,
		row.ConsentLocale,
		row.ConsentSurface,
		row.ConsentNoMarketing,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
			VALUES ($1, true, 'opt_in', $2)
			ON CONFLICT (network_id) DO UPDATE
			SET
				product_updates = true,
				product_updates_source = 'opt_in',
				product_updates_source_time = $2
		`,
		row.NetworkId,
		row.ConsentTime,
	))
}

// EndLiveProductUpdatesEmailInTx ends the network's live consent for reason,
// and returns it as it was, or nil when there was none.
func EndLiveProductUpdatesEmailInTx(tx server.PgTx, ctx context.Context, networkId server.Id, reason string, now time.Time) (ended *ProductUpdatesEmail) {
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_product_updates_email
			SET end_time = $2, end_reason = $3
			WHERE network_id = $1 AND end_time IS NULL
			RETURNING `+productUpdatesEmailColumns+`
		`,
		networkId,
		now,
		reason,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			ended = scanProductUpdatesEmail(result)
		}
	})
	return
}

// ProductUpdatesEmailSendsSince counts the confirmation emails sent since
// `since`, for the network and for the address (any network): each row
// whose last send is in the window counts all its sends, which overcounts a
// little and never under.
func ProductUpdatesEmailSendsSince(ctx context.Context, networkId server.Id, email string, since time.Time) (networkSends int, addressSends int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, productUpdatesEmailSendsSinceSql, networkId, email, since)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkSends, &addressSends))
			}
		})
	})
	return
}

// ProductUpdatesEmailSendsSinceInTx is ProductUpdatesEmailSendsSince in the
// caller's transaction.
func ProductUpdatesEmailSendsSinceInTx(tx server.PgTx, ctx context.Context, networkId server.Id, email string, since time.Time) (networkSends int, addressSends int) {
	result, err := tx.Query(ctx, productUpdatesEmailSendsSinceSql, networkId, email, since)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkSends, &addressSends))
		}
	})
	return
}

// The confirmation emails of network $1 and of address $2 sent since $3.
const productUpdatesEmailSendsSinceSql = `
	SELECT
		COALESCE(SUM(confirm_send_count) FILTER (WHERE network_id = $1), 0),
		COALESCE(SUM(confirm_send_count) FILTER (WHERE lower(email) = lower($2)), 0)
	FROM network_product_updates_email
	WHERE
		(network_id = $1 OR lower(email) = lower($2)) AND
		$3 <= confirm_sent_time
`

// MarkProductUpdatesEmailConfirmSent records a confirmation email sent now
// with the token whose hash is tokenHash: only its link confirms from now on.
// Returns false when the row ended or was confirmed meanwhile.
func MarkProductUpdatesEmailConfirmSent(ctx context.Context, consentId server.Id, tokenHash []byte, now time.Time) (marked bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag, err := tx.Exec(
			ctx,
			`
				UPDATE network_product_updates_email
				SET
					confirm_token_hash = $2,
					confirm_sent_time = $3,
					confirm_send_count = confirm_send_count + 1
				WHERE consent_id = $1 AND end_time IS NULL AND confirm_time IS NULL
			`,
			consentId,
			tokenHash,
			now,
		)
		server.Raise(err)
		marked = tag.RowsAffected() == 1
	})
	return
}

// ConfirmProductUpdatesEmail applies a confirmation link: the row whose
// latest token hashes to tokenHash confirms now, unless it ended or its email
// went out more than `validity` ago. A confirmed row stays confirmed, so a
// second click reads as confirmed. Returns the status
// (ProductUpdatesEmailConfirm*) and the row as it is now, nil when invalid.
func ConfirmProductUpdatesEmail(ctx context.Context, tokenHash []byte, validity time.Duration, now time.Time) (status string, row *ProductUpdatesEmail) {
	status = ProductUpdatesEmailConfirmInvalid
	if len(tokenHash) == 0 {
		return
	}
	server.Tx(ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			ctx,
			`
				SELECT `+productUpdatesEmailColumns+`
				FROM network_product_updates_email
				WHERE confirm_token_hash = $1
				FOR UPDATE
			`,
			tokenHash,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row = scanProductUpdatesEmail(result)
			}
		})
		if row == nil {
			status = ProductUpdatesEmailConfirmInvalid
			return
		}
		switch {
		case row.EndTime != nil:
			status = ProductUpdatesEmailConfirmExpired
		case row.ConfirmTime != nil:
			status = ProductUpdatesEmailConfirmConfirmed
		case row.ConfirmSentTime == nil || validity < now.Sub(*row.ConfirmSentTime):
			status = ProductUpdatesEmailConfirmExpired
		default:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_product_updates_email
					SET confirm_time = $2
					WHERE consent_id = $1
				`,
				row.ConsentId,
				now,
			))
			confirmTime := now
			row.ConfirmTime = &confirmTime
			status = ProductUpdatesEmailConfirmConfirmed
		}
	})
	return
}

// UnsubscribeProductUpdatesEmailForEmail ends every live consent for the
// address and turns off the product updates of their networks, with the
// unsubscribe as the source. Returns the rows it ended, as they were.
func UnsubscribeProductUpdatesEmailForEmail(ctx context.Context, email string, now time.Time) (ended []*ProductUpdatesEmail) {
	email = strings.TrimSpace(email)
	if email == "" {
		return
	}
	server.Tx(ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			ctx,
			`
				UPDATE network_product_updates_email
				SET end_time = $2, end_reason = $3
				WHERE lower(email) = lower($1) AND end_time IS NULL
				RETURNING `+productUpdatesEmailColumns+`
			`,
			email,
			now,
			ProductUpdatesEmailEndUnsubscribe,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				ended = append(ended, scanProductUpdatesEmail(result))
			}
		})
		for _, row := range ended {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
					VALUES ($1, false, 'unsubscribe', $2)
					ON CONFLICT (network_id) DO UPDATE
					SET
						product_updates = false,
						product_updates_source = 'unsubscribe',
						product_updates_source_time = $2
				`,
				row.NetworkId,
				now,
			))
		}
	})
	return
}

// DeleteProductUpdatesEmailsInTx deletes every consent of a network that is
// being removed, and returns their addresses, once each, for the Brevo
// contacts' removal.
func DeleteProductUpdatesEmailsInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (emails []string) {
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM network_product_updates_email
			WHERE network_id = $1
			RETURNING email
		`,
		networkId,
	)
	seen := map[string]bool{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var email string
			server.Raise(result.Scan(&email))
			if key := strings.ToLower(email); !seen[key] {
				seen[key] = true
				emails = append(emails, email)
			}
		}
	})
	return
}

// GetAdminNetworkId is the network the user administers.
func GetAdminNetworkId(ctx context.Context, userId server.Id) (networkId server.Id, ok bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id FROM network WHERE admin_user_id = $1
				ORDER BY network_id
				LIMIT 1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				ok = true
			}
		})
	})
	return
}

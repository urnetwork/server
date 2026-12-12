package model

// The languages the mail programs kept before they kept only template
// locales (owner decision 27, 2026-12-11; controller/mail_template_locale.go):
// a network's mail context kept every reported tag and the onboarding row the
// first, regions included ("en-IN"), which name a country. The replacements
// here rewrite each with what the caller's rule keeps of it, the template
// locales the tags resolve to.

import (
	"context"
	"slices"

	"github.com/urnetwork/server/v2026"
)

// The most rows one batch of a replacement reads.
const replaceKeptMailLanguagesBatchSize = 1000

// ReplaceNetworkMailContextLanguages rewrites each network's kept language
// list that holds a value other than templateLocales with keep's list for it.
// Idempotent and resumable: the table is read once in key order, in bounded
// batches, under read committed so the live reports interleave, and a row
// whose list changed since its read is left as the report wrote it. Returns
// how many rows it changed.
func ReplaceNetworkMailContextLanguages(ctx context.Context, templateLocales []string, keep func(languages []string) []string) (replacedCount int64) {
	lastNetworkId := server.Id{}
	for {
		type keptRow struct {
			networkId server.Id
			languages []string
		}
		rows := []keptRow{}
		changedCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors; do not carry rows from a
			// rolled-back attempt
			rows = rows[:0]
			changedCount = 0
			result, err := tx.Query(
				ctx,
				`
					SELECT network_id, languages
					FROM network_mail_context
					WHERE network_id > $1 AND NOT (languages <@ $2::text[])
					ORDER BY network_id
					LIMIT $3
				`,
				lastNetworkId,
				templateLocales,
				replaceKeptMailLanguagesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					server.Raise(result.Scan(&row.networkId, &row.languages))
					rows = append(rows, row)
				}
			})
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for _, row := range rows {
					languages := keep(row.languages)
					if languages == nil {
						languages = []string{}
					}
					if slices.Equal(languages, row.languages) {
						continue
					}
					batch.Queue(
						`
							UPDATE network_mail_context
							SET languages = $2
							WHERE network_id = $1 AND languages = $3
						`,
						row.networkId,
						languages,
						row.languages,
					)
					changedCount += 1
				}
			})
		}, server.TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastNetworkId = rows[len(rows)-1].networkId
	}
}

// ReplaceNetworkOnboardingLocales rewrites each onboarding row's kept locale
// that is not one of templateLocales with keep's locale for it, "" for none.
// Idempotent and resumable as ReplaceNetworkMailContextLanguages. Returns how
// many rows it changed.
func ReplaceNetworkOnboardingLocales(ctx context.Context, templateLocales []string, keep func(locale string) string) (replacedCount int64) {
	lastNetworkId := server.Id{}
	for {
		type keptRow struct {
			networkId server.Id
			locale    string
		}
		rows := []keptRow{}
		changedCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			rows = rows[:0]
			changedCount = 0
			result, err := tx.Query(
				ctx,
				`
					SELECT network_id, locale
					FROM network_onboarding
					WHERE network_id > $1 AND locale <> '' AND NOT (locale = ANY($2::text[]))
					ORDER BY network_id
					LIMIT $3
				`,
				lastNetworkId,
				templateLocales,
				replaceKeptMailLanguagesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					server.Raise(result.Scan(&row.networkId, &row.locale))
					rows = append(rows, row)
				}
			})
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for _, row := range rows {
					locale := keep(row.locale)
					if locale == row.locale {
						continue
					}
					batch.Queue(
						`
							UPDATE network_onboarding
							SET locale = $2
							WHERE network_id = $1 AND locale = $3
						`,
						row.networkId,
						locale,
						row.locale,
					)
					changedCount += 1
				}
			})
		}, server.TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastNetworkId = rows[len(rows)-1].networkId
	}
}

// One onboarding row of a network with an email login, as the Brevo LOCALE
// re-sync reads it (controller.ResyncBrevoOnboardingLocales).
type NetworkOnboardingLocale struct {
	NetworkId server.Id
	// the locale the row keeps, a template locale once the replacement above
	// ran, or the tag kept before it
	Locale string
}

// ListNetworkOnboardingLocales reads the onboarding rows of the networks with
// an email login (network_onboarding.email), exited or not, by network id
// after `after`, at most `limit`.
func ListNetworkOnboardingLocales(ctx context.Context, after server.Id, limit int) (rows []*NetworkOnboardingLocale) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, locale
				FROM network_onboarding
				WHERE network_id > $1 AND email
				ORDER BY network_id
				LIMIT $2
			`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &NetworkOnboardingLocale{}
				server.Raise(result.Scan(&row.NetworkId, &row.Locale))
				rows = append(rows, row)
			}
		})
	})
	return
}

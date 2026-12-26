package model

// The countries the price tier evidence of the purchases the server prices
// itself kept (server price_tier_evidence_schema.go; owner decision 25,
// 2026-12-11). The release before kept on a crypto invoice, a Gamma intent
// and an old Solana Pay intent, beside the tier and each signal's tier, the
// country the client claimed (claimed_country) and the country of each
// signal (country): the request address's, the sign-up's, the connections',
// the billing card's and the stores'. A purchase now keeps the tiers alone
// (controller.PriceTierEvidence), and no reader needs the claim or its tier.
// The replacement removes the countries the rows kept: the claim and each
// signal's country go, each signal is kept once, in the order it was read,
// and every tier stays, so the evidence still says what priced the purchase.
// A Stripe subscription's evidence never kept a country.
//
// It reads and writes the rows with SQL of its own, so it does not depend on
// how the purchase paths read them.

import (
	"context"
	"fmt"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The most rows one batch of ReplaceKeptPriceTierEvidenceCountries reads.
// Replaceable only by tests.
var replaceKeptPriceTierEvidenceCountriesBatchSize = 1000

// The tables that keep a purchase's price tier evidence, each with its key
// and the key's type.
var priceTierEvidenceTables = []struct {
	table     string
	keyColumn string
	keyType   string
}{
	{table: "crypto_payment_intent", keyColumn: "intent_id", keyType: "uuid"},
	{table: "gamma_payment_intent", keyColumn: "intent_id", keyType: "uuid"},
	{table: "solana_payment_intent", keyColumn: "payment_reference", keyType: "text"},
}

// Whether a row's evidence keeps a country: the claim, or a signal's.
const priceTierEvidenceKeepsCountrySql = `(
	price_tier_evidence->'claimed_country' IS NOT NULL OR
	CASE
		WHEN jsonb_typeof(price_tier_evidence->'signals') = 'array' THEN EXISTS (
			SELECT 1
			FROM jsonb_array_elements(price_tier_evidence->'signals') AS kept_signal(value)
			WHERE kept_signal.value->'country' IS NOT NULL
		)
		ELSE false
	END
)`

// The evidence without its countries: the claim and each signal's country
// go, each signal is kept once, in the order it was read, and every tier
// stays.
const priceTierEvidenceWithoutCountriesSql = `
	CASE
		WHEN jsonb_typeof(price_tier_evidence->'signals') = 'array' THEN
			(price_tier_evidence - 'claimed_country') || jsonb_build_object('signals', (
				SELECT COALESCE(jsonb_agg(signal_once.value ORDER BY signal_once.first_read), '[]'::jsonb)
				FROM (
					SELECT
						CASE
							WHEN jsonb_typeof(read_signal.value) = 'object' THEN read_signal.value - 'country'
							ELSE read_signal.value
						END AS value,
						min(read_signal.read_order) AS first_read
					FROM jsonb_array_elements(price_tier_evidence->'signals') WITH ORDINALITY AS read_signal(value, read_order)
					GROUP BY 1
				) AS signal_once
			))
		ELSE price_tier_evidence - 'claimed_country'
	END
`

// ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration is the nightly
// replacement: nothing while the release before, which writes the countries,
// may still run, within server.ReleaseBeforeWindow of the purchase outcomes
// migration that came with this release, and the replacement after, so the
// rows that release wrote are replaced too. Returns how many rows it changed.
func ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx context.Context) int64 {
	if server.ReleaseBeforeMayRun(ctx, server.PurchaseOutcomesSchemaVersion()) {
		return 0
	}
	return ReplaceKeptPriceTierEvidenceCountries(ctx)
}

// ReplaceKeptPriceTierEvidenceCountries removes the countries every
// purchase's price tier evidence kept, keeping its tiers. Idempotent and
// resumable: each table is read once in key order, in bounded batches, under
// read committed so the live purchase paths' updates interleave, and only a
// row whose evidence keeps a country is changed. Returns how many rows it
// changed.
func ReplaceKeptPriceTierEvidenceCountries(ctx context.Context) (replacedCount int64) {
	for _, evidenceTable := range priceTierEvidenceTables {
		// nil before the first batch
		var lastKey *string
		for {
			keys := []string{}
			batchCount := int64(0)
			server.Tx(ctx, func(tx server.PgTx) {
				// the tx is retried on transient errors; do not carry keys
				// from a rolled-back attempt
				keys = keys[:0]
				batchCount = 0
				result, err := tx.Query(
					ctx,
					fmt.Sprintf(
						`
							SELECT %[2]s::text
							FROM %[1]s
							WHERE
								($1::text IS NULL OR ($1::text)::%[3]s < %[2]s) AND
								price_tier_evidence IS NOT NULL AND
								%[4]s
							ORDER BY %[2]s
							LIMIT $2
							FOR UPDATE
						`,
						evidenceTable.table,
						evidenceTable.keyColumn,
						evidenceTable.keyType,
						priceTierEvidenceKeepsCountrySql,
					),
					lastKey,
					replaceKeptPriceTierEvidenceCountriesBatchSize,
				)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var key string
						server.Raise(result.Scan(&key))
						keys = append(keys, key)
					}
				})
				if len(keys) == 0 {
					return
				}
				tag := server.RaisePgResult(tx.Exec(
					ctx,
					fmt.Sprintf(
						`
							UPDATE %[1]s
							SET price_tier_evidence = %[4]s
							WHERE %[2]s = ANY(($1::text[])::%[3]s[])
						`,
						evidenceTable.table,
						evidenceTable.keyColumn,
						evidenceTable.keyType,
						priceTierEvidenceWithoutCountriesSql,
					),
					keys,
				))
				batchCount = tag.RowsAffected()
			}, server.TxReadCommitted)
			if len(keys) == 0 {
				break
			}
			replacedCount += batchCount
			last := keys[len(keys)-1]
			lastKey = &last
		}
	}
	if 0 < replacedCount {
		glog.Infof("[pricetier]removed the kept countries from the price tier evidence of %d purchases\n", replacedCount)
	}
	return
}

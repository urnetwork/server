package model

// The countries a purchase's price tier evidence kept before 2026-12-11
// (price_tier_evidence_places.go; owner decision 25) are removed after the
// deploy, every tier kept: by the command at once, and by the nightly job
// from two days after the purchase outcomes migration, so what the release
// before wrote while it ran goes too. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// What the release before kept: the claim, and a country on every signal,
// two stores' of the same tier among them.
const priceTierEvidenceTestKept = `{"tier":"regional","source":"signals","claimed_country":"PK","signals":[` +
	`{"kind":"ip","country":"IN","tier":"regional"},` +
	`{"kind":"signup","country":"IN","tier":"regional"},` +
	`{"kind":"connection","country":"BD","tier":"regional"},` +
	`{"kind":"billing","country":"IN","tier":"regional"},` +
	`{"kind":"store","country":"IN","tier":"regional"},` +
	`{"kind":"store","country":"PK","tier":"regional"}]}`

// The same without its countries: each signal once, in the order it was read,
// every tier kept.
const priceTierEvidenceTestReplaced = `{"tier":"regional","source":"signals","signals":[` +
	`{"kind":"ip","tier":"regional"},` +
	`{"kind":"signup","tier":"regional"},` +
	`{"kind":"connection","tier":"regional"},` +
	`{"kind":"billing","tier":"regional"},` +
	`{"kind":"store","tier":"regional"}]}`

// Connections in two tiers, which disagreed, and their claim.
const priceTierEvidenceTestKeptDisagreement = `{"tier":"standard","source":"signals","claimed_country":"US","signals":[` +
	`{"kind":"connection","country":"US","tier":"standard"},` +
	`{"kind":"connection","country":"IN","tier":"regional"},` +
	`{"kind":"connection","country":"CA","tier":"standard"}]}`

const priceTierEvidenceTestReplacedDisagreement = `{"tier":"standard","source":"signals","signals":[` +
	`{"kind":"connection","tier":"standard"},` +
	`{"kind":"connection","tier":"regional"}]}`

// A claim without a signal, priced the default tier.
const priceTierEvidenceTestKeptClaim = `{"tier":"standard","source":"default","claimed_country":"US"}`

const priceTierEvidenceTestReplacedClaim = `{"tier":"standard","source":"default"}`

// What this release keeps.
const priceTierEvidenceTestCurrent = `{"tier":"regional","source":"signals","signals":[{"kind":"ip","tier":"regional"},{"kind":"billing","tier":"regional"}]}`

func TestPriceTierEvidenceKeepsNoCountryAfterTheReplacement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		// one row a batch, so each table is read across batches
		previousBatchSize := replaceKeptPriceTierEvidenceCountriesBatchSize
		replaceKeptPriceTierEvidenceCountriesBatchSize = 1
		defer func() {
			replaceKeptPriceTierEvidenceCountriesBatchSize = previousBatchSize
		}()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}

		type evidenceRow struct {
			table     string
			keyColumn string
			key       any
		}
		// a row of each table that keeps the evidence, "" for none
		crypto := func(evidence string) evidenceRow {
			intentId := server.NewId()
			exec(
				`
					INSERT INTO crypto_payment_intent (
						intent_id, status_token_hash, asset, delivery, item,
						price_usd_nano_cents, regular_price_usd_nano_cents, address,
						amount_atomic, rate_usd, quoted_at, expires_at, price_tier_evidence
					)
					VALUES ($1, $2, $3, $4, $5, 1, 1, $6, 1, 1, $7, $7, NULLIF($8, '')::jsonb)
				`,
				intentId,
				intentId.Bytes(),
				CryptoAssetUsdcSolana,
				CryptoDeliveryNetwork,
				SolanaPlanYearly,
				"address-"+intentId.String(),
				now,
				evidence,
			)
			return evidenceRow{table: "crypto_payment_intent", keyColumn: "intent_id", key: intentId}
		}
		gamma := func(evidence string) evidenceRow {
			intentId := server.NewId()
			exec(
				`
					INSERT INTO gamma_payment_intent (
						intent_id, status_token_hash, network_id, hotkey, purpose,
						reference, delivery, item, price_usd_nano_cents,
						regular_price_usd_nano_cents, create_time, expires_at, price_tier_evidence
					)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, 1, $9, $9, NULLIF($10, '')::jsonb)
				`,
				intentId,
				intentId.Bytes(),
				server.NewId(),
				"hk-"+intentId.String(),
				GammaPurposePurchase,
				intentId.Bytes(),
				CryptoDeliveryAccount,
				SolanaPlanYearly,
				now,
				evidence,
			)
			return evidenceRow{table: "gamma_payment_intent", keyColumn: "intent_id", key: intentId}
		}
		solana := func(evidence string) evidenceRow {
			reference := "evidence-" + server.NewId().String()
			exec(
				`
					INSERT INTO solana_payment_intent (payment_reference, network_id, expires_at, price_tier_evidence)
					VALUES ($1, $2, $3, NULLIF($4, '')::jsonb)
				`,
				reference,
				server.NewId(),
				now,
				evidence,
			)
			return evidenceRow{table: "solana_payment_intent", keyColumn: "payment_reference", key: reference}
		}
		expect := func(name string, row evidenceRow, want string) {
			t.Helper()
			var same bool
			var kept *string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT price_tier_evidence IS NOT DISTINCT FROM NULLIF($2, '')::jsonb, price_tier_evidence::text
						FROM `+row.table+`
						WHERE `+row.keyColumn+` = $1
					`,
					row.key,
					want,
				).Scan(&same, &kept))
			})
			if !same {
				value := "none"
				if kept != nil {
					value = *kept
				}
				t.Fatalf("%s: the evidence is %s, want %q", name, value, want)
			}
		}
		migratedAt := func(sql string) {
			var updated int64
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, server.PurchaseOutcomesSchemaVersion()))
				updated = tag.RowsAffected()
			})
			if updated == 0 {
				t.Fatal("the purchase outcomes migration has no success row in migration_audit")
			}
		}

		cryptoKept := crypto(priceTierEvidenceTestKept)
		cryptoClaim := crypto(priceTierEvidenceTestKeptClaim)
		cryptoCurrent := crypto(priceTierEvidenceTestCurrent)
		// an invoice unlinked from its network keeps none
		cryptoUnlinked := crypto("")
		gammaKept := gamma(priceTierEvidenceTestKeptDisagreement)
		gammaCurrent := gamma(priceTierEvidenceTestCurrent)
		solanaKept := solana(priceTierEvidenceTestKept)

		// while the release before may run, the nightly run changes nothing
		migratedAt(`LOCALTIMESTAMP - interval '47 hours'`)
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx), int64(0))
		expect("the nightly run within two days", cryptoKept, priceTierEvidenceTestKept)

		// the command after the deploy removes them at once, and only them
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountries(ctx), int64(4))
		expect("crypto", cryptoKept, priceTierEvidenceTestReplaced)
		expect("crypto claim", cryptoClaim, priceTierEvidenceTestReplacedClaim)
		expect("crypto current", cryptoCurrent, priceTierEvidenceTestCurrent)
		expect("crypto unlinked", cryptoUnlinked, "")
		expect("gamma", gammaKept, priceTierEvidenceTestReplacedDisagreement)
		expect("gamma current", gammaCurrent, priceTierEvidenceTestCurrent)
		expect("solana", solanaKept, priceTierEvidenceTestReplaced)
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountries(ctx), int64(0))

		// what the release before writes while it still runs goes with the
		// nightly run two days after the migration
		late := solana(priceTierEvidenceTestKept)
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx), int64(0))
		expect("late, within two days", late, priceTierEvidenceTestKept)
		migratedAt(`LOCALTIMESTAMP - interval '49 hours'`)
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx), int64(1))
		expect("late", late, priceTierEvidenceTestReplaced)
		connect.AssertEqual(t, ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx), int64(0))
		expect("crypto, again", cryptoKept, priceTierEvidenceTestReplaced)
	})
}

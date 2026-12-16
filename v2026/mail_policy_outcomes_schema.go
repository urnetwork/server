// What the mail programs keep of a reader's country (owner, 2026-12-10: "Rule
// outcomes only"; model/mail_outcomes.go): the mail policy's outcomes for it
// and the price tier it resolves to, never the country or a time zone.
//
//   - network_onboarding: no_marketing, no_offer and evidence_needed, the
//     policy's outcomes for the sign-up address's country, read once at
//     sign-up, and price_tier, the pro.yml tier that country resolved to, the
//     sign-up price signal. All NULL when the country was unknown, which every
//     rule reads as its strictest case.
//   - network_reengagement: the same four, an episode's copy.
//   - network_product_updates_email: consent_no_marketing, whether the
//     opt-in's address was in a no-marketing country, which its confirmation
//     refuses by.
//
// The columns are nullable with no default, so PostgreSQL adds them in the
// catalog and every stored row reads NULL until it is filled. They are added
// only when absent, under a two-second lock bound, safe to retry.
//
// The migration then fills them from the countries kept so far and removes
// every time zone and every country, with the country of an episode-started
// event's props (ReplaceKeptMailCountries), in bounded batches. It keeps one
// country: a no-marketing network's, which the release running beside the
// migration reads to keep the network off marketing mail and off the
// product-updates lists. The new release's nightly onboarding results job runs
// the same replacement (ReplaceKeptMailCountriesAfterTheMigration), which also
// replaces what the release before writes until it is gone, and from two days
// after the migration, when the deploy is done, removes the no-marketing
// countries too; `bringyourctl db replace-kept-places` removes them at once
// after the deploy.
//
// A later release, once no service of a release before this one runs, drops
// the emptied columns: network_onboarding.country and time_zone,
// network_reengagement.country and time_zone, and
// network_product_updates_email.consent_ip_country.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/glog/v2026"
)

// The migration's columns.
const mailPolicyOutcomesColumnsSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE network_onboarding
		ADD COLUMN IF NOT EXISTS no_marketing bool NULL,
		ADD COLUMN IF NOT EXISTS no_offer bool NULL,
		ADD COLUMN IF NOT EXISTS evidence_needed bool NULL,
		ADD COLUMN IF NOT EXISTS price_tier varchar(32) NULL;
	ALTER TABLE network_reengagement
		ADD COLUMN IF NOT EXISTS no_marketing bool NULL,
		ADD COLUMN IF NOT EXISTS no_offer bool NULL,
		ADD COLUMN IF NOT EXISTS evidence_needed bool NULL,
		ADD COLUMN IF NOT EXISTS price_tier varchar(32) NULL;
	ALTER TABLE network_product_updates_email
		ADD COLUMN IF NOT EXISTS consent_no_marketing bool NULL;
`

const mailPolicyOutcomesMigrationId = "20261210_mail_policy_outcomes"

var mailPolicyOutcomesMigration = newSchemaCodeMigration(mailPolicyOutcomesMigrationId, mailPolicyOutcomesColumnsSql, migration_20261210_MailPolicyOutcomes)

// Adds the columns, then replaces the kept countries and zones, keeping a
// no-marketing network's country for the release running beside it.
func migration_20261210_MailPolicyOutcomes(ctx context.Context) {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, mailPolicyOutcomesColumnsSql))
	})
	ReplaceKeptMailCountries(ctx, true)
}

// The version of the migration in this binary, found by its id, so a test
// follows it to whatever position a merge gives it. Zero when the binary
// lacks it.
func MailPolicyOutcomesSchemaVersion() int {
	return CodeMigrationVersion(mailPolicyOutcomesMigrationId)
}

// The lists the replacement reads a kept country with: the mail policy's
// default lists as the owner decided them on 2026-12-10, Canada among the
// evidence countries (onboarding.DefaultMailPolicy, which a model test pins
// them to). A kept country is read once, by these, whatever a later
// onboarding.yml says.
var (
	MailPolicyOutcomesNoMarketingCountries = []string{"CN", "RU", "IR", "CU", "KP", "SY"}
	MailPolicyOutcomesNoOfferCountries     = []string{"IR", "CU", "KP", "SY"}
	MailPolicyOutcomesEvidenceCountries    = []string{
		"AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR", "DE", "GR", "HU", "IE",
		"IT", "LV", "LT", "LU", "MT", "NL", "PL", "PT", "RO", "SK", "SI", "ES", "SE",
		"IS", "LI", "NO", "GB", "CH", "CA",
	}
)

// MailCountryOutcomes are the outcomes and the price tier a kept country
// resolves to; ok is false for no country (blank, or not two letters), which
// keeps none.
func MailCountryOutcomes(country string) (noMarketing bool, noOffer bool, evidenceNeeded bool, priceTier string, ok bool) {
	code := mailOutcomeCountryCode(country)
	if code == "" {
		return
	}
	noMarketing = slices.Contains(MailPolicyOutcomesNoMarketingCountries, code)
	noOffer = slices.Contains(MailPolicyOutcomesNoOfferCountries, code)
	evidenceNeeded = slices.Contains(MailPolicyOutcomesEvidenceCountries, code)
	priceTier = mailCountryPriceTier(code)
	ok = true
	return
}

// A country as the mail programs kept it: two letters, upper case; "" for
// anything else.
func mailOutcomeCountryCode(country string) string {
	code := strings.ToUpper(strings.TrimSpace(country))
	if len(code) != 2 {
		return ""
	}
	for _, c := range code {
		if c < 'A' || 'Z' < c {
			return ""
		}
	}
	return code
}

// A pro.yml price tier, as the replacement resolves a country's tier.
type mailPriceTier struct {
	name      string
	countries map[string]bool
}

// The price tiers of pro.yml, read once; an error when pro.yml cannot be
// read, absent or not its YAML. A pro.yml that names no tier has none.
var mailPriceTiers = sync.OnceValues(readMailPriceTiers)

// Whether the replacement goes on with the one standard tier when pro.yml
// cannot be read, instead of failing: only in a test binary, whose
// environment may have no config.
var mailPriceTiersSoft = testing.Testing()

func readMailPriceTiers() ([]mailPriceTier, error) {
	resource, err := Config.SimpleResource("pro.yml")
	if err != nil {
		return nil, err
	}
	var y struct {
		Pro struct {
			PriceTiers []struct {
				Name      string   `yaml:"name"`
				Countries []string `yaml:"countries"`
			} `yaml:"price_tiers"`
		} `yaml:"pro"`
	}
	if err := resource.UnmarshalYamlE(&y); err != nil {
		return nil, err
	}
	tiers := []mailPriceTier{}
	for _, t := range y.Pro.PriceTiers {
		tier := mailPriceTier{name: strings.TrimSpace(t.Name), countries: map[string]bool{}}
		for _, country := range t.Countries {
			if code := mailOutcomeCountryCode(country); code != "" {
				tier.countries[code] = true
			}
		}
		tiers = append(tiers, tier)
	}
	return tiers, nil
}

// Fails the replacement before it writes anything when pro.yml cannot be
// read, so the migration or the run can be run again with the config, instead
// of keeping every country's tier as the one standard tier for good (owner
// decision 27, 2026-12-11). A pro.yml that names no tier is read, as
// model.ProConfig.PriceTiers reads it: one standard tier.
func requireMailPriceTiers() {
	if _, err := mailPriceTiers(); err != nil {
		if !mailPriceTiersSoft {
			panic(fmt.Errorf("pro.yml cannot be read for the price tiers, so no kept country is replaced: %w", err))
		}
		glog.Errorf("[mail]pro.yml cannot be read for the price tiers; a test goes on with the standard tier: %s\n", err)
	}
}

// The tier a country resolves to, as model.ProConfig.PriceTierForCountry
// resolves it: the tier that names it, else the catch-all (a tier that names
// no country), else the first; the one standard tier without pro.yml's tiers.
func mailCountryPriceTier(code string) string {
	tiers, _ := mailPriceTiers()
	if len(tiers) == 0 {
		return "standard"
	}
	for _, tier := range tiers {
		if tier.countries[code] {
			return tier.name
		}
	}
	for _, tier := range tiers {
		if len(tier.countries) == 0 {
			return tier.name
		}
	}
	return tiers[0].name
}

// The most rows one batch of ReplaceKeptMailCountries reads.
const replaceKeptMailCountriesBatchSize = 1000

// How long after a migration what the release before reads is kept for it
// (ReleaseBeforeMayRun): the deploy that brings the migration's release is
// done within it. A no-marketing network's country is kept so long, which
// that release reads to keep the network off marketing mail.
const ReleaseBeforeWindow = 48 * time.Hour

// ReplaceKeptMailCountriesAfterTheMigration is the nightly replacement: it
// keeps a no-marketing network's country while the release before may still
// run, within ReleaseBeforeWindow of the migration, and removes it after.
// Returns how many rows and events it changed.
func ReplaceKeptMailCountriesAfterTheMigration(ctx context.Context) int64 {
	return ReplaceKeptMailCountries(ctx, ReleaseBeforeMayRun(ctx, MailPolicyOutcomesSchemaVersion()))
}

// ReleaseBeforeMayRun reports whether a service of the release before the
// one that brought the migration to `version` may still run: the migration
// completed within ReleaseBeforeWindow. What that release reads is kept while
// it may, and replaced after.
func ReleaseBeforeMayRun(ctx context.Context, version int) bool {
	return migrationCompletedWithin(ctx, version, ReleaseBeforeWindow)
}

// Whether the migration to `version` completed within the window, by its
// success row in migration_audit, read in the database's own clock. A binary
// without the migration (version 0), or a database whose audit has no such
// row (its position moved in a later merge, long after), did not.
func migrationCompletedWithin(ctx context.Context, version int, window time.Duration) (within bool) {
	if version == 0 {
		return false
	}
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(
			ctx,
			`
				SELECT COALESCE(MAX(migration_time) > LOCALTIMESTAMP - make_interval(secs => $2), false)
				FROM migration_audit
				WHERE status = 'success' AND end_version_number = $1
			`,
			version,
			window.Seconds(),
		).Scan(&within))
	})
	return
}

// ReplaceKeptMailCountries replaces the countries and time zones the mail
// programs kept with the outcomes and the tier they resolve to: a sign-up
// row, an episode row and a product-updates opt-in that keep a country take
// its outcomes where they have none (and a row its tier), and lose the
// country and the zone; an episode-started event loses its country prop, the
// outcomes taking its place. keepNoMarketingCountries keeps a no-marketing
// network's country, for a release before this one that reads it (the
// migration's run, and the nightly run while that release may still run).
// Idempotent and resumable: each table is read once in key order, in bounded
// batches, under read committed so the live programs' updates interleave; a
// row that keeps no country or zone is passed over, so a run with nothing
// left to replace reads each table once and changes nothing. It panics,
// having changed nothing, when pro.yml cannot be read (requireMailPriceTiers).
// Returns how many rows and events it changed.
func ReplaceKeptMailCountries(ctx context.Context, keepNoMarketingCountries bool) (replacedCount int64) {
	requireMailPriceTiers()
	for _, table := range []string{"network_onboarding", "network_reengagement"} {
		replacedCount += replaceKeptNetworkMailCountries(ctx, table, keepNoMarketingCountries)
	}
	replacedCount += replaceKeptProductUpdatesCountries(ctx, keepNoMarketingCountries)
	replacedCount += replaceKeptEpisodeEventCountries(ctx)
	if 0 < replacedCount {
		glog.Infof("[mail]replaced the kept countries and zones of %d rows and events\n", replacedCount)
	}
	return
}

// One table keyed by network_id with the four outcome columns.
func replaceKeptNetworkMailCountries(ctx context.Context, table string, keepNoMarketingCountries bool) (replacedCount int64) {
	lastNetworkId := Id{}
	for {
		type keptRow struct {
			networkId   Id
			country     string
			timeZone    string
			noMarketing *bool
		}
		rows := []keptRow{}
		changedCount := 0
		Tx(ctx, func(tx PgTx) {
			// the tx is retried on transient errors; do not carry rows from a
			// rolled-back attempt
			rows = rows[:0]
			changedCount = 0
			result, err := tx.Query(
				ctx,
				`
					SELECT network_id, country, time_zone, no_marketing
					FROM `+table+`
					WHERE network_id > $1 AND (country <> '' OR time_zone <> '')
					ORDER BY network_id
					LIMIT $2
					FOR UPDATE
				`,
				lastNetworkId,
				replaceKeptMailCountriesBatchSize,
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					Raise(result.Scan(&row.networkId, &row.country, &row.timeZone, &row.noMarketing))
					rows = append(rows, row)
				}
			})
			BatchInTx(ctx, tx, func(batch PgBatch) {
				for _, row := range rows {
					var fillNoMarketing, fillNoOffer, fillEvidenceNeeded *bool
					var fillPriceTier *string
					noMarketing := row.noMarketing != nil && *row.noMarketing
					if row.noMarketing == nil {
						if m, o, e, tier, ok := MailCountryOutcomes(row.country); ok {
							fillNoMarketing, fillNoOffer, fillEvidenceNeeded, fillPriceTier = &m, &o, &e, &tier
							noMarketing = m
						}
					}
					country := ""
					if keepNoMarketingCountries && noMarketing {
						country = row.country
					}
					if fillNoMarketing == nil && country == row.country && row.timeZone == "" {
						continue
					}
					batch.Queue(
						`
							UPDATE `+table+`
							SET
								no_marketing = COALESCE(no_marketing, $2),
								no_offer = COALESCE(no_offer, $3),
								evidence_needed = COALESCE(evidence_needed, $4),
								price_tier = COALESCE(price_tier, $5),
								country = $6,
								time_zone = ''
							WHERE network_id = $1
						`,
						row.networkId,
						fillNoMarketing,
						fillNoOffer,
						fillEvidenceNeeded,
						fillPriceTier,
						country,
					)
					changedCount += 1
				}
			})
		}, TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastNetworkId = rows[len(rows)-1].networkId
	}
}

// The product-updates opt-ins, keyed by consent_id.
func replaceKeptProductUpdatesCountries(ctx context.Context, keepNoMarketingCountries bool) (replacedCount int64) {
	lastConsentId := Id{}
	for {
		type keptRow struct {
			consentId          Id
			country            string
			consentNoMarketing *bool
		}
		rows := []keptRow{}
		changedCount := 0
		Tx(ctx, func(tx PgTx) {
			rows = rows[:0]
			changedCount = 0
			result, err := tx.Query(
				ctx,
				`
					SELECT consent_id, consent_ip_country, consent_no_marketing
					FROM network_product_updates_email
					WHERE consent_id > $1 AND (consent_ip_country <> '' OR consent_no_marketing IS NULL)
					ORDER BY consent_id
					LIMIT $2
					FOR UPDATE
				`,
				lastConsentId,
				replaceKeptMailCountriesBatchSize,
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					Raise(result.Scan(&row.consentId, &row.country, &row.consentNoMarketing))
					rows = append(rows, row)
				}
			})
			BatchInTx(ctx, tx, func(batch PgBatch) {
				for _, row := range rows {
					var fillNoMarketing *bool
					noMarketing := row.consentNoMarketing != nil && *row.consentNoMarketing
					if row.consentNoMarketing == nil {
						// an unknown country is no no-marketing country
						m, _, _, _, _ := MailCountryOutcomes(row.country)
						fillNoMarketing = &m
						noMarketing = m
					}
					country := ""
					if keepNoMarketingCountries && noMarketing {
						country = row.country
					}
					if fillNoMarketing == nil && country == row.country {
						continue
					}
					batch.Queue(
						`
							UPDATE network_product_updates_email
							SET
								consent_no_marketing = COALESCE(consent_no_marketing, $2),
								consent_ip_country = $3
							WHERE consent_id = $1
						`,
						row.consentId,
						fillNoMarketing,
						country,
					)
					changedCount += 1
				}
			})
		}, TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastConsentId = rows[len(rows)-1].consentId
	}
}

// The episode-started events whose props keep a country (the closed schema's
// reengage.episode.started, model.EventReengageEpisodeStarted), read in time
// order through the (name, at) index.
func replaceKeptEpisodeEventCountries(ctx context.Context) (replacedCount int64) {
	lastAt := time.Time{}
	lastEventId := Id{}
	for {
		type keptEvent struct {
			eventId Id
			at      time.Time
			country string
		}
		events := []keptEvent{}
		Tx(ctx, func(tx PgTx) {
			events = events[:0]
			result, err := tx.Query(
				ctx,
				`
					SELECT event_id, at, COALESCE(props->>'country', '')
					FROM network_onboarding_event
					WHERE name = 'reengage.episode.started'
						AND $1 <= at
						AND ($1 < at OR $2 < event_id)
						AND props ? 'country'
					ORDER BY at, event_id
					LIMIT $3
					FOR UPDATE
				`,
				lastAt,
				lastEventId,
				replaceKeptMailCountriesBatchSize,
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var event keptEvent
					Raise(result.Scan(&event.eventId, &event.at, &event.country))
					events = append(events, event)
				}
			})
			BatchInTx(ctx, tx, func(batch PgBatch) {
				for _, event := range events {
					outcomes := map[string]bool{}
					if m, o, e, _, ok := MailCountryOutcomes(event.country); ok {
						outcomes["no_marketing"] = m
						outcomes["no_offer"] = o
						outcomes["evidence_needed"] = e
					}
					outcomesJson, err := json.Marshal(outcomes)
					Raise(err)
					batch.Queue(
						`
							UPDATE network_onboarding_event
							SET props = (props - 'country') || $2::jsonb
							WHERE event_id = $1
						`,
						event.eventId,
						string(outcomesJson),
					)
				}
			})
		}, TxReadCommitted)
		if len(events) == 0 {
			return
		}
		replacedCount += int64(len(events))
		last := events[len(events)-1]
		lastAt, lastEventId = last.at, last.eventId
	}
}

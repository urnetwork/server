// The mail policy outcomes migration (mail_policy_outcomes_schema.go) against
// PostgreSQL: the sign-up rows, episodes, product-updates opt-ins and
// episode-started events the release before kept a country or a zone in take
// the mail policy's outcomes and the price tier the country resolves to, and
// lose the country and the zone. The migration keeps a no-marketing network's
// country for the release running beside it; the replacement after the deploy
// removes it; a run with nothing left changes nothing (owner, 2026-12-10:
// "Rule outcomes only").
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"
)

// The outcomes a kept country resolves to are the owner's lists: Canada joins
// the consent-evidence group; the no-marketing pair and the sanctioned
// countries get no marketing, and the sanctioned countries no offer. A value
// that is no country resolves to none.
func TestMailCountryOutcomes(t *testing.T) {
	for _, c := range []struct {
		country        string
		noMarketing    bool
		noOffer        bool
		evidenceNeeded bool
		ok             bool
	}{
		{"US", false, false, false, true},
		{"CA", false, false, true, true},
		{" ca ", false, false, true, true},
		{"DE", false, false, true, true},
		{"GB", false, false, true, true},
		{"CH", false, false, true, true},
		{"NO", false, false, true, true},
		{"CN", true, false, false, true},
		{"RU", true, false, false, true},
		{"IR", true, true, false, true},
		{"KP", true, true, false, true},
		{"IN", false, false, false, true},
		{"", false, false, false, false},
		{"1X", false, false, false, false},
		{"USA", false, false, false, false},
	} {
		noMarketing, noOffer, evidenceNeeded, priceTier, ok := MailCountryOutcomes(c.country)
		if noMarketing != c.noMarketing || noOffer != c.noOffer || evidenceNeeded != c.evidenceNeeded || ok != c.ok || ok != (priceTier != "") {
			t.Errorf("%q: (%t, %t, %t, %q, %t), want (%t, %t, %t, a tier, %t)", c.country, noMarketing, noOffer, evidenceNeeded, priceTier, ok, c.noMarketing, c.noOffer, c.evidenceNeeded, c.ok)
		}
	}
}

// A row's kept outcomes, as the test reads them.
type mailOutcomesTestRow struct {
	country        string
	timeZone       string
	noMarketing    *bool
	noOffer        *bool
	evidenceNeeded *bool
	priceTier      *string
}

func (self mailOutcomesTestRow) String() string {
	show := func(value any) string {
		switch v := value.(type) {
		case *bool:
			if v == nil {
				return "NULL"
			}
			return fmt.Sprint(*v)
		case *string:
			if v == nil {
				return "NULL"
			}
			return fmt.Sprintf("%q", *v)
		}
		return fmt.Sprint(value)
	}
	return fmt.Sprintf("country=%q time_zone=%q outcomes=(%s, %s, %s) price_tier=%s", self.country, self.timeZone, show(self.noMarketing), show(self.noOffer), show(self.evidenceNeeded), show(self.priceTier))
}

func TestMailPolicyOutcomesMigrationReplacesKeptCountries(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		defer testingSetMailPriceTiersOfTheConfig()()
		ctx := context.Background()
		if MailPolicyOutcomesSchemaVersion() == 0 {
			t.Fatal("the migration is not in the list")
		}
		exec := func(sql string, args ...any) {
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		now := NowUtc().Truncate(time.Second)

		// what the release before kept: a country and a zone for each
		// sign-up and each episode
		type place struct {
			country  string
			timeZone string
		}
		places := map[string]place{
			"germany": {"DE", "Europe/Berlin"},
			"canada":  {"CA", "America/Toronto"},
			"iran":    {"IR", "Asia/Tehran"},
			"china":   {"CN", ""},
			"india":   {"IN", "Asia/Kolkata"},
			"unknown": {"", "Europe/Paris"},
			"junk":    {"1X", ""},
		}
		signups := map[string]Id{}
		episodes := map[string]Id{}
		for name, p := range places {
			signups[name] = NewId()
			exec(
				`INSERT INTO network_onboarding (network_id, created_at, email, country, time_zone) VALUES ($1, $2, true, $3, $4)`,
				signups[name], now, p.country, p.timeZone,
			)
			episodes[name] = NewId()
			exec(
				`INSERT INTO network_reengagement (network_id, stream, started_at, country, time_zone) VALUES ($1, 'lapsed', $2, $3, $4)`,
				episodes[name], now, p.country, p.timeZone,
			)
		}
		// a sign-up this release kept: its outcomes and tier, no place
		current := NewId()
		exec(
			`INSERT INTO network_onboarding (network_id, created_at, email, no_marketing, no_offer, evidence_needed, price_tier) VALUES ($1, $2, true, false, false, true, 'standard')`,
			current, now,
		)
		// an episode this release opened, which the release before then
		// reopened with its sign-up's country and zone: the kept outcomes
		// stand
		reopened := NewId()
		exec(
			`INSERT INTO network_reengagement (network_id, stream, started_at, no_marketing, no_offer, evidence_needed, price_tier, country, time_zone) VALUES ($1, 'lapsed', $2, false, false, false, 'regional', 'DE', 'Europe/Berlin')`,
			reopened, now,
		)

		// product-updates opt-ins: the release before's with the request
		// address's country, and this release's with the bit
		consents := map[string]Id{}
		consent := func(name string, country string, noMarketing *bool) {
			consents[name] = NewId()
			exec(
				`INSERT INTO network_product_updates_email (consent_id, network_id, email, consent_time, consent_text_version, consent_ip_country, consent_no_marketing) VALUES ($1, $2, $3, $4, 'product_updates_email_1', $5, $6)`,
				consents[name], NewId(), name+"@example.com", now, country, noMarketing,
			)
		}
		consent("iran", "IR", nil)
		consent("germany", "DE", nil)
		consent("unknown", "", nil)
		yes := true
		consent("current", "", &yes)

		// episode-started events with the episode's country, and events
		// the replacement leaves alone
		events := map[string]Id{}
		event := func(name string, eventName string, props map[string]any) {
			propsJson, err := json.Marshal(props)
			Raise(err)
			events[name] = NewId()
			exec(
				`INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at, props) VALUES ($1, $2, $3, $4, $4, $5::jsonb)`,
				events[name], NewId(), eventName, now.Add(-time.Duration(len(events))*time.Minute), string(propsJson),
			)
		}
		event("germany", "reengage.episode.started", map[string]any{"stream": "lapsed", "country": "DE", "country_source": "onboarding"})
		event("canada", "reengage.episode.started", map[string]any{"stream": "lapsed", "country": "CA", "country_source": "stripe"})
		event("india", "reengage.episode.started", map[string]any{"stream": "winback", "country": "IN", "country_source": "play"})
		event("blank", "reengage.episode.started", map[string]any{"stream": "lapsed", "country": ""})
		event("current", "reengage.episode.started", map[string]any{"stream": "lapsed", "no_marketing": false, "no_offer": false, "evidence_needed": true, "country_source": "onboarding"})
		event("other", "reengage.email.sent", map[string]any{"stream": "lapsed", "step": "r1"})

		readRow := func(table string, networkId Id) (row mailOutcomesTestRow) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(
					ctx,
					`SELECT country, time_zone, no_marketing, no_offer, evidence_needed, price_tier FROM `+table+` WHERE network_id = $1`,
					networkId,
				).Scan(&row.country, &row.timeZone, &row.noMarketing, &row.noOffer, &row.evidenceNeeded, &row.priceTier))
			})
			return
		}
		readConsent := func(consentId Id) (country string, noMarketing *bool) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(
					ctx,
					`SELECT consent_ip_country, consent_no_marketing FROM network_product_updates_email WHERE consent_id = $1`,
					consentId,
				).Scan(&country, &noMarketing))
			})
			return
		}
		readProps := func(eventId Id) (props map[string]any) {
			var propsJson []byte
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, `SELECT props FROM network_onboarding_event WHERE event_id = $1`, eventId).Scan(&propsJson))
			})
			Raise(json.Unmarshal(propsJson, &props))
			return
		}
		b := func(value bool) *bool {
			return &value
		}
		tier := func(country string) *string {
			name := mailCountryPriceTier(country)
			return &name
		}
		// the tiers of config/all/pro.yml: Canada and Germany are standard,
		// India, Iran and China every other country's
		if *tier("CA") != "standard" || *tier("DE") != "standard" || *tier("IN") != "regional" || *tier("IR") != "regional" || *tier("CN") != "regional" {
			t.Fatalf("pro.yml's tiers: CA %s, DE %s, IN %s, IR %s, CN %s", *tier("CA"), *tier("DE"), *tier("IN"), *tier("IR"), *tier("CN"))
		}
		same := func(a *bool, b *bool) bool {
			return (a == nil) == (b == nil) && (a == nil || *a == *b)
		}
		sameTier := func(a *string, b *string) bool {
			return (a == nil) == (b == nil) && (a == nil || *a == *b)
		}
		expectRow := func(label string, got mailOutcomesTestRow, want mailOutcomesTestRow) {
			t.Helper()
			if got.country != want.country || got.timeZone != want.timeZone || !same(got.noMarketing, want.noMarketing) || !same(got.noOffer, want.noOffer) || !same(got.evidenceNeeded, want.evidenceNeeded) || !sameTier(got.priceTier, want.priceTier) {
				t.Errorf("%s: %s, want %s", label, got, want)
			}
		}
		// what each place's row keeps once replaced; keep is the country a
		// no-marketing row keeps for the release before
		want := func(name string, keep bool) mailOutcomesTestRow {
			switch name {
			case "germany":
				return mailOutcomesTestRow{noMarketing: b(false), noOffer: b(false), evidenceNeeded: b(true), priceTier: tier("DE")}
			case "canada":
				return mailOutcomesTestRow{noMarketing: b(false), noOffer: b(false), evidenceNeeded: b(true), priceTier: tier("CA")}
			case "iran":
				row := mailOutcomesTestRow{noMarketing: b(true), noOffer: b(true), evidenceNeeded: b(false), priceTier: tier("IR")}
				if keep {
					row.country = "IR"
				}
				return row
			case "china":
				row := mailOutcomesTestRow{noMarketing: b(true), noOffer: b(false), evidenceNeeded: b(false), priceTier: tier("CN")}
				if keep {
					row.country = "CN"
				}
				return row
			case "india":
				return mailOutcomesTestRow{noMarketing: b(false), noOffer: b(false), evidenceNeeded: b(false), priceTier: tier("IN")}
			}
			// no country: no outcomes, which every rule reads as its
			// strictest case
			return mailOutcomesTestRow{}
		}
		expectAll := func(stage string, keep bool) {
			t.Helper()
			for name := range places {
				expectRow(stage+": sign-up "+name, readRow("network_onboarding", signups[name]), want(name, keep))
				expectRow(stage+": episode "+name, readRow("network_reengagement", episodes[name]), want(name, keep))
			}
			standard := "standard"
			expectRow(stage+": the current sign-up", readRow("network_onboarding", current), mailOutcomesTestRow{noMarketing: b(false), noOffer: b(false), evidenceNeeded: b(true), priceTier: &standard})
			regional := "regional"
			expectRow(stage+": the reopened episode", readRow("network_reengagement", reopened), mailOutcomesTestRow{noMarketing: b(false), noOffer: b(false), evidenceNeeded: b(false), priceTier: &regional})

			for name, wantConsent := range map[string]struct {
				country     string
				noMarketing bool
			}{
				"iran":    {"", true},
				"germany": {"", false},
				"unknown": {"", false},
				"current": {"", true},
			} {
				if name == "iran" && keep {
					wantConsent.country = "IR"
				}
				if country, noMarketing := readConsent(consents[name]); country != wantConsent.country || noMarketing == nil || *noMarketing != wantConsent.noMarketing {
					t.Errorf("%s: opt-in %s: country %q, no-marketing %v, want %q %t", stage, name, country, noMarketing, wantConsent.country, wantConsent.noMarketing)
				}
			}

			for name, wantProps := range map[string]map[string]any{
				"germany": {"stream": "lapsed", "country_source": "onboarding", "no_marketing": false, "no_offer": false, "evidence_needed": true},
				"canada":  {"stream": "lapsed", "country_source": "stripe", "no_marketing": false, "no_offer": false, "evidence_needed": true},
				"india":   {"stream": "winback", "country_source": "play", "no_marketing": false, "no_offer": false, "evidence_needed": false},
				"blank":   {"stream": "lapsed"},
				"current": {"stream": "lapsed", "no_marketing": false, "no_offer": false, "evidence_needed": true, "country_source": "onboarding"},
				"other":   {"stream": "lapsed", "step": "r1"},
			} {
				if props := readProps(events[name]); !maps.Equal(props, wantProps) {
					t.Errorf("%s: event %s: props %v, want %v", stage, name, props, wantProps)
				}
			}
		}

		// the migration, as the deploy runs it beside the release before
		migration_20261210_MailPolicyOutcomes(ctx)
		expectAll("the migration", true)
		// a second run has nothing left to replace
		if replaced := ReplaceKeptMailCountries(ctx, true); replaced != 0 {
			t.Errorf("a second run replaced %d", replaced)
		}
		expectAll("a second run", true)

		// the nightly run within two days of the migration keeps them for the
		// release before, which may still run
		migratedAt := func(sql string) {
			t.Helper()
			var updated int64
			MaintenanceTx(ctx, func(tx PgTx) {
				tag := RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, MailPolicyOutcomesSchemaVersion()))
				updated = tag.RowsAffected()
			})
			if updated == 0 {
				t.Fatal("the migration has no success row in migration_audit")
			}
		}
		migratedAt(`LOCALTIMESTAMP - interval '47 hours'`)
		if replaced := ReplaceKeptMailCountriesAfterTheMigration(ctx); replaced != 0 {
			t.Errorf("the nightly run within two days of the migration replaced %d", replaced)
		}
		expectAll("the nightly run within two days", true)

		// once the release before is gone: the no-marketing countries go too
		// (two sign-ups, two episodes and an opt-in), by the nightly run two
		// days after the migration, as by the command after the deploy
		migratedAt(`LOCALTIMESTAMP - interval '49 hours'`)
		if replaced := ReplaceKeptMailCountriesAfterTheMigration(ctx); replaced != 5 {
			t.Errorf("the nightly run two days after the migration replaced %d, want 5", replaced)
		}
		expectAll("after the deploy", false)
		if replaced := ReplaceKeptMailCountries(ctx, false); replaced != 0 {
			t.Errorf("a run after the replacement replaced %d", replaced)
		}

		// nothing keeps a country or a zone
		for _, check := range []string{
			`SELECT count(*) FROM network_onboarding WHERE country <> '' OR time_zone <> ''`,
			`SELECT count(*) FROM network_reengagement WHERE country <> '' OR time_zone <> ''`,
			`SELECT count(*) FROM network_product_updates_email WHERE consent_ip_country <> '' OR consent_no_marketing IS NULL`,
			`SELECT count(*) FROM network_onboarding_event WHERE props ? 'country'`,
		} {
			var count int
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, check).Scan(&count))
			})
			if count != 0 {
				t.Errorf("%d rows kept a place: %s", count, check)
			}
		}
	})
}

// Reads the price tiers in the shape of config/all/pro.yml, until the returned
// func restores them: Canada and Germany in the standard tier, and a regional
// catch-all that names no country, so India, Iran and China resolve to it.
// The tests set these instead of reading the environment's pro.yml, which may
// name no tier: the qualification's server fixture writes an inert one
func testingSetMailPriceTiersOfTheConfig() func() {
	return testingSetMailPriceTiers(
		[]mailPriceTier{
			{name: "standard", countries: map[string]bool{"CA": true, "DE": true}},
			{name: "regional", countries: map[string]bool{}},
		},
		nil,
		false,
	)
}

// Reads the price tiers as given, with the soft default of a test binary on
// or off, until the returned func restores them.
func testingSetMailPriceTiers(tiers []mailPriceTier, err error, soft bool) func() {
	previous, previousSoft := mailPriceTiers, mailPriceTiersSoft
	mailPriceTiers = func() ([]mailPriceTier, error) {
		return tiers, err
	}
	mailPriceTiersSoft = soft
	return func() {
		mailPriceTiers, mailPriceTiersSoft = previous, previousSoft
	}
}

// When pro.yml cannot be read the replacement fails, having changed nothing,
// instead of keeping every country's tier as the standard tier, so the
// migration or the run can be run again with the config (owner decision 27,
// 2026-12-11). With pro.yml read again it goes on; a pro.yml that names no
// tier is read as the one standard tier.
func TestReplaceKeptMailCountriesFailsWhenProYmlCannotBeRead(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		defer testingSetMailPriceTiersOfTheConfig()()
		ctx := context.Background()
		networkId := NewId()
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_onboarding (network_id, created_at, email, country, time_zone) VALUES ($1, $2, true, 'IN', 'Asia/Kolkata')`,
				networkId,
				NowUtc(),
			))
		})
		read := func() (row mailOutcomesTestRow) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(
					ctx,
					`SELECT COALESCE(country, ''), COALESCE(time_zone, ''), no_marketing, no_offer, evidence_needed, price_tier FROM network_onboarding WHERE network_id = $1`,
					networkId,
				).Scan(&row.country, &row.timeZone, &row.noMarketing, &row.noOffer, &row.evidenceNeeded, &row.priceTier))
			})
			return
		}

		restore := testingSetMailPriceTiers(nil, fmt.Errorf("pro.yml is not in this environment"), false)
		func() {
			defer restore()
			defer func() {
				if recover() == nil {
					t.Fatal("the replacement went on without pro.yml")
				}
			}()
			ReplaceKeptMailCountries(ctx, false)
		}()
		if row := read(); row.country != "IN" || row.timeZone != "Asia/Kolkata" || row.noMarketing != nil || row.priceTier != nil {
			t.Fatalf("without pro.yml the row became %s", row)
		}

		// a pro.yml that names no tier: the one standard tier
		func() {
			defer testingSetMailPriceTiers([]mailPriceTier{}, nil, false)()
			if tier := mailCountryPriceTier("IN"); tier != "standard" {
				t.Fatalf("with no tiers India's tier is %q", tier)
			}
		}()

		// pro.yml read again: India's tier
		if replaced := ReplaceKeptMailCountries(ctx, false); replaced != 1 {
			t.Fatalf("with pro.yml the replacement changed %d rows, want 1", replaced)
		}
		if row := read(); row.country != "" || row.timeZone != "" || row.priceTier == nil || *row.priceTier != "regional" {
			t.Fatalf("with pro.yml the row became %s", row)
		}
	})
}

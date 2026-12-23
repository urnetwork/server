package controller

// What the mail programs keep of a reader's place, read through the tables and
// the tooling's status (owner, 2026-12-10: "Rule outcomes only"): a sign-up
// and a product-updates opt-in keep no country and no zone of the request's
// address; a zone or a country the release before kept places no mail and is
// shown nowhere, and a reader whose devices reported no zone is mailed at the
// sign-up hour; a Canadian reader needs consent evidence. Written against the
// tables, the entry points and the status only, with no type or name the
// change added, so the file runs on the release before too, where each test
// fails. 81.2.69.142 is in the United Kingdom in the test GeoLite2 database.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Places the tests' address in the United Kingdom, whatever GeoLite2 database
// the config home has, or if it has none.
func useMailPlaceTestCityDb(t testing.TB) {
	t.Helper()
	useLagTestCityDb(t, map[string]lagTestCityBlock{
		"81.2.69.0/24": {
			countryCode: "gb", country: "United Kingdom", countryGeonameId: 2635167,
			region: "England", regionGeonameId: 6269131,
			city: "London", cityGeonameId: 2643743,
			latitude: 51.5142, longitude: -0.0931,
		},
	})
}

// An email sign-up from an address in the United Kingdom: the campaign row
// keeps no country and no zone.
func TestOnboardingEnrollmentKeepsNoPlaceOfTheAddress(t *testing.T) {
	useMailPlaceTestCityDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId, userId := server.NewId(), server.NewId()
		name := "synthetic-place-" + networkId.String()
		model.Testing_CreateNetwork(ctx, networkId, name, userId)
		clientSession := session.NewLocalClientSession(ctx, "81.2.69.142:4000", &session.ByJwt{NetworkId: networkId, UserId: userId})
		defer clientSession.Cancel()
		EnrollNetworkOnboarding(clientSession, networkId, name+"@example.com", false)

		var country, timeZone string
		found := false
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT country, time_zone FROM network_onboarding WHERE network_id = $1`, networkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					server.Raise(result.Scan(&country, &timeZone))
					found = true
				}
			})
		})
		if !found {
			tb.Fatal("the sign-up did not enter the campaign")
		}
		if country != "" || timeZone != "" {
			tb.Errorf("the sign-up row kept the address's place: country %q, time zone %q", country, timeZone)
		}
	})
}

// A product-updates opt-in from an address in the United Kingdom keeps no
// country of the address.
func TestProductUpdatesOptInKeepsNoCountryOfTheAddress(t *testing.T) {
	useMailPlaceTestCityDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId, clientSession := testingOpenNetworkWithoutEmailLogin(tb, ctx, "synthetic-place-opt-in")
		clientSession.ClientAddress = "81.2.69.142:4000"
		address := "place-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"
		result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession)
		if err != nil || result.Error != nil {
			tb.Fatalf("the opt-in: %+v %v", result, err)
		}
		var country string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT consent_ip_country FROM network_product_updates_email WHERE network_id = $1 AND end_time IS NULL`, networkId).Scan(&country))
		})
		if country != "" {
			tb.Errorf("the opt-in kept the address's country %q", country)
		}
	})
}

// The context a re-engagement scan would open an episode in names no country
// and no zone it did not get from the reader's own device: a sign-up row of
// the release before, which kept Japan and Tokyo's zone, places no mail, and
// the sends go at the sign-up hour; so do those of a network with nothing on
// record.
func TestReengagementContextKeepsNoPlace(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		now := server.NowUtc()
		contextJson := func(networkId server.Id) map[string]any {
			status := ReengagementNetworkStatus(ctx, networkId)
			value, err := json.Marshal(status.Context)
			server.Raise(err)
			fields := map[string]any{}
			server.Raise(json.Unmarshal(value, &fields))
			return fields
		}

		legacyId, legacyUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, legacyId, "synthetic-place-legacy-"+legacyId.String(), legacyUserId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_onboarding (network_id, created_at, email, platform, country, time_zone) VALUES ($1, $2, true, 'android', 'JP', 'Asia/Tokyo')`,
				legacyId,
				now,
			))
		})
		legacy := contextJson(legacyId)
		if _, ok := legacy["country"]; ok {
			tb.Errorf("the context names a country: %v", legacy)
		}
		if legacy["time_zone"] != "" || legacy["time_zone_source"] != "signup" {
			tb.Errorf("a stored zone placed the mail: %v", legacy)
		}

		unknownId, unknownUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, unknownId, "synthetic-place-unknown-"+unknownId.String(), unknownUserId)
		if unknown := contextJson(unknownId); unknown["time_zone"] != "" || unknown["time_zone_source"] != "signup" {
			tb.Errorf("a network with nothing on record is not mailed at the sign-up hour: %v", unknown)
		}
	})
}

// A Canadian reader without consent evidence gets no re-engagement mail
// (owner, 2026-12-10: Canada joins the consent-evidence group), though the
// network signed up within Canada's former six-month inquiry window: an
// episode the release before opened with Canada's country exits for consent
// evidence.
func TestReengagementCanadaNeedsConsentEvidence(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		now := server.NowUtc()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-place-canada-"+networkId.String(), userId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_reengagement (network_id, stream, started_at, country, next_step, next_send_at) VALUES ($1, 'lapsed', $2, 'CA', 'r1', $2)`,
				networkId,
				now,
			))
		})
		status := ReengagementNetworkStatus(ctx, networkId)
		if status.Facts == nil || status.Facts.PolicyExit != "consent_evidence" {
			tb.Fatalf("a Canadian episode without consent evidence: %+v", status.Facts)
		}
	})
}

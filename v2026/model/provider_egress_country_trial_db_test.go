package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// One stored general outcome of clientId with a country check beside it.
func countryTrialDbTestStore(t testing.TB, clientId server.Id, at time.Time, cycle time.Time, ok bool, check string, checkOk bool, countryCode string) ProviderEgressHealthStored {
	document := func(name string, ok bool) *egresshealth.UrlProbeEvidence {
		evidence := fp2TestUrlProbeEvidence(at, ok)
		evidence.Destination = egresshealth.Destination{Name: name, Class: egresshealth.ClassSite, Url: "https://" + name + ".example/"}
		evidence.Security = []egresshealth.UrlProbeSecurityEvent{{Destination: evidence.Destination, MeasuredAt: at, TlsAuthenticated: true}}
		return evidence
	}
	count := map[bool]int{true: 1}
	evidence := document("general-site", ok)
	if check != "" {
		evidence.CountryCheck = &egresshealth.UrlProbeCountryCheckEvidence{OkCount: count[checkOk], TotalCount: 1, Evidence: document(check, checkOk)}
	}
	return StoreProviderEgressHealth(t.Context(), &ProviderEgressHealth{
		RunId: server.NewId(), ClientId: clientId, MeasuredAt: at, CycleStartedAt: cycle, Total: 1, OKCount: count[ok],
		ClassResults:     map[string]ProviderEgressHealthClassResult{"site": {OK: count[ok], Total: 1}},
		UrlProbeEvidence: evidence, UrlSource: ProviderEgressUrlSourceGeneral, CountryCheckCountryCode: countryCode,
	})
}

// A country check costs its provider nothing: a provider with one beside every
// load has the counts, the history rows and the failures of one without, however
// the checks went. Each check is paired with its own turn's general load, not
// with a share of eight hours that holds the repeats after failures too.
func TestCountryCheckIsPairedWithItsTurnAndCountsNowhere(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		networkId := server.NewId()
		with, without := server.NewId(), server.NewId()
		for _, clientId := range []server.Id{with, without} {
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
		}
		at := now.Add(-time.Hour)
		// the general loads pass, fail, pass, pass; the checks fail, fail, pass, pass
		general, checks := []bool{true, false, true, true}, []bool{false, false, true, true}
		for i := range general {
			at = at.Add(time.Minute)
			if stored := countryTrialDbTestStore(t, with, at, time.Time{}, general[i], "de-site", checks[i], "de"); !stored.Stored || stored.Probation {
				t.Fatalf("a general outcome with a check stored %+v, want scored", stored)
			}
			countryTrialDbTestStore(t, without, at, time.Time{}, general[i], "", false, "")
		}
		counts := GetAllProviderEgressHealthCounts(ctx)
		if counts[with].Total != 4 || counts[with].OKCount != 3 || counts[with].Total != counts[without].Total || counts[with].OKCount != counts[without].OKCount {
			t.Fatalf("counted %+v with checks and %+v without", counts[with], counts[without])
		}
		rows := func(sql string, args ...any) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
			})
			return
		}
		for _, clientId := range []server.Id{with, without} {
			if count := rows(`SELECT count(*) FROM provider_egress_health_history WHERE client_id = $1`, clientId); count != 4 {
				t.Fatalf("%d history rows, want one a turn", count)
			}
		}
		if count := rows(`SELECT count(*) FROM provider_egress_country_site_tally`); count != 0 {
			t.Fatalf("%d rows of the drawn sites' tally, want none", count)
		}
		// a stored document keeps its check, for the reads of single sites
		if count := rows(`SELECT count(*) FROM provider_egress_health_history WHERE client_id = $1 AND url_probe_evidence->'country_check'->'evidence'->'destination'->>'name' = 'de-site'`, with); count != 4 {
			t.Fatalf("%d stored checks, want 4", count)
		}

		key := ProviderEgressCountrySiteKey{Name: "de-site", CountryCode: "de"}
		starts := map[ProviderEgressCountrySiteKey]time.Time{key: now.Add(-24 * time.Hour)}
		establishedBy := now.Add(-ProviderEgressCountrySiteMinNetworkAge)
		testingTlsEstablishNetworks(ctx, with, without)
		evidence := GetProviderEgressCountrySiteEvidence(ctx, starts, nil, ProviderEgressCountrySiteRecentStart(now), establishedBy, nil)[key]
		if len(evidence) != 1 || evidence[0].PairedLoads != 4 || evidence[0].PairedOk != 2 || evidence[0].ExpectedOk != 3 || evidence[0].Providers != 1 {
			t.Fatalf("trial evidence %+v, want 2 of 4 against the turns' own 3", evidence)
		}
		// a scored site is judged on its draws, of which there are none
		if evidence := GetProviderEgressCountrySiteEvidence(ctx, starts, map[ProviderEgressCountrySiteKey]bool{key: true}, ProviderEgressCountrySiteRecentStart(now), establishedBy, nil)[key]; len(evidence) != 0 {
			t.Fatalf("a scored site took the trial's evidence: %+v", evidence)
		}
		// a site the catalog lists for no country is tallied for none
		countryTrialDbTestStore(t, with, now.Add(-time.Minute), time.Time{}, true, "unlisted-site", true, "")
		if count := rows(`SELECT count(*) FROM provider_egress_country_trial_tally WHERE name = 'unlisted-site'`); count != 0 {
			t.Fatalf("an unlisted site was tallied %d times", count)
		}
	})
}

// A certificate failure of the site on probation is recorded as the site's, and
// leaves the turn's own outcome clean.
func TestCountryCheckKeepsItsCertificateFailure(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		at := server.NowUtc().Truncate(time.Microsecond).Add(-time.Minute)
		clientId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
		evidence := fp2TestUrlProbeEvidence(at, true)
		evidence.CountryCheck = &egresshealth.UrlProbeCountryCheckEvidence{TotalCount: 1, TlsFailure: true, Evidence: fp2TestUrlEvidence(at, "https://de-site.example/", true)}
		evidence.CountryCheck.Evidence.Destination.Name = "de-site"
		stored := StoreProviderEgressHealth(ctx, &ProviderEgressHealth{
			RunId: server.NewId(), ClientId: clientId, MeasuredAt: at, Total: 1, OKCount: 1,
			ClassResults:     map[string]ProviderEgressHealthClassResult{"site": {OK: 1, Total: 1}},
			UrlProbeEvidence: evidence, UrlSource: ProviderEgressUrlSourceGeneral, CountryCheckCountryCode: "de",
		})
		if !stored.Stored {
			t.Fatal("the turn was not stored")
		}
		var findings, tlsFailures int
		var turnFailed bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM provider_egress_url_security WHERE client_id = $1 AND tls_failure`, clientId).Scan(&findings))
			server.Raise(conn.QueryRow(ctx, `SELECT tls_authentication_failure FROM provider_egress_health_history WHERE client_id = $1`, clientId).Scan(&turnFailed))
			server.Raise(conn.QueryRow(ctx, `SELECT tls_failure_count FROM provider_egress_country_trial_tally WHERE client_id = $1`, clientId).Scan(&tlsFailures))
		})
		if findings != 1 || turnFailed || tlsFailures != 1 {
			t.Fatalf("%d findings, turn failed %t, %d in the tally; want the site's failure alone", findings, turnFailed, tlsFailures)
		}
	})
}

// Only a turn of the ordinary schedule may make a check: not a repeat soon after
// a failure, not a post-quantum turn and not a full test. Nor may one of a country
// without a site on trial.
func TestProviderUrlProbeCountryCheckTurns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultProviderEgressCountryCheckSettings()
		now := server.NowUtc().Truncate(time.Microsecond)
		never, passed, repeat, later, postQuantum, fullTest := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
		countryTrialDbTestStore(t, passed, now.Add(-time.Minute), time.Time{}, true, "", false, "")
		countryTrialDbTestStore(t, repeat, now.Add(-5*time.Minute), time.Time{}, false, "", false, "")
		countryTrialDbTestStore(t, later, now.Add(-settings.RepeatAge-time.Minute), time.Time{}, false, "", false, "")
		providers := []ProviderUrlProbeDue{{ClientId: never}, {ClientId: passed}, {ClientId: repeat}, {ClientId: later}, {ClientId: postQuantum, PostQuantum: true}, {ClientId: fullTest, FullTest: true}, {ClientId: server.NewId()}, {ClientId: server.NewId()}}
		for i := range providers {
			providers[i].CountryCode = "de"
		}
		// a country without a site on trial, and a provider without a country
		providers[6].CountryCode, providers[7].CountryCode = "fr", ""
		MarkProviderUrlProbeCountryCheckTurns(ctx, now, providers, map[string]bool{"de": true, "at": true}, settings)
		for i, want := range []bool{true, true, false, true, false, false, false, false} {
			if providers[i].CountryCheck != want {
				t.Errorf("turn %d marked %t, want %t", i, providers[i].CountryCheck, want)
			}
		}
	})
}

// A country check's later legs are judged by place as a drawn load's are, and are
// the place evidence of its site: three networks whose checks reached the site
// over QUIC confirm it there, so a fourth's silent leg is that provider's. The
// comparison counts the HTTPS leg alone, and the turn's own outcome is untouched.
func TestCountryCheckLegsAreJudgedByPlaceAndMakeIt(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		at := server.NowUtc().Truncate(time.Microsecond)
		if _, err := providerEgressCountryTrialPartitionFamily.EnsureRangeFor(ctx, at); err != nil {
			t.Fatal(err)
		}
		city := egressTestCity(ctx, "Check City", "Check Region", "Check Country", "zx")
		providers := testingH3Providers(t, city, 4)
		testingTlsEstablishNetworks(ctx, providers...)
		testingH3Locate(t)
		site := testingTlsSite("zx-site", "https://zx-site.example/")
		submit := func(clientId server.Id, at time.Time, udp string) *ProviderEgressHealth {
			check := testingH3UrlResult(clientId, site, at, udp)
			turn := testingH3UrlResult(clientId, testingTlsSite("general-site", "https://general-site.example/"), at, egresshealth.UrlProbeH3UdpAnswered)
			turn.UrlSource, turn.CountryCheckCountryCode = ProviderEgressUrlSourceGeneral, "zx"
			turn.UrlProbeEvidence.CountryCheck = &egresshealth.UrlProbeCountryCheckEvidence{OkCount: check.OKCount, TotalCount: 1, Evidence: check.UrlProbeEvidence}
			judged := JudgeProviderEgressCountryCheckLegs(ctx, JudgeProviderEgressLegs(ctx, turn))
			if judged.OKCount != 1 || judged.Total != 1 || judged.FailedNames != "" {
				t.Fatalf("a country check changed its turn's outcome: %+v", judged)
			}
			if turn.UrlProbeEvidence.CountryCheck.Evidence.HasLegVerdict() {
				t.Fatal("the caller's record was modified")
			}
			if !StoreProviderEgressHealth(ctx, judged).Stored {
				t.Fatal("the judged turn was not stored")
			}
			return judged
		}
		// before the place is made a silent leg is the place's, and the check
		// counts as its HTTPS leg
		early := submit(providers[3], at.Add(-time.Minute), egresshealth.UrlProbeH3UdpSilent).UrlProbeEvidence.CountryCheck
		if early.OkCount != 1 || early.Evidence.H3.Verdict != egresshealth.UrlProbeH3VerdictPlace {
			t.Fatalf("a silent leg before the place is made: ok %d, verdict %q", early.OkCount, early.Evidence.H3.Verdict)
		}
		for i, clientId := range providers[:3] {
			submit(clientId, at.Add(time.Duration(i)*time.Second), egresshealth.UrlProbeH3UdpPassed)
		}
		late := submit(providers[3], at.Add(time.Minute), egresshealth.UrlProbeH3UdpSilent).UrlProbeEvidence.CountryCheck
		if late.OkCount != 0 || late.Evidence.H3.Verdict != egresshealth.UrlProbeH3VerdictProvider || !late.HttpsOk() {
			t.Fatalf("a silent leg where three networks reach the site: ok %d, verdict %q", late.OkCount, late.Evidence.H3.Verdict)
		}
		var loads, ok int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT load_count, ok_count FROM provider_egress_country_trial_tally WHERE client_id = $1 AND name = 'zx-site'`, providers[3]).Scan(&loads, &ok))
		})
		if loads != 2 || ok != 2 {
			t.Fatalf("%d of %d in the comparison, want both HTTPS legs", ok, loads)
		}
	})
}

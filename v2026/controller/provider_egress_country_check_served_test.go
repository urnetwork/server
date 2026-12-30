package controller

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// Marks every listed country site as graduated, for a test of lists that are drawn.
func testScoreCountrySites(sites *ProviderEgressSites) {
	sites.scoredCountrySites = map[model.ProviderEgressCountrySiteKey]bool{}
	for country, destinations := range sites.Countries {
		for _, destination := range destinations {
			sites.scoredCountrySites[model.ProviderEgressCountrySiteKey{Name: destination.Name, CountryCode: country}] = true
		}
	}
}

// A country site on probation is never served where a prober draws it in place of
// a general destination: a provider would lose a scored check to every such draw,
// and be judged by fewer of them than a provider in a country without a list.
// A site the refresh graduated is drawn, and each part keeps the list's share in
// proportion to its sites.
func TestServedCountryListsAreDrawnOnlyOnceScored(t *testing.T) {
	const catalog = testDisjointGeneral + "settings:\n  country_checks: true\ncountries:\n  de:" + testDisjointCleanDe + testDisjointCleanFr
	de := func(name string) model.ProviderEgressCountrySiteKey {
		return model.ProviderEgressCountrySiteKey{Name: name, CountryCode: "de"}
	}
	served := func(shares map[string]float64, scored ...model.ProviderEgressCountrySiteKey) *egresshealth.Pool {
		sites := testParseDisjointCatalog(t, catalog)
		sites.CountryTurnShares = shares
		sites.scoredCountrySites = map[model.ProviderEgressCountrySiteKey]bool{}
		for _, key := range scored {
			sites.scoredCountrySites[key] = true
		}
		// a fixed seed, so a run replays
		pool, err := sites.servePool(nil, time.Date(2026, time.December, 27, 9, 0, 0, 0, time.UTC), rand.New(rand.NewPCG(1, 0)))
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	for _, c := range []struct {
		name                  string
		pool                  *egresshealth.Pool
		drawn, checked        int
		drawShare, checkShare float64
	}{
		{name: "none scored", pool: served(nil), checked: 2, checkShare: 0.5},
		{name: "none scored, a share of its own", pool: served(map[string]float64{"de": 0.2}), checked: 2, checkShare: 0.2},
		{name: "one scored", pool: served(nil, de("de-one")), drawn: 1, drawShare: 0.25, checked: 1, checkShare: 0.25},
		{name: "another country's site of that name", pool: served(nil, model.ProviderEgressCountrySiteKey{Name: "de-one", CountryCode: "at"}), checked: 2, checkShare: 0.5},
		{name: "all scored", pool: served(nil, de("de-one"), de("de-two")), drawn: 2, drawShare: 0.5},
		{name: "all scored, a share of its own", pool: served(map[string]float64{"de": 0.2}, de("de-one"), de("de-two")), drawn: 2, drawShare: 0.2},
	} {
		drawn, drawShare := c.pool.CountryList("de")
		checked, checkShare := c.pool.CountryCheckList("de")
		if len(drawn) != c.drawn || len(checked) != c.checked || (0 < c.drawn && drawShare != c.drawShare) || checkShare != c.checkShare {
			t.Errorf("%s: %d drawn at %v and %d checked at %v, want %d at %v and %d at %v",
				c.name, len(drawn), drawShare, len(checked), checkShare, c.drawn, c.drawShare, c.checked, c.checkShare)
		}
		if sites := c.pool.CountrySites()["de"]; len(sites) != 2 {
			t.Errorf("%s: the pool names %d of its sites, want both", c.name, len(sites))
		}
	}
	// the version says which pool a pass ran, so a graduation changes it
	if served(nil).Version == served(nil, de("de-one")).Version {
		t.Error("a pool that draws a site has the version of one that does not")
	}
}

// With country checks off, or not named, a country's sites on trial are nowhere in
// the served pool: it is byte for byte the pool of the catalog without the lists,
// its version included. The sites already scored are served as with the switch on.
func TestServedPoolWithCountryChecksOffHasNoSiteOnTrial(t *testing.T) {
	lists := "countries:\n  de:" + testDisjointCleanDe + testDisjointCleanFr
	serve := func(text string, scored ...string) (*egresshealth.Pool, string) {
		sites := testParseDisjointCatalog(t, text)
		sites.scoredCountrySites = map[model.ProviderEgressCountrySiteKey]bool{}
		for _, name := range scored {
			sites.scoredCountrySites[model.ProviderEgressCountrySiteKey{Name: name, CountryCode: "de"}] = true
		}
		pool, err := sites.servePool(nil, time.Date(2026, time.December, 27, 9, 0, 0, 0, time.UTC), rand.New(rand.NewPCG(1, 0)))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(pool)
		if err != nil {
			t.Fatal(err)
		}
		return pool, string(raw)
	}
	_, without := serve(testDisjointGeneral)
	for _, setting := range []string{"", "settings:\n  country_checks: false\n"} {
		if _, off := serve(testDisjointGeneral + setting + lists); off != without {
			t.Errorf("%q: the pool is %s, want %s", setting, off, without)
		}
	}
	on, raw := serve(testDisjointGeneral + "settings:\n  country_checks: true\n" + lists)
	if checked, _ := on.CountryCheckList("de"); len(checked) != 2 || raw == without {
		t.Fatalf("with the switch on %d sites are checked", len(checked))
	}
	// a prober that predates the checks reads the pool's other fields, where a
	// site on trial is not, so it draws general destinations alone
	wire := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatal(err)
	}
	delete(wire, "country_checks")
	older, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(older), "de-one") || strings.Contains(string(older), "fr-one") || !strings.Contains(string(older), "general-news") {
		t.Errorf("an older prober reads %s", older)
	}
	for _, setting := range []string{"", "settings:\n  country_checks: true\n"} {
		pool, _ := serve(testDisjointGeneral+setting+lists, "de-one", "de-two")
		if drawn, share := pool.CountryList("de"); len(drawn) != 2 || share != egresshealth.DefaultCountryTurnShare {
			t.Errorf("%q: %d scored sites drawn at %v", setting, len(drawn), share)
		}
	}
}

// A check a prober sends that is not valid, or that this server does not want,
// leaves the submission, and the turn stays as it was: refused with the run, it
// would cost the provider its counted check.
func TestSubmittedCountryCheckIsTakenOutOfAnIntactTurn(t *testing.T) {
	on := &providerEgressUrlSources{countryChecks: true}
	args := func(change func(check *egresshealth.UrlProbeCountryCheckEvidence)) *SubmitProviderEgressHealthArgs {
		at := server.NowUtc().Truncate(time.Microsecond)
		document := func(name string) *egresshealth.UrlProbeEvidence {
			evidence := statsEgressTestUrlEvidence(at, true)
			evidence.Destination.Name, evidence.Destination.Url = name, "https://"+name+".example/"
			evidence.Security = []egresshealth.UrlProbeSecurityEvent{{Destination: evidence.Destination, MeasuredAt: at, TlsAuthenticated: true}}
			if err := evidence.ValidateOutcome(1, 1, false); err != nil {
				t.Fatalf("the test's evidence is not valid: %v", err)
			}
			return evidence
		}
		evidence := document("turn-site")
		evidence.CountryCheck = &egresshealth.UrlProbeCountryCheckEvidence{OkCount: 1, TotalCount: 1, Evidence: document("check-site")}
		if change != nil {
			change(evidence.CountryCheck)
		}
		return &SubmitProviderEgressHealthArgs{ClientId: server.NewId(), RunId: server.NewId(), OKCount: 1, TotalCount: 1, UrlProbeEvidence: evidence}
	}
	counter := func() float64 {
		return testutil.ToFloat64(model.Testing_ProviderEgressCountryCheckStepFailures(model.ProviderEgressCountryCheckStepSubmitted))
	}
	valid := args(nil)
	if got := valid.withValidCountryCheck(on); got != valid {
		t.Fatal("a valid check was taken out")
	}
	for _, c := range []struct {
		name     string
		args     *SubmitProviderEgressHealthArgs
		sources  *providerEgressUrlSources
		failures float64
	}{
		{name: "the switch is off", args: args(nil), sources: &providerEgressUrlSources{}},
		{name: "the catalog cannot be read", args: args(nil)},
		{name: "no load", args: args(func(check *egresshealth.UrlProbeCountryCheckEvidence) { check.TotalCount = 0 }), sources: on, failures: 1},
		{name: "no document", args: args(func(check *egresshealth.UrlProbeCountryCheckEvidence) { check.Evidence = nil }), sources: on, failures: 1},
		{name: "a pass its document does not bear out", args: args(func(check *egresshealth.UrlProbeCountryCheckEvidence) { check.Evidence.StatusCode = 0 }), sources: on, failures: 1},
		{name: "a prober's verdict", args: args(func(check *egresshealth.UrlProbeCountryCheckEvidence) {
			check.Evidence.Destination.H3 = true
			check.Evidence.Security[0].Destination = check.Evidence.Destination
			check.Evidence.FailureStage = egresshealth.FailureStageH3
			check.Evidence.H3 = &egresshealth.UrlProbeH3Evidence{Udp: egresshealth.UrlProbeH3UdpSilent, FailureStage: egresshealth.FailureStageDialQuic}
			check.OkCount = 0
			if err := check.Evidence.ValidateOutcome(0, 1, false); err != nil {
				t.Fatalf("the silent leg is not valid without a verdict: %v", err)
			}
			check.Evidence.H3.Verdict = egresshealth.UrlProbeH3VerdictPlace
		}), sources: on, failures: 1},
	} {
		failures := counter()
		got := c.args.withValidCountryCheck(c.sources)
		if got.UrlProbeEvidence.CountryCheck != nil {
			t.Errorf("%s: the check stayed", c.name)
			continue
		}
		if c.args.UrlProbeEvidence.CountryCheck == nil {
			t.Errorf("%s: the caller's submission changed", c.name)
		}
		if err := got.UrlProbeEvidence.ValidateOutcome(got.OKCount, got.TotalCount, got.TLSAuthenticationFailure); err != nil || got.RunId != c.args.RunId || got.ClientId != c.args.ClientId {
			t.Errorf("%s: the turn is not what it was: %v", c.name, err)
		}
		if counted := counter() - failures; counted != c.failures {
			t.Errorf("%s: %v failures counted, want %v", c.name, counted, c.failures)
		}
	}
}

// A claim answered with the switch off is the model's own, and asks the database
// nothing: this test has none.
func TestClaimWithCountryChecksOffMarksNoTurn(t *testing.T) {
	lists := "countries:\n  de:" + testDisjointCleanDe
	for _, text := range []string{testDisjointGeneral + lists, testDisjointGeneral + "settings:\n  country_checks: false\n" + lists, testDisjointGeneral + "settings:\n  country_checks: true\n"} {
		func() {
			defer server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(text))()
			due := model.ProviderUrlProbeDue{ClientId: server.NewId(), CountryCode: "de"}
			claim := func(context.Context, time.Time, int, int, int, *model.ProviderUrlProbeDueObservation) model.ProviderUrlProbeDueResult {
				return model.ProviderUrlProbeDueResult{Providers: []model.ProviderUrlProbeDue{due}}
			}
			failures := testutil.ToFloat64(model.Testing_ProviderEgressCountryCheckStepFailures(model.ProviderEgressCountryCheckStepStates))
			result := ClaimProviderUrlProbeDueObserved(t.Context(), 1, 0, 1, claim, NewProviderUrlProbeDueTiming(prometheus.NewRegistry()))
			if len(result.Providers) != 1 || result.Providers[0].CountryCheck || result.Providers[0].ClientId != due.ClientId {
				t.Errorf("%q: the claim is %+v", text, result.Providers)
			}
			if counted := testutil.ToFloat64(model.Testing_ProviderEgressCountryCheckStepFailures(model.ProviderEgressCountryCheckStepStates)) - failures; counted != 0 {
				t.Errorf("%q: the claim asked for the sites' states", text)
			}
		}()
	}
}

// States that cannot be read, or not in time, leave the general pool as it is and
// its country sites out: the pool is the one of a catalog without lists. The
// claims mark no turn, and both work again once the states are back.
func TestPoolAndClaimsSurviveUnreadableCountrySites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		general := testDisjointGeneral + "settings:\n  country_checks: true\n"
		defer server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(general))()
		without, err := GetProviderEgressDestinationPool(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(general+"countries:\n  de:"+testDisjointCleanDe))()
		claimed := func(now time.Time) bool {
			providers := []model.ProviderUrlProbeDue{{ClientId: server.NewId(), CountryCode: "de"}}
			providerEgressTrialCountries.readTime = time.Time{}
			markProviderUrlProbeCountryCheckTurns(ctx, now, providers)
			return providers[0].CountryCheck
		}
		exec := func(sql string) {
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, sql)) })
		}
		listed := func() {
			pool, err := GetProviderEgressDestinationPool(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if checked, _ := pool.CountryCheckList("de"); len(checked) != 2 || !claimed(server.NowUtc()) {
				t.Fatalf("with the states readable %d sites are checked, or a turn is not marked", len(checked))
			}
		}
		listed()
		for _, c := range []struct {
			name          string
			fault, repair func()
		}{
			{
				name:   "the table is missing",
				fault:  func() { exec(`ALTER TABLE provider_egress_country_site RENAME TO country_check_test_gone`) },
				repair: func() { exec(`ALTER TABLE country_check_test_gone RENAME TO provider_egress_country_site`) },
			},
			func() (c struct {
				name          string
				fault, repair func()
			}) {
				release, done := make(chan struct{}), make(chan struct{})
				c.name = "the table is locked"
				c.fault = func() {
					held := make(chan struct{})
					go func() {
						defer close(done)
						server.HandleError(func() {
							server.MaintenanceTx(ctx, func(tx server.PgTx) {
								server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE provider_egress_country_site IN ACCESS EXCLUSIVE MODE`))
								close(held)
								<-release
							}, server.OptNoRetry())
						})
					}()
					select {
					case <-held:
					case <-done:
						t.Fatal("the lock was not taken")
					}
				}
				c.repair = func() {
					close(release)
					<-done
				}
				return
			}(),
		} {
			c.fault()
			failures := testutil.ToFloat64(model.Testing_ProviderEgressCountryCheckStepFailures(model.ProviderEgressCountryCheckStepStates))
			startTime := time.Now()
			pool, err := GetProviderEgressDestinationPool(ctx)
			marked := claimed(server.NowUtc())
			elapsed := time.Since(startTime)
			c.repair()
			if err != nil {
				t.Fatalf("%s: no pool: %v", c.name, err)
			}
			if pool.Version != without.Version || len(pool.Destinations) != len(without.Destinations) || len(pool.CountrySites()) != 0 {
				t.Errorf("%s: served version %d with %d general and %v country sites, want version %d", c.name, pool.Version, len(pool.Destinations), pool.CountrySites(), without.Version)
			}
			if marked {
				t.Errorf("%s: a turn was marked", c.name)
			}
			if counted := testutil.ToFloat64(model.Testing_ProviderEgressCountryCheckStepFailures(model.ProviderEgressCountryCheckStepStates)) - failures; counted != 2 {
				t.Errorf("%s: %v failures counted, want the pool's and the claim's", c.name, counted)
			}
			if bound := 2*model.DefaultProviderEgressCountryCheckSettings().StepTimeout + 3*time.Second; bound < elapsed {
				t.Errorf("%s: the pool and the claim took %s", c.name, elapsed)
			}
			listed()
		}
	})
}

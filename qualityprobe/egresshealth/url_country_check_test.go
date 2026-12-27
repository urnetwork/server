package egresshealth

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A valid document of one load of destination, passed or failed.
func countryCheckTestEvidence(name string, ok bool) *UrlProbeEvidence {
	at := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)
	destination := Destination{Name: name, Class: ClassSite, Url: "https://" + name + ".example/"}
	evidence := &UrlProbeEvidence{
		PolicyVersion: UrlProbePolicyVersion, Policy: DefaultUrlProbePolicy(),
		Destination: destination, MeasuredAt: at, ContentMatcherVersion: 1,
		Security:   []UrlProbeSecurityEvent{{Destination: destination, MeasuredAt: at, TlsAuthenticated: true}},
		StatusCode: http.StatusOK, ByteCount: 32, WireByteCount: 32, WireSampleByteCount: 31, BodyComplete: true,
		RequestWritten: true, FirstByteReceived: true, TtfbMillis: 10, BodyMillis: 1, BodyBitsPerSecond: 248000,
		ContentClassification: "content", PerformanceClassification: "insufficient_sample",
	}
	if !ok {
		evidence.ContentClassification, evidence.PerformanceClassification, evidence.FailureStage = "captcha", "", "response_content"
	}
	return evidence
}

// A turn's country check is held to every rule of a turn's own load, and says
// nothing about the turn: the turn's outcome validates the same with a check
// that passed, one that failed and none.
func TestUrlProbeCountryCheckEvidence(t *testing.T) {
	for _, turnOk := range []bool{true, false} {
		for _, checkOk := range []bool{true, false} {
			evidence := countryCheckTestEvidence("general", turnOk)
			count := map[bool]int{true: 1}
			evidence.CountryCheck = &UrlProbeCountryCheckEvidence{OkCount: count[checkOk], TotalCount: 1, Evidence: countryCheckTestEvidence("de-site", checkOk)}
			if err := evidence.ValidateOutcome(count[turnOk], 1, false); err != nil {
				t.Fatalf("turn passed %t, check passed %t: %v", turnOk, checkOk, err)
			}
			if evidence.CountryCheck.HttpsOk() != checkOk || evidence.HttpsOk(count[turnOk]) != turnOk {
				t.Fatalf("turn passed %t, check passed %t: one took the other's outcome", turnOk, checkOk)
			}
			encoded, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			decoded := &UrlProbeEvidence{}
			if err := json.Unmarshal(encoded, decoded); err != nil || !decoded.HasCountryCheck() || decoded.CountryCheck.Evidence.Destination.Name != "de-site" {
				t.Fatalf("the stored document lost its check: %v %s", err, encoded)
			}
		}
	}
	check := func() *UrlProbeCountryCheckEvidence {
		return &UrlProbeCountryCheckEvidence{OkCount: 1, TotalCount: 1, Evidence: countryCheckTestEvidence("de-site", true)}
	}
	for _, c := range []struct {
		name   string
		change func(turn *UrlProbeEvidence)
		total  int
		want   string
	}{
		{name: "no load", change: func(turn *UrlProbeEvidence) { turn.CountryCheck.Evidence = nil }, total: 1, want: "one measured load"},
		{name: "not measured", change: func(turn *UrlProbeEvidence) { turn.CountryCheck.TotalCount = 0 }, total: 1, want: "one measured load"},
		{name: "a check in a check", change: func(turn *UrlProbeEvidence) { turn.CountryCheck.Evidence.CountryCheck = check() }, total: 1, want: "more than its load"},
		{name: "the turn's own site", change: func(turn *UrlProbeEvidence) { turn.CountryCheck.Evidence = countryCheckTestEvidence("general", true) }, total: 1, want: "repeats"},
		{name: "an outcome its record does not bear out", change: func(turn *UrlProbeEvidence) { turn.CountryCheck.Evidence.StatusCode = http.StatusForbidden }, total: 1, want: "country check"},
		{name: "a turn that measured nothing", change: func(turn *UrlProbeEvidence) {}, total: 0, want: "not measured"},
	} {
		turn := countryCheckTestEvidence("general", true)
		turn.CountryCheck = check()
		c.change(turn)
		if err := turn.ValidateOutcome(c.total, c.total, false); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	turn := countryCheckTestEvidence("general", true)
	if turn.WithoutCountryCheck() != turn {
		t.Error("evidence without a check was copied")
	}
	turn.CountryCheck = check()
	if without := turn.WithoutCountryCheck(); without.HasCountryCheck() || !turn.HasCountryCheck() || without.Destination.Name != "general" {
		t.Error("the copy for an older server is not the turn alone")
	}
}

// Sites on probation are served apart from the drawn ones, where a prober that
// predates them finds no list, and are held to the same rules.
func TestPoolServesSitesOnProbationApart(t *testing.T) {
	site := func(name string) Destination {
		return Destination{Name: name, Url: "https://" + name + ".example/", Class: ClassSite}
	}
	pool := func() *Pool {
		return &Pool{
			Destinations:  []Destination{site("general")},
			CountryLists:  map[string]CountryList{"de": {TurnShare: 0.1, Destinations: []Destination{site("de-scored")}}},
			CountryChecks: map[string]CountryList{"de": {TurnShare: 0.4, Destinations: []Destination{site("de-one"), site("de-two")}}},
		}
	}
	served := pool()
	if err := ValidatePool(served); err != nil {
		t.Fatal(err)
	}
	if drawn, share := served.CountryList("de"); len(drawn) != 1 || drawn[0].Name != "de-scored" || share != 0.1 {
		t.Fatalf("drawn %v at %v, want the scored site alone", drawn, share)
	}
	if checked, share := served.CountryCheckList(" DE "); len(checked) != 2 || share != 0.4 {
		t.Fatalf("checked %v at %v, want both sites on probation", checked, share)
	}
	if checked, share := served.CountryCheckList("fr"); len(checked) != 0 || share != 0 {
		t.Fatalf("a country without a list has %v at %v", checked, share)
	}
	if sites := served.CountrySites()["de"]; len(sites) != 3 {
		t.Fatalf("the pool's country sites are %v, want all three", sites)
	}
	for name, change := range map[string]func(pool *Pool){
		"no share": func(pool *Pool) { pool.CountryChecks["de"] = CountryList{Destinations: []Destination{site("de-one")}} },
		"both scored and not": func(pool *Pool) {
			pool.CountryChecks["de"] = CountryList{TurnShare: 0.4, Destinations: []Destination{site("de-scored")}}
		},
		"overlaps the general": func(pool *Pool) {
			pool.CountryChecks["de"] = CountryList{TurnShare: 0.4, Destinations: []Destination{site("general")}}
		},
		"a key that is no country": func(pool *Pool) {
			pool.CountryChecks["deu"] = CountryList{TurnShare: 0.4, Destinations: []Destination{site("x")}}
		},
	} {
		broken := pool()
		change(broken)
		if err := ValidatePool(broken); err == nil {
			t.Errorf("%s: the pool passes", name)
		}
	}
}

// A provider whose country has sites, none scored yet, draws general sites as
// every other does, and that is no gap in the country's coverage.
func TestUrlProbeCountryOnProbationDrawsTheGeneralList(t *testing.T) {
	_, sources := countryShareTestDraws(t, 50, Options{CountryTurnShare: 0.5})
	if sources["country"] == 0 {
		t.Fatalf("a scored list is not drawn: %v", sources)
	}
	for _, c := range []struct {
		checked bool
		want    string
	}{{true, "general"}, {false, "general_country_unavailable"}} {
		source := urlProbeGeneralSourceOf(t, c.checked)
		if source != c.want || !UrlSourceGeneralDraw(source) {
			t.Errorf("checked %t: source %q, want %q", c.checked, source, c.want)
		}
	}
}

func urlProbeGeneralSourceOf(t *testing.T, checked bool) string {
	t.Helper()
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return nil, http.ErrHandlerTimeout
	})}
	result, err := Check(t.Context(), client, Options{UrlProbe: true, CountryChecked: checked,
		Destinations: []Destination{{Name: "general", Url: "https://general.example/", Class: ClassSite}}})
	if err != nil {
		t.Fatal(err)
	}
	return result.UrlSource
}

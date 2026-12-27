package monitor

// SIGNALS.md §33.4 (CSRV-M12-06): web search's pages at their lines and not below them.

import (
	"testing"
)

// One engine's failure rate at 5% and more over 100 searches pages for that engine alone; the same share over 99 does
// not, nor 4% over 100. With few searches an engine pages once each of at least 5 failed.
func TestComputeSearchFailureRatePagesFromAHundredSearches(t *testing.T) {
	for _, c := range []struct {
		all, ok float64
		pages   bool
	}{{all: 100, ok: 94, pages: true}, {all: 99, ok: 93, pages: false}, {all: 100, ok: 96, pages: false},
		{all: 5, ok: 0, pages: true}, {all: 5, ok: 1, pages: false}, {all: 4, ok: 0, pages: false}} {
		findings := computeFamilyJudge(computeSearchFamily(), computeTestSettings("search"), []*sidecarStorageSample{
			computeTestLive(),
			computeTestSample("compute-search-failure-rate", "all", c.all, map[string]string{"engine": "brave"}),
			computeTestSample("compute-search-failure-rate", "ok", c.ok, map[string]string{"engine": "brave"}),
			computeTestSample("compute-search-failure-rate", "all", 1000, map[string]string{"engine": "parallel"}),
			computeTestSample("compute-search-failure-rate", "ok", 1000, map[string]string{"engine": "parallel"}),
		})
		rates := computeTestFindings(findings, "compute-search-failure-rate")
		if rates["brave"].healthy == c.pages || !rates["parallel"].healthy {
			t.Errorf("%.0f ok of %.0f: %+v", c.ok, c.all, rates)
		}
	}
}

// The float under a day pages; the signer's unsettled value past 80% of max_unsettled pages and 79% does not; a
// day's unattributed value past $10 pages.
func TestComputeSearchFloatUnsettledAndUnattributed(t *testing.T) {
	for _, c := range []struct {
		float, unsettled, unattributed float64
		pages                          bool
	}{
		{float: 0.9, unsettled: 81, unattributed: 11 * 1000 * 1000 * 1000, pages: true},
		{float: 1.1, unsettled: 79, unattributed: 1 * 1000 * 1000 * 1000, pages: false},
	} {
		findings := computeFamilyJudge(computeSearchFamily(), computeTestSettings("search"), []*sidecarStorageSample{
			computeTestLive(),
			computeTestSample("compute-search-float-low", "days", c.float, nil),
			computeTestSample("compute-search-unsettled-high", "unsettled", c.unsettled, nil),
			computeTestSample("compute-search-unsettled-high", "max", 100, nil),
			computeTestSample("compute-search-unattributed", "unattributed", c.unattributed, nil),
			computeTestSample("compute-search-unattributed", "settled", 1000*1000*1000*1000, nil),
			computeTestSample("compute-search-unattributed", "unbalanced", 0, nil),
		})
		for _, class := range []string{"compute-search-float-low", "compute-search-unsettled-high", "compute-search-unattributed"} {
			if found := computeTestFindings(findings, class)["compute"]; found.healthy == c.pages || found.unobservable {
				t.Errorf("%s: %+v", class, found)
			}
		}
	}
}

// A payer under $25 pages whatever its days, and with no search, when the days have no value; at $25 it doesn't. Lapses
// page from 20 authorizations, or once at least 5 in an hour all lapsed.
func TestComputeSearchLowBalanceAndLapses(t *testing.T) {
	for _, c := range []struct {
		title    string
		class    string
		samples  map[string]float64
		pages    bool
		measured bool
	}{
		{title: "under $25, no days", class: "compute-search-float-low", samples: map[string]float64{"balance": 24_999_999_999}, pages: true, measured: true},
		{title: "at $25, no days", class: "compute-search-float-low", samples: map[string]float64{"balance": 25_000_000_000}, measured: true},
		{title: "under $25, many days", class: "compute-search-float-low", samples: map[string]float64{"balance": 1, "days": 9}, pages: true, measured: true},
		{title: "neither read", class: "compute-search-float-low"},
		{title: "2 of 20 lapsed", class: "compute-search-lapses", samples: map[string]float64{"authorized": 20, "lapsed": 2}, pages: true, measured: true},
		{title: "2 of 19 lapsed", class: "compute-search-lapses", samples: map[string]float64{"authorized": 19, "lapsed": 2}, measured: true},
		{title: "all 5 of an hour lapsed", class: "compute-search-lapses", samples: map[string]float64{"hour_lapsed": 5}, pages: true, measured: true},
		{title: "5 of an hour lapsed and 1 settled", class: "compute-search-lapses", samples: map[string]float64{"hour_lapsed": 5, "hour_settled": 1}, measured: true},
		{title: "all 4 of an hour lapsed", class: "compute-search-lapses", samples: map[string]float64{"hour_lapsed": 4}, measured: true},
	} {
		samples := []*sidecarStorageSample{computeTestLive()}
		for tag, value := range c.samples {
			samples = append(samples, computeTestSample(c.class, tag, value, nil))
		}
		found := computeTestFindings(computeFamilyJudge(computeSearchFamily(), computeTestSettings("search"), samples), c.class)["compute"]
		if found.unobservable == c.measured || c.measured && found.healthy == c.pages {
			t.Errorf("%s: %+v", c.title, found)
		}
	}
}

// What one device's word or an engine's own cap raises warns, and pages nobody.
func TestComputeSearchWarnings(t *testing.T) {
	for _, class := range []string{"compute-search-payee-changed", "compute-search-engine-closed", "compute-search-volume-review"} {
		findings := computeFamilyJudge(computeSearchFamily(), computeTestSettings("search"), []*sidecarStorageSample{
			computeTestLive(), computeTestSample(class, "alarms", 1, nil),
		})
		if found := computeTestFindings(findings, class)["compute"]; found.healthy || found.tier != tierWarn {
			t.Errorf("%s: %+v", class, found)
		}
	}
}

// Each of the signer's and the watchers' alarms pages within its window.
func TestComputeSearchAlarmsPage(t *testing.T) {
	samples := []*sidecarStorageSample{computeTestLive()}
	classes := []string{"compute-search-payer-transfer", "compute-search-nonce-unknown", "compute-search-sanctions-record", "compute-search-base-disagree", "compute-search-row-retained"}
	for _, class := range classes {
		samples = append(samples, computeTestSample(class, "alarms", 1, nil))
	}
	findings := computeFamilyJudge(computeSearchFamily(), computeTestSettings("search"), samples)
	for _, class := range classes {
		if found := computeTestFindings(findings, class)["compute"]; found.healthy {
			t.Errorf("%s: %+v", class, found)
		}
	}
}

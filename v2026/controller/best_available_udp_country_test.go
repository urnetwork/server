package controller

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// Best available keeps on the US the callers of every country whose quality
// probe turns UDP probes off (owner decision 2026-11-28: one list for both).
// The model reads country_settings on its own, so for every spelling the file
// may hold, its countries are exactly the ones the probe pool serves off.
func TestBestAvailableUsCountriesAreTheUdpProbeSwitchCountries(t *testing.T) {
	for _, countrySettings := range []string{
		"",
		`country_settings:
  de:
    udp_probes: true
  fr: {}
`,
		`country_settings:
  cn:
    udp_probes: false
  ir:
    udp_probes: false
  ru:
    udp_probes: false
  tm:
    udp_probes: false
`,
		// either case, a repeated country (the first spelling in key order
		// holds), a key that is no code and a code no country is assigned
		`country_settings:
  CN:
    udp_probes: false
  " Ir ":
    udp_probes: false
  RU:
    udp_probes: true
  ru:
    udp_probes: false
  usa:
    udp_probes: false
  zz:
    udp_probes: false
  de:
    udp_probes: true
`,
	} {
		text := udpCountryTestCatalog + countrySettings
		unmarshal := func(out any) error { return yaml.Unmarshal([]byte(text), out) }
		sites, err := ParseProviderEgressSites(unmarshal)
		connect.AssertEqual(t, err, nil)
		probeOffCountries := map[string]bool{}
		for country := range sites.CountrySettings {
			probeOffCountries[country] = true
		}
		usCountries, err := model.ProviderEgressUdpProbesOffCountriesFromYaml(unmarshal)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, usCountries, probeOffCountries)
	}
}

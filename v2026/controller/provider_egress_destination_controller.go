package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// URL contracts come from qualityprobe.yml. Stored rows contribute learned
// retirement and place-compatibility state, never a compiled-in target list.

// Converts one prober destination to a pool row, refusing it when the prober
// could not run it (egresshealth's own Destination.Validate) or when its name
// could not be matched back to a row from a failed_names list.
func ProviderEgressDestinationFromWire(
	destination egresshealth.Destination,
	category string,
	region string,
	revision int,
) (*model.ProviderEgressDestination, error) {
	if err := destination.Validate(); err != nil {
		return nil, fmt.Errorf("destination %q: %w", destination.Name, err)
	}
	if err := model.ValidateProviderEgressDestinationName(destination.Name); err != nil {
		return nil, err
	}
	expect, err := destination.Expect.MarshalText()
	if err != nil {
		return nil, fmt.Errorf("destination %q: %w", destination.Name, err)
	}
	var headers map[string]string
	if 0 < len(destination.Headers) {
		headers = make(map[string]string, len(destination.Headers))
		for name, value := range destination.Headers {
			headers[name] = value
		}
	}
	incompatible := []model.ProviderEgressDestinationPlace{}
	for _, place := range destination.Incompatible {
		incompatible = append(incompatible, model.ProviderEgressDestinationPlace{
			Country: strings.ToLower(strings.TrimSpace(place.Country)),
			Region:  strings.TrimSpace(place.Region),
		})
	}
	return &model.ProviderEgressDestination{
		Name:     destination.Name,
		Class:    string(destination.Class),
		Url:      destination.Url,
		Expect:   string(expect),
		Status:   destination.Status,
		MaxBytes: destination.MaxBytes,
		H3:       destination.H3,
		Ipv6:     destination.ServesIpv6(),
		NoIpv4:   !destination.ServesIpv4(),
		Headers:  headers,
		Verify: model.ProviderEgressDestinationVerify{
			Kind: string(destination.Verify.Kind),
			Text: destination.Verify.Text,
		},
		Category:     category,
		Region:       region,
		Incompatible: incompatible,
		Revision:     revision,
	}, nil
}

// A row as the prober loads it. The learned places' bookkeeping (when marked,
// since when the canaries pass) is the server's and is not served.
func ProviderEgressDestinationToWire(row *model.ProviderEgressDestination) (egresshealth.Destination, error) {
	var expect egresshealth.Expect
	if err := expect.UnmarshalText([]byte(row.Expect)); err != nil {
		return egresshealth.Destination{}, fmt.Errorf("destination %q: %w", row.Name, err)
	}
	var headers map[string]string
	if 0 < len(row.Headers) {
		headers = make(map[string]string, len(row.Headers))
		for name, value := range row.Headers {
			headers[name] = value
		}
	}
	var incompatible []egresshealth.Place
	for _, place := range row.Incompatible {
		incompatible = append(incompatible, egresshealth.Place{Country: place.Country, Region: place.Region})
	}
	destination := egresshealth.Destination{
		Name:         row.Name,
		Class:        egresshealth.Class(row.Class),
		Url:          row.Url,
		Headers:      headers,
		Expect:       expect,
		Status:       row.Status,
		MaxBytes:     row.MaxBytes,
		Verify:       egresshealth.BodyCheck{Kind: egresshealth.BodyCheckKind(row.Verify.Kind), Text: row.Verify.Text},
		Incompatible: incompatible,
		H3:           row.H3,
		Ipv6:         row.Ipv6,
	}
	if row.NoIpv4 {
		// only false is served, so a URL that says nothing keeps its pool
		// version
		ipv4 := false
		destination.Ipv4 = &ipv4
	}
	if err := destination.Validate(); err != nil {
		return egresshealth.Destination{}, fmt.Errorf("destination %q: %w", row.Name, err)
	}
	return destination, nil
}

// Seeds an empty pool from the destinations of the served catalog, the
// deployment's explicit URL contracts, and reports whether it did. No catalog is
// an observation failure, never a silent fallback to compiled-in destinations.
func EnsureProviderEgressDestinationsSeeded(ctx context.Context) (bool, error) {
	sites, err := LoadServedProviderEgressSites(ctx)
	if err != nil {
		return false, err
	}
	return model.SeedProviderEgressDestinations(ctx, sites.Destinations), nil
}

// The parsed qualityprobe.yml: refresh settings, request policy and the
// operator-owned destination, country and candidate catalogs.
type ProviderEgressSites struct {
	Settings *model.ProviderEgressSiteSettings
	// Only these configured URL contracts may be served. Database rows retain
	// learned retirement state, not authority to invent or retain removed URLs.
	Destinations []*model.ProviderEgressDestination
	// Countries are the country lists, disjoint from every destination and
	// candidate by name and by website (ProviderEgressSiteKey).
	Countries map[string][]egresshealth.Destination
	// CountryTurnShares are the shares of the lists that have one of their own
	// (country_lists); every other list has egresshealth.DefaultCountryTurnShare.
	CountryTurnShares map[string]float64
	// The country sites the refresh graduated into scoring, read for one served
	// pool; none is what a parse holds. Only these are drawn in place of a
	// general destination (servedCountryLists).
	scoredCountrySites map[model.ProviderEgressCountrySiteKey]bool
	// Profile is the served request profile; the prober module's default when
	// the file names none.
	Profile        egresshealth.RequestProfile
	UrlProbePolicy egresshealth.UrlProbePolicy
	// Candidates are the file's destinations, each validated as the prober
	// would run it, none named like a destination.
	Candidates []*model.ProviderEgressDestination
	// Refused are the entries the parse kept out, each with its reason; the
	// rest of the file stands. The loads count and log them.
	Refused []ProviderEgressCatalogRefusal
	// CountrySettings are the countries whose probe settings differ from the
	// defaults (country_settings), served with the pool: today, the countries
	// that disable UDP probes.
	CountrySettings map[string]egresshealth.CountrySettings
	// Downloads are the files a full test's download loads a part of
	// (downloads), served with the pool.
	Downloads []download.Target
	// listedCountries are the valid country sites under valid keys before the
	// collision check: the refresh holds back a candidate that collides with
	// any of them (PromotionConflict).
	listedCountries map[string][]egresshealth.Destination
}

// One place of a candidate's incompatible list, as the file spells it.
type providerEgressSitesPlaceYaml struct {
	Country string `yaml:"country"`
	Region  string `yaml:"region"`
}

// One candidate entry, as the file spells it.
type providerEgressSitesCandidateYaml struct {
	Name     string            `yaml:"name"`
	Class    string            `yaml:"class"`
	Category string            `yaml:"category"`
	Region   string            `yaml:"region"`
	Url      string            `yaml:"url"`
	Expect   string            `yaml:"expect"`
	Status   int               `yaml:"status"`
	MaxBytes int               `yaml:"max_bytes"`
	Headers  map[string]string `yaml:"headers"`
	Verify   struct {
		Kind string `yaml:"kind"`
		Text string `yaml:"text"`
	} `yaml:"verify"`
	Incompatible []providerEgressSitesPlaceYaml `yaml:"incompatible"`
	Revision     int                            `yaml:"revision"`
	// h3: true declares that the URL serves the same probe over HTTP/3, so a
	// provider passes it only with both its HTTPS and its HTTP/3 legs
	// (egresshealth.Destination.H3). A missing key is false. It holds in
	// every IP family the entry serves.
	H3 bool `yaml:"h3"`
	// ipv6: true declares that the host has an AAAA record and serves the
	// probe over IPv6, so a provider that advertises IPv6 passes it only with
	// its IPv6 legs as well (egresshealth.Destination.Ipv6). A missing key is
	// false: the URL is never used for an IPv6 leg.
	Ipv6 bool `yaml:"ipv6"`
	// ipv4: false declares that the host has no A record or fails over IPv4;
	// a missing key is true. Such an entry needs ipv6: true, and is not drawn
	// while every load's first leg is IPv4 (egresshealth url_family.go).
	Ipv4 *bool `yaml:"ipv4"`
}

// One country's settings, as the file spells them (country_settings).
type providerEgressCountrySettingsYaml struct {
	// udp_probes: false runs no UDP (HTTP/3) leg for a provider whose exit is
	// in the country, for a national firewall that drops QUIC; absent or true
	// runs them as designed (egresshealth.CountrySettings).
	UdpProbes *bool `yaml:"udp_probes"`
}

// One country's list with the share of turns it takes (country_lists).
type providerEgressCountryListYaml struct {
	// turn_share is the share of the normal turns of the country's providers
	// drawn from the list, above 0 and at most 0.5. It is required: a list is
	// here because half of the turns would load its sites too much. It is read
	// as any value, so one that is no number refuses its list, not the file.
	TurnShare any                                `yaml:"turn_share"`
	Sites     []providerEgressSitesCandidateYaml `yaml:"sites"`
}

// The file's profile and candidates; the settings block is read apart.
type providerEgressSitesYaml struct {
	SchemaVersion  int                          `yaml:"schema_version"`
	UrlProbePolicy *egresshealth.UrlProbePolicy `yaml:"url_probe_policy"`
	Profile        *struct {
		UserAgent string            `yaml:"user_agent"`
		Headers   map[string]string `yaml:"headers"`
	} `yaml:"profile"`
	Candidates   []providerEgressSitesCandidateYaml            `yaml:"candidates"`
	Destinations []providerEgressSitesCandidateYaml            `yaml:"destinations"`
	Countries    map[string][]providerEgressSitesCandidateYaml `yaml:"countries"`
	// Country lists that take another share of the turns than half, under a
	// key of their own: a binary that predates shares ignores the key and has
	// no such list, rather than draw half of a large country's turns from it.
	CountryLists map[string]providerEgressCountryListYaml `yaml:"country_lists"`
	// Per-country probe settings, keyed by alpha-2 country in either case
	// (parseProviderEgressCountrySettings). A binary that predates the key
	// ignores it: the file is not read strictly.
	CountrySettings map[string]providerEgressCountrySettingsYaml `yaml:"country_settings"`
	// The files a full test's download loads a part of
	// (parseProviderEgressDownloads). A binary that predates the key ignores
	// it.
	Downloads []providerEgressDownloadYaml `yaml:"downloads"`
}

// One large public file, as the file spells it (downloads).
type providerEgressDownloadYaml struct {
	Name string `yaml:"name"`
	Url  string `yaml:"url"`
	// the file's size at least, in bytes: parts are drawn from within it
	ByteCount int64 `yaml:"byte_count"`
}

// Reads one qualityprobe.yml. Every destination and candidate must be one the
// prober can run -- the same Destination.Validate it applies to a served pool
// -- with a category, and a name unique in its list. The file is refused whole
// when it has no usable destination, or when more of either list than
// ProviderEgressCatalogSettings.MaxGeneralRefusedShare is broken: that is the
// file's fault, not an entry's, and the rest of it is not what was meant.
//
// Other entries are refused one by one, and the rest of the file stands (each
// refusal is in Refused):
//
//   - a destination or candidate the prober could not run, without a category,
//     or repeating a name of its list: one slip costs its own entry, not every
//     measurement;
//   - a candidate named like a destination: the destination's contract is
//     authoritative, so a candidate never silently replaces it;
//   - a country site that repeats the name or the website (ProviderEgressSiteKey)
//     of any destination or candidate, promoted or not: the served pool holds
//     whichever candidates the refresh has promoted, and the prober refuses a
//     pool whose country lists overlap it;
//   - a country site the prober could not run, or a list under a key that is
//     not a lower-case country code: a country list is coverage, and its
//     absence is a coverage gap, never a reason to stop measuring;
//   - an entry of any list whose URL names an IP address rather than a host
//     (providerEgressIpLiteralDetail): the prober could run it, but its
//     handshakes carry no server name, so a path that resets those fails it
//     for every provider behind the path. A file whose every destination is
//     one is refused whole.
//
// What the parse accepts is therefore served as parsed, with no candidate
// promoted or every one.
func ParseProviderEgressSites(unmarshal func(any) error) (*ProviderEgressSites, error) {
	settings, err := model.ProviderEgressSiteSettingsFromYaml(unmarshal)
	if err != nil {
		return nil, err
	}
	var document providerEgressSitesYaml
	if err := unmarshal(&document); err != nil {
		return nil, err
	}
	if document.SchemaVersion != 1 || len(document.Destinations) == 0 {
		return nil, errors.New("qualityprobe.yml requires schema_version 1 and a nonempty destinations catalog")
	}
	sites := &ProviderEgressSites{
		Settings:       settings,
		Profile:        egresshealth.DefaultRequestProfile(),
		UrlProbePolicy: egresshealth.DefaultUrlProbePolicy(),
	}
	if document.UrlProbePolicy != nil {
		sites.UrlProbePolicy = *document.UrlProbePolicy
	}
	if err := sites.UrlProbePolicy.Validate(); err != nil {
		return nil, err
	}
	if document.Profile != nil {
		if strings.TrimSpace(document.Profile.UserAgent) == "" {
			// an empty user agent would fall back to the module's default on
			// the prober anyway; refusing it here says so where it was written
			return nil, errors.New("egress sites: profile.user_agent is empty")
		}
		sites.Profile = egresshealth.RequestProfile{
			UserAgent: document.Profile.UserAgent,
			Headers:   document.Profile.Headers,
		}
	}

	countrySettings, countrySettingsRefused := parseProviderEgressCountrySettings(document.CountrySettings)
	sites.CountrySettings = countrySettings
	sites.Refused = append(sites.Refused, countrySettingsRefused...)
	downloads, downloadsRefused := parseProviderEgressDownloads(document.Downloads)
	sites.Downloads = downloads
	sites.Refused = append(sites.Refused, downloadsRefused...)

	// one list's entries converted to rows, each validated as the prober
	// would run it, with a category and a name unique in the list; a problem
	// names the entry it refuses
	type entryProblem struct {
		name    string
		problem string
	}
	parseDestinations := func(entries []providerEgressSitesCandidateYaml, noun string) ([]*model.ProviderEgressDestination, []entryProblem) {
		rows := []*model.ProviderEgressDestination{}
		problems := []entryProblem{}
		seen := map[string]bool{}
		for i, entry := range entries {
			var expect egresshealth.Expect
			expectWord := entry.Expect
			if expectWord == "" {
				expectWord = "body"
			}
			if err := expect.UnmarshalText([]byte(expectWord)); err != nil {
				problems = append(problems, entryProblem{entry.Name, fmt.Sprintf("%s %d (%q): %s", noun, i, entry.Name, err)})
				continue
			}
			destination := egresshealth.Destination{
				Name:     entry.Name,
				Class:    egresshealth.Class(entry.Class),
				Url:      entry.Url,
				Headers:  entry.Headers,
				Expect:   expect,
				Status:   entry.Status,
				MaxBytes: entry.MaxBytes,
				Verify:   egresshealth.BodyCheck{Kind: egresshealth.BodyCheckKind(entry.Verify.Kind), Text: entry.Verify.Text},
				H3:       entry.H3,
				Ipv6:     entry.Ipv6,
			}
			if entry.Ipv4 != nil && !*entry.Ipv4 {
				ipv4 := false
				destination.Ipv4 = &ipv4
			}
			for _, place := range entry.Incompatible {
				destination.Incompatible = append(destination.Incompatible, egresshealth.Place{
					Country: strings.TrimSpace(place.Country),
					Region:  strings.TrimSpace(place.Region),
				})
			}
			if strings.TrimSpace(entry.Category) == "" {
				problems = append(problems, entryProblem{entry.Name, fmt.Sprintf("%s %d (%q): no category", noun, i, entry.Name)})
				continue
			}
			if seen[entry.Name] {
				problems = append(problems, entryProblem{entry.Name, fmt.Sprintf("%s %d repeats the name %q", noun, i, entry.Name)})
				continue
			}
			seen[entry.Name] = true
			region := strings.TrimSpace(entry.Region)
			if region == "" {
				region = "global"
			}
			row, err := ProviderEgressDestinationFromWire(destination, strings.TrimSpace(entry.Category), region, entry.Revision)
			if err != nil {
				problems = append(problems, entryProblem{entry.Name, fmt.Sprintf("%s %d: %s", noun, i, err)})
				continue
			}
			row.Source = model.ProviderEgressDestinationSourceCandidates
			rows = append(rows, row)
		}
		return rows, problems
	}
	// a general list's broken entries are refused alone, and past the share the
	// settings allow, the file with them; list is the file's key the entries are
	// under, "" for the candidates
	maxRefusedShare := DefaultProviderEgressCatalogSettings().MaxGeneralRefusedShare
	parseGeneral := func(entries []providerEgressSitesCandidateYaml, noun string, list string) ([]*model.ProviderEgressDestination, error) {
		rows, problems := parseDestinations(entries, noun)
		if maxRefusedShare*float64(len(entries)) < float64(len(problems)) {
			messages := []string{}
			for _, problem := range problems {
				messages = append(messages, problem.problem)
			}
			return nil, fmt.Errorf("qualityprobe catalog: %d of %d %ss cannot be run: %s", len(problems), len(entries), noun, strings.Join(messages, "; "))
		}
		for _, problem := range problems {
			sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalGeneralInvalid,
				Name:   problem.name,
				Detail: "cannot be run: " + problem.problem,
				List:   list,
			})
		}
		return rows, nil
	}
	// a general entry whose URL names an IP address is refused alone; list is
	// the file's key the rows are under, "" for the candidates
	keepHostNamed := func(rows []*model.ProviderEgressDestination, list string) []*model.ProviderEgressDestination {
		named := make([]*model.ProviderEgressDestination, 0, len(rows))
		for _, row := range rows {
			if detail := providerEgressIpLiteralDetail(row.Url); detail != "" {
				sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
					Reason: ProviderEgressRefusalIpLiteral,
					Name:   row.Name,
					Detail: detail,
					List:   list,
				})
				continue
			}
			named = append(named, row)
		}
		return named
	}
	destinations, err := parseGeneral(document.Destinations, "destination", "destinations")
	if err != nil {
		return nil, err
	}
	sites.Destinations = keepHostNamed(destinations, "destinations")
	if len(sites.Destinations) == 0 {
		return nil, errors.New("qualityprobe.yml names no destination by host: every one names an IP address")
	}
	candidates, err := parseGeneral(document.Candidates, "candidate", "")
	if err != nil {
		return nil, err
	}
	candidates = keepHostNamed(candidates, "")

	// a candidate never takes a destination's name
	general := newProviderEgressGeneralIndex()
	destinationNames := map[string]bool{}
	for _, row := range sites.Destinations {
		destinationNames[row.Name] = true
		general.add(row.Name, row.Url)
	}
	sites.Candidates = []*model.ProviderEgressDestination{}
	for _, row := range candidates {
		if destinationNames[row.Name] {
			sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalCandidateName,
				Name:   row.Name,
				Detail: "repeats a destination's name: the destination's contract is served (a site retired for good returns as a candidate alone, with a higher revision)",
			})
			continue
		}
		sites.Candidates = append(sites.Candidates, row)
		general.add(row.Name, row.Url)
	}

	// each country site is refused alone: one the prober could not run, one
	// that names an IP address, or one that collides with a destination or a
	// candidate
	sites.Countries = map[string][]egresshealth.Destination{}
	sites.listedCountries = map[string][]egresshealth.Destination{}
	listed, turnShares, listsRefused := providerEgressCountryLists(document.Countries, document.CountryLists)
	sites.CountryTurnShares = turnShares
	sites.Refused = append(sites.Refused, listsRefused...)
	for _, country := range providerEgressCountryCodes(listed) {
		entries := listed[country]
		if !providerEgressCountryKeyValid(country) {
			for _, entry := range entries {
				sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
					Reason:  ProviderEgressRefusalCountryInvalid,
					Country: country,
					Name:    entry.Name,
					Detail:  "is listed under a key that is not a lower-case two-letter country code",
				})
			}
			continue
		}
		rows, problems := parseDestinations(entries, "entry")
		for _, problem := range problems {
			sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
				Reason:  ProviderEgressRefusalCountryInvalid,
				Country: country,
				Name:    problem.name,
				Detail:  "cannot be run: " + problem.problem,
			})
		}
		for _, row := range rows {
			destination, err := ProviderEgressDestinationToWire(row)
			if err != nil {
				sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
					Reason:  ProviderEgressRefusalCountryInvalid,
					Country: country,
					Name:    row.Name,
					Detail:  "cannot be run: " + err.Error(),
				})
				continue
			}
			sites.listedCountries[country] = append(sites.listedCountries[country], destination)
			if detail := providerEgressIpLiteralDetail(destination.Url); detail != "" {
				sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
					Reason:  ProviderEgressRefusalIpLiteral,
					Country: country,
					Name:    destination.Name,
					Detail:  detail,
				})
				continue
			}
			if conflict := general.conflict(destination.Name, destination.Url); conflict != "" {
				sites.Refused = append(sites.Refused, ProviderEgressCatalogRefusal{
					Reason:  ProviderEgressRefusalCountryConflict,
					Country: country,
					Name:    destination.Name,
					Detail:  conflict,
				})
				continue
			}
			sites.Countries[country] = append(sites.Countries[country], destination)
		}
	}

	// the prober's own check, over every general entry the refresh could
	// serve beside the country lists; the refusals above leave it nothing to
	// refuse
	pool := &egresshealth.Pool{Countries: sites.Countries}
	for _, row := range append(append([]*model.ProviderEgressDestination{}, sites.Destinations...), sites.Candidates...) {
		destination, err := ProviderEgressDestinationToWire(row)
		if err != nil {
			return nil, err
		}
		pool.Destinations = append(pool.Destinations, destination)
	}
	if err := egresshealth.ValidatePool(pool); err != nil {
		return nil, err
	}
	return sites, nil
}

// The country lists of both keys, by country, and the turn shares of those of
// country_lists. A country_lists entry is refused whole (country_invalid) when
// its turn_share is missing, no number, not above 0 or above 0.5, when its key
// is no country code, or when countries lists its country already. Its
// providers then draw the general list alone, not the list at the default
// share: that is what the key exists to prevent.
func providerEgressCountryLists(
	countries map[string][]providerEgressSitesCandidateYaml,
	lists map[string]providerEgressCountryListYaml,
) (map[string][]providerEgressSitesCandidateYaml, map[string]float64, []ProviderEgressCatalogRefusal) {
	listed := map[string][]providerEgressSitesCandidateYaml{}
	maps.Copy(listed, countries)
	turnShares := map[string]float64{}
	refused := []ProviderEgressCatalogRefusal{}
	for _, country := range providerEgressCountryCodes(lists) {
		list := lists[country]
		turnShare := 0.0
		switch value := list.TurnShare.(type) {
		case float64:
			turnShare = value
		case int:
			turnShare = float64(value)
		}
		detail := ""
		if _, twice := countries[country]; twice {
			detail = "is listed under countries as well"
		} else if !providerEgressCountryKeyValid(country) {
			detail = "is not a lower-case two-letter country code"
		} else if list.TurnShare == nil {
			detail = "has no turn_share, so its list is not drawn"
		} else if !egresshealth.CountryTurnShareValid(turnShare) {
			detail = fmt.Sprintf("has turn_share %v, which must be a number above 0 and at most %v, so its list is not drawn", list.TurnShare, egresshealth.DefaultCountryTurnShare)
		}
		if detail != "" {
			refused = append(refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalCountryInvalid,
				List:   "country_lists",
				Name:   country,
				Detail: detail,
			})
			continue
		}
		listed[country] = list.Sites
		turnShares[country] = turnShare
	}
	return listed, turnShares, refused
}

// Reads country_settings: the countries whose settings differ from the
// defaults, today those with udp_probes: false. A key is an ISO 3166-1
// alpha-2 code in either case, read as lower case, as the prober matches a
// provider's country (egresshealth.Pool.UdpProbesDisabled). A key that is
// still not a two-letter code, or one that repeats a country another spelling
// already set, is refused alone (country_invalid, counted and logged with the
// other refusals) and the rest of the file stands, as for a country list
// under a bad key: a setting that applies to no country leaves that country's
// UDP probes on, and must never stop URL measurement fleet-wide. A
// well-formed code ISO 3166-1 does not assign (zz) matches no provider, and is
// ignored. A country whose settings are all defaults is not served, so the
// pool keeps its version.
func parseProviderEgressCountrySettings(document map[string]providerEgressCountrySettingsYaml) (map[string]egresshealth.CountrySettings, []ProviderEgressCatalogRefusal) {
	settings := map[string]egresshealth.CountrySettings{}
	refused := []ProviderEgressCatalogRefusal{}
	// the spelling that set each country, in key order
	setBy := map[string]string{}
	for _, key := range providerEgressCountryCodes(document) {
		country := strings.ToLower(strings.TrimSpace(key))
		if !providerEgressCountryKeyValid(country) {
			refused = append(refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalCountryInvalid,
				List:   "country_settings",
				Name:   key,
				Detail: "is not a two-letter country code, so its settings apply to no country",
			})
			continue
		}
		if _, assigned := model.ISOCountryName(country); !assigned {
			continue
		}
		if first, ok := setBy[country]; ok {
			refused = append(refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalCountryInvalid,
				List:   "country_settings",
				Name:   key,
				Detail: fmt.Sprintf("repeats country %s, which %q already sets", country, first),
			})
			continue
		}
		setBy[country] = key
		if udpProbes := document[key].UdpProbes; udpProbes != nil && !*udpProbes {
			disabled := false
			settings[country] = egresshealth.CountrySettings{UdpProbes: &disabled}
		}
	}
	return settings, refused
}

// Reads downloads: the files a full test's download loads a part of. An entry
// the prober could not run, one named by an IP address
// (providerEgressIpLiteralDetail), and one that repeats an earlier entry's name
// or host are refused alone (download_invalid), and the rest of the file
// stands: a missing file costs a download, never URL measurement.
func parseProviderEgressDownloads(entries []providerEgressDownloadYaml) ([]download.Target, []ProviderEgressCatalogRefusal) {
	var targets []download.Target
	refused := []ProviderEgressCatalogRefusal{}
	for _, entry := range entries {
		target := download.Target{Name: strings.TrimSpace(entry.Name), Url: strings.TrimSpace(entry.Url), ByteCount: entry.ByteCount}
		detail := providerEgressIpLiteralDetail(target.Url)
		if detail == "" {
			if err := download.ValidateTargets(append(append([]download.Target{}, targets...), target)); err != nil {
				detail = "cannot be served: " + err.Error()
			}
		}
		if detail != "" {
			refused = append(refused, ProviderEgressCatalogRefusal{
				Reason: ProviderEgressRefusalDownloadInvalid,
				List:   "downloads",
				Name:   entry.Name,
				Detail: detail,
			})
			continue
		}
		targets = append(targets, target)
	}
	return targets, refused
}

// The files whose sites are not resting (model provider_download_sites.go).
func downloadsNotAtRest(targets []download.Target, atRest map[string]bool) []download.Target {
	var awake []download.Target
	for _, target := range targets {
		if atRest[target.Host()] {
			providerDownloadSiteAtRest.WithLabelValues(target.Host()).Set(1)
			continue
		}
		providerDownloadSiteAtRest.WithLabelValues(target.Host()).Set(0)
		awake = append(awake, target)
	}
	return awake
}

var providerDownloadSiteAtRest = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_provider_download_site_at_rest",
	Help: "Whether a site (site_host) of the full tests' downloads (qualityprobe.yml downloads) was left out of the pool this process built last (1) or served (0). A site rests for a day once it refuses or fails too many networks within four hours, and until the next UTC day once it carried its day's bytes",
}, []string{"site_host"})

func init() {
	prometheus.MustRegister(providerDownloadSiteAtRest)
}

// Reads the deployment's qualityprobe.yml as it stands; an absent or unusable
// file is an error. It is for judging the file: what serves or judges by the
// catalog reads LoadServedProviderEgressSites. The entries the parse refused are
// counted and logged under the parse stage.
func LoadProviderEgressSites() (*ProviderEgressSites, error) {
	file, err := readProviderEgressCatalogFile(ParseProviderEgressSites)
	if err != nil {
		return nil, err
	}
	RecordProviderEgressCatalogRefusals(ProviderEgressRefusalStageParse, file.sites.Refused)
	return file.sites, nil
}

// The pool the prober is served: every active row, probation included (a site
// on probation is loaded and recorded; what it may not do is count, which
// ingest decides: model.ScoreProviderEgressHealth for a legacy run, the store
// for a URL outcome, provider_egress_url_source.go), in name order, with the
// profile. A row with places it is
// incompatible with is served as a canary in canaryShare of pool fetches --
// each pass fetches once, so about that share of the runs from a marked place
// load it, unscored, which is how the refresh learns it works there again
// (GEOMAP §11.4).
//
// Version identifies the contents, canary draws aside, so a log line can say
// which pool a pass ran. The pool is validated as the prober validates it: a
// pool it would refuse whole is refused here, where the log says why.
func BuildProviderEgressDestinationPool(
	rows []*model.ProviderEgressDestination,
	profile egresshealth.RequestProfile,
	now time.Time,
	canaryShare float64,
	rng *rand.Rand,
) (*egresshealth.Pool, error) {
	active := []*model.ProviderEgressDestination{}
	for _, row := range rows {
		if row.Active {
			active = append(active, row)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Name < active[j].Name })

	destinations := make([]egresshealth.Destination, 0, len(active))
	for _, row := range active {
		destination, err := ProviderEgressDestinationToWire(row)
		if err != nil {
			return nil, err
		}
		destinations = append(destinations, destination)
	}
	if err := egresshealth.ValidateDestinations(destinations); err != nil {
		return nil, err
	}

	versionJson, err := json.Marshal(struct {
		Destinations []egresshealth.Destination  `json:"destinations"`
		Profile      egresshealth.RequestProfile `json:"profile"`
	}{Destinations: destinations, Profile: profile})
	if err != nil {
		return nil, err
	}
	hash := fnv.New32a()
	hash.Write(versionJson)
	version := int(hash.Sum32() & 0x7fffffff)

	for i := range destinations {
		if 0 < len(destinations[i].Incompatible) && rng != nil && rng.Float64() < canaryShare {
			destinations[i].Canary = true
		}
	}

	return &egresshealth.Pool{
		Version:      version,
		GeneratedAt:  now.UTC(),
		Destinations: destinations,
		Profile:      profile,
	}, nil
}

// Serves the pool (GET /network/provider-egress-destinations). A first request
// seeds an empty pool from the configured contracts without waiting for the
// refresh task; every response intersects stored state with the served catalog.
func GetProviderEgressDestinationPool(ctx context.Context) (*egresshealth.Pool, error) {
	sites, err := LoadServedProviderEgressSites(ctx)
	if err != nil {
		return nil, err
	}
	model.SeedProviderEgressDestinations(ctx, sites.Destinations)
	if 0 < len(sites.Downloads) {
		// without an answer every site is served: a rest is a courtesy
		atRest, err := model.GetProviderDownloadSitesAtRest(ctx, server.NowUtc())
		if err != nil {
			glog.Warningf("[egress]the download sites at rest were not read: %s\n", err)
		}
		sites.Downloads = downloadsNotAtRest(sites.Downloads, atRest)
	}
	sites.loadScoredCountrySites(ctx)
	return sites.servePool(model.GetProviderEgressDestinations(ctx), server.NowUtc(), nil)
}

// Serves each country's sites by whether they are scored. A scored site is drawn
// in place of a general destination, since its outcome counts like one's. A site
// on probation is only loaded beside a turn's general load
// (egresshealth.Pool.CountryChecks): in its place it would cost the provider a
// scored check. While country checks are off (settings.country_checks) it is not
// served at all. Each part keeps the list's turn share in proportion to its sites,
// so a site's requests do not depend on how many of the others are scored.
//
// A list whose sites are all scored and that has no share of its own is served
// under countries; every other scored part has a share, and is served where a
// prober that predates shares does not look.
func (self *ProviderEgressSites) servedCountryLists(countries map[string][]egresshealth.Destination, pool *egresshealth.Pool) {
	pool.Countries = map[string][]egresshealth.Destination{}
	for country, destinations := range countries {
		scored, unscored := []egresshealth.Destination{}, []egresshealth.Destination{}
		for _, destination := range destinations {
			if self.scoredCountrySites[model.ProviderEgressCountrySiteKey{Name: destination.Name, CountryCode: country}] {
				scored = append(scored, destination)
			} else {
				unscored = append(unscored, destination)
			}
		}
		share, own := self.CountryTurnShares[country]
		if !own {
			share = egresshealth.DefaultCountryTurnShare
		}
		part := func(sites []egresshealth.Destination) egresshealth.CountryList {
			return egresshealth.CountryList{TurnShare: share * float64(len(sites)) / float64(len(destinations)), Destinations: sites}
		}
		if len(unscored) == 0 && !own {
			pool.Countries[country] = scored
		} else if 0 < len(scored) {
			if pool.CountryLists == nil {
				pool.CountryLists = map[string]egresshealth.CountryList{}
			}
			pool.CountryLists[country] = part(scored)
		}
		if 0 < len(unscored) && self.Settings.CountryChecks {
			if pool.CountryChecks == nil {
				pool.CountryChecks = map[string]egresshealth.CountryList{}
			}
			pool.CountryChecks[country] = part(unscored)
		}
	}
}

// The pool served over the stored rows: the general pool of the configured
// contracts the rows hold active (BuildProviderEgressDestinationPool), and
// beside it the country lists less any site that collides with a served
// general entry. A collision drops that one country site, counted and logged
// under the serve stage, and never refuses the pool: one bad country entry
// must not stop URL measurement fleet-wide.
//
// rng draws the canaries. Nil, which is what a request passes, draws them from
// a fresh connect.NewSecureRand generator, so a provider that knows when a pool
// was served cannot tell which marked sites it served as canaries; the draw was
// seeded from the request time. Tests pass a deterministic generator.
func (self *ProviderEgressSites) servePool(stored []*model.ProviderEgressDestination, now time.Time, rng *rand.Rand) (*egresshealth.Pool, error) {
	if rng == nil {
		rng = connect.NewSecureRand()
	}
	pool, err := BuildProviderEgressDestinationPool(
		self.configuredRows(stored),
		self.Profile,
		now,
		self.Settings.SiteRegionCanaryShare,
		rng,
	)
	if err != nil {
		return nil, err
	}
	countries, dropped := self.servedCountries(pool.Destinations)
	RecordProviderEgressCatalogRefusals(ProviderEgressRefusalStageServe, dropped)
	self.servedCountryLists(countries, pool)
	pool.UrlProbePolicy = &self.UrlProbePolicy
	if 0 < len(self.CountrySettings) {
		pool.CountrySettings = self.CountrySettings
	}
	pool.Downloads = self.Downloads
	if err := egresshealth.ValidatePool(pool); err != nil {
		return nil, err
	}
	// Country publication is part of the same generation as global contracts,
	// and so are the country settings, the lists with a share and the downloads;
	// with none, the version is what it was before they existed.
	contents, err := json.Marshal(struct {
		GeneralVersion  int                                     `json:"general_version"`
		Countries       map[string][]egresshealth.Destination   `json:"countries"`
		UrlProbePolicy  egresshealth.UrlProbePolicy             `json:"url_probe_policy"`
		CountrySettings map[string]egresshealth.CountrySettings `json:"country_settings,omitempty"`
		CountryLists    map[string]egresshealth.CountryList     `json:"country_lists,omitempty"`
		CountryChecks   map[string]egresshealth.CountryList     `json:"country_checks,omitempty"`
		Downloads       []download.Target                       `json:"downloads,omitempty"`
	}{GeneralVersion: pool.Version, Countries: pool.Countries, UrlProbePolicy: self.UrlProbePolicy, CountrySettings: pool.CountrySettings, CountryLists: pool.CountryLists, CountryChecks: pool.CountryChecks, Downloads: pool.Downloads})
	if err != nil {
		return nil, err
	}
	hash := fnv.New32a()
	hash.Write(contents)
	pool.Version = int(hash.Sum32() & 0x7fffffff)
	return pool, nil
}

// Config owns URL contracts; stored rows contribute only learned pool state.
// Removing an entry takes effect immediately even if a stale DB row is active.
// A destination's contract is served under its name whatever the candidates
// say: a candidate is served only under a name of its own, while its stored
// row is active.
func (self *ProviderEgressSites) configuredRows(stored []*model.ProviderEgressDestination) []*model.ProviderEgressDestination {
	byName := map[string]*model.ProviderEgressDestination{}
	for _, row := range stored {
		byName[row.Name] = row
	}
	configured := map[string]*model.ProviderEgressDestination{}
	for _, row := range self.Destinations {
		configured[row.Name] = row
	}
	for _, row := range self.Candidates {
		if _, destination := configured[row.Name]; destination {
			// the parse refuses such a candidate; it never replaces a
			// destination here either
			continue
		}
		if existing := byName[row.Name]; existing == nil || !existing.Active {
			continue
		}
		configured[row.Name] = row
	}
	rows := make([]*model.ProviderEgressDestination, 0, len(configured))
	for name, row := range configured {
		copy := *row
		copy.Active = true
		if existing := byName[name]; existing != nil {
			copy.Active, copy.Probation = existing.Active, existing.Probation
			for _, place := range existing.Incompatible {
				if place.MarkedAt != nil {
					copy.Incompatible = append(append([]model.ProviderEgressDestinationPlace(nil), copy.Incompatible...), place)
				}
			}
		}
		rows = append(rows, &copy)
	}
	return rows
}

package egresshealth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
)

// The server's destination pool: its wire format, fetching it, and refusing
// one that cannot be run.

// Where the server serves the active destination pool (GEOMAP
// §11.4): GET <api url>/network/provider-egress-destinations, under the
// operator secret the other egress routes use.
const PoolPath = "/network/provider-egress-destinations"

// The header every operator endpoint authenticates
// with. It is spelled out here rather than imported because ingest imports
// this package; TestFetchPoolSendsTheIngestOperatorSecretHeader (in ingest)
// holds the two spellings together.
const operatorSecretHeader = "X-UR-Operator-Secret"

// Bounds the pool response read. A pool is a few hundred
// destinations of a few hundred bytes each; the bound is what keeps a
// misbehaving server from filling the prober's memory with one answer.
const maxPoolBytes = 4 * 1024 * 1024

// The destination pool as the server serves it: the active sites per
// class with their load contracts, and the request profile to load them with.
// The server keeps it representative from the prober's own results (retiring
// sites that fail healthy exits, promoting candidates), which is why it is
// data loaded from config/<env>/qualityprobe.yml, never a compiled-in fallback.
type Pool struct {
	// Identifies the pool's contents, so a log line or a stored run
	// can say which pool it was drawn from. BuiltinPool is version 0.
	Version     int       `json:"version"`
	GeneratedAt time.Time `json:"generated_at"`
	// Sampled per run exactly as the built-in table is (see
	// sampleSizes); the blackhole check draws from its connectivity class.
	Destinations []Destination `json:"destinations"`
	// Country targets are disjoint from the general catalog. Absence is a
	// catalog coverage gap, not a provider failure or an additional FP2 gate.
	Countries map[string][]Destination `json:"countries,omitempty"`
	// Country lists that take another share of the turns than
	// DefaultCountryTurnShare (qualityprobe.yml country_lists), for no country of
	// Countries. They have a field of their own because a prober that predates
	// shares ignores it, and so never draws half of the turns of a country with
	// very many providers from such a list, which would load its sites too much.
	CountryLists map[string]CountryList `json:"country_lists,omitempty"`
	// The country sites that are not scored yet. They are never drawn in place
	// of a destination: a turn the claim marked for it loads one beside its own
	// load, with the list's turn share as the chance (url_country_check.go). A
	// prober that predates the field loads none of them.
	CountryChecks map[string]CountryList `json:"country_checks,omitempty"`
	// What every request carries. An empty UserAgent means the
	// default (see RequestProfile.orDefault).
	Profile        RequestProfile  `json:"profile"`
	UrlProbePolicy *UrlProbePolicy `json:"url_probe_policy,omitempty"`
	// Per-country probe settings (qualityprobe.yml country_settings), keyed by
	// lower-case alpha-2 country. Only a country whose settings differ from the
	// defaults is served, so a pool without any keeps its version; a prober
	// that predates the field ignores it, as it does any unknown field.
	CountrySettings map[string]CountrySettings `json:"country_settings,omitempty"`
	// The files a marked turn's download loads a part of (package download),
	// one drawn at random for each turn. They are no destinations: loading one
	// never decides an outcome. Served only when the deployment names some, so
	// a pool without any keeps its version, and a turn then makes no download.
	Downloads []download.Target `json:"downloads,omitempty"`
}

// One country's probe settings. Every field's zero value is the default.
type CountrySettings struct {
	// Nil or true: a URL that declares h3 makes its UDP (HTTP/3) legs as
	// designed. False (udp_probes: false, for a national firewall that drops
	// QUIC): a provider whose exit is in the country makes no UDP leg in any
	// family, and its URLs are judged on their HTTPS legs alone; the legs not
	// made are counted as country_disabled, never as failures.
	UdpProbes *bool `json:"udp_probes,omitempty"`
}

// One country's list with the share of turns it takes.
type CountryList struct {
	// The share of the normal turns of the country's providers drawn from the
	// list (CountryTurnShareValid).
	TurnShare    float64       `json:"turn_share"`
	Destinations []Destination `json:"destinations"`
}

// Whether share can be a country's turn share: some of the normal turns, and
// at most the default half, since the general list, the one whose outcomes are
// scored from the start, keeps at least the other half.
func CountryTurnShareValid(share float64) bool {
	return 0 < share && share <= DefaultCountryTurnShare
}

// The country's list and the share of its providers' normal turns drawn from
// it, whichever field serves it; no list has the default share, which then
// draws nothing.
func (self *Pool) CountryList(country string) ([]Destination, float64) {
	if self == nil {
		return nil, DefaultCountryTurnShare
	}
	country = strings.ToLower(strings.TrimSpace(country))
	if list, ok := self.CountryLists[country]; ok {
		return list.Destinations, list.TurnShare
	}
	return self.Countries[country], DefaultCountryTurnShare
}

// Every country site the pool serves, by country, scored or not.
func (self *Pool) CountrySites() map[string][]Destination {
	sites := map[string][]Destination{}
	if self == nil {
		return sites
	}
	maps.Copy(sites, self.Countries)
	for country, list := range self.CountryLists {
		sites[country] = list.Destinations
	}
	for country, list := range self.CountryChecks {
		sites[country] = slices.Concat(sites[country], list.Destinations)
	}
	return sites
}

// Whether the country disables UDP probes. An unknown or empty country
// disables nothing.
func (self *Pool) UdpProbesDisabled(country string) bool {
	if self == nil {
		return false
	}
	settings, ok := self.CountrySettings[strings.ToLower(strings.TrimSpace(country))]
	return ok && settings.UdpProbes != nil && !*settings.UdpProbes
}

// Reports that the server did not answer the pool endpoint
// with a pool that can be run. No alternate URLs may be fabricated; callers
// retry the catalog without reporting a negative provider result.
var ErrPoolUnavailable = errors.New("egresshealth: could not get a usable destination pool from the server")

// Fetches the server's active destination pool from url with a GET,
// authenticated with the operator secret exactly as the ingest submissions
// are, and returns it only if every destination in it can be run (see
// ValidateDestinations).
//
// A pool with one broken entry is refused whole rather than run without it.
// Running a partial pool would change the sample's composition -- a class
// short, a name missing from every run -- without anything saying so, while
// the fallback the caller takes instead, the built-in table, is always a
// well-defined measurement. The error names every entry that failed, so the
// server-side fault is one log line away.
func FetchPool(ctx context.Context, client *http.Client, url string, secret string) (*Pool, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: %w", ErrPoolUnavailable, ErrNilClient)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPoolUnavailable, err)
	}
	req.Header.Set(operatorSecretHeader, secret)

	resp, err := client.Do(req)
	if err != nil {
		// %w so a caller triaging a shutdown can still see context.Canceled.
		return nil, fmt.Errorf("%w: %w", ErrPoolUnavailable, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: status 401: the server rejected the operator secret", ErrPoolUnavailable)
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: status 404: this server has not deployed %s", ErrPoolUnavailable, PoolPath)
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%w: status %d: %s", ErrPoolUnavailable, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var pool Pool
	// Unknown fields are allowed on purpose: the server keeps per-site
	// bookkeeping (category, region, retirement) the prober has no use for,
	// and may add more without a prober release.
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPoolBytes)).Decode(&pool); err != nil {
		return nil, fmt.Errorf("%w: decoding the response: %w", ErrPoolUnavailable, err)
	}
	if err := ValidatePool(&pool); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPoolUnavailable, err)
	}
	return &pool, nil
}

// Reports why a destination list cannot be run as a
// pool, or nil. It holds a pool to the rules the built-in table's own tests
// hold it to, so a server-side mistake is refused at the prober rather than
// measured as a provider fault on every exit:
//
//   - every destination is valid on its own (see Destination.Validate);
//   - names are unique, because they are what failed_names and the server's
//     per-site failure share key on;
//   - every scored class has at least one destination, because a class absent
//     from the pool is a fault mode nobody is watching, and the blackhole
//     check has nothing to draw without connectivity.
//
// The server can use it to vet a candidate before promoting it.
func ValidateDestinations(dests []Destination) error {
	if len(dests) == 0 {
		return ErrNoDestinations
	}
	var problems []string
	seen := map[string]bool{}
	for i, d := range dests {
		if err := d.Validate(); err != nil {
			problems = append(problems, fmt.Sprintf("destination %d (%q): %s", i, d.Name, err))
			continue
		}
		if seen[d.Name] {
			problems = append(problems, fmt.Sprintf("destination %d repeats the name %q", i, d.Name))
			continue
		}
		seen[d.Name] = true
	}
	if 0 < len(problems) {
		return errors.New("the pool cannot be run: " + strings.Join(problems, "; "))
	}
	return nil
}

// The country's sites that are not scored yet, and the share of its providers'
// marked turns that load one of them; no list draws nothing.
func (self *Pool) CountryCheckList(country string) ([]Destination, float64) {
	if self == nil {
		return nil, 0
	}
	list := self.CountryChecks[strings.ToLower(strings.TrimSpace(country))]
	return list.Destinations, list.TurnShare
}

// Whether a country key is one the prober matches a provider's country to: a
// lower-case ISO 3166-1 alpha-2 code.
func CountryCodeValid(country string) bool {
	return len(country) == 2 && 'a' <= country[0] && country[0] <= 'z' && 'a' <= country[1] && country[1] <= 'z'
}

// Validates independent country catalogs and prevents global targets from
// being relabeled country-specific. Missing country coverage stays explicit.
func ValidatePool(pool *Pool) error {
	if pool != nil && pool.UrlProbePolicy != nil {
		if err := pool.UrlProbePolicy.Validate(); err != nil {
			return err
		}
	}
	if pool == nil {
		return ErrNoDestinations
	}
	if err := ValidateDestinations(pool.Destinations); err != nil {
		return err
	}
	for country := range pool.CountrySettings {
		if !CountryCodeValid(country) {
			return fmt.Errorf("country settings key %q must be a lower-case two-letter code", country)
		}
	}
	if err := download.ValidateTargets(pool.Downloads); err != nil {
		return err
	}
	hosts := map[string]bool{}
	names := map[string]bool{}
	for _, destination := range pool.Destinations {
		u, _ := url.Parse(destination.Url)
		hosts[strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")] = true
		names[destination.Name] = true
	}
	for country, list := range pool.CountryLists {
		if _, twice := pool.Countries[country]; twice {
			return fmt.Errorf("country %s has two lists", country)
		}
		if !CountryTurnShareValid(list.TurnShare) {
			return fmt.Errorf("country %s: turn_share %v must be above 0 and at most %v", country, list.TurnShare, DefaultCountryTurnShare)
		}
	}
	for country, list := range pool.CountryChecks {
		if !CountryTurnShareValid(list.TurnShare) {
			return fmt.Errorf("country %s: turn_share %v of its unscored sites must be above 0 and at most %v", country, list.TurnShare, DefaultCountryTurnShare)
		}
		scored, _ := pool.CountryList(country)
		for _, destination := range list.Destinations {
			if slices.ContainsFunc(scored, func(other Destination) bool { return other.Name == destination.Name }) {
				return fmt.Errorf("country %s: %q is both scored and not", country, destination.Name)
			}
		}
	}
	for country, destinations := range pool.CountrySites() {
		if len(country) != 2 || country[0] < 'a' || country[0] > 'z' || country[1] < 'a' || country[1] > 'z' {
			return errors.New("country catalog key must be a lower-case two-letter code")
		}
		if len(destinations) == 0 {
			continue
		}
		if err := ValidateDestinations(destinations); err != nil {
			return fmt.Errorf("country %s: %w", country, err)
		}
		for _, destination := range destinations {
			u, _ := url.Parse(destination.Url)
			if names[destination.Name] || hosts[strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")] {
				return fmt.Errorf("country %s overlaps the general catalog", country)
			}
		}
	}
	return nil
}

// Reports why one destination cannot be loaded as declared, or nil.
//
// Every rule here is one the built-in table is already held to by its tests,
// restated for data that arrives over the network:
//
//   - a name, and a class that is one of Classes;
//   - an https url on the default port. Plaintext could be forged by the very
//     provider under test, and the tunnel refuses it anyway; another port
//     would fall outside the confinement self-check, which dials 443;
//   - a coherent success contract: ExpectStatus names a 2xx or 3xx (a 4xx is
//     a refusal and must stay a failure), ExpectBody and ExpectReachable name
//     none (it would be ignored), and ExpectReachable -- the weakest contract
//     -- stays confined to the site class;
//   - a body check it can run, and one where a status line and some bytes are
//     not evidence: every dns destination verifies its answer, and every
//     connectivity destination that reads a body verifies it, because those
//     are the endpoints a captive portal imitates;
//   - no negative byte cap (zero means MaxBodyBytes, and anything above the
//     ceiling is clamped to it, never honoured);
//   - incompatible places the prober can match: a lower-case alpha-2 country,
//     with or without a region. A place it could not match would silently
//     charge that place's exits with a site known not to work there;
//   - at least one IP family: ipv4: false names a URL with no usable A record,
//     which only an ipv6: true URL can be.
func (self Destination) Validate() error {
	if strings.TrimSpace(self.Name) == "" {
		return errors.New("no name")
	}
	known := false
	for _, c := range Classes {
		if self.Class == c {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("class %q is not one of %v", self.Class, Classes)
	}

	u, err := url.Parse(self.Url)
	if err != nil {
		return fmt.Errorf("url %q does not parse: %w", self.Url, err)
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("url %q is not an https url with a host", self.Url)
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("url %q is on port %s; only 443 is covered by the confinement self-check", self.Url, port)
	}

	switch self.Expect {
	case ExpectBody:
		if self.Status != 0 {
			return fmt.Errorf("expect %q declares status %d, which it would ignore", self.Expect, self.Status)
		}
	case ExpectStatus:
		if self.Status < 200 || 400 <= self.Status {
			return fmt.Errorf("expect %q must name a 2xx or 3xx status (got %d)", self.Expect, self.Status)
		}
	case ExpectReachable:
		if self.Status != 0 {
			return fmt.Errorf("expect %q declares status %d, which it would ignore", self.Expect, self.Status)
		}
		if self.Class != ClassSite {
			return fmt.Errorf("expect %q is confined to class %q", self.Expect, ClassSite)
		}
	default:
		return fmt.Errorf("unknown expect %d", self.Expect)
	}

	if err := self.Verify.valid(); err != nil {
		return err
	}
	if self.Class == ClassDns && self.Verify.Kind != BodyCheckDnsJson {
		return fmt.Errorf("a dns destination must verify its answer with %q; a portal answers 200 with a body too", BodyCheckDnsJson)
	}
	if self.Class == ClassConnectivity && self.Expect == ExpectBody && self.Verify.Kind == "" {
		return errors.New("a connectivity destination that reads a body must verify it; these are the endpoints a captive portal imitates")
	}
	if self.MaxBytes < 0 {
		return fmt.Errorf("negative max_bytes %d", self.MaxBytes)
	}
	if !self.ServesIpv4() && !self.ServesIpv6() {
		return errors.New("ipv4: false without ipv6: true serves the probe over no IP family")
	}
	for _, place := range self.Incompatible {
		if err := place.valid(); err != nil {
			return err
		}
	}
	return nil
}

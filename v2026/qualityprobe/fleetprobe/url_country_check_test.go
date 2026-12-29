package fleetprobe

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
)

// A tunnel whose provider swallows every request, or fails it at once.
type countryCheckTunnel struct {
	*fakeTunnel
	err    error
	panics bool
	calls  []string
}

func (self *countryCheckTunnel) HttpClientForHosts(timeout time.Duration, hosts []string) *http.Client {
	self.hosts = hosts
	return &http.Client{Transport: self}
}

func (self *countryCheckTunnel) RoundTrip(request *http.Request) (*http.Response, error) {
	self.calls = append(self.calls, request.URL.Hostname())
	if self.panics {
		panic("synthetic")
	}
	if self.err != nil {
		return nil, self.err
	}
	<-request.Context().Done()
	return nil, request.Context().Err()
}

func countryCheckPool(share float64) *egresshealth.Pool {
	pool := *smallPool()
	pool.CountryChecks = map[string]egresshealth.CountryList{"de": {TurnShare: share, Destinations: []egresshealth.Destination{
		{Name: "de-one", Url: "https://de-one.example/", Class: egresshealth.ClassSite},
		{Name: "de-two", Url: "https://de-two.example/", Class: egresshealth.ClassSite},
		{Name: "de-not-here", Url: "https://de-three.example/", Class: egresshealth.ClassSite, Incompatible: []egresshealth.Place{{Country: "de"}}},
	}}}
	return &pool
}

func countryCheckTurnOptions() egresshealth.Options {
	options := EgressHealthOptions(45*time.Second, false)
	options.UrlProbe = true
	return options
}

// The list's share of the marked turns makes a check, each compatible site as
// often as the other, and a country without sites on probation makes none.
func TestCountryCheckDraw(t *testing.T) {
	const turns = 4000
	rng := rand.New(rand.NewPCG(7, 0))
	drawn := map[string]int{}
	for range turns {
		if check := newUrlProbeCountryCheck(countryCheckPool(0.3), egresshealth.Place{Country: "de"}, egresshealth.IpFamilyV4Only, DefaultUrlProbeCountryCheckSettings(), rng); check != nil {
			drawn[check.destination.Name]++
		}
		if check := newUrlProbeCountryCheck(countryCheckPool(0.3), egresshealth.Place{Country: "fr"}, egresshealth.IpFamilyV4Only, DefaultUrlProbeCountryCheckSettings(), rng); check != nil {
			t.Fatalf("a country without a list drew %s", check.destination.Name)
		}
	}
	// 0.03 of the turns is over four standard deviations
	for _, name := range []string{"de-one", "de-two"} {
		if got := float64(drawn[name]) / turns; got < 0.12 || 0.18 < got {
			t.Errorf("%s in %.3f of the turns, want about 0.15", name, got)
		}
	}
	if len(drawn) != 2 {
		t.Errorf("drawn %v, want the two compatible sites alone", drawn)
	}
}

// Whatever becomes of the country check, the general result arrives as it was,
// and in time: a site that swallows the load is recorded as failed at the
// check's own limit, and a turn or a tunnel that ends meanwhile records nothing.
func TestCountryCheckLeavesTheGeneralResultAlone(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(tunnel *countryCheckTunnel, result *egresshealth.Result)
		// what is left of the turn's budget; 0 is enough
		left time.Duration
		// the turn ends while the load hangs
		endAfter time.Duration
		// the check meets a turn without its path, which it needs first
		noPath   bool
		calls    int
		recorded bool
	}{
		{name: "the site swallows the load", calls: 1, recorded: true},
		{name: "after a general failure too", change: func(_ *countryCheckTunnel, result *egresshealth.Result) { result.OkCount = 0 }, calls: 1, recorded: true},
		{name: "the site refuses at once", change: func(tunnel *countryCheckTunnel, _ *egresshealth.Result) { tunnel.err = errors.New("reset") }, calls: 1, recorded: true},
		{name: "the load panics", change: func(tunnel *countryCheckTunnel, _ *egresshealth.Result) { tunnel.panics = true }, calls: 1},
		{name: "the check itself panics", noPath: true},
		{name: "the turn ends during the load", endAfter: time.Second, calls: 1},
		{name: "the tunnel is gone", change: func(tunnel *countryCheckTunnel, _ *egresshealth.Result) {
			tunnel.err = errors.New("reset")
			tunnel.lose(errors.New("gone"))
		}, calls: 1},
		{name: "no time left", left: time.Second},
		{name: "a security recheck", change: func(_ *countryCheckTunnel, result *egresshealth.Result) {
			result.UrlSource = egresshealth.UrlSourceSecurityRecheck
		}},
		{name: "a post-quantum turn", change: func(_ *countryCheckTunnel, result *egresshealth.Result) {
			result.UrlSource = egresshealth.UrlSourceGeneralPostQuantum
		}},
		{name: "a scored country draw", change: func(_ *countryCheckTunnel, result *egresshealth.Result) { result.UrlSource = "country" }},
		{name: "a general load that was not measured", change: func(_ *countryCheckTunnel, result *egresshealth.Result) { result.OkCount, result.Total = 0, 0 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lost, lose := context.WithCancelCause(context.Background())
				tunnel := &countryCheckTunnel{fakeTunnel: &fakeTunnel{lost: lost, lose: lose}}
				defer tunnel.Close()
				result := passedUrlResult()
				result.UrlSource = "general"
				result.UrlProbeEvidence.MeasuredAt = time.Now()
				if c.change != nil {
					c.change(tunnel, result)
				}
				check := newUrlProbeCountryCheck(countryCheckPool(0.5), egresshealth.Place{Country: "de"}, egresshealth.IpFamilyV4Only, DefaultUrlProbeCountryCheckSettings(), rand.New(rand.NewPCG(1, 0)))
				for seed := uint64(2); check == nil; seed++ {
					check = newUrlProbeCountryCheck(countryCheckPool(0.5), egresshealth.Place{Country: "de"}, egresshealth.IpFamilyV4Only, DefaultUrlProbeCountryCheckSettings(), rand.New(rand.NewPCG(seed, 0)))
				}
				path, err := openProbePath(t.Context(), func(context.Context) (probeTunnel, error) { return tunnel, nil }, check.hosts(), time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				options := countryCheckTurnOptions()
				limit := check.settings.Timeout
				left := c.left
				if left == 0 {
					left = limit
				}
				before := *result
				evidenceBefore := *result.UrlProbeEvidence
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if 0 < c.endAfter {
					time.AfterFunc(c.endAfter, cancel)
				}
				if c.noPath {
					path = nil
				}
				startTime := time.Now()
				check.measure(ctx, path, result, options, startTime.Add(left))
				if elapsed := time.Since(startTime); limit < elapsed {
					t.Errorf("held the turn for %s of %s", elapsed, limit)
				}
				if len(tunnel.calls) != c.calls {
					t.Errorf("%d loads %q, want %d", len(tunnel.calls), tunnel.calls, c.calls)
				}
				recorded := result.UrlProbeEvidence.CountryCheck
				if (recorded != nil) != c.recorded {
					t.Fatalf("recorded %+v, want a check: %t", recorded, c.recorded)
				}
				if recorded != nil && (recorded.OkCount != 0 || recorded.TotalCount != 1 || recorded.HttpsOk() || recorded.Evidence.Destination.Name != check.destination.Name) {
					t.Errorf("recorded %+v, want one failed load of %s", recorded, check.destination.Name)
				}
				after := *result.UrlProbeEvidence
				after.CountryCheck = nil
				if !reflect.DeepEqual(after, evidenceBefore) {
					t.Errorf("the general evidence changed: %+v, was %+v", after, evidenceBefore)
				}
				result.UrlProbeEvidence, before.UrlProbeEvidence = nil, nil
				if !reflect.DeepEqual(*result, before) {
					t.Errorf("the general result changed: %+v, was %+v", *result, before)
				}
			})
		})
	}
}

// A check never holds its turn longer than its bound, and the bound never falls
// between its legs: whatever the site declares and the provider carries, it makes
// at most one leg after its IPv4 HTTPS leg, and two legs fit. A load that could
// make both is drawn for each in turn, so both are measured.
func TestCountryCheckLegsFitItsTime(t *testing.T) {
	settings := DefaultUrlProbeCountryCheckSettings()
	if settings.Timeout != 10*time.Second || settings.Timeout <= 2*settings.RequestTimeout {
		t.Fatalf("two legs of %s don't fit in %s", settings.RequestTimeout, settings.Timeout)
	}
	turn := countryCheckTurnOptions()
	if turn.RunBudget(1) < 4*settings.Timeout {
		t.Fatalf("a check of up to %s is not small beside a turn's %s", settings.Timeout, turn.RunBudget(1))
	}
	rng := rand.New(rand.NewPCG(3, 0))
	for _, c := range []struct {
		h3, ipv6, udpOff   bool
		ipFamily           egresshealth.IpFamily
		madeH3, madeIpv6   bool
		eitherOfTwoIsDrawn bool
	}{
		{ipFamily: egresshealth.IpFamilyDualstack},
		{h3: true, ipFamily: egresshealth.IpFamilyV4Only, madeH3: true},
		{h3: true, ipFamily: egresshealth.IpFamilyDualstack, madeH3: true},
		{ipv6: true, ipFamily: egresshealth.IpFamilyV4Only},
		{ipv6: true, ipFamily: egresshealth.IpFamilyDualstack, madeIpv6: true},
		{h3: true, ipv6: true, ipFamily: egresshealth.IpFamilyV4Only, madeH3: true},
		{h3: true, ipv6: true, ipFamily: egresshealth.IpFamilyDualstack, madeH3: true, madeIpv6: true, eitherOfTwoIsDrawn: true},
		{h3: true, ipv6: true, udpOff: true, ipFamily: egresshealth.IpFamilyDualstack, madeIpv6: true},
	} {
		pool := *smallPool()
		pool.CountryChecks = map[string]egresshealth.CountryList{"de": {TurnShare: 0.5, Destinations: []egresshealth.Destination{
			{Name: "de-one", Url: "https://de-one.example/", Class: egresshealth.ClassSite, H3: c.h3, Ipv6: c.ipv6},
		}}}
		if c.udpOff {
			off := false
			pool.CountrySettings = map[string]egresshealth.CountrySettings{"de": {UdpProbes: &off}}
		}
		h3, ipv6 := 0, 0
		for range 400 {
			check := newUrlProbeCountryCheck(&pool, egresshealth.Place{Country: "de"}, c.ipFamily, settings, rng)
			if check == nil {
				continue
			}
			turn := countryCheckTurnOptions()
			turn.ProviderIpFamily, turn.UdpProbesDisabled = c.ipFamily, c.udpOff
			options := check.options(turn)
			if options.Budget != settings.Timeout || options.PerRequestTimeout != settings.RequestTimeout {
				t.Fatalf("%+v: bounds %s and %s", c, options.Budget, options.PerRequestTimeout)
			}
			legH3 := check.destination.H3 && !options.UdpProbesDisabled
			legIpv6 := check.destination.ServesIpv6() && options.ProviderIpFamily.Ipv6()
			if legH3 && legIpv6 {
				t.Fatalf("%+v: a check with two later legs", c)
			}
			if legH3 {
				h3 += 1
			}
			if legIpv6 {
				ipv6 += 1
			}
		}
		if (0 < h3) != c.madeH3 || (0 < ipv6) != c.madeIpv6 {
			t.Errorf("%+v: %d checks with HTTP/3 and %d with IPv6", c, h3, ipv6)
		}
		if c.eitherOfTwoIsDrawn && (h3 < 60 || ipv6 < 60) {
			t.Errorf("%d checks with HTTP/3 and %d with IPv6, want about as many of each", h3, ipv6)
		}
	}
}

// The claim's mark reaches the prober, and only a marked turn, that makes neither
// a full test nor a post-quantum session, may dial a site on probation.
func TestCountryCheckTurnReachesTheTunnel(t *testing.T) {
	providers := ProvidersFromDue([]ingest.DueProvider{{ClientId: "a", CountryCheck: true}, {ClientId: "b"}})
	if !providers[0].CountryCheck || providers[1].CountryCheck {
		t.Fatalf("marks %+v", providers)
	}
	hosts := (&urlProbeCountryCheck{destination: egresshealth.Destination{Url: "https://de-one.example/path"}}).hosts()
	if !slices.Equal(hosts, []string{"de-one.example"}) {
		t.Fatalf("hosts %q", hosts)
	}
}

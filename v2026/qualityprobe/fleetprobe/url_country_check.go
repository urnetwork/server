// This file is the country check of a URL turn the claim marked for it
// (prober.Provider.CountryCheck): one load of a site of the provider's country
// that is not scored yet. It rides the turn's own tunnel, after the general
// load's result is fixed, whether that load passed or failed: a site tried only
// where the general load passed would look better than it is. It opens no tunnel
// and never changes the turn's outcome.
//
// It has at most one leg after its IPv4 HTTPS leg, over HTTP/3 or over IPv6, so
// that its legs always fit in its time. A load whose later leg the clock cut off
// is not measured, so a bound that could fall between the legs would lose the
// good loads of just the sites whose later legs are slow.
package fleetprobe

import (
	"context"
	"log"
	"math/rand/v2"
	"net/url"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The tunables of the country check.
type UrlProbeCountryCheckSettings struct {
	// The longest each leg of the load takes. A provider that swallows it holds
	// the turn's tunnel this long for a check that is not scored, so it is
	// shorter than the general load's.
	RequestTimeout time.Duration
	// The longest the whole check holds the turn: its two legs and the moments
	// around them.
	Timeout time.Duration
}

func DefaultUrlProbeCountryCheckSettings() *UrlProbeCountryCheckSettings {
	return &UrlProbeCountryCheckSettings{
		RequestTimeout: 4500 * time.Millisecond,
		Timeout:        10 * time.Second,
	}
}

type urlProbeCountryCheck struct {
	settings    *UrlProbeCountryCheckSettings
	destination egresshealth.Destination
	// of a site and a provider that could make both later legs, the one drawn;
	// otherwise the one they can make, if any, is made
	onlyH3   bool
	onlyIpv6 bool
}

// Draws the turn's country check before the tunnel opens, since the site's host
// joins the hosts the tunnel may dial: with the list's turn share as the chance,
// one of its sites that can be loaded from place. Nil when the turn makes none.
func newUrlProbeCountryCheck(pool *egresshealth.Pool, place egresshealth.Place, ipFamily egresshealth.IpFamily, settings *UrlProbeCountryCheckSettings, rng *rand.Rand) *urlProbeCountryCheck {
	destinations, share := pool.CountryCheckList(place.Country)
	if share <= rng.Float64() {
		return nil
	}
	compatible := []egresshealth.Destination{}
	for _, destination := range destinations {
		if !destination.IncompatibleWith(place) && destination.ServesIpv4() {
			compatible = append(compatible, destination)
		}
	}
	if len(compatible) == 0 {
		return nil
	}
	check := &urlProbeCountryCheck{settings: settings, destination: compatible[rng.IntN(len(compatible))]}
	if check.destination.H3 && !pool.UdpProbesDisabled(place.Country) && check.destination.ServesIpv6() && ipFamily.Ipv6() {
		check.onlyIpv6 = rng.IntN(2) == 0
		check.onlyH3 = !check.onlyIpv6
	}
	return check
}

func (self *urlProbeCountryCheck) hosts() []string {
	u, err := url.Parse(self.destination.Url)
	if err != nil {
		return nil
	}
	return []string{u.Hostname()}
}

// The options of the load: the turn's own, for this one site, once, in the
// tunnel as it is. A panic of the load ends the load alone.
func (self *urlProbeCountryCheck) options(opts egresshealth.Options) egresshealth.Options {
	opts.Destinations = []egresshealth.Destination{self.destination}
	opts.CountryDestinations = nil
	opts.SecurityDestinations = nil
	opts.E2e = nil
	opts.Path = nil
	opts.LoadAttempts = 1
	opts.PerRequestTimeout = min(self.settings.RequestTimeout, opts.PerRequestTimeout)
	opts.ColdStartTimeout = opts.PerRequestTimeout
	opts.Budget = self.settings.Timeout
	opts.ContainPanic = true
	if self.onlyH3 {
		opts.ProviderIpFamily = egresshealth.IpFamilyV4Only
	}
	if self.onlyIpv6 {
		opts.UdpProbesDisabled = true
	}
	return opts
}

// Adds the country check to the turn's evidence. Only a measured general load is
// compared with one; a security recheck and a post-quantum turn are none. A turn
// too near its deadline, one that ends meanwhile, a tunnel that is gone and a
// panic leave the evidence as it was: nothing was learned about the site.
func (self *urlProbeCountryCheck) measure(ctx context.Context, path *probePath, result *egresshealth.Result, turnOptions egresshealth.Options, deadline time.Time) {
	if result == nil || result.UrlProbeEvidence == nil || result.Total != 1 || !egresshealth.UrlSourceGeneralDraw(result.UrlSource) {
		return
	}
	if time.Until(deadline) < self.settings.Timeout {
		return
	}
	// the turn's outcome is complete and waits for its caller
	defer func() {
		if r := recover(); r != nil {
			log.Printf("fleetprobe: a country check of %s panicked: %v", self.destination.Name, r)
		}
	}()
	opts := self.options(turnOptions)
	client, lost := path.Current()
	check, err := egresshealth.Check(ctx, client, opts)
	if err != nil || check == nil || check.Total != 1 || check.UrlProbeEvidence == nil {
		return
	}
	evidence := &egresshealth.UrlProbeCountryCheckEvidence{
		OkCount:    check.OkCount,
		TotalCount: check.Total,
		TlsFailure: check.TlsAuthenticationFailure,
		Evidence:   check.UrlProbeEvidence,
	}
	if !evidence.HttpsOk() && (ctx.Err() != nil || lost.Err() != nil || egresshealth.ProviderPathUnavailable(client)) {
		return
	}
	result.UrlProbeEvidence.CountryCheck = evidence
}

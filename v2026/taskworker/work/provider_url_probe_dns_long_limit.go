// Whether a lookup that fails at the URL turns' DNS limit would have been
// answered by a longer one: a small share of the turns lets the lookup run on
// and counts when its answer came. It only records: no outcome, evidence or
// latency of a turn changes (providertunnel.UrlDnsLongLimit).
//
// The answer, by country, once enough turns are counted:
//
//	sum by (country) (increase(urnetwork_url_probe_dns_long_limit_total{outcome=~"within_6s|within_7s|within_8s|within_10s"}[7d]))
//	/ sum by (country) (increase(urnetwork_url_probe_dns_long_limit_total{outcome!~"within_5s|canceled"}[7d]))
//
// is the share of the failing lookups that the longer limit would answer. It
// is an upper bound of the turns that would pass: their connect, tls and
// response still follow. Near zero, the limit is not what fails them; the
// outcome's steps say how long a limit would have to be.
//
// The observation ends by itself at EndTime. Delete this file, its use in
// runFull and providertunnel.UrlDnsLongLimit after that.
package work

import (
	"math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/providertunnel"
)

type providerUrlProbeDnsLongLimitSettings struct {
	// The observation runs from StartTime until EndTime.
	StartTime time.Time
	EndTime   time.Time
	// The longer limit, from the start of a turn's first DNS phase.
	Limit time.Duration
	// The share of turns that observe it. A turn whose lookup fails at the
	// ordinary limit keeps its worker and tunnel up to Limit less that limit
	// longer; every other turn costs nothing.
	TurnShare float64
}

// One turn in fifty, for two weeks.
func defaultProviderUrlProbeDnsLongLimitSettings() *providerUrlProbeDnsLongLimitSettings {
	return &providerUrlProbeDnsLongLimitSettings{
		StartTime: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
		EndTime:   time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC),
		Limit:     10 * time.Second,
		TurnShare: 0.02,
	}
}

var urlProbeDnsLongLimit = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_dns_long_limit_total",
	Help: "First DNS phases of the URL turns that observed a longer limit (one in fifty, 2026-12-28 to 2027-01-11), by the country of the provider's claim (other for a country without a site list of its own) and what ten seconds would have changed: within_5s (resolved within the limit every turn has); within_6s, within_7s, within_8s, within_10s (failed at the limit of five seconds, and its answer came by then); unanswered (failed at the limit, and no answer came in ten seconds); failed_early (every wave failed before the limit); canceled (the turn was, which says nothing of a limit). Recorded only: each turn's outcome is that of the five-second limit",
}, []string{"country", "outcome"})

func init() {
	prometheus.MustRegister(urlProbeDnsLongLimit)
}

// The label of every country without a site list of its own, so that the
// series stay as few as the lists.
const urlProbeDnsLongLimitOtherCountry = "other"

// The outcome label of an observed phase: its answer's time in steps, or how
// it ended without one.
func urlProbeDnsLongLimitOutcomeLabel(result providertunnel.UrlDnsLongLimitResult) string {
	switch result.Outcome {
	case providertunnel.UrlDnsLongLimitInTime:
		return "within_5s"
	case providertunnel.UrlDnsLongLimitLate:
		switch {
		case result.Elapsed <= 6*time.Second:
			return "within_6s"
		case result.Elapsed <= 7*time.Second:
			return "within_7s"
		case result.Elapsed <= 8*time.Second:
			return "within_8s"
		}
		return "within_10s"
	default:
		return string(result.Outcome)
	}
}

// The observation of one claimed URL turn at now, nil for a turn outside the
// observation or its sample (draw, uniform in [0, 1)). A post-quantum turn is
// left out: it holds its first lookup for the session's seal on a limit of its
// own.
func (self *providerUrlProbeDnsLongLimitSettings) turn(now time.Time, provider ingest.DueProvider, pool *egresshealth.Pool, draw float64) *providertunnel.UrlDnsLongLimit {
	if now.Before(self.StartTime) || !now.Before(self.EndTime) || provider.PostQuantum || self.TurnShare <= draw {
		return nil
	}
	country := urlProbeDnsLongLimitOtherCountry
	if destinations, _ := pool.CountryList(provider.CountryCode); 0 < len(destinations) {
		country = egressProbeCountryLabel(provider.CountryCode)
	}
	return &providertunnel.UrlDnsLongLimit{
		Limit: self.Limit,
		Observe: func(result providertunnel.UrlDnsLongLimitResult) {
			urlProbeDnsLongLimit.WithLabelValues(country, urlProbeDnsLongLimitOutcomeLabel(result)).Inc()
		},
	}
}

// The observation of a URL turn now claimed, by the default settings.
func newProviderUrlProbeDnsLongLimit(provider ingest.DueProvider, pool *egresshealth.Pool) *providertunnel.UrlDnsLongLimit {
	return defaultProviderUrlProbeDnsLongLimitSettings().turn(time.Now(), provider, pool, rand.Float64())
}

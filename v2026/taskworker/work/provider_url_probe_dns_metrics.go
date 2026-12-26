// Which resolver servers the URL turns' DNS phases tried, and how each
// attempt ended, by the provider's country: where one resolver fails and the
// others do not, and which one answers (egresshealth url_dns.go). The stored
// evidence keeps the rest of each attempt: how far it got, and when.
//
// Cardinality is bounded by fixed vocabularies, with no provider in them: the
// country's (egressProbeCountryLabel), the addresses of connect's default DNS
// over HTTPS servers with three words for every other resolver, the
// outcomes, and three words for how an answer's tls connection was made. A
// country costs about as many series as it does in
// urnetwork_egress_probe_health_checks_by_country_total.
package work

import (
	"net/netip"
	"net/url"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The resolver label's values that are no server's address.
const (
	// a server asked over plain DNS: the regional resolvers of the provider's
	// country, raced with the tunnel's own
	urlProbeDnsResolverPlain = "plain"
	// a DNS over HTTPS server that is none of connect's defaults
	urlProbeDnsResolverOther = "other"
	// a phase that tried no server
	urlProbeDnsResolverNone = "none"
)

// The outcome label of an outcome outside its vocabulary.
const urlProbeDnsOutcomeOther = "other"

// The tls label of an attempt that is no answer over DNS over HTTPS on a tls
// connection the resolver reported: a failed or beaten attempt, a plain DNS
// server, a phase that tried none.
const urlProbeDnsTlsNone = "none"

var urlProbeDnsAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_dns_attempts_total",
	Help: "Resolver servers tried by the DNS phases of the measured legs of acknowledged URL loads, by the country of the provider's claim, the server (resolver: the address of a default DNS over HTTPS server; plain is any server asked over plain DNS, other any other, and none a phase that tried none, counted once under the phase's own outcome: answer is the tunnel's cached one, timeout a phase that ended before any server was asked, as for a route to the provider) and the attempt's outcome: answer (its answer is the one the load used), empty (it replied, and the name has no address), timeout (the wave that asked it ended unanswered), beaten (another server answered first), reset (its connection was reset before it sent a byte), unsent (the tunnel took none of the packets to it), error (its wave gave up on it before the deadline), canceled (the request was). An attempt is read from the tunnel's own packets, so it is what came back through the provider. tls says how the connection that delivered an answer over DNS over HTTPS was made: name (its handshake carried the name the server's operator serves DoH under), address (no name, verified against the address: the retry connect makes when the named handshake ended before the server's hello), none (every other attempt)",
}, []string{"country", "resolver", "outcome", "tls"})

func init() {
	prometheus.MustRegister(urlProbeDnsAttempts)
}

// The outcomes an attempt, or a phase that tried no server, is counted under.
var urlProbeDnsOutcomes = []string{
	qualityprobe.UrlDnsAttemptAnswer, qualityprobe.UrlDnsAttemptEmpty, qualityprobe.UrlDnsAttemptTimeout,
	qualityprobe.UrlDnsAttemptBeaten, qualityprobe.UrlDnsAttemptReset, qualityprobe.UrlDnsAttemptUnsent,
	qualityprobe.UrlDnsAttemptError, qualityprobe.UrlDnsAttemptCanceled,
	qualityprobe.UrlDnsOutcomeAnswer, qualityprobe.UrlDnsOutcomeAuthoritativeEmpty, qualityprobe.UrlDnsOutcomeTimeout,
	qualityprobe.UrlDnsOutcomeUnanswered, qualityprobe.UrlDnsOutcomeCanceled,
}

// The addresses of connect's default DNS over HTTPS servers, the ones every
// tunnel without an override asks.
var urlProbeDnsResolvers = sync.OnceValue(func() map[string]bool {
	settings := connect.DefaultDnsResolverSettings()
	serverNames := map[string]bool{}
	for _, dohUrl := range slices.Concat(settings.RemoteDohUrlsIpv4, settings.RemoteDohUrlsIpv6) {
		if parsed, err := url.Parse(dohUrl); err == nil {
			if addr, err := netip.ParseAddr(parsed.Hostname()); err == nil {
				serverNames[addr.Unmap().String()] = true
			}
		}
	}
	return serverNames
})

func urlProbeDnsResolverLabel(attempt qualityprobe.UrlDnsAttempt) string {
	switch {
	case attempt.Plain:
		return urlProbeDnsResolverPlain
	case urlProbeDnsResolvers()[attempt.Server]:
		return attempt.Server
	default:
		return urlProbeDnsResolverOther
	}
}

func urlProbeDnsTlsLabel(attempt qualityprobe.UrlDnsAttempt) string {
	switch attempt.Tls {
	case qualityprobe.UrlDnsTlsName, qualityprobe.UrlDnsTlsAddress:
		return attempt.Tls
	default:
		return urlProbeDnsTlsNone
	}
}

func urlProbeDnsOutcomeLabel(outcome string) string {
	if slices.Contains(urlProbeDnsOutcomes, outcome) {
		return outcome
	}
	return urlProbeDnsOutcomeOther
}

// Counts the DNS attempts of every measured leg of an acknowledged turn under
// country(), which is asked only when there is one. A leg that was not
// measured, its tunnel gone or its contract not acquired, says nothing about a
// resolver; a canary's does.
func observeUrlProbeDnsAttempts(result *egresshealth.Result, country func() string) {
	if result == nil {
		return
	}
	observe := func(leg *egresshealth.CheckResult) {
		if leg == nil || leg.NotMeasured || leg.Dns == nil {
			return
		}
		if len(leg.Dns.Attempts) == 0 {
			urlProbeDnsAttempts.WithLabelValues(country(), urlProbeDnsResolverNone, urlProbeDnsOutcomeLabel(leg.Dns.Outcome), urlProbeDnsTlsNone).Inc()
		}
		for _, attempt := range leg.Dns.Attempts {
			urlProbeDnsAttempts.WithLabelValues(country(), urlProbeDnsResolverLabel(attempt), urlProbeDnsOutcomeLabel(attempt.Outcome), urlProbeDnsTlsLabel(attempt)).Inc()
		}
	}
	for i := range result.Checks {
		check := &result.Checks[i]
		observe(check)
		observe(check.H3)
		if check.Ipv6 != nil {
			observe(check.Ipv6)
			observe(check.Ipv6.H3)
		}
	}
}

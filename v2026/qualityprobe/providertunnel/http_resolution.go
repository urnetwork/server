// Provider URL resolution is an explicit bounded phase before target sockets.
package providertunnel

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe"
)

// One lookup of a record type and name: the answer, and whether it is
// authoritative (connect DohCache.QueryResult).
type providerUrlQuery = func(ctx context.Context, recordType string, host string) ([]netip.Addr, bool)

// Each independent tunnel supplies its own cache and socket dialer. A URL
// probe request resolves and dials one IP family, its grant's
// (providerUrlProbeTarget): the A record and IPv4 addresses for 4, the AAAA
// record and IPv6 addresses for 6, never the other family's. Every other
// request resolves IPv4 alone, as before families were probed. This does not
// change general Connect resolution.
type providerUrlResolver struct {
	waitRoute func(context.Context) error
	// The lookups of the tunnel's own resolver, and whether it asks its
	// servers over plain DNS rather than DNS over HTTPS.
	query      providerUrlQuery
	queryPlain bool
	// The servers that delivered query's DNS over HTTPS answers, nil when not
	// observed, and the tunnel's packets to its resolvers' servers, nil when
	// not observed: the evidence of a request's DNS phase (url_dns.go).
	answers *providerUrlDnsAnswers
	dnsWire *providerDnsWire
	// A resolver whose lookups race query's, nil for none
	// (providerDnsResolvers).
	race                *providerUrlDnsRace
	dial                func(context.Context, string, string, []netip.Addr) (net.Conn, error)
	observations        *DnsObservations
	pathState           func() dnsPathState
	routeState          func() dnsRouteSnapshot
	contractUnavailable func() bool
	// The URL-probe address policy, publicUrlProbeAddressFor when nil, which
	// is what production leaves it. A test of a loopback origin sets it on its
	// own tunnel's resolver.
	publicAddress func(netip.Addr, int) bool
	// The phase budgets; nil, a test's bare resolver, reads as the defaults.
	phases *providerUrlPhaseSettings
	// The tunnel's first-sends hold, shared by its every resolver; nil adds
	// nothing.
	firstSends *providerFirstSendsHold
	// The turn's observation of a longer DNS limit; nil, all but a small share
	// of turns, observes nothing.
	dnsLongLimit *UrlDnsLongLimit
}

// The resolver's phase budgets.
func (self *providerUrlResolver) phaseSettings() *providerUrlPhaseSettings {
	if self.phases == nil {
		return defaultProviderUrlPhaseSettings()
	}
	return self.phases
}

// The lookup one wave makes: the tunnel's own resolver's, raced with the
// other resolver's when there is one, their answers reported to phase.
func (self *providerUrlResolver) waveQuery(phase *providerUrlDnsPhase) providerUrlQuery {
	query := phase.observe(self.queryPlain, self.answers, self.query)
	if self.race != nil {
		query = raceProviderUrlQueries(query, phase.observe(self.race.plain, self.race.answers, self.race.query))
	}
	return query
}

// Whether a URL probe request of the family may be dialed to ip.
func (self *providerUrlResolver) addressAllowed(ip netip.Addr, ipVersion int) bool {
	if self.publicAddress != nil {
		return self.publicAddress(ip, ipVersion)
	}
	return publicUrlProbeAddressFor(ip, ipVersion)
}

// The IP family a request resolves and dials, and whether it is a scoped URL
// probe request: its grant's family, or IPv4 for any other request.
func providerUrlRequestFamily(ctx context.Context) (int, bool) {
	target, scoped := ctx.Value(providerUrlProbeKey{}).(providerUrlProbeTarget)
	if !scoped {
		return 4, false
	}
	return target.family(), true
}

// The network a URL probe request's socket is dialed on: the family-narrowed
// form of network (tcp4 or tcp6, udp4 or udp6), so the tunnel's dial admits no
// address of the other family whatever an answer held. Any other request
// keeps network.
func providerUrlDialNetwork(ctx context.Context, network string) string {
	ipVersion, scoped := providerUrlRequestFamily(ctx)
	if !scoped {
		return network
	}
	switch network {
	case "tcp", "tcp4", "tcp6":
		return "tcp" + strconv.Itoa(ipVersion)
	case "udp", "udp4", "udp6":
		return "udp" + strconv.Itoa(ipVersion)
	}
	return network
}

// Keeps the answers of one family, unmapped: IPv4 for 4, and for 6 the IPv6
// addresses that are not IPv4-mapped, which are IPv4.
func addressesOfFamily(addrs []netip.Addr, ipVersion int) []netip.Addr {
	kept := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		addr = addr.Unmap()
		if (ipVersion == 6 && addr.Is6()) || (ipVersion != 6 && addr.Is4()) {
			kept = append(kept, addr)
		}
	}
	return kept
}

// Retries resolver failures before attempting a socket. All attempts share the
// HTTP request's hard deadline; one timeout cannot consume every retry or the
// final connection allowance. Outer sampled-load retries remain independent.
func (self *providerUrlResolver) dialContext(ctx context.Context, network, address string, observation *providerHttpDialTrace) (net.Conn, error) {
	addrs, err := self.resolve(ctx, address, observation)
	if err != nil {
		return nil, err
	}
	return self.dialResolved(ctx, network, address, addrs)
}

// The bounded resolution phase alone: the answers of the request's family a
// target socket may be dialed to (providerUrlRequestFamily), through this
// tunnel's own resolver, every one public in that family when the request is
// a scoped URL probe. Only that family's record is asked for: A for IPv4,
// AAAA for IPv6. The HTTPS leg dials them over TCP and the HTTP/3 leg over
// UDP, so both legs of a URL in one family resolve the same way.
func (self *providerUrlResolver) resolve(ctx context.Context, address string, observation *providerHttpDialTrace) ([]netip.Addr, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ipVersion, scoped := providerUrlRequestFamily(ctx)
	if literal, err := netip.ParseAddr(host); err == nil {
		if scoped && !self.addressAllowed(literal, ipVersion) {
			return nil, &providerHttpStageError{stage: "policy", err: fmt.Errorf("provider URL is a literal that is not a public IPv%d address", ipVersion)}
		}
		return []netip.Addr{literal.Unmap()}, nil
	}
	recordType := "A"
	if ipVersion == 6 {
		recordType = "AAAA"
	}
	observation.observe(connect.TunDialDnsStarted)
	settings := self.phaseSettings()
	// One URL-only budget covers route waiting, all resolver waves and jitter.
	// It must never become the target TCP/TLS/body deadline. The tunnel's first
	// query is its first send, so that resolution's budget also carries the
	// tunnel's first-sends hold (providerFirstSendsHold).
	limit := settings.DnsTimeout + self.firstSends.claim()
	// A turn that observes a longer limit lets the lookups of its first phase
	// run past resolutionCtx, whose end still decides the phase
	// (UrlDnsLongLimit). For every other phase lookupsCtx is resolutionCtx.
	var longLimit *urlDnsLongLimitPhase
	if scoped {
		longLimit = self.dnsLongLimit.claim(ctx, limit)
	}
	resolutionCtx, resolutionCancel := providerUrlPhaseContext(ctx, limit)
	defer resolutionCancel()
	lookupsCtx, lookupsCancel := longLimit.lookupContext(ctx, resolutionCtx)
	defer lookupsCancel()
	waveCount := max(1, settings.DnsWaveCount)
	var addrs []netip.Addr
	var authoritative bool
	// The phase's resolver evidence, for a request that records it, however
	// the resolution returns. An answer the address policy refuses is one.
	expired := false
	phase := beginProviderUrlDnsPhase(ctx, self.dnsWire)
	defer func() {
		switch {
		case 0 < len(addrs):
			phase.finish(qualityprobe.UrlDnsOutcomeAnswer)
		case authoritative:
			phase.finish(qualityprobe.UrlDnsOutcomeAuthoritativeEmpty)
		case errors.Is(ctx.Err(), context.Canceled):
			phase.finish(qualityprobe.UrlDnsOutcomeCanceled)
		case expired || ctx.Err() != nil || resolutionCtx.Err() != nil:
			phase.finish(qualityprobe.UrlDnsOutcomeTimeout)
		default:
			// every wave was made: the last one's end
			phase.finish("")
		}
	}()
	// The phase ends at its limit, though an observed one's lookups go on. Its
	// own end above then finds it ended.
	stopAtLimit := longLimit.atLimit(resolutionCtx, func() {
		phase.finish(qualityprobe.UrlDnsOutcomeTimeout)
		observation.dnsFailed(providerUrlResolutionTimeout(host))
	})
	defer stopAtLimit()
	defer func() {
		longLimit.finish(ctx, longLimit.late(resolutionCtx), 0 < len(addrs) || authoritative)
	}()
	// the phase's limit had passed when the wave before ended, so its waves
	// are no longer the phase's
	late := false
resolution:
	for wave := 0; wave < waveCount; wave++ {
		if err := ctx.Err(); err != nil && !late {
			return nil, err
		}
		if lookupsCtx.Err() != nil {
			break
		}
		lookupTimeout := settings.DnsWaveTimeout
		if deadline, ok := ctx.Deadline(); ok {
			// Share the actual request allowance, including a cold tunnel's
			// longer establishment window. A fixed per-wave ceiling would
			// exhaust retries while that window still has usable time left.
			lookupTimeout = time.Until(deadline) / time.Duration(waveCount-wave+1)
		}
		if deadline, ok := lookupsCtx.Deadline(); ok {
			lookupTimeout = min(lookupTimeout, time.Until(deadline))
		}
		if lookupTimeout <= 0 {
			expired = true
			return nil, context.DeadlineExceeded
		}
		// Resolver-internal DoH HTTP/TCP traces must never impersonate progress
		// of the sampled website. Carry cancellation/deadline, not trace values.
		lookupCtx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
		stop := context.AfterFunc(lookupsCtx, cancel)
		if lookupsCtx.Err() != nil {
			cancel()
		}
		phase.beginWave()
		var waveStart, waveEnd time.Time
		var before, after dnsRouteSnapshot
		if self.observations != nil {
			if self.routeState != nil {
				before = self.routeState()
			}
			waveStart = time.Now()
		}
		if self.waitRoute == nil || self.waitRoute(lookupCtx) == nil {
			addrs, authoritative = self.waveQuery(phase)(lookupCtx, recordType, host)
		}
		lookupErr := lookupCtx.Err()
		waveEnd = time.Now()
		answeredLate := false
		if resolutionCtx.Err() != nil {
			if longLimit.late(resolutionCtx) {
				if 0 < len(addressesOfFamily(addrs, ipVersion)) || authoritative {
					answeredLate = true
					longLimit.answeredLate(waveEnd)
				}
				// the wave the limit cut ended at it
				if deadline, ok := resolutionCtx.Deadline(); ok && deadline.Before(waveEnd) {
					waveEnd = deadline
				}
			}
			// A late answer cannot reopen an expired phase.
			addrs, authoritative = nil, false
			lookupErr = resolutionCtx.Err()
		}
		// Snapshot before our own lookup cancellation can release a wait.
		// This exact tunnel's monotonic write fence is owned by Connect;
		// registration/admission and separate process counters cannot supply it.
		contractEvidence := 0
		if self.observations != nil && self.contractUnavailable != nil {
			contractEvidence = 2
			if self.contractUnavailable() {
				contractEvidence = 1
			}
		}
		stop()
		cancel()
		if self.observations != nil && self.routeState != nil {
			after = self.routeState()
		}
		addrs = addressesOfFamily(addrs, ipVersion)
		result := dnsUnanswered
		switch {
		case ctx.Err() != nil:
			result = dnsCanceled
		case len(addrs) != 0:
			result = dnsAnswer
		case authoritative:
			result = dnsAuthoritativeEmpty
		case errors.Is(lookupErr, context.DeadlineExceeded):
			result = dnsTimeout
		}
		phase.endWave(dnsResultOutcome(result, ctx.Err()), waveEnd)
		if self.observations != nil && !late {
			path := dnsPathUnknown
			if self.routeState != nil {
				path = after.path
			} else if self.pathState != nil {
				path = self.pathState()
			}
			self.observations.record(result, path)
			self.observations.recordRouteTiming(result, waveStart, waveEnd, before, after)
			self.observations.recordContract(result, contractEvidence, waveEnd.Sub(waveStart))
		}
		late = longLimit.late(resolutionCtx)
		if len(addrs) != 0 || authoritative || answeredLate {
			break
		}
		if wave+1 < waveCount {
			retryDelay := max(0, settings.DnsRetryDelay)
			if 0 < settings.DnsRetryJitter {
				retryDelay += time.Duration(rand.Int64N(int64(settings.DnsRetryJitter)))
			}
			select {
			case <-lookupsCtx.Done():
				if ctx.Err() != nil && !late {
					return nil, context.Cause(ctx)
				}
				break resolution
			case <-time.After(retryDelay):
			}
		}
	}
	// from here the limit cannot end a phase that resolved in time
	stopAtLimit()
	if longLimit.late(resolutionCtx) {
		// what happened to the request since its phase failed changes nothing
		return nil, providerUrlResolutionTimeout(host)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resolutionCtx.Err() != nil {
		return nil, providerUrlResolutionTimeout(host)
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "provider URL resolution exhausted", Name: host, IsNotFound: authoritative, IsTemporary: !authoritative}
	}
	if scoped {
		for _, address := range addrs {
			if !self.addressAllowed(address, ipVersion) {
				return nil, &providerHttpStageError{stage: "policy", err: errors.New("provider URL resolved to a nonpublic address")}
			}
		}
	}
	observation.observe(connect.TunDialDnsAnswered)
	return addrs, nil
}

// The failure of a DNS phase that ended at its limit.
func providerUrlResolutionTimeout(host string) error {
	return &net.DNSError{Err: "provider URL resolution timed out", Name: host, IsTimeout: true, IsTemporary: true}
}

// Races one lookup through every query and returns the first answer with
// addresses, canceling the rest. A miss is not such an answer: the race waits
// for the other queries, so one resolver's negative (a censor's NXDOMAIN, a
// server that only refers) cannot end a lookup another may still answer.
// Without addresses the result is authoritative when any query's was, so an
// authoritative negative is still not repeated at once (dialContext). Each
// query runs on its own goroutine, and the race's return cancels the rest.
func raceProviderUrlQueries(queries ...providerUrlQuery) providerUrlQuery {
	return func(ctx context.Context, recordType string, host string) ([]netip.Addr, bool) {
		raceCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type queryResult struct {
			addrs         []netip.Addr
			authoritative bool
		}
		// buffered, so a canceled query never blocks on a finished race
		queryResults := make(chan queryResult, len(queries))
		for _, query := range queries {
			go func() {
				addrs, authoritative := query(raceCtx, recordType, host)
				queryResults <- queryResult{addrs: addrs, authoritative: authoritative}
			}()
		}
		authoritative := false
		for range queries {
			result := <-queryResults
			if 0 < len(result.addrs) {
				return result.addrs, result.authoritative
			}
			authoritative = authoritative || result.authoritative
		}
		return nil, authoritative
	}
}

// Starts a fresh socket budget after DNS; it cannot extend a shorter caller
// deadline or affect the successfully returned connection's lifetime. A URL
// probe request dials on its family's network alone (providerUrlDialNetwork).
// A literal host makes no query, so its connect is the tunnel's first send
// when nothing came before it, and then carries the tunnel's first-sends hold
// (providerFirstSendsHold).
func (self *providerUrlResolver) dialResolved(ctx context.Context, network, address string, addrs []netip.Addr) (net.Conn, error) {
	dialCtx, cancel := providerUrlPhaseContext(ctx, self.phaseSettings().TcpTimeout+self.firstSends.claim())
	defer cancel()
	return self.dial(dialCtx, providerUrlDialNetwork(ctx, network), address, addrs)
}

// Package fleetprobe composes the reusable one-pass provider probes. Process
// lifetime and scheduling belong to callers: the standalone command may loop,
// while the server taskworker runs one bounded batch and persists its successor.
package fleetprobe

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/qualityprobe/bandwidth"
	"github.com/urnetwork/server/qualityprobe/egresshealth"
	"github.com/urnetwork/server/qualityprobe/prober"
	"github.com/urnetwork/server/qualityprobe/providertunnel"
)

// Returns the current certificate-pin set, already validated (see
// ValidatePins). Long-lived commands can refresh it between calls; a task
// normally supplies one snapshot. A nil source, or an empty set, pins nothing:
// every host is then verified by WebPKI.
type PinSource func() map[string][]string

// Returns the current set, or nil for a nil source.
func (self PinSource) pins() map[string][]string {
	if self == nil {
		return nil
	}
	return self()
}

// Concurrency defaults for a pass: how many providers are probed at once,
// each on its own tunnel.
//
// They are sized for tunnels that mostly wait. A run now spends most of its
// wall clock between spaced retries (minutes apart, GEOMAP §11.3) and a check
// up to about fifteen minutes when nothing answers, so a pass holds many
// tunnels open and few of them busy; at the old defaults a pass would sit idle
// on a handful of waiting tunnels. What bounds the number is memory, not CPU or
// bandwidth: every tunnel carries its own gvisor network stack, multi-client
// and transports, and a re-created tunnel briefly doubles that while the dead
// one tears down. So these are settings to calibrate against the prober
// host's memory -- measure the resident size per open tunnel, and set
// concurrency to what the host can hold -- not numbers to raise for
// throughput. Sixteen each follows the §11.3 blackhole default and keeps a
// standalone prober's full and blackhole lanes, together, near the tunnel
// count the previous defaults (4 + 32) already held.
var (
	DefaultFullConcurrency      = 16
	DefaultBlackholeConcurrency = 16
)

// Holds everything needed for one full health pass. Each network
// dependency is explicit so tests can substitute it without a provider, and a
// task can remain a small scheduling adapter.
type FullOptions struct {
	// Scheduled mode records one random URL and returns its tunnel immediately.
	UrlProbe     bool
	TunnelConfig providertunnel.Config
	// The served pin set, restricted per probe to the hosts it dials.
	Pins PinSource
	// The configured destination pool (see LoadPool). Missing catalogs fail
	// before a provider tunnel opens; there is no built-in table fallback.
	Pool PoolSource
	// Shared cold-start allowance per tunnel generation. Sampled loads start
	// directly; established requests use the ordinary smaller timeout.
	ProbeTimeout time.Duration
	// How many providers are probed at once. Zero uses
	// DefaultFullConcurrency.
	Concurrency int
	// How many closed tunnels the run holds while their derived clients
	// acknowledge late provider returns (providertunnel.Retirements), when
	// TunnelConfig carries no owner of the caller's. Zero uses twice the
	// concurrency: a URL probe holds its slot about 6s and a closed tunnel
	// about 10s more, so the run seldom waits for room. A held tunnel costs
	// what an open one does.
	RetirementCount int
	AllDestinations bool
	// Deprecated compatibility input. Never requested.
	IpEchoUrl string
	// Passed through to egresshealth.Options, like the two fields below;
	// zero uses its defaults (3, 5 minutes, 2).
	LoadAttempts           int
	LoadRetryMeanInterval  time.Duration
	TunnelRecreateAttempts int
	Submit                 prober.Submitter
	Attempts               prober.AttemptReporter
	HealthResults          prober.HealthReporter
	// Deprecated automatic bandwidth inputs. Fixed target requests are never
	// attached to a Full provider probe; only randomized pool URLs are fetched.
	Bandwidth      *bandwidth.Sampler
	BandwidthHosts []string
	// Identity-free actual worker entry/return, before batch guard/release.
	// Called concurrently outside scheduler locks; must be nonblocking.
	ObserveProgress func(prober.Progress)
	// Optional same-call wall timing after ProbeOne returns, including cleanup.
	// Called concurrently; it must not block or perform I/O.
	ObserveTiming func(prober.ProbeTiming)
	// A URL turn the claim marks for post-quantum (prober.Provider.PostQuantum)
	// opens an end-to-end session with these timings (url_e2e.go). Nil uses
	// DefaultUrlProbePostQuantumSettings.
	PostQuantum *UrlProbePostQuantumSettings
	// Resolves a peer's published identity key for a post-quantum turn's
	// session when no contract carried one, as the platform's own store
	// answers it. Nil leaves a contract-carried key the only source.
	NewPeerClientPublicKeyFetcher func(peerId connect.Id) func(context.Context) ([]byte, error)
	// Passed through to egresshealth.Options.LocalStall: whether the probing
	// process stalled across a URL attempt, which then is not measured. Nil
	// judges no stall.
	LocalStall func(from time.Time, to time.Time) bool
}

// Returns PostQuantum, or the default settings when unset.
func (self FullOptions) postQuantum() *UrlProbePostQuantumSettings {
	if self.PostQuantum != nil {
		return self.PostQuantum
	}
	return DefaultUrlProbePostQuantumSettings()
}

// Returns Concurrency, or DefaultFullConcurrency when unset.
func (self FullOptions) concurrency() int {
	if 0 < self.Concurrency {
		return self.Concurrency
	}
	return DefaultFullConcurrency
}

// Returns RetirementCount, or twice the concurrency when unset.
func (self FullOptions) retirementCount() int {
	if 0 < self.RetirementCount {
		return self.RetirementCount
	}
	return 2 * self.concurrency()
}

// Returns IpEchoUrl, or the echo derived from the tunnel's api url.
func (self FullOptions) ipEchoUrl() string {
	if self.IpEchoUrl != "" {
		return self.IpEchoUrl
	}
	return IpEchoUrl(self.TunnelConfig.ApiUrl)
}

// Rejects configurations that would hang a worker pool or
// turn every provider in a batch into the same synthetic failure.
// Required dependencies and bounds fail before a provider tunnel is opened.
func validateFullOptions(options FullOptions) error {
	if options.ProbeTimeout <= 0 {
		return fmt.Errorf("fleetprobe: probe timeout must be positive (got %s)", options.ProbeTimeout)
	}
	if options.Concurrency < 0 {
		return fmt.Errorf("fleetprobe: concurrency must not be negative (got %d)", options.Concurrency)
	}
	if options.RetirementCount < 0 {
		return fmt.Errorf("fleetprobe: retirement count must not be negative (got %d)", options.RetirementCount)
	}
	if options.HealthResults == nil {
		return fmt.Errorf("fleetprobe: health reporter is required")
	}
	if options.Attempts == nil {
		return fmt.Errorf("fleetprobe: attempt reporter is required")
	}
	return nil
}

// What one probe's tunnel carries beside its client: the path
// that can re-create it, and the pool it was opened against, so the health
// run and the bandwidth sample use exactly what the tunnel's allowlist was
// built for, whatever the pool source says by then.
type probeState struct {
	path                 *probePath
	pool                 *egresshealth.Pool
	outcomeCount         int
	securityDestinations []egresshealth.Destination
	// the IP families the provider advertises, from its claim
	ipFamily egresshealth.IpFamily
	// the end-to-end session of a turn the claim marked for post-quantum,
	// nil for every other
	e2e *urlProbeE2eObservation
	// the full test of a turn the claim marked for it, nil for every other
	fullTest *urlProbeFullTest
	// the country check of a turn the claim marked for it that drew one, nil
	// for every other
	countryCheck *urlProbeCountryCheck
}

// Finds a probe's state from the client the prober hands its
// hooks. Safe for concurrent use: the probes of a pass run at once.
type probeRegistry struct {
	stateLock sync.Mutex
	byClient  map[*http.Client]*probeState
}

// Records the state of the probe whose tunnel client is client.
func (self *probeRegistry) put(client *http.Client, state *probeState) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.byClient == nil {
		self.byClient = map[*http.Client]*probeState{}
	}
	self.byClient[client] = state
}

// Returns the state recorded for client, or nil.
func (self *probeRegistry) get(client *http.Client) *probeState {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.byClient[client]
}

// Forgets client's probe once its tunnel is closed.
func (self *probeRegistry) remove(client *http.Client) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.byClient, client)
}

// Wires one tunnel per provider -- re-created when it dies
// part-way -- and runs every measurement over it. Callers that need
// validation and bounded scheduling should normally use RunFull.
func NewFullProber(options FullOptions) *prober.Prober {
	probes := &probeRegistry{}

	providerProber := &prober.Prober{
		ObserveTiming: options.ObserveTiming,
		OpenProvider: func(ctx context.Context, provider prober.Provider) (*http.Client, func() error, error) {
			providerClientId := provider.ClientId
			clientId, err := connect.ParseId(providerClientId)
			if err != nil {
				return nil, nil, err
			}
			pool := options.Pool.pool()
			if pool == nil || len(pool.Destinations) == 0 {
				return nil, nil, egresshealth.ErrNoDestinations
			}
			destinations := append([]egresshealth.Destination(nil), pool.Destinations...)
			countryDestinations, _ := pool.CountryList(provider.Place.Country)
			destinations = append(destinations, countryDestinations...)
			destinations = append(destinations, provider.SecurityDestinations...)
			hosts := egresshealth.HostsOf(destinations)
			// a turn the claim marked for the full test may also dial the one
			// site its download loads
			var fullTest *urlProbeFullTest
			if options.UrlProbe && provider.FullTest {
				fullTest = newUrlProbeFullTest(pool, options.LocalStall)
				hosts = append(hosts, fullTest.hosts()...)
			}
			// and one it makes a country check in, that site
			var countryCheck *urlProbeCountryCheck
			if options.UrlProbe && provider.CountryCheck && !provider.FullTest && !provider.PostQuantum {
				countryCheck = newUrlProbeCountryCheck(pool, provider.Place, provider.IpFamily.Normalize(), DefaultUrlProbeCountryCheckSettings(), rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
			}
			if countryCheck != nil {
				hosts = append(hosts, countryCheck.hosts()...)
			}
			tunnelConfig := options.TunnelConfig
			// URL probes evaluate the selected provider by resolving DNS and
			// loading the URL. Other full probes keep their selection pings.
			tunnelConfig.DataOnlyProbe = options.UrlProbe
			tunnelConfig.Pins = options.Pins.pins()
			tunnelConfig.RedirectPins = tunnelConfig.Pins
			tunnelConfig.ProviderCountry = provider.Place.Country
			// a provider that advertises IPv6 gets a tunnel that carries it,
			// for the URL loads' IPv6 legs (egresshealth url_family.go)
			tunnelConfig.ProviderIpFamily = connect.IpFamily(provider.IpFamily.Normalize())
			// a turn the claim marked for post-quantum opens an end-to-end
			// session in every tunnel it opens, recorded in the turn's own
			// recorder (url_e2e.go)
			var recorder *connect.PeerCapabilityRecorder
			if options.UrlProbe && provider.PostQuantum {
				recorder = connect.NewPeerCapabilityRecorder(urlProbeE2eMaxObservedPeerCount)
				tunnelConfig.CapabilityObservation = urlProbeE2eCapabilityObservation(recorder, options.postQuantum(), options.NewPeerClientPublicKeyFetcher)
			}
			path, err := openProbePath(ctx, providerTunnelOpener(tunnelConfig, clientId, hosts), hosts, options.ProbeTimeout)
			if err != nil {
				return nil, nil, err
			}
			client, _ := path.Current()
			state := &probeState{path: path, pool: pool, outcomeCount: provider.OutcomeCount,
				securityDestinations: provider.SecurityDestinations, ipFamily: provider.IpFamily.Normalize(),
				fullTest: fullTest, countryCheck: countryCheck}
			if recorder != nil {
				state.e2e = &urlProbeE2eObservation{
					read: func() (connect.PeerCapabilityObservation, bool) {
						return recorder.Get(clientId)
					},
					settings: options.postQuantum(),
					unmeasurable: func() bool {
						return 0 < path.reopens() || path.clientReplaced()
					},
					now: time.Now,
				}
			}
			probes.put(client, state)
			return client, func() error {
				probes.remove(client)
				if reopens := path.reopens(); 0 < reopens {
					log.Printf("fleetprobe: provider=%s tunnel re-created %d time(s) during the run", providerClientId, reopens)
				}
				return path.Close()
			}, nil
		},
		Health: func(ctx context.Context, client *http.Client, place egresshealth.Place) (*egresshealth.Result, error) {
			state := probes.get(client)
			opts, err := fullHealthOptions(options, state, place)
			if err != nil {
				return nil, err
			}
			deadline := time.Now().Add(opts.RunBudget(1))
			result, err := egresshealth.Check(ctx, client, opts)
			if err == nil && state != nil && state.fullTest != nil {
				state.fullTest.measure(ctx, state.path, result, deadline)
			}
			if err == nil && state != nil && state.countryCheck != nil {
				state.countryCheck.measure(ctx, state.path, result, opts, deadline)
			}
			return result, err
		},
		Submit:        options.Submit,
		Attempts:      options.Attempts,
		HealthResults: options.HealthResults,
	}
	// Retain the identifier-only API for older direct callers. Scheduled probes
	// use OpenProvider and carry the due provider's place without an ID cache.
	providerProber.Open = func(ctx context.Context, providerClientId string) (*http.Client, func() error, error) {
		return providerProber.OpenProvider(ctx, prober.Provider{ClientId: providerClientId})
	}

	return providerProber
}

// The options of one probe's health run: the pass's geometry, the pool its
// tunnel was opened against with the provider's claim (state, nil for a client
// no probe opened), and the place it is published under.
func fullHealthOptions(options FullOptions, state *probeState, place egresshealth.Place) (egresshealth.Options, error) {
	opts := EgressHealthOptions(options.ProbeTimeout, options.AllDestinations)
	opts.UrlProbe = options.UrlProbe
	opts.LocalStall = options.LocalStall
	opts.LoadAttempts = options.LoadAttempts
	opts.LoadRetryMeanInterval = options.LoadRetryMeanInterval
	opts.TunnelRecreateAttempts = options.TunnelRecreateAttempts
	opts.ProviderPlace = place
	pool := options.Pool.pool()
	if state != nil {
		pool = state.pool
		opts.Path = state.path
		opts.OutcomeCount = state.outcomeCount
		opts.SecurityDestinations = state.securityDestinations
		opts.ProviderIpFamily = state.ipFamily
		if state.e2e != nil {
			opts.E2e = state.e2e
		}
	}
	if pool == nil || len(pool.Destinations) == 0 {
		return egresshealth.Options{}, egresshealth.ErrNoDestinations
	}
	opts.Destinations = pool.Destinations
	opts.UrlProbePolicy = pool.UrlProbePolicy
	opts.CountryDestinations, opts.CountryTurnShare = pool.CountryList(place.Country)
	countryChecks, _ := pool.CountryCheckList(place.Country)
	opts.CountryChecked = 0 < len(countryChecks)
	// a country whose national firewall drops QUIC runs no UDP leg
	// (qualityprobe.yml country_settings udp_probes: false)
	opts.UdpProbesDisabled = pool.UdpProbesDisabled(place.Country)
	opts.Profile = profileOf(pool)
	return opts, nil
}

// Executes one bounded batch. It owns no timer and schedules nothing;
// this is what lets a durable task checkpoint after every batch. Each
// provider's place decides the destinations its sample may draw from.
func RunFull(ctx context.Context, providers []prober.Provider, options FullOptions) (prober.Summary, error) {
	if err := validateFullOptions(options); err != nil {
		return prober.Summary{}, err
	}
	// A run whose caller holds no retirements of its own owns its tunnels'
	// and joins them before it returns, so no derived client outlives the run
	// or its prober shard.
	if options.TunnelConfig.Retirements == nil {
		retirements := providertunnel.NewRetirements(options.retirementCount())
		defer retirements.Close()
		options.TunnelConfig.Retirements = retirements
	}
	scheduler := &prober.Scheduler{
		Prober:          NewFullProber(options),
		Concurrency:     options.concurrency(),
		CacheTtl:        0,
		ObserveProgress: options.ObserveProgress,
	}
	return scheduler.Run(ctx, providers), nil
}

// Returns how many sequential request rounds one attempt
// of every load of a health run needs at its configured sampling geometry.
func EgressHealthRounds(destinations []egresshealth.Destination, allDestinations bool) int {
	requestCount := egresshealth.SamplePerRunOf(destinations) + egresshealth.MaxSampledCanaries
	concurrency := egresshealth.DefaultConcurrency
	if allDestinations {
		requestCount = len(destinations)
		concurrency = egresshealth.AllConcurrency
	}
	if rounds := (requestCount + concurrency - 1) / concurrency; 1 < rounds {
		return rounds
	}
	return 1
}

// The health run's geometry for one probe timeout.
//
// The probe timeout is one shared cold-start window per tunnel generation,
// paid by its first randomized sampled requests, not a separate warm-up URL.
// Established load attempts get the smaller of it and
// egresshealth.DefaultPerRequestTimeout; slow loads retry minutes later.
// The run's budget is
// left to egresshealth.Options.RunBudget, which is derived from the retry
// schedule: a run spans minutes by design now, and no longer has to fit in one
// probe timeout the way it did when every load had one try.
//
// A probe timeout under the per-request floor leaves each attempt less than a
// warm request needs; callers check PerRequestTimeout against
// egresshealth.DefaultPerRequestTimeout at startup and refuse such a value.
func EgressHealthOptions(probeTimeout time.Duration, allDestinations bool) egresshealth.Options {
	concurrency := egresshealth.DefaultConcurrency
	if allDestinations {
		concurrency = egresshealth.AllConcurrency
	}
	return egresshealth.Options{
		PerRequestTimeout: min(probeTimeout, egresshealth.DefaultPerRequestTimeout),
		ColdStartTimeout:  probeTimeout,
		AllDestinations:   allDestinations,
		Concurrency:       concurrency,
	}
}

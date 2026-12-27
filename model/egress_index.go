package model

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// Provider serving eligibility is shared by score export, location counts,
// request hard exclusions and diagnostics. Reliability, ARIN risk and URL TLS
// findings judged the provider's own (provider_egress_tls_verdict.go: a
// finding excludes only once corroborated, and never for a site, prober,
// place or retired-URL fault) gate every bucket. Every bucket also requires a
// measured URL success within eight hours, unless the provider has too little
// history to show one or its country is one where the probe itself fails (the
// URL-success rule, egress_online_success.go). That gate is bucket membership
// only: probes, explicit client ids and force_minimum quality or speed answers
// still reach the provider. A force_minimum online answer is the Online pool,
// which does not. Online includes every provider past these gates; quality and
// speed additionally require a passing ratio of accepted URL outcomes within
// eight hours and, while the modern provider gate is on (only with its
// switch true in provider.yml, FP2-MODERN.md), probe evidence of end-to-end
// post-quantum encryption with resizable transfer windows
// (egress_modern_provider.go), which is bucket membership too. Only
// quality excludes ARIN non-quality entries. Performance and the success ratio
// order admitted providers, never add gates.
//
// The Online URL ratio (egress_online_success.go), off by default, is the one
// exception: while it is on, a provider measured repeatedly with a share of
// successes below it leaves every bucket, Online included, as one without a
// success does, under the same kill switch and, unless
// online_url_ratio_country_exemption is false, the same country guard.
//
// The country floor (network_client_score_country_floor.go) acts after these
// decisions, in the score export: a country with fewer than
// country_floor_providers public providers online gets its best providers
// that the URL bar alone keeps out of Online (providerEgressBarredFromOnline)
// admitted there, so no country goes empty while it has a connected provider
// past every other gate. Quality and Speed keep the bar's members alone; their
// answers reach the admitted providers through the Online fallback. The
// decisions themselves are unchanged; the location counts add the admissions
// the export publishes, and the dashboard counts, provider status and inspect
// read the decisions alone.

// The weights of the index and the bounds of its evidence, with the other
// tunables of the egress rules. The `egress_index` block of provider.yml,
// beside the rollout flag, overrides any of the index's (egressIndexSettings).
type EgressIndexSettings struct {
	// Explicit reader activation after complete native publication is attested.
	// False keeps union-cache reads while receipt writers and publishers roll out.
	NativeReaderEnabled bool
	// Legacy configuration compatibility; measured URLs now have equal weight.
	ClassWeights map[string]int
	// Legacy configuration compatibility, unused by the URL success ratio.
	DefaultClassWeight int
	// Maximum ranking penalty for a measured failure ratio of one.
	MaxFailureIndex int
	// Evidence lifetime, capped at eight hours; the exact boundary is stale.
	EvidenceMaxAge time.Duration
	// Maximum age of a post-quantum export snapshot, in addition to the
	// eight-hour proof lifetime. Non-positive gives no reusable proof.
	PostQuantumMaxStaleness time.Duration
	// A window passes when
	// QualityOkNumerator·total ≤ QualityOkDenominator·ok over all its scored
	// loads, compared in integers so the boundary is exact for every total.
	QualityOkNumerator   int
	QualityOkDenominator int
	// Legacy configuration compatibility; any measured denominator above zero
	// is evidence, regardless of the former minimum sample size.
	MinScoredLoads int
	// Legacy diagnostic setting. Only ARIN risk gates country admission.
	CountryGate bool
	// added to the tier of a provider FindProviders2
	// borrows from the other bucket when a request's own bucket comes up short
	// (GEOMAP §10.3 "Backfill"); a provider borrowed from the online bucket
	// carries twice the offset. The client ranks on the tier plus demerits of
	// its own, up to MaxClientTierDemerit, which the server never sees, so the
	// default holds both edges of the borrowed band with every demerit added
	// on the better side and none on the worse:
	//
	//   - a native carries at most ClientScoreCutoffTier (3), so at most 10
	//     demerited, and a borrowed provider at least the offset: a demerited
	//     native ranks ahead of every borrowed provider from an offset of
	//     3 + 1 + 7 = 11;
	//   - a provider borrowed from the other bucket carries at most
	//     ClientScoreCutoffTier (3) plus the offset, so at most the offset
	//     plus 10 demerited, and an online one twice the offset: a demerited
	//     borrowed provider ranks ahead of the online bucket from an offset of
	//     3 + 1 + 7 = 11.
	//
	// The default is the larger, 11, with online at 22, and the borrowed keep
	// their order among themselves. The client bounds no tier -- a larger one
	// only ranks later -- so it can be raised. It is never set below
	// ClientScoreCutoffTier + 1 (4), the least that keeps every native
	// ahead of every borrowed provider before demerits.
	BackfillTierOffset int
	// Whether FindProviders2 takes providers with measured evidence before
	// those without in every draw of a Quality or Speed request that is not
	// force_minimum: its own bucket, the bucket it borrows from and the Online
	// fallback (network_client_selection_evidence.go). Within each family
	// facet, URL-probe evidence comes first, then a reliability score, and the
	// providers without evidence still fill whatever the measured leave, so
	// no answer gets shorter. The api, and the proxy for its hosted devices,
	// apply it as they answer; the taskworker's export does not read it. A
	// service sees only the config version its container was created with,
	// so turning it on or off is a config release and a restart of the api
	// and the proxy. Each restarted process then applies it within
	// RequestSettingsMaxAge, and
	// urnetwork_findproviders2_rank_measured_first_enabled shows each
	// process's value. False, the default, is the order before it.
	// `rank_measured_first` in the block.
	RankMeasuredFirst bool
	// Whether FindProviders2 draws every modern provider of a band before any
	// other (FP2-MODERN.md): the readers traverse each target's modern pages,
	// across every requested family, before its other pages, and each band's
	// draw takes its modern candidates first, so a provider that is not
	// modern only fills what the band's modern candidates leave. It replaces
	// the modern provider gate and changes no membership, tier or band order.
	// The api, alt and the proxy apply it as they answer; the export
	// partitions the pages whatever it says. True, the default, is on, and
	// false is the kill switch: a config release and a restart of those
	// readers, each applying it within RequestSettingsMaxAge.
	// urnetwork_findproviders2_rank_modern_first_enabled shows each process's
	// value. `rank_modern_first` in the block.
	RankModernFirst bool
	// Whether FindProviders2 answers a city or region target the score export
	// published without an admitted provider from its region, then its
	// country, for a request that is not strict
	// (network_client_location_fallback.go). The api, alt and the proxy
	// apply it as they answer. True, the default, is on (owner decision
	// 2026-10-31), and false is the kill switch: a config release and a
	// restart of those readers, each applying it within
	// RequestSettingsMaxAge. `location_fallback` in the block.
	LocationFallback bool
	// The fewest providers FindProviders2 draws for a discovery request that
	// does not force its count, so a client asking for a few at a time comes
	// back less often: a request for fewer is answered up to this many. A
	// need fill, a selector-mode request whose count is its whole target and
	// that holds none of it, is answered its own count instead
	// (findProviders2DiscoveryCount): connect's udp fill leads its discovery
	// round, and the extra exits of a block would take one exit of every
	// payout party the window does not hold, leaving the round's main fill
	// none (provider_payout_diversity.go). Non-positive answers every request
	// its own count. Code only.
	DiscoveryMinCount int
	// how old the settings a request path reads may be. The passes read
	// provider.yml on every call; a request path runs far too often to read
	// and parse a file each time.
	RequestSettingsMaxAge time.Duration
	// The URL-success rule (egress_online_success.go): a provider measured
	// ProviderOnlineMinMeasuredUrlRuns or more times in the evidence window
	// without one success leaves every bucket, Online included. False is the
	// kill switch, `online_requires_url_success: false` in provider.yml.
	OnlineRequiresUrlSuccess bool
	// The rule's country guard: a published country where fewer than this
	// share of the measured Online providers have a success is one where the
	// probe itself fails, and its providers keep the benefit of the doubt.
	// `online_success_country_floor` in provider.yml, within [0, 1].
	OnlineSuccessCountryFloor float64
	// The guard's hysteresis: a country the score export's last trusted
	// published guard exempted stays exempt until its share reaches the floor
	// plus this margin, so a share that hovers at the floor does not move the
	// country's providers in and out of Online on every pass
	// (readProviderOnlineSuccessPreviousBaseline). Zero is the plain floor.
	// `online_success_country_floor_margin` in provider.yml, within [0, 1].
	OnlineSuccessCountryFloorMargin float64
	// The guard's outlier networks (egress_online_success.go,
	// selectProviderOnlineSuccessOutlierNetworks): a network whose providers
	// in a country mostly fail, far below the rest of the country, is left out
	// of the country's share, so one fleet with a broken egress cannot exempt
	// the country it sits in. These three bound it. Code only, with no
	// provider.yml keys; the rule's kill switch turns it off with the rule.
	//
	// The fewest measured providers a network needs in the country before
	// the guard can leave it out. Ten keeps a household or a small office,
	// whose few providers can fail together on their own line, in the share,
	// while a fleet that can move a country's share has far more. Below one
	// is one.
	OnlineSuccessOutlierNetworkMinMeasured int
	// How far below the rest of the country a network's share must be for
	// the guard to leave it out, in share points, compared exactly like the
	// floor. At 0.3, against a rest just at the floor (0.36), a network
	// leaves only with at most 6% of its providers succeeding. A fleet with
	// a broken egress fails nearly every run (99.1% on Main on 2026-12-06),
	// while where the probe itself fails every network fails together, so
	// none is this far below the others. In a country the previous guard
	// exempted the floor's margin is added, as it is to the floor, so a
	// network near the line does not move the country in and out of its
	// exemption between passes. Above one leaves out none.
	OnlineSuccessOutlierNetworkGap float64
	// The fewest networks of the rest of the country with a provider that
	// has a success, the networks that show the probe works there: the
	// server's distinct-network quorum (ProviderClientVerdictQuorum), so one
	// or two networks never decide that another's failures are its own.
	// Below one is one.
	OnlineSuccessOutlierQuorumNetworks int
	// The Online URL ratio (egress_online_success.go; the owner is
	// considering it, 2026-10-15): a provider measured
	// ProviderOnlineMinMeasuredUrlRuns or more times in the evidence window,
	// with a success but a share of successes below this, leaves every
	// bucket, Online included, as one without a success does. Compared in
	// exact millionths, like the country floor. Zero, the default, is off:
	// Online keeps the rule of one success. `online_url_success_ratio` in
	// provider.yml, within [0, 1]; a value that cannot be read, or one
	// outside [0, 1], is off.
	OnlineUrlSuccessRatio float64
	// Whether a country the guard exempts keeps its providers below the
	// Online URL ratio, as it keeps those without a success. False applies
	// the ratio in every country, which also takes the providers without a
	// success out of an exempt country's Online.
	// `online_url_ratio_country_exemption` in provider.yml, default true; a
	// value that cannot be read keeps true.
	OnlineUrlRatioCountryExemption bool
	// Where the Online URL ratio applies, a provider whose newest runs of the
	// general catalog carried nothing this many times in a row leaves every
	// bucket until a run carries again (provider_egress_failed_in_a_row.go):
	// its share of the last eight hours still shows the time before it
	// stopped. `online_max_failed_in_a_row` in provider.yml, at most
	// ProviderOnlineMaxFailedInARow. Zero, the default, is off, and so is a
	// value that cannot be read or is outside that range; the score export
	// counts the providers either way, behind its lists while it is off.
	OnlineMaxFailedInARow int
	// The modern provider gate (egress_modern_provider.go): a provider the
	// probe has not shown to be modern leaves Quality and Speed, keeping
	// Online. `quality_speed_requires_modern_provider` in provider.yml, nil
	// while the key is absent, which is off: modern-first priority within
	// each band replaced the gate (owner decision 2026-10-28, FP2-MODERN.md),
	// so only true turns it on, and nothing turns it on by itself. False is
	// the kill switch, and a switch that is unreadable, given twice or given
	// without a value is false. RequiresModernProvider applies it.
	QualitySpeedRequiresModernProvider *bool
	// The country floor (network_client_score_country_floor.go, owner
	// decision 2026-11-13): the fewest public providers each country keeps
	// online. Where fewer pass the URL bar, the score export admits to
	// Online the country's best providers that the bar alone keeps out, in
	// the Online fallback's order, until Online holds this many or the
	// candidates run out. It only adds: Quality and Speed keep the bar's
	// members, so their answers lend an admitted provider only from the
	// Online fallback, after every native and borrowed native. The taskworker's
	// score export and location counts read it, so a change is a config
	// release and a taskworker restart. Non-positive is off, the kill switch.
	// `country_floor_providers` in the egress_index block.
	CountryFloorProviders int
	// How long the export's publication of the floor's admissions, and the
	// location counts' read of it, may wait on Redis
	// (publishProviderCountryFloor). Neither holds up its pass: the export
	// keeps its pages, and the counts count the decisions alone. Code only.
	CountryFloorRedisTimeout time.Duration
	// Whether the score export writes its score pages in the typed format
	// (network_client_score_page_codec.go) instead of gob. Readers from
	// CPUOPT8 on (api, alt, proxy, mcp and the taskworker) read both, but a
	// reader from before fails every typed page it reads, so this waits
	// until every reader runs CPUOPT8 (CPUOPT8.md, "Rollout"). The
	// taskworker's export reads it at the start of each pass, so a change is
	// a config release and a taskworker restart, and turning it off is the
	// rollback: the next pass writes gob again. False, the default, writes
	// gob. `typed_score_pages` in the egress_index block.
	TypedScorePages bool
	// The speed under which a provider's downloads are slow
	// (network_client_score_download.go). Zero is none.
	// `slow_download_bytes_per_second` in the block.
	SlowDownloadBytesPerSecond ByteCount
	// The most discovered exits of one payout group that FindProviders2
	// answers a client's window with (provider_payout_diversity.go), counted
	// across the request's window destinations and the answer as each pool is
	// drawn. A payout group is whatever pays one party: the exit's operator
	// network, the subnet claim wallet or payout address that networks share,
	// and the coldkey the exit's settled epochs paid. One, the default, keeps
	// every party to one slot of a window, so colluding exits need as many
	// parties as slots; exits under one payout wallet carried over a quarter
	// of all credited bytes (paper data, 2026-12-08). A window that distinct
	// parties cannot fill may hold up to PayoutGroupShortfallMaxCount of a
	// party for the slots they leave. The api, alt and the proxy apply it as
	// they answer. Non-positive turns the rule off, and zero
	// in the block is the kill switch: a config release and a restart of
	// those readers, each applying it within RequestSettingsMaxAge.
	// `max_providers_per_payout_group` in the block.
	MaxProvidersPerPayoutGroup int
	// How long the payout group reads of one request may take, their own
	// durations summed: the request's other work between them does not
	// count. A read that fails or runs out ends the request's reads, and the
	// rule then groups exits as PayoutGroupStaleMaxAge and
	// PayoutGroupUnverifiedMaxCount say. Non-positive bounds the reads by the
	// request alone. Code only.
	PayoutGroupReadTimeout time.Duration
	// The most window destinations whose exits the rule counts, in the
	// request's order: a window holds a handful, then the round's answers and
	// remembered exits, so this bounds the read a request can ask for.
	// Non-positive counts none, and the rule then counts the answer alone.
	// Code only.
	PayoutGroupWindowMaxCount int
	// How many of the newest settled epochs of each deployment the rule reads
	// earning coldkeys from (st_payout_wallet_resolution): an exit that
	// earned to a coldkey in any of them belongs to that coldkey's group.
	// Four keeps a provider that sat out an epoch or two in its group, at four
	// primary key probes per exit read. Non-positive reads none. Code only.
	PayoutGroupEarningEpochCount int
	// The most draws one pool makes for an answer: a draw that loses
	// candidates to the rule draws again from the rest of its pool, so a
	// party that holds most of a pool cannot crowd out the pool's other
	// parties. Each draw reads the groups of what it drew. A network's exits
	// leave the pool without a read, so four is room for parties that share a
	// wallet across networks. Below one is read as one. Code only.
	PayoutGroupDrawMaxCount int
	// How long the payout groups this process read for an exit answer the
	// rule's draws without a read. Groups change seldom: a network's wallets
	// when its owner sets them, an earning coldkey when an epoch settles. Read
	// on every draw, the rule read Main 1,000 to 1,500 times a second, two
	// statements a read and about 7% of its buffer hits (2026-12-13). At five
	// minutes half the draws still read, about 330 reads a second from the
	// proxies alone (2026-12-14). Fifteen minutes applies a wallet change, or
	// a settled epoch's earning coldkeys, within fifteen minutes, and reads
	// each exit a process draws at most once in that time;
	// PayoutGroupStaleMaxCount bounds what it keeps. Non-positive reads on
	// every draw. Code only.
	PayoutGroupFreshMaxAge time.Duration
	// How old the payout groups this process last read for an exit may be
	// when a request whose reads fail groups the exit by them in their place.
	// Groups change seldom: a network's wallets when its owner sets them, an
	// earning coldkey when an epoch settles. An hour carries a process
	// through a database or replica outage with the rule whole for every exit
	// it read in that hour. Non-positive uses none. Code only.
	PayoutGroupStaleMaxAge time.Duration
	// The most exits whose last read payout groups, or network, this process
	// keeps for requests whose reads fail, a few hundred bytes each; a new
	// exit replaces an arbitrary one. 32 Ki holds about ten megabytes, room
	// for the exits that answer windows. Non-positive keeps none. Code only.
	PayoutGroupStaleMaxCount int
	// The most exits one answer adds whose payout groups this process has not
	// read in PayoutGroupStaleMaxAge, its reads having failed or held no row
	// for them: each is grouped by its operator network alone, so a party
	// whose networks share a wallet is not known as one. One refills a window
	// an exit at a time, a dying exit replaced. Non-positive adds none. Code
	// only.
	PayoutGroupUnverifiedMaxCount int
	// The most such exits a window and its answer hold, the window's own
	// included, so however many answers an outage spans, a party whose
	// networks share a wallet holds at most this many slots of a window, where
	// the rule otherwise holds it to one. Two lets a window that holds one
	// such exit still replace a dying exit with another; one would stop it
	// refilling from exits this process has not read at all. Exits it read
	// before, up to PayoutGroupStaleMaxAge, still join. Non-positive adds
	// none. Code only.
	PayoutGroupUnverifiedWindowMaxCount int
	// The most exits of one payout group a window and its answer may hold
	// when distinct parties run out before the window's open slots are
	// covered (provider_payout_diversity.go, drawShortfall): a selector-mode
	// request that sends its target and names its window may then be answered
	// a second exit of a party the window and the answer hold one of, for
	// each open slot its draws left, the largest party first. Wherever
	// parties suffice, MaxProvidersPerPayoutGroup holds exactly. Two holds a
	// party to two slots of a window, and only where no other party is left
	// to take them (owner decision 2026-12-14); the unverified groups keep
	// their own counts. At most MaxProvidersPerPayoutGroup answers no second
	// exit. Code only.
	PayoutGroupShortfallMaxCount int
	// How often at most this process logs that payout group reads fail, with
	// how many failed since its last line;
	// urnetwork_findproviders2_payout_group_reads counts each one.
	// Non-positive logs none. Code only.
	PayoutGroupReadFailureLogInterval time.Duration
	// The most exits of one egress address a window and its answer may hold
	// (provider_payout_diversity.go): exits whose fresh egress probes saw one
	// address (one IPv4 address, or one IPv6 /64, by the keyed egress hash
	// the unique-exit allocation compares) are one vantage point on the
	// traffic, however many providers or networks they are, so the address
	// is one more group of the payout diversity rule. One counts each
	// address once (owner decision 2026-12-18, (c)): a fleet of a thousand
	// providers on a dozen addresses fills a dozen slots of an answer, not
	// the answer. The draws pick which exit of an address answers, in
	// proportion to the exits' weights, so the exits of an address take
	// turns across answers. The window's shortfall never raises it.
	// Non-positive makes an address no group. The rule's kill switch,
	// MaxProvidersPerPayoutGroup, turns it off too. Code only.
	MaxProvidersPerEgressAddress int
}

// The format the score export writes its pages in.
func (self *EgressIndexSettings) scorePageFormat() clientScorePageFormat {
	if self.TypedScorePages {
		return clientScorePageFormatTyped
	}
	return clientScorePageFormatGob
}

// The most a connect client adds to a provider's tier from what it sees
// itself (connect ip_remote_multi_client.go, effectiveTier): +1 while no probe
// or traffic has proven the provider, +2 while its dials are starved, +2 while
// quarantined or remembering a quarantine, +1 for an unhealthy stats window,
// and +1 while a busy-flow probe is unanswered. It is the client's number,
// mirrored here only to size the default backfill offset.
const MaxClientTierDemerit = 7

// The rules as connect/GEOMAP.md §10.3 sets them, before any provider.yml
// override.
func DefaultEgressIndexSettings() *EgressIndexSettings {
	return &EgressIndexSettings{
		ClassWeights: map[string]int{
			"dns":          1,
			"connectivity": 1,
			"cdn":          1,
			"site":         1,
		},
		DefaultClassWeight:      1,
		MaxFailureIndex:         6,
		EvidenceMaxAge:          ProviderEgressHealthMaxAge,
		PostQuantumMaxStaleness: 30 * time.Minute,
		QualityOkNumerator:      4,
		QualityOkDenominator:    5,
		MinScoredLoads:          1,
		CountryGate:             true,
		BackfillTierOffset:      ClientScoreCutoffTier + 1 + MaxClientTierDemerit,
		// modern-first priority replaces the modern provider gate (owner
		// decision 2026-10-28)
		RankModernFirst:       true,
		RequestSettingsMaxAge: time.Minute,
		// a city or region without admitted supply answers from its region,
		// then its country (owner decision 2026-10-31)
		LocationFallback: true,
		// the block FindProviders2 has always answered
		DiscoveryMinCount: 20,
		// The floor is pending the owner's confirmation. Measured on
		// 2026-10-13, it exempts the countries whose probe failed
		// structurally (VN 0.03, JP 0.24, RU 0.25, TW 0.27, ZA and IN 0.35)
		// and no country of a hundred or more Online providers where the
		// probe worked (the lowest of those, HK, measured 0.46).
		OnlineRequiresUrlSuccess:  true,
		OnlineSuccessCountryFloor: 0.36,
		// Off, Online's rule of one success, until the owner decides
		// (2026-10-15); measured on Main, 0.8 would leave about half of Online
		OnlineUrlSuccessRatio:          0,
		OnlineUrlRatioCountryExemption: true,
		// Pending the owner's confirmation. IN and ZA measured 0.35 against
		// the 0.36 floor on 2026-10-13; the margin keeps such a country's
		// exemption until its share passes the noise of one pass to the next.
		OnlineSuccessCountryFloorMargin: 0.03,
		// Owner decision 2026-12-06: fleets with a broken egress must not
		// exempt their country. That day two networks failing about 99% of
		// their probes held the US exempt and kept over 40,000 providers
		// without a success in Online.
		OnlineSuccessOutlierNetworkMinMeasured: 10,
		OnlineSuccessOutlierNetworkGap:         0.3,
		OnlineSuccessOutlierQuorumNetworks:     ProviderClientVerdictQuorum,
		// Shadow first (owner decision 2026-10-14); absent is off, since
		// modern-first priority replaced the gate (owner decision 2026-10-28)
		QualitySpeedRequiresModernProvider: nil,
		// On (owner decision 2026-11-13: keep the 80% URL bar, but never
		// let a country go empty). Three keeps a country's answers off a
		// single exit while admitting only its best few below the bar
		// (FP2FIX.md, "The country floor", "Why three").
		CountryFloorProviders: 3,
		// 3.2 Mbit/s
		SlowDownloadBytesPerSecond: 400_000,
		// as long as the online url-success guard's reads and writes wait
		CountryFloorRedisTimeout: 2 * time.Second,
		// one slot of a window per party (see the field)
		MaxProvidersPerPayoutGroup: 1,
		// the budget of FindProviders2's other per-request primary read
		// (defaultProviderQualityValidationTimeout)
		PayoutGroupReadTimeout: 250 * time.Millisecond,
		// a quality window holds six exits; the rest is room for a round's
		// answers and remembered exits
		PayoutGroupWindowMaxCount: 64,
		// see the field
		PayoutGroupEarningEpochCount: 4,
		// see the field
		PayoutGroupDrawMaxCount: 4,
		// see the field
		PayoutGroupFreshMaxAge: 15 * time.Minute,
		// see the field
		PayoutGroupStaleMaxAge: time.Hour,
		// see the field
		PayoutGroupStaleMaxCount: 32 * 1024,
		// see the field
		PayoutGroupUnverifiedMaxCount: 1,
		// see the field
		PayoutGroupUnverifiedWindowMaxCount: 2,
		// a second exit of a party, only for a window parties cannot fill
		// (owner decision 2026-12-14)
		PayoutGroupShortfallMaxCount: 2,
		// a failing process says so once a minute
		PayoutGroupReadFailureLogInterval: time.Minute,
		// one exit of an address per window and answer (owner decision
		// 2026-12-18)
		MaxProvidersPerEgressAddress: 1,
	}
}

// The `egress_index` block of provider.yml. Every field is optional; an
// absent one keeps its default.
type egressIndexSettingsBlock struct {
	NativeReaderEnabled  *bool          `yaml:"native_reader_enabled"`
	ClassWeights         map[string]int `yaml:"class_weights"`
	DefaultClassWeight   *int           `yaml:"default_class_weight"`
	MaxFailureIndex      *int           `yaml:"max_failure_index"`
	EvidenceMaxAge       *string        `yaml:"evidence_max_age"`
	QualityOkNumerator   *int           `yaml:"quality_ok_numerator"`
	QualityOkDenominator *int           `yaml:"quality_ok_denominator"`
	MinScoredLoads       *int           `yaml:"min_scored_loads"`
	CountryGate          *bool          `yaml:"country_gate"`
	BackfillTierOffset   *int           `yaml:"backfill_tier_offset"`
	RankMeasuredFirst    *bool          `yaml:"rank_measured_first"`
	RankModernFirst      *bool          `yaml:"rank_modern_first"`
	LocationFallback     *bool          `yaml:"location_fallback"`
	// non-positive turns the country floor off
	CountryFloorProviders *int  `yaml:"country_floor_providers"`
	TypedScorePages       *bool `yaml:"typed_score_pages"`
	// zero is no bar
	SlowDownloadBytesPerSecond *int `yaml:"slow_download_bytes_per_second"`
	// zero turns the payout rule off
	MaxProvidersPerPayoutGroup *int `yaml:"max_providers_per_payout_group"`
}

// Whether this process has logged that its provider.yml still carries the
// retired quality_speed_modern_provider_start. Settings are decoded on every
// pass and request refresh, so the notice is logged once per process.
var modernProviderStartIgnoredLogged atomic.Bool

// The defaults with the overrides of provider.yml, read on every call like the
// rollout flag, so a process applies a changed file at its next pass. A warp
// container sees only the config version it was created with, so a config
// release reaches a running service with its restart (capprobe/README.md,
// "Switching it on"). A missing provider.yml is the defaults, as it is for the
// rollout flag; an unreadable value, or one out of range, keeps the default and says
// so, since a typo in one weight must not take the index away from the whole
// fleet. The file is parsed once, and each top-level key read here is decoded
// on its own: the egress_index block, the URL-success rule's keys and the
// modern provider gate's switch beside subscriber_quality_policy_version. A
// value of the wrong type, or a key the file gives twice, fails only that key;
// a bad value inside the block fails the block. An unreadable kill switch, or
// a file that is not yaml at all, disables the rule: it may be an attempt to
// turn the rule off, and the behaviour before the rule is the one to fall
// back to. For the same reason an unreadable modern provider switch, one
// given twice or without a value, or such a file holds that gate off, as an
// absent switch does; each is logged, and the first is the second result, ""
// for none. quality_speed_modern_provider_start, the instant an absent switch
// once turned the gate on at, is retired (FP2-MODERN.md): whatever it holds
// it is ignored, and the first decode of the process that finds it logs so.
func decodeEgressIndexSettings() (*EgressIndexSettings, string) {
	settings := DefaultEgressIndexSettings()
	var modernGateFailure string
	resource, err := server.Config.SimpleResource(providerConfigResourceName)
	if err != nil || resource == nil {
		return settings, modernGateFailure
	}
	// Resolve top-level merges before decoding each setting. Keep duplicate
	// explicit keys local to their setting, including inherited duplicates.
	keyValues, keyCounts, err := func() (map[string]*yaml.Node, map[string]int, error) {
		value, err := resource.BytesE()
		if err != nil {
			return nil, nil, err
		}
		var root yaml.Node
		if err := yaml.Unmarshal(value, &root); err != nil {
			return nil, nil, err
		}
		keyValues := map[string]*yaml.Node{}
		keyCounts := map[string]int{}
		if len(root.Content) == 0 {
			// empty, or only comments
			return keyValues, keyCounts, nil
		}
		mapping := root.Content[0]
		if mapping.Kind == yaml.ScalarNode && mapping.Tag == "!!null" {
			return keyValues, keyCounts, nil
		}
		type resolvedMapping struct {
			values map[string]*yaml.Node
			counts map[string]int
		}
		resolvedMappings := map[*yaml.Node]resolvedMapping{}
		resolvingNodes := map[*yaml.Node]bool{}
		var resolveMapping func(*yaml.Node) (resolvedMapping, error)
		resolveMapping = func(node *yaml.Node) (resolvedMapping, error) {
			if resolved, ok := resolvedMappings[node]; ok {
				return resolved, nil
			}
			if node == nil || resolvingNodes[node] {
				return resolvedMapping{}, fmt.Errorf("the provider mapping contains a cyclic merge")
			}
			resolvingNodes[node] = true
			defer delete(resolvingNodes, node)
			if node.Kind == yaml.AliasNode {
				return resolveMapping(node.Alias)
			}
			if node.Kind != yaml.MappingNode {
				return resolvedMapping{}, fmt.Errorf("the provider mapping or merge is not a mapping")
			}
			resolved := resolvedMapping{values: map[string]*yaml.Node{}, counts: map[string]int{}}
			var merge *yaml.Node
			for i := 0; i+1 < len(node.Content); i += 2 {
				key, value := node.Content[i], node.Content[i+1]
				if key.Tag == "!!merge" {
					if merge != nil {
						return resolvedMapping{}, fmt.Errorf("the provider mapping gives its merge key twice")
					}
					merge = value
					continue
				}
				resolved.values[key.Value] = value
				resolved.counts[key.Value] += 1
			}
			if merge != nil {
				mergeNodes := []*yaml.Node{merge}
				if merge.Kind == yaml.SequenceNode {
					mergeNodes = merge.Content
				}
				for _, mergeNode := range mergeNodes {
					inherited, err := resolveMapping(mergeNode)
					if err != nil {
						return resolvedMapping{}, err
					}
					for key, value := range inherited.values {
						// Explicit keys win, then the first mapping of a merge
						// sequence, matching the typed yaml decoder.
						if resolved.counts[key] == 0 {
							resolved.values[key] = value
							resolved.counts[key] = inherited.counts[key]
						}
					}
				}
			}
			resolvedMappings[node] = resolved
			return resolved, nil
		}
		resolved, err := resolveMapping(mapping)
		return resolved.values, resolved.counts, err
	}()
	// holds the modern provider gate off for a failure: the switch set false,
	// and the first failure kept
	modernGateFailed := func(failure string) {
		off := false
		settings.QualitySpeedRequiresModernProvider = &off
		if modernGateFailure == "" {
			modernGateFailure = failure
		}
	}
	if err != nil {
		glog.Errorf("[egress]provider config is unreadable (%s); the egress index keeps its defaults, the online url-success rule is disabled and the modern provider gate is off\n", err)
		settings.OnlineRequiresUrlSuccess = false
		modernGateFailed("provider.yml cannot be read")
		return settings, modernGateFailure
	}
	// decodes one top-level key into target; an absent key leaves it as it is
	decode := func(key string, target any) error {
		switch count := keyCounts[key]; count {
		case 0:
			return nil
		case 1:
			return keyValues[key].Decode(target)
		default:
			return fmt.Errorf("the file gives %s %d times", key, count)
		}
	}

	var enabled *bool
	if err := decode("online_requires_url_success", &enabled); err != nil {
		glog.Errorf("[egress]provider config online_requires_url_success is unreadable (%s); the online url-success rule is disabled\n", err)
		settings.OnlineRequiresUrlSuccess = false
	} else if enabled != nil {
		settings.OnlineRequiresUrlSuccess = *enabled
	}
	var floor *float64
	if err := decode("online_success_country_floor", &floor); err != nil {
		glog.Errorf("[egress]provider config online_success_country_floor is unreadable (%s); kept %v\n", err, settings.OnlineSuccessCountryFloor)
	} else if floor != nil {
		// a share outside [0, 1], NaN included, would exempt every country or none
		if 0 <= *floor && *floor <= 1 {
			settings.OnlineSuccessCountryFloor = *floor
		} else {
			glog.Errorf("[egress]provider config online_success_country_floor = %v is outside [0, 1]; kept %v\n", *floor, settings.OnlineSuccessCountryFloor)
		}
	}
	var margin *float64
	if err := decode("online_success_country_floor_margin", &margin); err != nil {
		glog.Errorf("[egress]provider config online_success_country_floor_margin is unreadable (%s); kept %v\n", err, settings.OnlineSuccessCountryFloorMargin)
	} else if margin != nil {
		if 0 <= *margin && *margin <= 1 {
			settings.OnlineSuccessCountryFloorMargin = *margin
		} else {
			glog.Errorf("[egress]provider config online_success_country_floor_margin = %v is outside [0, 1]; kept %v\n", *margin, settings.OnlineSuccessCountryFloorMargin)
		}
	}
	// A ratio that cannot be read, or one outside [0, 1], NaN included, is
	// off: Online's rule of one success, the behaviour before the ratio, and
	// the larger Online.
	var urlSuccessRatio *float64
	if err := decode("online_url_success_ratio", &urlSuccessRatio); err != nil {
		glog.Errorf("[egress]provider config online_url_success_ratio is unreadable (%s); the online url ratio is off\n", err)
		settings.OnlineUrlSuccessRatio = 0
	} else if urlSuccessRatio != nil {
		if 0 <= *urlSuccessRatio && *urlSuccessRatio <= 1 {
			settings.OnlineUrlSuccessRatio = *urlSuccessRatio
		} else {
			glog.Errorf("[egress]provider config online_url_success_ratio = %v is outside [0, 1]; the online url ratio is off\n", *urlSuccessRatio)
			settings.OnlineUrlSuccessRatio = 0
		}
	}
	// an unreadable exemption switch keeps the exemption, the larger Online
	var urlRatioCountryExemption *bool
	if err := decode("online_url_ratio_country_exemption", &urlRatioCountryExemption); err != nil {
		glog.Errorf("[egress]provider config online_url_ratio_country_exemption is unreadable (%s); kept %t\n", err, settings.OnlineUrlRatioCountryExemption)
	} else if urlRatioCountryExemption != nil {
		settings.OnlineUrlRatioCountryExemption = *urlRatioCountryExemption
	}
	var maxFailedInARow *int
	if err := decode("online_max_failed_in_a_row", &maxFailedInARow); err != nil {
		glog.Errorf("[egress]provider config online_max_failed_in_a_row is unreadable (%s); it is off\n", err)
	} else if maxFailedInARow != nil {
		// a run in a row is one of the newest ProviderOnlineMaxFailedInARow; a
		// higher number could never be reached, and one alone would take a
		// provider out for a single run
		if *maxFailedInARow == 0 || (ProviderOnlineMinMeasuredUrlRuns <= *maxFailedInARow && *maxFailedInARow <= ProviderOnlineMaxFailedInARow) {
			settings.OnlineMaxFailedInARow = *maxFailedInARow
		} else {
			glog.Errorf("[egress]provider config online_max_failed_in_a_row = %d is neither 0 nor within [%d, %d]; it is off\n", *maxFailedInARow,
				ProviderOnlineMinMeasuredUrlRuns, ProviderOnlineMaxFailedInARow)
		}
	}
	// A switch given without a value (empty, ~ or null) decodes as absent,
	// which is off too, but it is most likely a switch that was meant, so it
	// is a failure the monitor reports, as one that cannot be read is.
	var modernGate *bool
	if err := decode("quality_speed_requires_modern_provider", &modernGate); err != nil {
		glog.Errorf("[egress]provider config quality_speed_requires_modern_provider is unreadable (%s); the modern provider gate is off\n", err)
		modernGateFailed("quality_speed_requires_modern_provider cannot be read")
	} else if modernGate != nil {
		settings.QualitySpeedRequiresModernProvider = modernGate
	} else if 0 < keyCounts["quality_speed_requires_modern_provider"] {
		glog.Errorf("[egress]provider config quality_speed_requires_modern_provider has no value; the modern provider gate is off\n")
		modernGateFailed("quality_speed_requires_modern_provider has no value")
	}
	// the retired start decides nothing, whatever it holds, and is no
	// failure; a provider.yml from before the retirement still carries it
	if 0 < keyCounts["quality_speed_modern_provider_start"] && modernProviderStartIgnoredLogged.CompareAndSwap(false, true) {
		glog.Infof("[egress]provider config quality_speed_modern_provider_start is retired and ignored; an absent quality_speed_requires_modern_provider is off (FP2-MODERN.md)\n")
	}

	var overrides *egressIndexSettingsBlock
	if err := decode("egress_index", &overrides); err != nil {
		glog.Errorf("[egress]provider config egress_index is unreadable (%s); the egress index keeps its defaults\n", err)
		return settings, modernGateFailure
	}
	if overrides == nil {
		return settings, modernGateFailure
	}

	if overrides.NativeReaderEnabled != nil {
		settings.NativeReaderEnabled = *overrides.NativeReaderEnabled
	}

	// every value is stored or multiplied into a smallint score, so each is
	// held to what that column can carry
	setInt := func(name string, value *int, minValue int, target *int) {
		if value == nil {
			return
		}
		if *value < minValue || math.MaxInt16 < *value {
			glog.Errorf("[egress]provider config egress_index.%s = %d is outside [%d, %d]; kept %d\n", name, *value, minValue, math.MaxInt16, *target)
			return
		}
		*target = *value
	}
	for class, weight := range overrides.ClassWeights {
		defaultWeight := settings.classWeight(class)
		setInt(fmt.Sprintf("class_weights.%s", class), &weight, 0, &defaultWeight)
		settings.ClassWeights[class] = defaultWeight
	}
	setInt("default_class_weight", overrides.DefaultClassWeight, 0, &settings.DefaultClassWeight)
	setInt("max_failure_index", overrides.MaxFailureIndex, 0, &settings.MaxFailureIndex)
	// a run of no loads measures nothing, so at least one is required
	setInt("min_scored_loads", overrides.MinScoredLoads, 1, &settings.MinScoredLoads)
	// below one past the highest native tier a borrowed provider could tie
	// with, or rank ahead of, a native one even before the client's demerits
	setInt("backfill_tier_offset", overrides.BackfillTierOffset, ClientScoreCutoffTier+1, &settings.BackfillTierOffset)
	// zero turns the country floor off; a negative value is out of range
	// and keeps the default, like any other
	setInt("country_floor_providers", overrides.CountryFloorProviders, 0, &settings.CountryFloorProviders)
	// zero turns the payout rule off, the same way
	setInt("max_providers_per_payout_group", overrides.MaxProvidersPerPayoutGroup, 0, &settings.MaxProvidersPerPayoutGroup)

	numerator := settings.QualityOkNumerator
	denominator := settings.QualityOkDenominator
	setInt("quality_ok_numerator", overrides.QualityOkNumerator, 0, &numerator)
	setInt("quality_ok_denominator", overrides.QualityOkDenominator, 1, &denominator)
	// a rule above one no run can pass, which would empty quality fleet-wide
	if denominator < numerator {
		glog.Errorf("[egress]provider config egress_index quality ratio %d/%d is above one; kept %d/%d\n", numerator, denominator, settings.QualityOkNumerator, settings.QualityOkDenominator)
	} else {
		settings.QualityOkNumerator = numerator
		settings.QualityOkDenominator = denominator
	}

	if overrides.EvidenceMaxAge != nil {
		if evidenceMaxAge, err := time.ParseDuration(*overrides.EvidenceMaxAge); err == nil && 0 < evidenceMaxAge {
			settings.EvidenceMaxAge = evidenceMaxAge
		} else {
			glog.Errorf("[egress]provider config egress_index.evidence_max_age = %q is not a positive duration; kept %s\n", *overrides.EvidenceMaxAge, settings.EvidenceMaxAge)
		}
	}
	if overrides.CountryGate != nil {
		settings.CountryGate = *overrides.CountryGate
	}
	if overrides.RankMeasuredFirst != nil {
		settings.RankMeasuredFirst = *overrides.RankMeasuredFirst
	}
	if overrides.RankModernFirst != nil {
		settings.RankModernFirst = *overrides.RankModernFirst
	}
	if overrides.LocationFallback != nil {
		settings.LocationFallback = *overrides.LocationFallback
	}
	if overrides.TypedScorePages != nil {
		settings.TypedScorePages = *overrides.TypedScorePages
	}
	slowDownloadBytesPerSecond := int(settings.SlowDownloadBytesPerSecond)
	setInt("slow_download_bytes_per_second", overrides.SlowDownloadBytesPerSecond, 0, &slowDownloadBytesPerSecond)
	settings.SlowDownloadBytesPerSecond = ByteCount(slowDownloadBytesPerSecond)
	return settings, modernGateFailure
}

// The settings decodeEgressIndexSettings gives.
func egressIndexSettings() *EgressIndexSettings {
	settings, _ := decodeEgressIndexSettings()
	return settings
}

// The settings as a request path last read them.
type egressIndexSettingsSnapshot struct {
	settings *EgressIndexSettings
	loadTime time.Time
}

// The settings a request path reads: at most their own RequestSettingsMaxAge
// old, re-read by the first request past that age. Two requests racing past
// it both read the file, which is harmless.
var requestEgressIndexSettingsSnapshot atomic.Pointer[egressIndexSettingsSnapshot]

// One immutable settings pointer is captured by each discovery request, so a
// refresh cannot switch cache schemas between its primary and alternate loads.
func requestEgressIndexSettings() *EgressIndexSettings {
	snapshot := requestEgressIndexSettingsSnapshot.Load()
	if snapshot == nil || snapshot.settings.RequestSettingsMaxAge <= time.Since(snapshot.loadTime) {
		snapshot = &egressIndexSettingsSnapshot{settings: egressIndexSettings(), loadTime: time.Now()}
		requestEgressIndexSettingsSnapshot.Store(snapshot)
	}
	return snapshot.settings
}

// Quiet processes also expose their effective setting. Scraping uses the same
// bounded local-config cache as requests; it does not read provider storage.
var findProviders2NativeReaderEnabled = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
	Name: "urnetwork_findproviders2_native_reader_enabled",
	Help: "Effective cached native-reader configuration for non-forced discovery requests; does not attest publication or request outcomes",
}, func() float64 {
	if requestEgressIndexSettings().NativeReaderEnabled {
		return 1
	}
	return 0
})

// Registers the backfill metrics, and forgets the request settings on a test
// reset so a test's provider.yml is read.
func init() {
	prometheus.MustRegister(findProviders2BackfillProviders, findProviders2AnsweredProviders, findProviders2NativeReaderEnabled)
	server.OnReset(func() {
		requestEgressIndexSettingsSnapshot.Store(nil)
	})
}

// The cost of one failed load of `class`.
func (self *EgressIndexSettings) classWeight(class string) int {
	if weight, ok := self.ClassWeights[class]; ok {
		return weight
	}
	return self.DefaultClassWeight
}

// The largest index these settings can produce, which bounds the dashboard's
// index labels.
func (self *EgressIndexSettings) MaxIndex() int {
	return min(self.MaxFailureIndex, math.MaxInt16)
}

// Whether the modern provider gate holds Quality and Speed to modern
// providers: only while provider.yml sets the switch true. An absent switch is
// off at every instant, since modern-first priority replaced the gate (owner
// decision 2026-10-28, FP2-MODERN.md), so the gate never turns on by itself.
// now is the instant the reader decides at, a pass's or a request's filter
// time; the decision no longer depends on it.
func (self *EgressIndexSettings) RequiresModernProvider(now time.Time) bool {
	return self.QualitySpeedRequiresModernProvider != nil && *self.QualitySpeedRequiresModernProvider
}

// How provider.yml sets the modern provider gate, for the logs, the
// inspection and the monitor: the switch as given, or absent, which is off.
func (self *EgressIndexSettings) ModernProviderGateSchedule() string {
	if self.QualitySpeedRequiresModernProvider != nil {
		return fmt.Sprintf("quality_speed_requires_modern_provider: %t", *self.QualitySpeedRequiresModernProvider)
	}
	return "quality_speed_requires_modern_provider absent (off)"
}

// Whether the modern provider gate holds Quality and Speed under this
// process's provider.yml at now. The stats collector publishes it for the
// monitor's readiness signal, which checks that the taskworkers decide alike.
func GetModernProviderGateOn(now time.Time) bool {
	return egressIndexSettings().RequiresModernProvider(now)
}

// The egress settings this process's provider.yml sets, decoded as every
// pass decodes them. The monitor reads the deployment's desired modern
// provider gate with it (RequiresModernProvider).
func GetEgressIndexSettings() *EgressIndexSettings {
	return egressIndexSettings()
}

// Why this process's provider.yml holds the modern provider gate off by a
// failure, a fixed text, "" when it does not: a file that cannot be read, or
// a switch that cannot be read, is given twice or has no value. Each reads
// as the switch false, as an absent one does, though it is most likely a
// switch that was meant, so the monitor's readiness signal reports it from
// the deployment's desired provider.yml (monitor SIGNALS.md §2.29). The
// retired quality_speed_modern_provider_start is never a failure.
func GetModernProviderGateFailure() string {
	_, failure := decodeEgressIndexSettings()
	return failure
}

// The part of a provider's latest health run the index reads: its scored
// loads and their per-class tally. Nothing of the reputation tally is read;
// after GEOMAP §11 there is no reputation class, and before it the tally was
// never a health figure.
type EgressHealthRun struct {
	MeasuredAt   time.Time
	OkCount      int
	Total        int
	ClassResults map[string]ProviderEgressHealthClassResult
}

// One provider's index and the verdict it was decided with.
type EgressIndex struct {
	Index int
	// whether a usable run decided the index
	Evidence bool
	// the success-ratio verdict over measured URLs, meaningful only with
	// Evidence
	Quality bool
}

// Quality as the egress_quality column holds it: nil when there is no
// evidence, since "not probed" must stay distinguishable from "probed and
// failing".
func (self EgressIndex) QualityVerdict() *bool {
	if !self.Evidence {
		return nil
	}
	quality := self.Quality
	return &quality
}

// Computes admission and ranking from accepted URL outcomes in the evidence
// window. Zero measured outcomes are unknown. The index is the ceiling of the
// failure fraction times MaxFailureIndex; every measured URL has equal weight.
func ComputeEgressIndex(run *EgressHealthRun, now time.Time, settings *EgressIndexSettings) EgressIndex {
	if run == nil || run.Total <= 0 || !run.MeasuredAt.After(now.Add(-min(settings.EvidenceMaxAge, ProviderEgressHealthMaxAge))) {
		return EgressIndex{}
	}

	// Normalize by measured URLs so collecting more samples cannot turn the
	// same success ratio into a worse tier merely by accumulating failures.
	failures := max(0, run.Total-run.OkCount)
	failureIndex := (int64(failures)*int64(settings.MaxFailureIndex) + int64(run.Total) - 1) / int64(run.Total)
	return EgressIndex{
		Index:    int(min(failureIndex, int64(settings.MaxFailureIndex), int64(math.MaxInt16))),
		Evidence: true,
		Quality:  settings.QualityOkNumerator*run.Total <= settings.QualityOkDenominator*run.OkCount,
	}
}

// A measured success ratio contributes a positive selection weight alongside
// reliability. Missing evidence is neutral and remains available online.
func providerUrlProbeSuccessWeight(counts ProviderEgressHealthCounts) float64 {
	if counts.Total <= 0 {
		return 1
	}
	ratio := max(0.0, min(1.0, float64(counts.OKCount)/float64(counts.Total)))
	return 0.1 + 0.9*ratio
}

// Common gate failures exclude every bucket. No success, the URL-success rule,
// and low success, the Online URL ratio while it is on, also exclude every
// bucket but are no common gate: probes, explicit client ids and
// force_minimum quality or speed answers keep the provider (a force_minimum
// online answer is the Online pool, which does not).
// Health/unprobed, not modern (the modern provider gate, while it is on) and
// ARIN non-quality explain missing native membership while preserving online
// supply. Unprobed also counts a passing ratio on too few URL runs for a
// native bucket (egress_native_min_runs.go), out of Quality, and of Speed
// below its minimum.
// Zero carry, a verdict that the provider's contracts from several networks
// carried nothing (provider_zero_carry.go), excludes like a common gate:
// every bucket, result and count, explicit client ids and force_minimum
// included.
// Legacy blackhole/country reason labels remain for metric compatibility only.
const (
	ProviderExcludedBlackhole      = "blackhole"
	ProviderExcludedTls            = "tls"
	ProviderExcludedCountry        = "country"
	ProviderExcludedHealth         = "health"
	ProviderExcludedUnprobed       = "unprobed"
	ProviderExcludedArinRisk       = "arin_risk"
	ProviderExcludedArinNonQuality = "arin_non_quality"
	ProviderExcludedReliability    = "reliability"
	ProviderExcludedNoSuccess      = "no_success"
	ProviderExcludedNotModern      = "not_modern"
	ProviderExcludedLowSuccess     = "low_success"
	ProviderExcludedZeroCarry      = "zero_carry"
)

// Every reason label, in the order the labels were added. A provider counts
// under the first reason decideProviderEgress finds, in this precedence:
// reliability, arin_risk, tls, zero_carry, no_success, low_success, then
// unprobed for no evidence or health (exclusive of each other), then
// not_modern, then unprobed for a passing ratio on too few runs (the native
// URL-run minimums, egress_native_min_runs.go: the provider status's
// egress_warming_up), then arin_non_quality. Blackhole and country are never
// reported any more.
var ProviderExcludedReasons = []string{
	ProviderExcludedBlackhole,
	ProviderExcludedTls,
	ProviderExcludedCountry,
	ProviderExcludedHealth,
	ProviderExcludedUnprobed,
	ProviderExcludedArinRisk,
	ProviderExcludedArinNonQuality,
	ProviderExcludedReliability,
	ProviderExcludedNoSuccess,
	ProviderExcludedNotModern,
	ProviderExcludedLowSuccess,
	ProviderExcludedZeroCarry,
}

// What the rules read about one provider.
type providerEgressFacts struct {
	arinRisk                bool
	arinNonQuality          bool
	reliabilityFailed       bool
	blackholed              bool
	tlsAuthenticationFailed bool
	// a zero-carry verdict is in force (provider_zero_carry.go)
	zeroCarry bool
	// the native URL-run minimums (egress_native_min_runs.go): the accepted
	// URL runs behind the ratio are enough, and far enough apart, to decide
	// Quality, and enough to decide Speed. The zero value has met neither, so
	// facts that leave them out admit a passing ratio to no native bucket.
	qualityRunsMet bool
	speedRunsMet   bool
	// a fresh probe observed the exit in a country other than the published one
	countryMismatch bool
	// The rollup index is a ranking diagnostic; the verdict uses current history.
	egressIndex   *int
	egressQuality *bool
	// the URL-success rule holds: measured often enough without one success,
	// and the filter's guard applies the rule in the published country (it
	// is enabled there and the country is not exempt), or applies the Online
	// URL ratio there, which every provider without a success is below
	noUrlSuccess bool
	// the Online URL ratio holds: measured often enough, with a success but
	// below the filter's guard's ratio, which applies in the published
	// country; or, where the ratio applies, the newest runs one after another
	// carried nothing (stoppedCarryingIn)
	lowUrlSuccess bool
	// the modern provider gate: the outcome the latest probe evidence gives
	// the provider, "" read as no evidence, and whether the gate holds
	// Quality and Speed to it at the filter's instant
	modernOutcome string
	modernGate    bool
}

// What the rules do with one provider.
type providerEgressDecision struct {
	// the first rule that took the provider out of a bucket, "" for none
	reason string
	// absent from every result and count, force_minimum and an explicit client
	// id included
	hardExcluded bool
	// Native membership in each request mode; performance adds no gate.
	quality bool
	speed   bool
	// Every common-gate pass the URL-success rule keeps belongs to online and
	// advertised supply.
	online  bool
	counted bool
	// Native membership in each mode before the modern provider gate, and
	// the gate's outcome for a provider admitted to either ("" otherwise).
	// The gate's shadow counts read them, so they read the same whether the
	// gate is on or off.
	qualityBeforeModernGate bool
	speedBeforeModernGate   bool
	modernOutcome           string
	// the latest probe evidence classifies the provider modern at the
	// filter's instant, whatever its buckets; false for a hard exclusion.
	// Modern-first priority and modern-only requests read it
	// (FP2-MODERN.md), through ClientScore.Modern.
	modern bool
}

// Gathers what the rules read about one provider from this pass's bulk loads
// and the provider's rollup row. The published country is the country of the
// rollup's location, the observed one a fresh probe's.
func (self providerCountFilter) egressFacts(
	clientId server.Id,
	rollupCountryCode *string,
	egressIndex *int,
	egressQuality *bool,
	settings *EgressIndexSettings,
) *providerEgressFacts {
	// Read accepted health directly so an old rollup cannot extend freshness.
	counts, ok := self.healthCounts[clientId]
	return self.egressFactsWithCounts(clientId, rollupCountryCode, egressIndex, egressQuality, settings, counts, ok)
}

// The facts the classified decision reads (FP2-PROTOCOL.md §3.4): the
// provider's facts with the window counts its classification gives, in
// which the runs its class forgives are passes. Every other fact, the
// country guard the strict decision published among them, is unchanged, so
// a provider that is not downgraded gets exactly its strict facts.
func (self providerCountFilter) classifiedEgressFacts(
	clientId server.Id,
	rollupCountryCode *string,
	egressIndex *int,
	egressQuality *bool,
	settings *EgressIndexSettings,
	classification providerCapabilityClassification,
) *providerEgressFacts {
	counts, ok := self.healthCounts[clientId]
	if ok {
		counts = classification.classifiedCounts(counts)
	}
	return self.egressFactsWithCounts(clientId, rollupCountryCode, egressIndex, egressQuality, settings, counts, ok)
}

// The provider's facts with the window counts given: hasCounts false for a
// provider without accepted outcomes in the window.
func (self providerCountFilter) egressFactsWithCounts(
	clientId server.Id,
	rollupCountryCode *string,
	egressIndex *int,
	egressQuality *bool,
	settings *EgressIndexSettings,
	counts ProviderEgressHealthCounts,
	hasCounts bool,
) *providerEgressFacts {
	publishedCountryCode := normalizeCountryCode(rollupCountryCode)
	observedCountryCode := self.countryCodes[clientId]
	urlIndex := EgressIndex{}
	// the Online rule decides by the general catalog's outcomes alone
	onlineCounts := counts
	onlineUrlIndex := EgressIndex{}
	if hasCounts {
		urlIndex = ComputeEgressIndex(&EgressHealthRun{MeasuredAt: counts.MeasuredAt, OkCount: counts.OKCount, Total: counts.Total}, self.now, settings)
		onlineCounts = counts.onlineCounts()
		onlineUrlIndex = ComputeEgressIndex(&EgressHealthRun{MeasuredAt: onlineCounts.MeasuredAt, OkCount: onlineCounts.OKCount, Total: onlineCounts.Total}, self.now, settings)
	}
	return &providerEgressFacts{
		arinRisk:                self.arinRisk[clientId],
		arinNonQuality:          self.arinNonQuality[clientId],
		reliabilityFailed:       self.failsReliability(clientId),
		blackholed:              self.isBlackholed(clientId),
		tlsAuthenticationFailed: self.tlsAuthenticationFailed[clientId],
		zeroCarry:               self.zeroCarry[clientId],
		qualityRunsMet:          providerQualityUrlRunsMet(counts, urlIndex),
		speedRunsMet:            providerSpeedUrlRunsMet(counts, urlIndex),
		// a provider nobody has located, or whose own country is unknown,
		// cannot contradict itself
		countryMismatch: settings.CountryGate &&
			observedCountryCode != "" &&
			publishedCountryCode != "" &&
			observedCountryCode != publishedCountryCode,
		egressIndex:   egressIndex,
		egressQuality: urlIndex.QualityVerdict(),
		// the guard carries the kill switch and the ratio it was decided
		// under: a fleet pass's own settings, or the score export's for a
		// scoped reader
		noUrlSuccess: providerCarriesNoUrl(onlineCounts, onlineUrlIndex) &&
			self.onlineSuccessBaseline.noSuccessAppliesIn(publishedCountryCode),
		lowUrlSuccess: self.onlineSuccessBaseline.belowUrlRatioIn(onlineCounts, onlineUrlIndex, publishedCountryCode) ||
			self.onlineSuccessBaseline.stoppedCarryingIn(onlineCounts, onlineUrlIndex, publishedCountryCode),
		modernOutcome: classifyProviderModernEvidence(self.modernEvidence[clientId], self.now),
		// at the filter's instant, as every reader decides it
		modernGate: settings.RequiresModernProvider(self.now),
	}
}

// A provider's accepted URL outcomes in the evidence window and the index
// they give now: no Evidence when there are none, or none current.
func (self providerCountFilter) urlIndex(clientId server.Id, settings *EgressIndexSettings) (ProviderEgressHealthCounts, EgressIndex) {
	counts, ok := self.healthCounts[clientId]
	if !ok {
		return counts, EgressIndex{}
	}
	return counts, ComputeEgressIndex(&EgressHealthRun{MeasuredAt: counts.MeasuredAt, OkCount: counts.OKCount, Total: counts.Total}, self.now, settings)
}

// The part of a provider's accepted URL outcomes the Online rule, its URL
// ratio and its country guard decide by, the general catalog's outcomes
// (ProviderEgressHealthCounts.General), and the index they give now: no
// Evidence when there are none, or none current.
func (self providerCountFilter) onlineUrlIndex(clientId server.Id, settings *EgressIndexSettings) (ProviderEgressHealthCounts, EgressIndex) {
	counts, ok := self.healthCounts[clientId]
	if !ok {
		return counts, EgressIndex{}
	}
	online := counts.onlineCounts()
	return online, ComputeEgressIndex(&EgressHealthRun{MeasuredAt: online.MeasuredAt, OkCount: online.OKCount, Total: online.Total}, self.now, settings)
}

// Decides bucket membership once. The historical rollout flag has no authority
// to admit unmeasured rows or bypass common gates.
func decideProviderEgress(facts *providerEgressFacts, egressTestEnabled bool) providerEgressDecision {
	switch {
	case facts.reliabilityFailed:
		return providerEgressDecision{
			reason:       ProviderExcludedReliability,
			hardExcluded: true,
		}
	case facts.arinRisk:
		return providerEgressDecision{
			reason:       ProviderExcludedArinRisk,
			hardExcluded: true,
		}
	case facts.tlsAuthenticationFailed:
		return providerEgressDecision{
			reason:       ProviderExcludedTls,
			hardExcluded: true,
		}
	case facts.zeroCarry:
		// Its contracts from several networks carried nothing, while every
		// URL probe failed: out of every bucket, result and count, whatever
		// the country guard says. The URL probe
		// keeps measuring it, and a success, a new app version or the
		// verdict's expiry brings it back (provider_zero_carry.go).
		return providerEgressDecision{
			reason:       ProviderExcludedZeroCarry,
			hardExcluded: true,
		}
	}

	modern := facts.modernOutcome == ProviderModernOutcomeModern
	switch {
	case facts.noUrlSuccess:
		// Measured repeatedly and never carried a URL: out of every bucket
		// and the counts, but no hard exclusion. Probing continues, and the
		// first success brings the provider back on the next pass.
		return providerEgressDecision{
			reason: ProviderExcludedNoSuccess,
			modern: modern,
		}
	case facts.lowUrlSuccess:
		// Measured repeatedly with successes, but too few for the Online URL
		// ratio: out of every bucket and the counts as above, and no hard
		// exclusion either. Probing continues, and a share back at the ratio
		// brings the provider back on the next pass.
		return providerEgressDecision{
			reason: ProviderExcludedLowSuccess,
			modern: modern,
		}
	case facts.egressQuality == nil:
		// no probe verdict at all, no negative mark but the exclusions and
		// no positive one: the online bucket, and counted, since it never
		// fails closed
		return providerEgressDecision{
			reason:  ProviderExcludedUnprobed,
			online:  true,
			counted: true,
			modern:  modern,
		}
	case !*facts.egressQuality:
		// A measured failing ratio belongs to online, not quality or speed.
		return providerEgressDecision{
			reason:  ProviderExcludedHealth,
			online:  true,
			counted: true,
			modern:  modern,
		}
	default:
		modernOutcome := facts.modernOutcome
		if modernOutcome == "" {
			modernOutcome = ProviderModernOutcomeNoEvidence
		}
		// A passing ratio on too few runs, or for Quality on runs too close
		// together, is no verdict for that bucket yet (the native URL-run
		// minimums): online and counted, out of the bucket as unprobed. The
		// modern provider gate reads only the providers the other rules
		// admit, so one short for both buckets has no gate outcome and
		// counts as unprobed; one the gate reads counts as not_modern first.
		quality := !facts.arinNonQuality && facts.qualityRunsMet
		speed := facts.speedRunsMet
		decision := providerEgressDecision{
			quality:                 quality,
			speed:                   speed,
			online:                  true,
			counted:                 true,
			qualityBeforeModernGate: quality,
			speedBeforeModernGate:   speed,
			modern:                  modern,
		}
		if quality || speed {
			decision.modernOutcome = modernOutcome
		}
		switch {
		case facts.modernGate && decision.modernOutcome != "" && modernOutcome != ProviderModernOutcomeModern:
			// The probe has not shown end-to-end post-quantum encryption with
			// resizable transfer windows: out of both native buckets, still
			// online and counted. Probing goes on, and evidence of both
			// brings the provider back on the next pass.
			decision.quality = false
			decision.speed = false
			decision.reason = ProviderExcludedNotModern
		case !facts.qualityRunsMet || !facts.speedRunsMet:
			// Probing goes on, and the run that meets a minimum brings the
			// provider into that bucket on the next pass, while its ratio
			// still passes.
			decision.reason = ProviderExcludedUnprobed
		case facts.arinNonQuality:
			decision.reason = ProviderExcludedArinNonQuality
		}
		return decision
	}
}

// The bucket a request in rankMode borrows from first when its own comes up
// short, false for a mode that is neither. Online borrows from nothing: it
// already holds every online provider.
func backfillRankMode(rankMode RankMode) (RankMode, bool) {
	switch rankMode {
	case RankModeQuality:
		return RankModeSpeed, true
	case RankModeSpeed:
		return RankModeQuality, true
	default:
		return "", false
	}
}

// How many providers each FindProviders2 answer borrowed from outside its own
// bucket (GEOMAP §10.3 "Backfill"), per
// requested rank mode, so a mass probe failure that empties a bucket shows as
// a wave of backfill rather than as a silent change in what users are handed.
// Every non-forced answer to a location request is observed, a zero included,
// so the answer rate and the borrowed per answer read from the one series.
var findProviders2BackfillProviders = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "urnetwork_provider_backfill",
	Help:    "Providers a FindProviders2 answer borrowed from outside its own bucket, per requested rank mode",
	Buckets: []float64{0, 1, 2, 5, 10, 20, 50, 100},
}, []string{"rank_mode"})

// Every provider those answers held, native and borrowed, so the borrowed share of what users were handed reads
// as one ratio -- what SIGNALS.md §2.19b alerts on when it stays above half.
var findProviders2AnsweredProviders = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_answered_total",
	Help: "Providers FindProviders2 location answers held, native and borrowed, per requested rank mode",
}, []string{"rank_mode"})

// Cached common gate failures cover normal, explicit client and force_minimum
// paths. Candidates outside a published cohort use bounded database reads.
// The single key of builds before the shards, which readers still read for a
// shard that holds no publication.
const providerHardExclusionsKey = "{provider_hard_exclusions}"

// The same atomic set carries evidence that even an empty publication exists.
// This reserved member cannot be a provider id. Older writers omit it.
const providerHardExclusionsReadyMember = "ready:v2"

// A cohort publication identifies each client whose evidence was loaded. It
// deliberately omits ready:v2: older readers must read through, not mistake a
// missing historical client for an allowed one.
const providerHardExclusionsCohortReadyMember = "ready:v3:cohort"

// A reserved namespace keeps coverage distinct from positive exclusions.
func providerHardExclusionsCheckedMember(clientId server.Id) string {
	return "checked:" + clientId.String()
}

// A provider's exclusion and checked members, as clientId.String() and
// providerHardExclusionsCheckedMember format them, from one allocation. Every
// request reads both for each of its candidates, and Id.String formats
// through fmt.
func providerHardExclusionsMembers(clientId server.Id) (member string, checkedMember string) {
	const checkedPrefix = "checked:"
	var b [len(checkedPrefix) + 36]byte
	copy(b[:], checkedPrefix)
	id := b[len(checkedPrefix):]
	hex.Encode(id[0:8], clientId[0:4])
	id[8] = '-'
	hex.Encode(id[9:13], clientId[4:6])
	id[13] = '-'
	hex.Encode(id[14:18], clientId[6:8])
	id[18] = '-'
	hex.Encode(id[19:23], clientId[8:10])
	id[23] = '-'
	hex.Encode(id[24:36], clientId[10:16])
	checkedMember = string(b[:])
	return checkedMember[len(checkedPrefix):], checkedMember
}

// The hard exclusions are also published sharded by client id
// (provider_set_shards.go), so readers spread over the cluster and keep a
// per-process copy (provider_set_snapshot.go) instead of reading the one
// {provider_hard_exclusions} slot for every page of every find request.
// Every shard holds the cohort ready member and the checked and excluded
// members of its clients; a shard without a ready member holds no
// publication.
//
// Rollout: the build before this one wrote both layouts and read the single
// key only for a shard that holds no publication. This one writes only the
// shards; the single key's ttl removes it, and readers keep reading it for a
// shard without a publication, which then reads through to the database as
// a missing single key always did. Builds before the shards read only the
// single key, so this build follows one that every reader runs.
const providerHardExclusionsShardCount = 16

var providerHardExclusionsShardKeys = providerSetShardKeys("provider_hard_exclusions", providerHardExclusionsShardCount)

// The flags of a client in a hard-exclusion shard.
const (
	providerHardExclusionsFlagExcluded uint8 = 1 << iota
	providerHardExclusionsFlagChecked
)

// A member as a shard holds it: a ready member, a checked id or an excluded
// id. Other members, which a newer publisher may add, are skipped.
func parseProviderHardExclusionsMember(member string) (providerSetMember, bool) {
	switch member {
	case providerHardExclusionsReadyMember, providerHardExclusionsCohortReadyMember:
		return providerSetMember{marker: member}, true
	}
	flag := providerHardExclusionsFlagExcluded
	if idString, ok := strings.CutPrefix(member, "checked:"); ok {
		member = idString
		flag = providerHardExclusionsFlagChecked
	}
	clientId, err := server.ParseId(member)
	if err != nil {
		return providerSetMember{}, false
	}
	return providerSetMember{clientId: clientId, flag: flag}, true
}

// This process's copy of the sharded hard exclusions.
var providerHardExclusionsSnapshot = newProviderSetSnapshot(
	"hard_exclusions",
	defaultProviderSetSnapshotSettings(),
	providerHardExclusionsShardKeys,
	parseProviderHardExclusionsMember,
	redisProviderSetSnapshotIo{},
	time.Now,
)

// A reset environment reads the shards again.
func init() {
	server.OnReset(func() {
		providerHardExclusionsSnapshot.reset()
	})
}

// Replace exclusions, checked identities and their expiry, for each shard
// whose members changed in one transaction with its generation
// (publishProviderSetShards). A shard that fails keeps its previous
// publication until its ttl, and the error fails the export, which runs
// again.
func publishProviderHardExclusions(ctx context.Context, clientIds []server.Id, filter providerCountFilter, ttl time.Duration) error {
	shardMembers := make([][]string, providerHardExclusionsShardCount)
	for i := range shardMembers {
		shardMembers[i] = []string{providerHardExclusionsCohortReadyMember}
	}
	seen := map[server.Id]bool{}
	for _, clientId := range clientIds {
		if seen[clientId] {
			continue
		}
		seen[clientId] = true
		shard := providerSetShard(clientId, providerHardExclusionsShardCount)
		member, checkedMember := providerHardExclusionsMembers(clientId)
		shardMembers[shard] = append(shardMembers[shard], checkedMember)
		if filter.hasHardEgressFailure(clientId) {
			shardMembers[shard] = append(shardMembers[shard], member)
		}
	}
	var returnErr error
	server.Redis(ctx, func(r server.RedisClient) {
		_, returnErr = publishProviderSetShards(ctx, r, providerHardExclusionsShardKeys, shardMembers, ttl)
	})
	// this process's own readers see the publication at once
	providerHardExclusionsSnapshot.invalidate()
	return returnErr
}

// Bound every input before evaluating the shared fleet policy. Without these
// request-only relation names, hashed EXISTS alternatives can scan the fleet
// even though the outer candidate list and returned rows are bounded. With
// witnessRequired (providerReliabilityWitnessRequiredSql, read by the caller
// before, since these names shadow the fleet's scores), a connected provider
// without a completed reliability check is held too
// (providerReliabilityUncheckedSql).
func providerHardExclusionsSql(witnessRequired bool) string {
	uncheckedSql := ""
	if witnessRequired {
		uncheckedSql = `
		UNION
		` + providerReliabilityUncheckedSql(true)
	}
	return `
		WITH client_connection_reliability_score AS MATERIALIZED (
			SELECT client_id, lookback_index, independent_reliability_weight
			FROM client_connection_reliability_score WHERE client_id = ANY($1)
		), provider_egress_health AS MATERIALIZED (
			SELECT client_id, tls_authentication_failure, legacy_tls_authentication_failure, legacy_tls_cleared_at
			FROM provider_egress_health WHERE client_id = ANY($1)
		), provider_egress_url_security AS MATERIALIZED (
			SELECT client_id, tls_failure, tls_verdict
			FROM provider_egress_url_security WHERE client_id = ANY($1) AND tls_failure
		), provider_zero_carry AS MATERIALIZED (
			` + providerZeroCarryHardExclusionSql() + `
		)
		SELECT client_id
		FROM network_client_location_reliability AS provider_location
		WHERE client_id = ANY($1) AND NOT (` + providerEgressEligibilitySql("provider_location") + `)` + uncheckedSql + `
		UNION
		SELECT client_id
		FROM provider_egress_health
		WHERE client_id = ANY($1) AND tls_authentication_failure = true
		UNION
		SELECT client_id FROM provider_egress_url_security AS url_security
		WHERE client_id = ANY($1) AND ` + providerUrlSecurityExcludesSql("url_security") + `
		UNION
		SELECT client_id FROM provider_zero_carry
	`
}

// Read complete v2 snapshots during a rolling upgrade, or the checked members
// of a v3 cohort. Missing coverage uses only those candidates on the primary
// database. Backend errors never become an empty exclusion set.
//
// A candidate is answered from this process's copy of its shard; without a
// usable copy, from its shard in redis; and while its shard holds no
// publication, from the single key. Every redis read carries at most
// DirectReadMaxMembers members a command, pipelined, so neither a page of a
// thousand candidates nor a fleet-wide read holds one node's thread.
func getProviderHardExclusions(ctx context.Context, clientIds []server.Id) (excludedClientIds map[server.Id]bool, returnErr error) {
	excludedClientIds = map[server.Id]bool{}
	if len(clientIds) == 0 {
		return
	}
	settings := providerHardExclusionsSnapshot.settings
	unknownClientIds := []server.Id{}
	unpublishedClientIds := []server.Id{}
	observe := func(source string, count int) {
		if 0 < count {
			providerSetCandidates.WithLabelValues(providerHardExclusionsSnapshot.name, source).Add(float64(count))
		}
	}
	if snapshot := providerHardExclusionsSnapshot.get(ctx); snapshot != nil {
		for _, clientId := range clientIds {
			shard := snapshot.shards[providerSetShard(clientId, providerHardExclusionsShardCount)]
			complete := shard.markers[providerHardExclusionsReadyMember]
			cohort := shard.markers[providerHardExclusionsCohortReadyMember]
			if !complete && !cohort {
				unpublishedClientIds = append(unpublishedClientIds, clientId)
				continue
			}
			flags := shard.clientIdFlags[clientId]
			// a mixed-version set is not a valid atomic publication
			covered := complete && !cohort || cohort && !complete && flags&providerHardExclusionsFlagChecked != 0
			if !covered {
				unknownClientIds = append(unknownClientIds, clientId)
			} else if flags&providerHardExclusionsFlagExcluded != 0 {
				excludedClientIds[clientId] = true
			}
		}
		observe("copy", len(clientIds)-len(unknownClientIds)-len(unpublishedClientIds))
	} else {
		var err error
		unknownClientIds, unpublishedClientIds, err = readProviderHardExclusionsDirect(ctx, clientIds, func(clientId server.Id) string {
			return providerHardExclusionsShardKeys[providerSetShard(clientId, providerHardExclusionsShardCount)].setKey
		}, settings.DirectReadMaxMembers, excludedClientIds)
		if err != nil {
			return nil, err
		}
		observe("shards", len(clientIds)-len(unknownClientIds)-len(unpublishedClientIds))
	}
	if 0 < len(unpublishedClientIds) {
		unknown, unpublished, err := readProviderHardExclusionsDirect(ctx, unpublishedClientIds, func(server.Id) string {
			return providerHardExclusionsKey
		}, settings.DirectReadMaxMembers, excludedClientIds)
		if err != nil {
			return nil, err
		}
		observe("single_key", len(unpublishedClientIds)-len(unknown)-len(unpublished))
		unknownClientIds = append(unknownClientIds, unknown...)
		unknownClientIds = append(unknownClientIds, unpublished...)
	}
	observe("database", len(unknownClientIds))
	if len(unknownClientIds) != 0 {
		unknownExcluded, err := readProviderHardExclusions(ctx, unknownClientIds)
		if err != nil {
			return nil, err
		}
		for clientId := range unknownExcluded {
			excludedClientIds[clientId] = true
		}
	}
	return
}

// Reads clientIds' exclusion and checked members from the set keyOf names
// for each, in SMISMEMBER commands of at most maxMembers members, each led by
// the two ready members so it reads as a publication of its own, in one
// pipeline. Adds the excluded to excludedClientIds; returns the candidates
// their set does not cover, and those whose set holds no publication.
func readProviderHardExclusionsDirect(
	ctx context.Context,
	clientIds []server.Id,
	keyOf func(server.Id) string,
	maxMembers int,
	excludedClientIds map[server.Id]bool,
) (unknownClientIds []server.Id, unpublishedClientIds []server.Id, returnErr error) {
	keyClientIds := map[string][]server.Id{}
	keys := []string{}
	for _, clientId := range clientIds {
		key := keyOf(clientId)
		if _, ok := keyClientIds[key]; !ok {
			keys = append(keys, key)
		}
		keyClientIds[key] = append(keyClientIds[key], clientId)
	}
	chunkUnits := providerSetChunkUnits(maxMembers, 2, 2)
	type chunkRead struct {
		clientIds []server.Id
		cmd       *redis.BoolSliceCmd
	}
	chunks := []*chunkRead{}
	server.Redis(ctx, func(r server.RedisClient) {
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, key := range keys {
				ids := keyClientIds[key]
				for start := 0; start < len(ids); start += chunkUnits {
					chunkClientIds := ids[start:min(start+chunkUnits, len(ids))]
					members := make([]any, 0, 2*len(chunkClientIds)+2)
					members = append(members, providerHardExclusionsReadyMember, providerHardExclusionsCohortReadyMember)
					for _, clientId := range chunkClientIds {
						member, checkedMember := providerHardExclusionsMembers(clientId)
						members = append(members, member, checkedMember)
					}
					chunks = append(chunks, &chunkRead{
						clientIds: chunkClientIds,
						cmd:       pipe.SMIsMember(ctx, key, members...),
					})
				}
			}
			return nil
		})
		if err != nil {
			returnErr = err
			return
		}
		for _, chunk := range chunks {
			memberships, err := chunk.cmd.Result()
			if err != nil {
				returnErr = err
				return
			}
			if len(memberships) != 2*len(chunk.clientIds)+2 {
				returnErr = fmt.Errorf("incomplete provider hard-exclusion membership response")
				return
			}
			complete, cohort := memberships[0], memberships[1]
			if !complete && !cohort {
				unpublishedClientIds = append(unpublishedClientIds, chunk.clientIds...)
				continue
			}
			for i, clientId := range chunk.clientIds {
				// a mixed-version set is not a valid atomic publication
				covered := complete && !cohort || cohort && !complete && memberships[2*i+3]
				if !covered {
					unknownClientIds = append(unknownClientIds, clientId)
				} else if memberships[2*i+2] {
					excludedClientIds[clientId] = true
				}
			}
		}
	})
	return
}

// Read-through uses the exporter's reliability, ARIN-risk, security and
// zero-carry rules without loading the fleet. Each query has at most 256
// distinct candidates and result rows; it observes the caller's context and
// never publishes a partial global set.
func readProviderHardExclusions(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
	const chunkSize = 256
	uniqueClientIds := make([]server.Id, 0, len(clientIds))
	seenClientIds := make(map[server.Id]bool, len(clientIds))
	for _, clientId := range clientIds {
		if !seenClientIds[clientId] {
			seenClientIds[clientId] = true
			uniqueClientIds = append(uniqueClientIds, clientId)
		}
	}
	excludedClientIds := map[server.Id]bool{}
	if len(uniqueClientIds) == 0 {
		return excludedClientIds, nil
	}
	var returnErr error
	// This is a safety decision, not an analytics read: do not use a replica
	// whose lag could re-admit a provider with a newly accepted hard verdict.
	server.Db(ctx, func(conn server.PgConn) {
		var witnessRequired bool
		if err := conn.QueryRow(ctx, `SELECT `+providerReliabilityWitnessRequiredSql()).Scan(&witnessRequired); err != nil {
			returnErr = err
			return
		}
		query := providerHardExclusionsSql(witnessRequired)
		for start := 0; start < len(uniqueClientIds); start += chunkSize {
			chunkClientIds := uniqueClientIds[start:min(start+chunkSize, len(uniqueClientIds))]
			chunkClientIdSet := make(map[server.Id]bool, len(chunkClientIds))
			for _, clientId := range chunkClientIds {
				chunkClientIdSet[clientId] = true
			}
			if err := ctx.Err(); err != nil {
				returnErr = err
				return
			}
			rows, err := conn.Query(ctx, query, chunkClientIds)
			if err != nil {
				returnErr = err
				return
			}
			func() {
				defer rows.Close()
				for rows.Next() {
					var clientId server.Id
					if err := rows.Scan(&clientId); err != nil {
						returnErr = err
						return
					}
					if !chunkClientIdSet[clientId] || excludedClientIds[clientId] {
						returnErr = fmt.Errorf("invalid provider hard-exclusion result population")
						return
					}
					excludedClientIds[clientId] = true
				}
				returnErr = rows.Err()
			}()
			if returnErr != nil {
				return
			}
		}
	}, server.OptReadOnly(), server.OptNoRetry())
	if returnErr != nil {
		return nil, returnErr
	}
	return excludedClientIds, nil
}

// The newer of a provider's two runs, the health run and the location probe,
// whatever their age, so a reader can tell stale evidence from none; nil when
// there is neither.
func egressEvidenceTime(run *EgressHealthRun, observedAt *time.Time) *time.Time {
	var evidenceTime *time.Time
	if run != nil {
		measuredAt := run.MeasuredAt.UTC()
		evidenceTime = &measuredAt
	}
	if observedAt != nil && (evidenceTime == nil || evidenceTime.Before(*observedAt)) {
		observedTime := observedAt.UTC()
		evidenceTime = &observedTime
	}
	return evidenceTime
}

// The dashboard's index label for a provider whose row the new rollup has not
// written.
const ProviderEgressIndexNone = "none"

// The online bucket's name where the buckets are labelled beside the two rank
// modes, and the rank mode a request names it by (RankModeOnline).
const ProviderEgressBucketOnline = RankModeOnline

// The three buckets, in the order the backfill borrows toward.
var ProviderEgressBuckets = []string{
	RankModeQuality,
	RankModeSpeed,
	ProviderEgressBucketOnline,
}

// The connected public pool as the rules see it, for the providers dashboard:
// how many providers of each bucket carry each index, and how many each rule
// leaves out.
type ProviderEgressCounts struct {
	// bucket (a rank mode, or online), then index label, to providers.
	// Membership uses the shared common gates, the URL-success rule and the
	// URL ratio.
	BucketIndexCounts map[string]map[string]int64
	// reason to providers, each under the first rule that took it out of a
	// bucket, every reason present
	ReasonCounts map[string]int64
	// the largest index the settings can produce
	MaxIndex int
	// the modern provider gate's shadow: native bucket (quality or speed),
	// then the gate's outcome, to the providers the other rules admit to
	// the bucket, whether or not the gate is on; every bucket and outcome
	// present
	ModernGateShadowCounts map[string]map[string]int64
	// the Online members by modern outcome, every outcome present
	// (FP2-MODERN.md, "Observability"); nil in a snapshot written before it
	ModernOnlineCounts map[string]int64
	// The classified decision's buckets by capability label
	// (FP2-PROTOCOL.md §8.1): bucket, then IP label, then protocol label, to
	// providers; every bucket and label pair present. A provider that is
	// not downgraded counts by its strict decision, which the classified one
	// equals for it.
	CapabilityCounts map[string]map[string]map[string]int64
	// The classified decision's buckets by post-quantum signal (§8.1,
	// §12.4): bucket, then signal, to providers; every bucket and signal
	// present.
	PostQuantumCounts map[string]map[string]int64
	// The seal-proven providers, the online bucket's positive signal, by
	// whether the platform lists a post-quantum identity key for them
	// (ProviderPostQuantumIdentityStates): the share that starts strict
	// post-quantum identity (network_client_post_quantum_identity.go). nil
	// when the listings could not be read, and in a snapshot written before it.
	PostQuantumIdentityCounts map[string]int64
}

// The IP and protocol labels the dashboard counts publish, in that order.
var ProviderEgressCapabilityIps = []string{
	ProviderCapabilityIpDualstack,
	ProviderCapabilityIpIpv4,
}

var ProviderEgressCapabilityProtocols = []string{
	ProviderCapabilityProtocolDualproto,
	ProviderCapabilityProtocolTcp,
}

// A provider's post-quantum signal in the window (FP2-PROTOCOL.md §12.4):
// its newest outcome positive, its newest outcome negative, or no outcome.
const (
	ProviderPostQuantumSignalPositive = "positive"
	ProviderPostQuantumSignalNegative = "negative"
	ProviderPostQuantumSignalNone     = "none"
)

// Every signal, in the order the gauge lists them.
var ProviderPostQuantumSignals = []string{
	ProviderPostQuantumSignalPositive,
	ProviderPostQuantumSignalNegative,
	ProviderPostQuantumSignalNone,
}

// The provider's post-quantum signal from its window counts. A positive and a
// negative outcome at the same instant read negative, as postQuantumPositive
// requires the positive one to be later.
func providerPostQuantumSignal(counts ProviderEgressHealthCounts) string {
	switch {
	case counts.postQuantumPositive():
		return ProviderPostQuantumSignalPositive
	case counts.PostQuantumNegativeAt != nil:
		return ProviderPostQuantumSignalNegative
	default:
		return ProviderPostQuantumSignalNone
	}
}

// Every bucket with every label pair at zero, for CapabilityCounts.
func newProviderEgressCapabilityCounts() map[string]map[string]map[string]int64 {
	bucketCapabilityCounts := map[string]map[string]map[string]int64{}
	for _, bucket := range ProviderEgressBuckets {
		ipProtocolCounts := map[string]map[string]int64{}
		for _, ip := range ProviderEgressCapabilityIps {
			protocolCounts := map[string]int64{}
			for _, protocol := range ProviderEgressCapabilityProtocols {
				protocolCounts[protocol] = 0
			}
			ipProtocolCounts[ip] = protocolCounts
		}
		bucketCapabilityCounts[bucket] = ipProtocolCounts
	}
	return bucketCapabilityCounts
}

// Every bucket with every signal at zero, for PostQuantumCounts.
func newProviderPostQuantumCounts() map[string]map[string]int64 {
	bucketSignalCounts := map[string]map[string]int64{}
	for _, bucket := range ProviderEgressBuckets {
		signalCounts := map[string]int64{}
		for _, signal := range ProviderPostQuantumSignals {
			signalCounts[signal] = 0
		}
		bucketSignalCounts[bucket] = signalCounts
	}
	return bucketSignalCounts
}

// Counts one provider into CapabilityCounts and PostQuantumCounts: in each
// bucket its classified decision admits, under its labels and its
// post-quantum signal.
func (self *ProviderEgressCounts) addCapability(decision providerEgressDecision, classification providerCapabilityClassification, signal string) {
	buckets := []string{}
	if decision.quality {
		buckets = append(buckets, RankModeQuality)
	}
	if decision.speed {
		buckets = append(buckets, RankModeSpeed)
	}
	if decision.online {
		buckets = append(buckets, ProviderEgressBucketOnline)
	}
	for _, bucket := range buckets {
		self.CapabilityCounts[bucket][classification.class.ip()][classification.class.protocol()] += 1
		self.PostQuantumCounts[bucket][signal] += 1
	}
}

// Decides every connected, valid, active, top-level provider with a Public
// provide key -- the population the online provider gauge counts -- as the
// client-score job would, with the rollout flag as it is now.
func CountProviderEgress(ctx context.Context) *ProviderEgressCounts {
	settings := egressIndexSettings()
	egressTestEnabled := providerEgressTestEnabled()

	counts := &ProviderEgressCounts{
		BucketIndexCounts:      map[string]map[string]int64{},
		ReasonCounts:           map[string]int64{},
		MaxIndex:               settings.MaxIndex(),
		ModernGateShadowCounts: newProviderModernGateShadowCounts(),
		ModernOnlineCounts:     newProviderModernOnlineCounts(),
		CapabilityCounts:       newProviderEgressCapabilityCounts(),
		PostQuantumCounts:      newProviderPostQuantumCounts(),
	}
	for _, bucket := range ProviderEgressBuckets {
		counts.BucketIndexCounts[bucket] = map[string]int64{}
	}
	for _, reason := range ProviderExcludedReasons {
		counts.ReasonCounts[reason] = 0
	}

	rows := []providerCountRow{}
	clientIds := []server.Id{}
	// the families each provider's connections prove, for its advertised
	// capability labels (FP2-PROTOCOL.md §3.1)
	clientIdIpFamilies := map[server.Id]uint8{}
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_client_location_reliability.client_id,
				network_client_location_reliability.egress_index,
				network_client_location_reliability.egress_quality,
				country_location.country_code,
				network_client_location_reliability.ipv4_proven,
				network_client_location_reliability.ipv6_proven,
				network_client.network_id
			FROM network_client_location_reliability
			INNER JOIN network_client ON
				network_client.client_id = network_client_location_reliability.client_id
			LEFT JOIN location AS country_location ON
				country_location.location_id = network_client_location_reliability.country_location_id
			WHERE
				network_client.active = true AND
				network_client.source_client_id IS NULL AND
				network_client_location_reliability.connected = true AND
				network_client_location_reliability.valid = true AND
				EXISTS (
					SELECT 1 FROM provide_key
					WHERE
						provide_key.client_id = network_client_location_reliability.client_id AND
						provide_key.provide_mode = $1
				)
			`,
			ProvideModePublic,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row providerCountRow
				var ipv4Proven, ipv6Proven bool
				server.Raise(result.Scan(&row.clientId, &row.egressIndex, &row.egressQuality, &row.claimedCountryCode, &ipv4Proven, &ipv6Proven, &row.networkId))
				rows = append(rows, row)
				clientIds = append(clientIds, row.clientId)
				clientIdIpFamilies[row.clientId] = clientScoreIpFamilies(ipv4Proven, ipv6Proven)
			}
		})
	})
	// the online bucket's seal-proven providers, for the post-quantum
	// identity share
	sealProvenClientIds := []server.Id{}
	// Capture the exact dashboard population before loading its evidence.
	// Quality follows the score export's published ARIN decision.
	countFilter := newProviderQualityFilterForClients(ctx, clientIds)
	// the URL-success rule's country guard over this same population, its
	// margin held against the export's last published guard
	countFilter.onlineSuccessBaseline = newProviderOnlineSuccessBaseline(countFilter, providerCountRowCountryCodes(rows), providerCountRowNetworkIds(rows), settings, readProviderOnlineSuccessPreviousBaseline(ctx, "the dashboard counts"))
	for _, row := range rows {
		facts := countFilter.egressFacts(row.clientId, row.claimedCountryCode, row.egressIndex, row.egressQuality, settings)
		decision := decideProviderEgress(facts, egressTestEnabled)
		countProviderModernOnline(counts.ModernOnlineCounts, facts, decision)
		// the index as the dashboard labels it
		indexLabel := ProviderEgressIndexNone
		if row.egressIndex != nil {
			indexLabel = strconv.Itoa(*row.egressIndex)
		}
		if decision.quality {
			counts.BucketIndexCounts[RankModeQuality][indexLabel] += 1
		}
		if decision.speed {
			counts.BucketIndexCounts[RankModeSpeed][indexLabel] += 1
		}
		if decision.online {
			counts.BucketIndexCounts[ProviderEgressBucketOnline][indexLabel] += 1
		}
		if decision.reason != "" {
			counts.ReasonCounts[decision.reason] += 1
		}
		countProviderModernGateShadow(counts.ModernGateShadowCounts, decision)
		// the classified decision (FP2-PROTOCOL.md §3.4), which selector-mode
		// requests draw by; the strict one above stays what the other counts
		// read
		healthCounts := countFilter.healthCounts[row.clientId]
		classification := classifyProviderCapabilityOfFamilies(healthCounts, clientIdIpFamilies[row.clientId], countFilter.now, settings)
		classifiedDecision := decision
		if classification.downgraded() {
			classifiedFacts := countFilter.classifiedEgressFacts(row.clientId, row.claimedCountryCode, row.egressIndex, row.egressQuality, settings, classification)
			classifiedDecision = decideProviderEgress(classifiedFacts, egressTestEnabled)
		}
		signal := providerPostQuantumSignal(healthCounts)
		counts.addCapability(classifiedDecision, classification, signal)
		if classifiedDecision.online && signal == ProviderPostQuantumSignalPositive {
			sealProvenClientIds = append(sealProvenClientIds, row.clientId)
		}
	}
	counts.PostQuantumIdentityCounts = countProviderPostQuantumIdentity(ctx, sealProvenClientIds, ReadClientPostQuantumKeyListed)
	return counts
}

// The seal-proven providers by whether a post-quantum identity key is listed
// for them, every state present; nil when the listings cannot be read, so an
// unknown never reads as a share.
func countProviderPostQuantumIdentity(
	ctx context.Context,
	sealProvenClientIds []server.Id,
	readListed func(context.Context, []server.Id) (map[server.Id]bool, error),
) map[string]int64 {
	listed, err := readListed(ctx, sealProvenClientIds)
	if err != nil {
		return nil
	}
	counts := map[string]int64{
		ProviderPostQuantumIdentityListed:   0,
		ProviderPostQuantumIdentityUnlisted: 0,
	}
	for _, clientId := range sealProvenClientIds {
		if listed[clientId] {
			counts[ProviderPostQuantumIdentityListed] += 1
		} else {
			counts[ProviderPostQuantumIdentityUnlisted] += 1
		}
	}
	return counts
}

// One provider as the rules of GEOMAP §10.3 see it, for `bringyourctl provider
// inspect`.
type ProviderEgressInspection struct {
	ClientId  server.Id
	Connected bool
	Valid     bool
	// the country the provider is published under, "" when unknown
	PublishedCountryCode string
	MaxNetTypeScore      int
	MaxNetTypeScoreSpeed int
	// the rollup's columns
	EgressIndex        *int
	EgressQuality      *bool
	EgressEvidenceTime *time.Time
	// the latest health run, and the index it gives now, which the next
	// rollup will store
	HealthRun    *ProviderEgressHealth
	CurrentIndex EgressIndex
	// the country a fresh probe observed the exit in, "" for none
	ObservedCountryCode     string
	Blackholed              bool
	TlsAuthenticationFailed bool
	ArinRisk                bool
	ArinNonQuality          bool
	// the published ARIN serving epoch ArinNonQuality follows; 0 is the
	// provider's latest slot
	ArinServingEpoch  int64
	ReliabilityFailed bool
	// the zero-carry verdict in force (provider_zero_carry.go), nil for none
	ZeroCarry       *ProviderZeroCarryVerdict
	UrlSuccessCount int
	UrlErrorCount   int
	// the same over the general catalog's outcomes alone, which the Online
	// rule, its URL ratio and its country guard read (D4); equal to the above
	// while every scored outcome is general
	OnlineUrlSuccessCount int
	OnlineUrlErrorCount   int
	// whether the accepted URL runs in the evidence window meet the native
	// URL-run minimums (egress_native_min_runs.go) for Quality and for Speed
	QualityUrlRunsMet bool
	SpeedUrlRunsMet   bool
	// measured at least ProviderOnlineMinMeasuredUrlRuns times in the
	// evidence window without one success, whatever the rule then decides
	NoUrlSuccess bool
	// measured as often, with a success but below the Online URL ratio the
	// score export published, whatever the rule then decides; false while
	// the published ratio is off or no trusted guard is readable
	BelowOnlineUrlRatio bool
	// the URL-success rule as the score export last published it, which the
	// decision below follows rather than Settings: whether a trusted guard
	// was readable, when it was computed and published, the kill switch,
	// floor and margin the export applied, the published country's measured
	// Online providers and those with a success, and whether the country is
	// exempt
	OnlineSuccessBaselineKnown       bool
	OnlineSuccessBaselineTime        time.Time
	OnlineSuccessBaselinePublishTime time.Time
	OnlineSuccessBaselineEnabled     bool
	OnlineSuccessBaselineFloor       float64
	OnlineSuccessBaselineMargin      float64
	OnlineSuccessCountryMeasured     int
	OnlineSuccessCountrySucceeded    int
	OnlineSuccessCountryExempt       bool
	// the outlier networks the published guard left out of the country's
	// share, with their measured Online providers and those with a success,
	// which the two above include
	OnlineSuccessCountryOutlierNetworks  int
	OnlineSuccessCountryOutlierMeasured  int
	OnlineSuccessCountryOutlierSucceeded int
	// the Online URL ratio the score export applied, zero for off, and
	// whether it kept the country exemption
	OnlineUrlSuccessBaselineRatio          float64
	OnlineUrlRatioBaselineCountryExemption bool
	// the modern provider gate: the provider's evidence row, nil without
	// one, the outcome it gives now, and whether the gate holds Quality and
	// Speed under Settings at ModernGateTime, the instant this inspection
	// decided at; the decision below applies the outcome when it does
	ModernEvidence    *ProviderModernEvidenceRecord
	ModernOutcome     string
	ModernGate        bool
	ModernGateTime    time.Time
	EgressTestEnabled bool
	Settings          *EgressIndexSettings
	// the decision, as the client-score job makes it
	Reason       string
	HardExcluded bool
	Quality      bool
	Speed        bool
	Online       bool
	Counted      bool
}

// Reads one provider's rollup and accepted URL evidence for operator inspection.
// This diagnostic reads the publication pass's evidence for this provider only.
func InspectProviderEgress(ctx context.Context, clientId server.Id) *ProviderEgressInspection {
	var inspection *ProviderEgressInspection
	var publishedCountryCode *string
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_client_location_reliability.connected,
				network_client_location_reliability.valid,
				network_client_location_reliability.max_net_type_score,
				network_client_location_reliability.max_net_type_score_speed,
				network_client_location_reliability.egress_index,
				network_client_location_reliability.egress_quality,
				network_client_location_reliability.egress_evidence_time,
				country_location.country_code
			FROM network_client_location_reliability
			LEFT JOIN location AS country_location ON
				country_location.location_id = network_client_location_reliability.country_location_id
			WHERE network_client_location_reliability.client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				inspection = &ProviderEgressInspection{
					ClientId: clientId,
				}
				server.Raise(result.Scan(
					&inspection.Connected,
					&inspection.Valid,
					&inspection.MaxNetTypeScore,
					&inspection.MaxNetTypeScoreSpeed,
					&inspection.EgressIndex,
					&inspection.EgressQuality,
					&inspection.EgressEvidenceTime,
					&publishedCountryCode,
				))
			}
		})
	})
	if inspection == nil {
		return nil
	}

	inspection.Settings = egressIndexSettings()
	inspection.EgressTestEnabled = providerEgressTestEnabled()
	countFilter := newProviderQualityFilterForClients(ctx, []server.Id{clientId})
	// one provider cannot measure its country, so the guard, its kill switch
	// and floor included, is the score export's
	baseline := getProviderOnlineSuccessBaseline(ctx)
	countFilter.onlineSuccessBaseline = baseline

	facts := countFilter.egressFacts(
		clientId,
		publishedCountryCode,
		inspection.EgressIndex,
		inspection.EgressQuality,
		inspection.Settings,
	)
	decision := decideProviderEgress(facts, inspection.EgressTestEnabled)
	inspection.PublishedCountryCode = normalizeCountryCode(publishedCountryCode)
	if baseline != nil {
		inspection.OnlineSuccessBaselineKnown = true
		inspection.OnlineSuccessBaselineTime = baseline.computeTime
		inspection.OnlineSuccessBaselinePublishTime = baseline.publishTime
		inspection.OnlineSuccessBaselineEnabled = baseline.enabled
		inspection.OnlineSuccessBaselineFloor = baseline.floor
		inspection.OnlineSuccessBaselineMargin = baseline.margin
		count := baseline.countryCodeCounts[inspection.PublishedCountryCode]
		inspection.OnlineSuccessCountryMeasured = count.Measured
		inspection.OnlineSuccessCountrySucceeded = count.Succeeded
		inspection.OnlineSuccessCountryOutlierNetworks = count.OutlierNetworks
		inspection.OnlineSuccessCountryOutlierMeasured = count.OutlierMeasured
		inspection.OnlineSuccessCountryOutlierSucceeded = count.OutlierSucceeded
		inspection.OnlineUrlSuccessBaselineRatio = baseline.urlSuccessRatio
		inspection.OnlineUrlRatioBaselineCountryExemption = baseline.urlRatioCountryExemption
	}
	inspection.OnlineSuccessCountryExempt = baseline.exempt(inspection.PublishedCountryCode)
	inspection.ObservedCountryCode = countFilter.countryCodes[clientId]
	inspection.Blackholed = facts.blackholed
	inspection.TlsAuthenticationFailed = facts.tlsAuthenticationFailed
	inspection.ArinRisk = facts.arinRisk
	inspection.ArinNonQuality = facts.arinNonQuality
	inspection.ArinServingEpoch = countFilter.arindbServingEpoch
	inspection.ReliabilityFailed = facts.reliabilityFailed
	if facts.zeroCarry {
		inspection.ZeroCarry = GetProviderZeroCarryVerdict(ctx, clientId, countFilter.now)
	}
	inspection.QualityUrlRunsMet = facts.qualityRunsMet
	inspection.SpeedUrlRunsMet = facts.speedRunsMet
	inspection.ModernEvidence = countFilter.modernEvidence[clientId]
	inspection.ModernOutcome = facts.modernOutcome
	inspection.ModernGate = facts.modernGate
	inspection.ModernGateTime = countFilter.now
	inspection.Reason = decision.reason
	inspection.HardExcluded = decision.hardExcluded
	inspection.Quality = decision.quality
	inspection.Speed = decision.speed
	inspection.Online = decision.online
	inspection.Counted = decision.counted

	inspection.HealthRun = GetProviderEgressHealth(ctx, clientId)
	var run *EgressHealthRun
	if counts, ok := countFilter.healthCounts[clientId]; ok {
		inspection.UrlSuccessCount = counts.OKCount
		inspection.UrlErrorCount = counts.Total - counts.OKCount
		online := counts.onlineCounts()
		inspection.OnlineUrlSuccessCount = online.OKCount
		inspection.OnlineUrlErrorCount = online.Total - online.OKCount
		run = &EgressHealthRun{
			MeasuredAt: counts.MeasuredAt,
			OkCount:    counts.OKCount,
			Total:      counts.Total,
		}
	}
	// the Online rule's view: the general catalog's outcomes alone
	inspection.NoUrlSuccess = providerCarriesNoUrl(countFilter.onlineUrlIndex(clientId, inspection.Settings))
	if baseline != nil {
		counts, urlIndex := countFilter.onlineUrlIndex(clientId, inspection.Settings)
		inspection.BelowOnlineUrlRatio = providerBelowOnlineUrlRatio(counts, urlIndex, baseline.urlSuccessRatio)
	}
	inspection.CurrentIndex = ComputeEgressIndex(run, server.NowUtc(), inspection.Settings)
	return inspection
}

// A stored country code as the rules compare it: lower case, without the
// padding a char(2) column can carry, "" for none.
func normalizeCountryCode(countryCode *string) string {
	if countryCode == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*countryCode))
}

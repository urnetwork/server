// FindProviders2 in selector mode (FP2-PROTOCOL.md §5, §6): a request that
// names the capabilities its window wants (FindProviders2Args.Select) is
// filled from the classified buckets in the decided order (D7.2), as D11.1
// and D11.2 refine it:
//
//  1. the window's IPv6 need, from dualstack providers: A, then C; A and C
//     as one pool for any;
//  2. the requested protocol's classes as one pool: A and B for dualproto, C
//     and D for tcp, all four for any;
//  3. only for a dualproto request that is not enough, the tcp classes C and
//     D as overflow, each at the overflow band's tier.
//
// A request for protocol any (owner, 2026-11-13, for the hosted proxies'
// windows) prefers neither protocol: its one pool ranks dualproto and tcp
// providers by the request's rank mode alone, with no overflow and no
// overflow band.
//
// Every answered provider carries its labels. A request without select never
// comes here: it is answered by today's code, the hard gate exactly (D7.1).
//
// Each phase fills like a legacy request, within its pool: the requested
// mode's natives, then the other mode's natives at the backfill offset,
// then the Online union at twice the offset (a request that excludes the
// Quality pool, network_client_location_quality_pool.go, borrows no Quality
// native, so its speed request goes from Speed to the Online union); an
// Online request draws the pool's Online members uniformly, and
// force_minimum the pool's forced records. A force_minimum phase whose
// forced records answered nothing
// takes the online fallback: the pool's Online members drawn uniformly, as
// an Online request draws them, at twice the offset (owner decision
// 2026-12-06). A phase never redraws a provider an earlier phase or a name
// answered. The location fallback climbs only while every pool the level
// read was published without an admitted provider, so a level whose Online
// members answer is not climbed past.
//
// Once every level and fill has drawn, a request that names its window and
// still leaves the window's open slots uncovered for want of distinct payout
// parties draws its shortfall: second exits of the parties it holds one of,
// from the level's pools in their order (provider_payout_diversity.go,
// drawShortfall). Legacy mode has none.
//
// This is the legacy body of FindProviders2 per pool. Legacy mode is left
// exactly as it was, at the cost of the duplication; a fix to one is checked
// against the other.
package model

import (
	"context"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/stats"
)

// The band of an overflow provider (§6.6): its tier carries this many
// backfill offsets, after the native (0), borrowed (1) and Online (2) bands,
// so with any demerits a client adds every main-pool provider still ranks
// ahead of every overflow one.
const findProviders2OverflowBand = 3

// The selectors of one selector-mode request, every default filled (§5.1).
type findProviders2Selection struct {
	ip                   string
	protocol             string
	targetCount          int
	heldCount            int
	dualstackTargetCount int
	heldDualstackCount   int
}

// Validates a request's selectors before any spec is read, and fills their
// defaults (§5.3). Each refusal is a 400 in the "<code> message" convention.
func newFindProviders2Selection(args *FindProviders2Args) (*findProviders2Selection, error) {
	selection := &findProviders2Selection{
		ip:       ProviderCapabilityIpDualstack,
		protocol: ProviderCapabilityProtocolDualproto,
	}
	if ip := args.Select.Ip; ip != nil {
		switch *ip {
		case ProviderCapabilityIpDualstack, ProviderCapabilityIpIpv4:
			selection.ip = *ip
		default:
			return nil, fmt.Errorf("400 unknown select.ip %q", *ip)
		}
	}
	if protocol := args.Select.Protocol; protocol != nil {
		switch *protocol {
		case ProviderCapabilityProtocolDualproto, ProviderCapabilityProtocolTcp, ProviderCapabilityProtocolAny:
			selection.protocol = *protocol
		default:
			return nil, fmt.Errorf("400 unknown select.protocol %q", *protocol)
		}
	}
	selection.targetCount = max(args.Count, 1)
	if targetCount := args.Select.TargetCount; targetCount != nil {
		if *targetCount < 1 {
			return nil, fmt.Errorf("400 select.target_count must be at least 1")
		}
		selection.targetCount = *targetCount
	}
	if heldCount := args.Select.HeldCount; heldCount != nil {
		if *heldCount < 0 {
			return nil, fmt.Errorf("400 select.held_count must not be negative")
		}
		selection.heldCount = *heldCount
	}
	selection.dualstackTargetCount = 1
	if dualstackTargetCount := args.Select.DualstackTargetCount; dualstackTargetCount != nil {
		if *dualstackTargetCount < 0 {
			return nil, fmt.Errorf("400 select.dualstack_target_count must not be negative")
		}
		selection.dualstackTargetCount = *dualstackTargetCount
	}
	if heldDualstackCount := args.Select.HeldDualstackCount; heldDualstackCount != nil {
		if *heldDualstackCount < 0 {
			return nil, fmt.Errorf("400 select.held_dualstack_count must not be negative")
		}
		selection.heldDualstackCount = *heldDualstackCount
	}
	// an ipv4 request has no IPv6 minimum, whatever it sends
	if selection.ip == ProviderCapabilityIpIpv4 {
		selection.dualstackTargetCount = 0
	}
	return selection, nil
}

// The echo of the selectors applied (§5.2).
func (self *findProviders2Selection) echo() *FindProviders2Select {
	ip, protocol := self.ip, self.protocol
	targetCount, heldCount := self.targetCount, self.heldCount
	dualstackTargetCount, heldDualstackCount := self.dualstackTargetCount, self.heldDualstackCount
	return &FindProviders2Select{
		Ip:                   &ip,
		Protocol:             &protocol,
		TargetCount:          &targetCount,
		HeldCount:            &heldCount,
		DualstackTargetCount: &dualstackTargetCount,
		HeldDualstackCount:   &heldDualstackCount,
	}
}

// How many dualstack providers the window still wants (D11.1).
func (self *findProviders2Selection) ipv6Need() int {
	if self.ip != ProviderCapabilityIpDualstack {
		return 0
	}
	return max(0, self.dualstackTargetCount-self.heldDualstackCount)
}

// The pools the IPv6 need draws, in order (§6.3): A, then C for a dualproto
// request, where a C provider is overflow; C for a tcp request; A and C as
// one pool for an any request, which prefers neither protocol.
func (self *findProviders2Selection) needPools() []providerCapabilityClassSet {
	switch self.protocol {
	case ProviderCapabilityProtocolTcp:
		return []providerCapabilityClassSet{newProviderCapabilityClassSet(providerCapabilityClassC)}
	case ProviderCapabilityProtocolAny:
		return []providerCapabilityClassSet{newProviderCapabilityClassSet(providerCapabilityClassA, providerCapabilityClassC)}
	default:
		return []providerCapabilityClassSet{
			newProviderCapabilityClassSet(providerCapabilityClassA),
			newProviderCapabilityClassSet(providerCapabilityClassC),
		}
	}
}

// The requested protocol's classes, one pool (§6.3): every class for any.
func (self *findProviders2Selection) mainClasses() providerCapabilityClassSet {
	switch self.protocol {
	case ProviderCapabilityProtocolTcp:
		return newProviderCapabilityClassSet(providerCapabilityClassC, providerCapabilityClassD)
	case ProviderCapabilityProtocolAny:
		return newProviderCapabilityClassSet(providerCapabilityClasses...)
	default:
		return newProviderCapabilityClassSet(providerCapabilityClassA, providerCapabilityClassB)
	}
}

// The overflow pool (§6.3): the tcp classes for a dualproto request. None for
// a tcp request, which never receives a dualproto provider, or an any
// request, whose one pool already holds them.
func (self *findProviders2Selection) overflowClasses() providerCapabilityClassSet {
	if self.protocol != ProviderCapabilityProtocolDualproto {
		return 0
	}
	return newProviderCapabilityClassSet(providerCapabilityClassC, providerCapabilityClassD)
}

// Whether a provider of the class is overflow for the request: a tcp
// provider given to a dualproto request.
func (self *findProviders2Selection) overflow(class providerCapabilityClass) bool {
	return self.protocol == ProviderCapabilityProtocolDualproto && class.protocol() == ProviderCapabilityProtocolTcp
}

// Whether the providers of a pool are overflow for the request: every class
// of it is (overflow). A need pool is one class unless the request is for
// any, which has no overflow.
func (self *findProviders2Selection) overflowPool(classes providerCapabilityClassSet) bool {
	overflow := classes != 0
	for _, class := range classes.classes() {
		overflow = overflow && self.overflow(class)
	}
	return overflow
}

// The classes an ip_family filter keeps (§6.3), as a filter on IP labels.
// v6-only keeps none: the two-axis model assumes IPv4 (§3.6). An unknown
// filter is ipFamilyFacetsForFilter's 400.
func providerCapabilityClassesForIpFamily(ipFamily string) (providerCapabilityClassSet, error) {
	if _, err := ipFamilyFacetsForFilter(ipFamily); err != nil {
		return 0, err
	}
	switch connect.IpFamilyFilter(ipFamily) {
	case connect.IpFamilyFilterV6Capable, connect.IpFamilyFilterDualstack:
		return newProviderCapabilityClassSet(providerCapabilityClassA, providerCapabilityClassC), nil
	case connect.IpFamilyFilterV4Only:
		return newProviderCapabilityClassSet(providerCapabilityClassB, providerCapabilityClassD), nil
	case connect.IpFamilyFilterV6Only:
		return 0, nil
	default:
		return newProviderCapabilityClassSet(providerCapabilityClasses...), nil
	}
}

// The facets a pool reads (§6.4) and the filter each applies. Non-forced:
// A reads d and B reads 4, skipping a downgraded record there, whose
// classified copy is in its capability facet; B also reads i, C t and D x.
// Forced: d can hold every class after downgrades, and 4 can hold B or D.
// Read those original family facets, then keep each record by its class.
type findProviders2PoolFacets struct {
	familyFacets     []ipFamilyFacet
	capabilityFacets []ipFamilyFacet
	filters          map[ipFamilyFacet]func(*ClientScore) bool
}

// The facets and filters of a pool of classes, forced or not.
func newFindProviders2PoolFacets(classes providerCapabilityClassSet, forceMinimum bool) findProviders2PoolFacets {
	poolFacets := findProviders2PoolFacets{
		filters: map[ipFamilyFacet]func(*ClientScore) bool{},
	}
	inPool := func(score *ClientScore) bool {
		return classes.has(score.capabilityClass()) && score.IpFamily() != connect.IpFamilyV6Only
	}
	if forceMinimum {
		if classes != 0 {
			poolFacets.familyFacets = append(poolFacets.familyFacets, ipFamilyFacetDualstack)
		}
		if classes.has(providerCapabilityClassB) || classes.has(providerCapabilityClassD) {
			poolFacets.familyFacets = append(poolFacets.familyFacets, ipFamilyFacetV4Only)
		}
		for _, facet := range poolFacets.familyFacets {
			poolFacets.filters[facet] = inPool
		}
		return poolFacets
	}
	notDowngraded := func(score *ClientScore) bool {
		return score.CapabilityDowngrades == 0 && inPool(score)
	}
	if classes.has(providerCapabilityClassA) {
		poolFacets.familyFacets = append(poolFacets.familyFacets, ipFamilyFacetDualstack)
		poolFacets.filters[ipFamilyFacetDualstack] = notDowngraded
	}
	if classes.has(providerCapabilityClassB) {
		poolFacets.familyFacets = append(poolFacets.familyFacets, ipFamilyFacetV4Only)
		poolFacets.filters[ipFamilyFacetV4Only] = notDowngraded
	}
	for _, class := range classes.classes() {
		if facet, ok := clientScoreCapabilityFacetOf(class); ok {
			poolFacets.capabilityFacets = append(poolFacets.capabilityFacets, facet)
			// a capability facet holds the classified copies of its class
			poolFacets.filters[facet] = func(score *ClientScore) bool {
				return score.CapabilityDowngrades != 0 && score.capabilityClass() == class && inPool(score)
			}
		}
	}
	return poolFacets
}

// Every facet the pool's union pages are read from.
func (self findProviders2PoolFacets) unionFacets() []ipFamilyFacet {
	return append(slices.Clone(self.familyFacets), self.capabilityFacets...)
}

// The union read options of the pool: its filters, and no un-faceted
// fallback, whose pages hold every class.
func (self findProviders2PoolFacets) readOptions() clientScoreReadOptions {
	return clientScoreReadOptions{
		facetFilters:        self.filters,
		noUnfacetedFallback: true,
	}
}

// Loads a pool's union pages of one mode, every facet in one shuffled order
// (§6.3), from the non-forced or the forced pool.
func loadFindProviders2PoolUnion(
	forceMinimum bool,
	mode RankMode,
	read *findProviders2PoolRead,
	poolFacets findProviders2PoolFacets,
) (map[server.Id]*ClientScore, *clientScoreCursor, error) {
	return loadClientScoresWithOptions(forceMinimum, mode, read.ctx, read.locationIds, read.locationGroupIds, read.clientLocationId, read.n, poolFacets.unionFacets(), false, read.partition, poolFacets.readOptions(), read.observation)
}

// The targets, caller, allowance and partition one pool read shares.
type findProviders2PoolRead struct {
	ctx              context.Context
	locationIds      map[server.Id]bool
	locationGroupIds map[server.Id]bool
	clientLocationId server.Id
	n                int
	partition        clientScorePartitionMode
	observation      *findProviders2LoadObservation
}

// Loads a pool's native pages of one mode from both native snapshots, every
// facet in one shuffled order: today's family facets with their filters
// and the capability facets. available is false when neither snapshot has
// metadata for any target: a writer that predates the schema, whose union
// pages establish extent instead. A capability snapshot no export has
// published yet leaves its classes without natives (§5.4, the rolling
// deploy).
func loadFindProviders2PoolNative(
	mode RankMode,
	read *findProviders2PoolRead,
	poolFacets findProviders2PoolFacets,
) (scores map[server.Id]*ClientScore, cursor *clientScoreCursor, available bool, returnErr error) {
	ctx := read.ctx
	server.Redis(ctx, func(r server.RedisClient) {
		modernPages := map[string]clientScorePage{}
		otherPages := map[string]clientScorePage{}
		for _, source := range []struct {
			snapshot clientScoreNativeSnapshot
			facets   []ipFamilyFacet
		}{
			{snapshot: clientScoreNativeFamilySnapshot, facets: poolFacets.familyFacets},
			{snapshot: clientScoreNativeCapabilitySnapshot, facets: poolFacets.capabilityFacets},
		} {
			if len(source.facets) == 0 {
				continue
			}
			pages, err := clientScoreNativeTargetPages(ctx, r, source.snapshot, mode, read.locationIds, read.locationGroupIds, read.clientLocationId, source.facets)
			if pages.canceled {
				available = true
				returnErr = err
				return
			}
			if !pages.available {
				continue
			}
			available = true
			returnErr = errors.Join(returnErr, err)
			if read.partition != clientScorePartitionOff {
				for state, targetCount := range pages.targetStates {
					findProviders2ModernPartitionTargets.WithLabelValues("native", state).Add(float64(targetCount))
				}
			}
			for i, facet := range source.facets {
				filter := poolFacets.filters[facet]
				for key, page := range pages.modernByFacet[i] {
					page.filter = filter
					modernPages[key] = page
				}
				for key, page := range pages.otherByFacet[i] {
					page.filter = filter
					otherPages[key] = page
				}
			}
		}
		if !available {
			returnErr = nil
			return
		}
		var modernGroups, otherGroups []map[string]clientScorePage
		switch read.partition {
		case clientScorePartitionModernFirst:
			modernGroups, otherGroups = []map[string]clientScorePage{modernPages}, []map[string]clientScorePage{otherPages}
		case clientScorePartitionModernOnly:
			modernGroups = []map[string]clientScorePage{modernPages}
			if read.observation != nil {
				for _, page := range otherPages {
					read.observation.unreadNonModernRows += page.expectedCount
				}
			}
		default:
			pages := maps.Clone(modernPages)
			maps.Copy(pages, otherPages)
			otherGroups = []map[string]clientScorePage{pages}
		}
		cursor = newClientScorePhasedCursor(modernGroups, otherGroups, read.observation)
		cursor.nativeOnly = true
		cursor.sourceIncomplete = returnErr != nil
		var readErr error
		scores, readErr = cursor.readWithClient(ctx, r, read.n)
		returnErr = errors.Join(returnErr, readErr)
	})
	return
}

// A pool's Quality or Speed source, as loadPreferredClientScoresWithPartition
// reads today's: the native pages while the native reader is on, else, or
// when they are unavailable, the union pages, keeping validated native rows
// and the source marked incomplete.
func loadFindProviders2PoolPreferred(
	nativeReaderEnabled bool,
	forceMinimum bool,
	mode RankMode,
	read *findProviders2PoolRead,
	poolFacets findProviders2PoolFacets,
) (scores map[server.Id]*ClientScore, cursor *clientScoreCursor, returnErr error) {
	if nativeReaderEnabled && !forceMinimum {
		var available bool
		scores, cursor, available, returnErr = loadFindProviders2PoolNative(mode, read, poolFacets)
		if read.ctx.Err() != nil {
			returnErr = read.ctx.Err()
			return
		}
		if returnErr == nil && available {
			return
		}
		if returnErr != nil {
			nativeScores, nativeErr := scores, returnErr
			scores, cursor, returnErr = loadFindProviders2PoolUnion(false, mode, read, poolFacets)
			if scores == nil {
				scores = map[server.Id]*ClientScore{}
			}
			for clientId, score := range nativeScores {
				if scores[clientId] == nil {
					scores[clientId] = score
				}
			}
			if cursor != nil {
				cursor.sourceIncomplete = true
			}
			returnErr = errors.Join(nativeErr, returnErr)
			return
		}
	}
	return loadFindProviders2PoolUnion(forceMinimum, mode, read, poolFacets)
}

// Selector-mode requests by rank mode and selectors, and the providers they
// answered by overflow step and labels (§8.1).
var findProviders2SelectRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_select_requests_total",
	Help: "FindProviders2 requests in selector mode, per rank mode and requested ip and protocol (FP2-PROTOCOL.md §5)",
}, []string{"rank_mode", "ip", "protocol"})

var findProviders2SelectAnswered = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_select_answered_total",
	Help: "Providers FindProviders2 answered in selector mode, named and discovered, per rank mode, overflow step (0 or 1) and the provider's ip and protocol labels",
}, []string{"rank_mode", "overflow_step", "ip", "protocol"})

var findProviders2SelectOverflow = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_select_overflow_total",
	Help: "Selector-mode FindProviders2 requests given tcp overflow providers, per rank mode",
}, []string{"rank_mode"})

var findProviders2SelectIpv6Need = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_select_ipv6_need_total",
	Help: "Selector-mode FindProviders2 discovery requests with an IPv6 need, per rank mode and whether the answer met it (met, short)",
}, []string{"rank_mode", "outcome"})

// Requests that ask for post-quantum providers, per field (§12, §8.1),
// legacy and selector mode alike.
var findProviders2PostQuantumRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_post_quantum_requests_total",
	Help: "FindProviders2 requests that set post_quantum_encryption or require_modern_provider, per field",
}, []string{"field"})

// Every label set is exported from the first scrape.
func init() {
	for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
		for _, ip := range []string{ProviderCapabilityIpDualstack, ProviderCapabilityIpIpv4} {
			// a request may select any; an answered provider carries a label
			for _, protocol := range []string{ProviderCapabilityProtocolDualproto, ProviderCapabilityProtocolTcp, ProviderCapabilityProtocolAny} {
				findProviders2SelectRequests.WithLabelValues(rankMode, ip, protocol)
			}
			for _, protocol := range []string{ProviderCapabilityProtocolDualproto, ProviderCapabilityProtocolTcp} {
				for _, overflowStep := range []string{"0", "1"} {
					findProviders2SelectAnswered.WithLabelValues(rankMode, overflowStep, ip, protocol)
				}
			}
		}
		findProviders2SelectOverflow.WithLabelValues(rankMode)
		for _, outcome := range []string{"met", "short"} {
			findProviders2SelectIpv6Need.WithLabelValues(rankMode, outcome)
		}
	}
	for _, field := range []string{"post_quantum_encryption", "require_modern_provider"} {
		findProviders2PostQuantumRequests.WithLabelValues(field)
	}
	prometheus.MustRegister(findProviders2SelectRequests, findProviders2SelectAnswered, findProviders2SelectOverflow, findProviders2SelectIpv6Need, findProviders2PostQuantumRequests)
}

// Counts a request's post-quantum fields, as the request set them: a lookup
// the modern rule alone requires modern providers of counts in neither
// (findProviders2WithModernRule).
func recordFindProviders2PostQuantumRequest(findProviders2 *FindProviders2Args) {
	if findProviders2.PostQuantumEncryption {
		findProviders2PostQuantumRequests.WithLabelValues("post_quantum_encryption").Inc()
	}
	if findProviders2RequestedModernProvider(findProviders2) {
		findProviders2PostQuantumRequests.WithLabelValues("require_modern_provider").Inc()
	}
}

// Whether a strict post-quantum request reads the measured signal: the
// marker is set (§12.4). A request that asks for neither field reads
// nothing.
func findProviders2PostQuantumReady(findProviders2 *FindProviders2Args, session *session.ClientSession) (bool, error) {
	if !findProviders2.PostQuantumEncryption && !findProviders2.RequireModernProvider {
		return false, nil
	}
	return clientScorePostQuantumReadyState.get(session.Ctx, requestEgressIndexSettings().RequestSettingsMaxAge)
}

// The candidates a post_quantum_encryption request may answer (§12.4): once
// the marker is set, a candidate whose record is post-quantum positive, and
// a named provider in {provider_post_quantum_positive}; before it, or after
// a probe gap clears it, the providers whose modern evidence of the last
// seven days is post-quantum (readProviderPostQuantumEvidenceClientIds),
// named and discovered alike. Either way only a probe's positive counts,
// never a provider's own declaration (owner, 2026-11-13).
func readFindProviders2PostQuantumEncryption(session *session.ClientSession, postQuantumReady bool, scores map[server.Id]*ClientScore, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	if !postQuantumReady {
		return readProviderPostQuantumEvidenceClientIds(session.Ctx, clientIds, now)
	}
	capableClientIds := map[server.Id]bool{}
	namedClientIds := []server.Id{}
	for _, clientId := range clientIds {
		if score := scores[clientId]; score != nil {
			if score.postQuantumCurrent(now) {
				capableClientIds[clientId] = true
			}
		} else {
			namedClientIds = append(namedClientIds, clientId)
		}
	}
	members, err := readProviderPostQuantumSet(session.Ctx, providerPostQuantumPositiveKey, namedClientIds, now)
	if err != nil {
		return nil, err
	}
	maps.Copy(capableClientIds, members)
	return capableClientIds, nil
}

// The ids among clientIds that are modern at now, as a lookup decides a
// provider it does not draw from the score index: once the post-quantum
// marker is set, members of {provider_modern}, the export's own decision
// (§12.4), each within its proof's deadline; before it, those modern by their
// evidence of the last seven days (readProviderModernClientIds), network-only
// ones by the same evidence. A provider a request names is decided so
// (readFindProviders2NamedModern), and so is each provider the carrier list
// counts (readProviderCarrierRowsFromDb). An error is the caller's: no
// provider is modern without the read.
func readProviderLookupModernClientIds(ctx context.Context, postQuantumReady bool, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	if !postQuantumReady {
		return readProviderModernClientIds(ctx, clientIds, now)
	}
	return readProviderPostQuantumSet(ctx, providerPostQuantumModernKey, clientIds, now)
}

// The named providers a require_modern_provider request may answer: those
// modern as a lookup decides a provider it does not draw from the index
// (readProviderLookupModernClientIds).
//
// A named provider in the caller's own network is answered too, modern or
// not (owner, 2026-11-24). The probe cannot reach a device that provides
// only to its network, so the caller's own devices would never count, and a
// client in post-quantum mode could not connect to them. The caller's window
// client still requires a sealed end-to-end session with the device (connect
// EncryptionModeRequired), so a device that cannot seal costs a failed dial,
// never plaintext. Only the providers the modern check refused read their
// network, and a request without a jwt has no network.
func readFindProviders2NamedModern(session *session.ClientSession, postQuantumReady bool, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	modernClientIds, err := readProviderLookupModernClientIds(session.Ctx, postQuantumReady, clientIds, now)
	if err != nil {
		return nil, err
	}
	if session.ByJwt == nil {
		return modernClientIds, nil
	}
	refusedClientIds := []server.Id{}
	for _, clientId := range clientIds {
		if !modernClientIds[clientId] {
			refusedClientIds = append(refusedClientIds, clientId)
		}
	}
	ownClientIds, err := readNetworkOwnClientIds(session.Ctx, session.ByJwt.NetworkId, refusedClientIds)
	if err != nil {
		return nil, err
	}
	answerClientIds := maps.Clone(modernClientIds)
	if answerClientIds == nil {
		answerClientIds = map[server.Id]bool{}
	}
	maps.Copy(answerClientIds, ownClientIds)
	return answerClientIds, nil
}

// The ids among clientIds that are active clients of networkId. One
// read-only statement per chunk of 256 ids, each observing the caller's
// context; every error is returned, never raised.
func readNetworkOwnClientIds(ctx context.Context, networkId server.Id, clientIds []server.Id) (map[server.Id]bool, error) {
	const chunkSize = 256
	uniqueClientIds := make([]server.Id, 0, len(clientIds))
	seenClientIds := make(map[server.Id]bool, len(clientIds))
	for _, clientId := range clientIds {
		if !seenClientIds[clientId] {
			seenClientIds[clientId] = true
			uniqueClientIds = append(uniqueClientIds, clientId)
		}
	}
	ownClientIds := map[server.Id]bool{}
	if len(uniqueClientIds) == 0 {
		return ownClientIds, nil
	}
	var returnErr error
	// a connection that cannot be acquired raises; it is the caller's error
	// all the same
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			for start := 0; start < len(uniqueClientIds); start += chunkSize {
				chunkClientIds := uniqueClientIds[start:min(start+chunkSize, len(uniqueClientIds))]
				if err := ctx.Err(); err != nil {
					returnErr = err
					return
				}
				rows, err := conn.Query(
					ctx,
					`
					SELECT network_client.client_id
					FROM network_client
					WHERE
						network_client.client_id = ANY($1::uuid[]) AND
						network_client.network_id = $2 AND
						network_client.active
					`,
					chunkClientIds,
					networkId,
				)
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
						ownClientIds[clientId] = true
					}
					returnErr = rows.Err()
				}()
				if returnErr != nil {
					return
				}
			}
		}, server.OptReadOnly(), server.OptNoRetry())
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return ownClientIds, nil
}

// The answer's band of a discovered provider, for the answered-modern counts.
type findProviders2SelectAnswer struct {
	band     string
	modern   bool
	overflow bool
	need     bool
	// drawn by the online fallback of a force_minimum pool whose forced
	// records answered nothing
	fallback bool
}

// A pool a level's draws drew from, kept for the window's shortfall
// (provider_payout_diversity.go, drawShortfall): its candidates, its draw,
// and how an exit of it is answered, in its band.
type findProviders2ShortfallPool struct {
	candidateClientScores map[server.Id]*ClientScore
	draw                  func(map[server.Id]*ClientScore, int) []server.Id
	answer                func(server.Id)
}

// The window's open slots on the protocol axis (D11.2): the target_count the
// request sends less its held_count, which the window's shortfall fills
// (provider_payout_diversity.go, drawShortfall). A request that sends no
// target has none: the target it defaults to is no window's.
func findProviders2WindowOpenCount(findProviders2 *FindProviders2Args) int {
	selectArgs := findProviders2.Select
	if selectArgs == nil || selectArgs.TargetCount == nil {
		return 0
	}
	heldCount := 0
	if selectArgs.HeldCount != nil {
		heldCount = *selectArgs.HeldCount
	}
	return max(0, *selectArgs.TargetCount-heldCount)
}

// FindProviders2 for a request with select (§6.2).
func findProviders2WithSelect(
	findProviders2 *FindProviders2Args,
	session *session.ClientSession,
) (*FindProviders2Result, error) {
	requestTime := server.NowUtc()
	observation := newFindProviders2SelectionObservation(findProviders2)
	observation.beginPrivateCapture(session.Ctx)
	defer observation.finish(session.Ctx)
	// the selectors and the family filter are refused before any spec is
	// read: a selector this server cannot interpret must not widen
	selection, err := newFindProviders2Selection(findProviders2)
	if err != nil {
		return nil, err
	}
	keepClasses, err := providerCapabilityClassesForIpFamily(findProviders2.IpFamily)
	if err != nil {
		return nil, err
	}
	providers := []*FindProvidersProvider{}
	rankMode := RankModeQuality
	if findProviders2.RankMode != "" {
		rankMode = findProviders2.RankMode
	}
	// the lease shards whose read failed in this request, which its later
	// pages do not read again
	livenessRequest := newProviderLivenessRequest()
	metricRankMode := findProviders2MetricRankMode(rankMode)
	findProviders2SelectRequests.WithLabelValues(metricRankMode, selection.ip, selection.protocol).Inc()
	callerCountryCode := ""
	postQuantumReady, err := findProviders2PostQuantumReady(findProviders2, session)
	if err != nil {
		return nil, err
	}
	// FindProviders2 refused a carrier id it cannot read before this
	carrierAsn, err := parseFindProviders2Carrier(findProviders2.Carrier)
	if err != nil {
		return nil, err
	}

	locationIds := map[server.Id]bool{}
	locationGroupIds := map[server.Id]bool{}

	excludeFinalDestinations := sync.OnceValue(func() map[server.Id]uint8 {
		excludeFinalDestinations := map[server.Id]uint8{}
		for _, clientId := range findProviders2.ExcludeClientIds {
			excludeFinalDestinations[clientId] |= 1
		}
		for _, destination := range findProviders2.ExcludeDestinations {
			excludeFinalDestinations[destination[len(destination)-1]] |= 2
		}
		return excludeFinalDestinations
	})

	specClientIds := []server.Id{}
	for _, spec := range findProviders2.Specs {
		if spec.LocationId != nil {
			locationIds[*spec.LocationId] = true
		}
		if spec.LocationGroupId != nil {
			locationGroupIds[*spec.LocationGroupId] = true
		}
		if spec.ClientId != nil {
			clientId := *(spec.ClientId)
			if excludeFinalDestinations()[clientId] == 0 {
				specClientIds = append(specClientIds, clientId)
			}
		}
		if spec.BestAvailable {
			// the US, until the caller's country is known: its own country
			// may take the US's place (network_client_location_best_available.go)
			usLocationId, ok := countryCodeLocationIds()["us"]
			if ok {
				locationIds[usLocationId] = true
			}
		}
	}

	// Named providers precede discovery results, pass the common gates and
	// carry the labels of the named-provider sets (§6.4).
	namedClientIds := map[server.Id]bool{}
	// the caller the session names, which the request filter reads, as in
	// legacy mode
	var callerNetworkId server.Id
	if session.ByJwt != nil {
		callerNetworkId = session.ByJwt.NetworkId
	}
	// at most MaxProvidersPerPayoutGroup exits of a party in the caller's
	// window, kept by every draw of the answer as in legacy mode
	// (provider_payout_diversity.go); the rule alone also knows a caller the
	// route verified, as in legacy mode
	payoutRule := newFindProviders2PayoutRule(session.Ctx, requestEgressIndexSettings(), findProviders2, findProviders2PayoutCallerNetworkId(session), namedClientIds)
	appendSpecProviders := func(hardExcludedClientIds map[server.Id]bool) error {
		answeredClientIds := []server.Id{}
		for _, clientId := range specClientIds {
			if hardExcludedClientIds[clientId] || namedClientIds[clientId] {
				continue
			}
			namedClientIds[clientId] = true
			answeredClientIds = append(answeredClientIds, clientId)
		}
		clientIdCapabilities, err := readNamedProviderCapabilities(session.Ctx, answeredClientIds)
		if err != nil {
			return err
		}
		for _, clientId := range answeredClientIds {
			providers = append(providers, &FindProvidersProvider{
				ClientId:     clientId,
				Capabilities: clientIdCapabilities[clientId],
			})
			observation.explicitReturned++
		}
		return nil
	}

	if 0 < len(locationIds) || 0 < len(locationGroupIds) {
		observation.discovery = true
		observation.privateGroupCount = len(locationGroupIds)
		requestSettings := requestEgressIndexSettings()
		partition := findProviders2PartitionMode(requestSettings, findProviders2.RequireModernProvider)
		modernFirst := partition != clientScorePartitionOff
		modernPriorityIncomplete := false
		// the block of legacy mode, except for a need fill, which asks for
		// exactly what its window lacks: a block would take the parties its
		// round's main fill draws from (findProviders2NeedFill)
		count := findProviders2DiscoveryCount(findProviders2, requestSettings)
		observation.requestedCount = count
		loadCount := findProviders2LoadCount(count, len(excludeFinalDestinations()))
		backfillTierOffset := requestSettings.BackfillTierOffset
		// the pool draw: every candidate of a pool in one group (§6.3)
		poolFacets := []ipFamilyFacet{clientScorePoolFacet}

		observation.enter("caller_location")
		clientIp, _, err := session.ParseClientIpPort()
		if err != nil {
			return nil, err
		}
		ipInfo, err := server.GetIpInfo(clientIp)
		if err != nil {
			return nil, err
		}
		callerCountryCode = ipInfo.CountryCode

		countryLocations := countryCodeLocationIds()
		clientLocationId := countryLocations[ipInfo.CountryCode]
		var targetDirectory map[server.Id]*locationDirectoryEntry
		if snapshot := currentLocationDirectory.snapshot.Load(); snapshot != nil {
			targetDirectory = snapshot.entries
		}
		observation.targetKind = findProviders2TargetKind(findProviders2, countryLocations, targetDirectory)

		// a best-available spec reads the caller's own country in place of
		// the US, which fills what it leaves
		// (network_client_location_best_available.go)
		bestAvailable := newFindProviders2BestAvailable(findProviders2.Specs, ipInfo.CountryCode, countryLocations, bestAvailableUsCountries)
		// the carrier filter's targets, as in legacy mode
		carrierTargetLocationIds := maps.Clone(locationIds)
		locationIds = bestAvailable.firstLocationIds(locationIds)
		maps.Copy(carrierTargetLocationIds, locationIds)
		carrierFilter, err := newFindProviders2CarrierFilter(session.Ctx, carrierAsn, carrierTargetLocationIds, locationGroupIds, specClientIds, requestTime)
		if err != nil {
			return nil, err
		}

		var fallback *findProviders2LocationFallback
		match := LocationType("")
		// the discovered providers of the request and how each was answered:
		// a level the location fallback climbs from for want of supply
		// answered none, and a best-available US fill and a level the payout
		// rule left short keep theirs, so every count below is of the whole
		// answer
		clientIdAnswers := map[server.Id]*findProviders2SelectAnswer{}
		for {
			payoutRule.enterLevel()
			// what the level knows of each candidate, shared by its phases
			drawPools := make(findProviders2DrawPools, 0, 3)
			// the pools the level's phases drew from, in their order, for the
			// window's shortfall
			shortfallPools := []findProviders2ShortfallPool{}
			hardExcludedClientIds := map[server.Id]bool{}
			qualityExcludedClientIds := map[server.Id]bool{}
			offlineClientIds := map[server.Id]bool{}
			incapableClientIds := map[server.Id]bool{}
			exclusionReadClientIds := map[server.Id]bool{}
			qualityReadClientIds := map[server.Id]bool{}
			// the candidates the request's exit class refused, among
			// incapableClientIds: a union read counts no row of theirs toward
			// its row allowance (clientScoreCursor.allowanceReadCount)
			exitClassRefusedClientIds := map[server.Id]bool{}
			// counts the rows of a cursor's last read, before filterPool, that
			// the exit class refused
			noteExitClassRefused := func(cursor *clientScoreCursor, scores map[server.Id]*ClientScore) {
				refused := 0
				for clientId := range scores {
					if exitClassRefusedClientIds[clientId] {
						refused += 1
					}
				}
				cursor.noteExitClassRefused(refused)
			}
			filterTime := requestTime
			evidence := findProviders2Evidence(requestSettings, findProviders2.ForceMinimum, filterTime)
			validation := &providerQualityValidation{parent: session.Ctx}
			defer validation.close()
			// a best-available US fill ranks after every provider of the
			// caller's country, borrowed ones and demerits included
			fillTierOffset := bestAvailable.tierOffset(backfillTierOffset)
			loadDuration := time.Duration(0)
			var mainClientScores map[server.Id]*ClientScore
			directory := locationDirectory()
			observation.targetKind = findProviders2TargetKind(findProviders2, countryLocations, directory)
			observation.targetCountry = findProviders2TargetCountry(findProviders2, countryLocations, directory)

			// the current phase's pools, which pruneSelected revokes from
			var phaseClientScores, phaseNativeClientScores map[server.Id]*ClientScore
			pruneSelected := func() {
				offlineSelections := map[server.Id]bool{}
				rejected := func(clientId server.Id) bool {
					if offlineClientIds[clientId] {
						return !namedClientIds[clientId]
					}
					return hardExcludedClientIds[clientId] || incapableClientIds[clientId]
				}
				for clientId := range phaseClientScores {
					if rejected(clientId) {
						delete(phaseClientScores, clientId)
						delete(phaseNativeClientScores, clientId)
					}
				}
				providers = slices.DeleteFunc(providers, func(provider *FindProvidersProvider) bool {
					if offlineClientIds[provider.ClientId] && !namedClientIds[provider.ClientId] {
						offlineSelections[provider.ClientId] = true
					}
					reject := hardExcludedClientIds[provider.ClientId] || offlineSelections[provider.ClientId] || incapableClientIds[provider.ClientId]
					if reject {
						delete(clientIdAnswers, provider.ClientId)
						if namedClientIds[provider.ClientId] {
							observation.explicitReturned--
						}
					}
					return reject
				})
			}
			readQuality := func(ids []server.Id, strict bool) error {
				if len(ids) == 0 {
					return nil
				}
				observation.enter("hard_exclusions")
				excluded, risky, offline, err := validation.read(ids)
				if err != nil {
					if session.Ctx.Err() != nil || strict {
						return err
					}
					observation.backfillUnavailable = true
					return nil
				}
				maps.Copy(qualityExcludedClientIds, excluded)
				maps.Copy(qualityExcludedClientIds, offline)
				maps.Copy(offlineClientIds, offline)
				maps.Copy(hardExcludedClientIds, risky)
				for _, id := range ids {
					qualityReadClientIds[id] = true
				}
				pruneSelected()
				return nil
			}

			// Common refusals apply to every bucket of every phase; subscriber
			// refusals only to native Quality, as in legacy mode.
			readExclusions := func(requestFilter clientScoreRequestFilter, scores map[server.Id]*ClientScore, mode RankMode, native bool, namedIds []server.Id) error {
				observation.enter("hard_exclusions")
				candidateClientIds := requestFilter.unchecked(scores, exclusionReadClientIds)
				for _, clientId := range namedIds {
					if !exclusionReadClientIds[clientId] {
						candidateClientIds = append(candidateClientIds, clientId)
					}
				}
				if findProviders2.PostQuantumEncryption {
					capableClientIds, err := readFindProviders2PostQuantumEncryption(session, postQuantumReady, scores, candidateClientIds, requestTime)
					if err != nil {
						return err
					}
					candidateClientIds = slices.DeleteFunc(candidateClientIds, func(clientId server.Id) bool {
						if capableClientIds[clientId] {
							return false
						}
						incapableClientIds[clientId] = true
						exclusionReadClientIds[clientId] = true
						return true
					})
				}
				// the residential lock, as in legacy mode (proxy_exit_class_model.go)
				exitClassRefused := map[server.Id]bool{}
				candidateClientIds, err := dropFindProviders2ExitClassRefusals(session.Ctx, findProviders2.ExitClass, candidateClientIds, exitClassRefused, exclusionReadClientIds, requestTime)
				if err != nil {
					return err
				}
				maps.Copy(incapableClientIds, exitClassRefused)
				maps.Copy(exitClassRefusedClientIds, exitClassRefused)
				// the carrier filter, as in legacy mode (provider_carrier_model.go)
				candidateClientIds = carrierFilter.drop(candidateClientIds, incapableClientIds, exclusionReadClientIds)
				excluded, err := getProviderHardExclusions(session.Ctx, candidateClientIds)
				if err != nil {
					return err
				}
				maps.Copy(hardExcludedClientIds, excluded)
				namedClientIdSet := map[server.Id]bool{}
				for _, clientId := range namedIds {
					namedClientIdSet[clientId] = true
				}
				leaseClientIds := make([]server.Id, 0, len(candidateClientIds))
				for _, clientId := range candidateClientIds {
					if !hardExcludedClientIds[clientId] && !namedClientIdSet[clientId] {
						leaseClientIds = append(leaseClientIds, clientId)
					}
				}
				offline, err := readFindProviders2Liveness(session.Ctx, livenessRequest, leaseClientIds, server.NowUtc(), rankMode)
				if err != nil {
					return err
				}
				maps.Copy(offlineClientIds, offline)
				for _, clientId := range candidateClientIds {
					exclusionReadClientIds[clientId] = true
				}
				qualityClientIds := []server.Id{}
				if rankMode == RankModeQuality {
					for _, id := range namedIds {
						if !hardExcludedClientIds[id] && !incapableClientIds[id] && !qualityReadClientIds[id] {
							qualityClientIds = append(qualityClientIds, id)
						}
					}
				}
				if err := readQuality(qualityClientIds, true); err != nil {
					return err
				}
				// a later Quality page may expose common risk for an earlier
				// selection of any phase
				if mode == RankModeQuality && native {
					prior := []server.Id{}
					for _, provider := range providers {
						id := provider.ClientId
						if score := scores[id]; score != nil && !qualityReadClientIds[id] &&
							!hardExcludedClientIds[id] && score.PassesMinimums[mode] &&
							score.urlEvidenceCurrent(filterTime) {
							prior = append(prior, id)
						}
					}
					if err := readQuality(prior, findProviders2.ForceMinimum); err != nil {
						return err
					}
				}
				pruneSelected()
				return nil
			}

			filterPool := func(requestFilter clientScoreRequestFilter, clientScores map[server.Id]*ClientScore, mode RankMode, hardExcludedClientIds map[server.Id]bool) {
				observation.enter("filter")
				observation.noteDestinations(clientScores, requestFilter.excludedClientIds)
				now := filterTime
				for _, clientScore := range clientScores {
					if !clientScore.urlEvidenceCurrent(now) {
						if clientScore.PassesMinimums[RankModeQuality] || clientScore.PassesMinimums[RankModeSpeed] {
							clientScore.Online = true
						}
						clientScore.PassesMinimums = nil
						clientScore.UrlProbeSuccessWeight = 1
					}
				}
				if mode == RankModeOnline {
					for clientId, clientScore := range clientScores {
						if clientScore.PassesMinimums[RankModeQuality] || clientScore.PassesMinimums[RankModeSpeed] {
							clientScore.Online = true
						}
						if !clientScore.Online {
							delete(clientScores, clientId)
							continue
						}
						scaledWeights := maps.Clone(clientScore.ScaledWeights)
						if scaledWeights == nil {
							scaledWeights = map[string]float32{}
						}
						scaledWeights[mode] = 1.0
						clientScore.ScaledWeights = scaledWeights
					}
				}
				before := len(clientScores)
				for clientId := range hardExcludedClientIds {
					delete(clientScores, clientId)
				}
				for clientId := range offlineClientIds {
					delete(clientScores, clientId)
				}
				capabilityDropped := 0
				for clientId := range incapableClientIds {
					if _, ok := clientScores[clientId]; ok {
						delete(clientScores, clientId)
						capabilityDropped += 1
					}
				}
				for clientId := range qualityExcludedClientIds {
					if clientScore := clientScores[clientId]; clientScore != nil {
						if findProviders2.ForceMinimum && rankMode == RankModeQuality {
							delete(clientScores, clientId)
						} else if clientScore.PassesMinimums[RankModeQuality] {
							clientScore.Online = true
							clientScore.PassesMinimums = maps.Clone(clientScore.PassesMinimums)
							delete(clientScore.PassesMinimums, RankModeQuality)
						}
					}
				}
				// never redraws a provider an earlier phase or a name answered
				for _, provider := range providers {
					delete(clientScores, provider.ClientId)
				}
				observation.dropped[0] += before - len(clientScores) - capabilityDropped
				observation.dropped[4] += capabilityDropped
				requestFilter.apply(clientScores, observation)
				observation.passedRequestFilters = observation.passedRequestFilters || len(clientScores) > 0
				if findProviders2.ForceMinimum {
					for _, clientScore := range clientScores {
						clientScore.ScaledWeights = maps.Clone(clientScore.ScaledWeights)
						clientScore.ScaledWeights[mode] = 1.0
					}
				}
				intermediaryScale := float32(0.5)
				for _, destination := range findProviders2.ExcludeDestinations {
					for _, clientId := range destination[:len(destination)-1] {
						if clientScore, ok := clientScores[clientId]; ok {
							clientScore.ScaledWeights = maps.Clone(clientScore.ScaledWeights)
							clientScore.ScaledWeights[mode] *= intermediaryScale
						}
					}
				}
			}

			selectProviders := func(candidateClientScores map[server.Id]*ClientScore, mode RankMode, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					return selectClientScoresByWeight(candidateClientScores, mode, poolFacets, n, evidence)
				})
			}
			selectOnline := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					return selectOnlineClientScores(candidateClientScores, poolFacets, n, evidence, mathrand.Float64)
				})
			}
			selectOnlineUniformly := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					clientIds := slices.Collect(maps.Keys(candidateClientScores))
					mathrand.Shuffle(len(clientIds), func(i int, j int) {
						clientIds[i], clientIds[j] = clientIds[j], clientIds[i]
					})
					n = max(0, min(n, len(clientIds)))
					connect.WeightedSelectFunc(clientIds, n, func(clientId server.Id) float32 {
						return candidateClientScores[clientId].ScaledWeights[RankModeOnline]
					})
					return clientIds[:n]
				})
			}

			validateQualityPool := func(quota int, scores, priorScores map[server.Id]*ClientScore, mode RankMode, native bool) error {
				if mode != RankModeQuality || (!native && !findProviders2.ForceMinimum) {
					return nil
				}
				modernPasses := []bool{false}
				if modernFirst {
					modernPasses = []bool{true, false}
				}
				for _, modernPass := range modernPasses {
					for {
						pending := map[server.Id]*ClientScore{}
						validated := 0
						for id, score := range scores {
							if hardExcludedClientIds[id] || qualityExcludedClientIds[id] {
								if hardExcludedClientIds[id] || offlineClientIds[id] || findProviders2.ForceMinimum {
									delete(scores, id)
								} else {
									score.Online = true
									score.PassesMinimums = maps.Clone(score.PassesMinimums)
									delete(score.PassesMinimums, mode)
								}
								continue
							}
							if priorScores[id] != nil || (!findProviders2.ForceMinimum && !score.PassesMinimums[mode]) {
								continue
							}
							if modernPass && !score.Modern {
								continue
							}
							if qualityReadClientIds[id] {
								validated++
							} else {
								pending[id] = score
							}
						}
						needed := quota - len(priorScores) - validated
						if needed <= 0 || len(pending) == 0 || validation.unavailable != nil {
							break
						}
						ids := selectProviders(pending, mode, providerQualityValidationDraw(needed, findProviders2.ForceMinimum))
						if err := readQuality(ids, findProviders2.ForceMinimum); err != nil {
							return err
						}
					}
				}
				return nil
			}

			refillPool := func(requestFilter clientScoreRequestFilter, quota int, scores, priorScores map[server.Id]*ClientScore, mode RankMode, cursor *clientScoreCursor, knownHardExclusions map[server.Id]bool, backfill, native bool) error {
				if quota <= 0 {
					return nil
				}
				if err := validateQualityPool(quota, scores, priorScores, mode, native); err != nil {
					return err
				}
				uniqueCount := func(modernOnly bool) int {
					uniqueCount := 0
					for clientId, score := range scores {
						if mode == RankModeQuality && (native || findProviders2.ForceMinimum) && !qualityReadClientIds[clientId] {
							continue
						}
						if !findProviders2.ForceMinimum && ((native && !score.PassesMinimums[mode]) || (!native && !score.Online)) {
							continue
						}
						if modernOnly && !score.Modern {
							continue
						}
						if priorScores[clientId] == nil {
							uniqueCount++
						}
					}
					return uniqueCount
				}
				unknown := cursor == nil || cursor.sourceIncomplete || 0 < cursor.missingPages
				for cursor.hasMore() {
					if mode == RankModeQuality && native && validation.unavailable != nil {
						unknown = true
						break
					}
					modernPhase := modernFirst && cursor.inModernPhase()
					if quota <= len(priorScores)+uniqueCount(modernPhase) {
						break
					}
					var additionalRows int
					if native && cursor.nativeOnly {
						additionalRows = loadCount
					} else {
						// of the rows the request's exit class admits
						phaseReadCount := cursor.allowanceReadCount(modernFirst, modernPhase)
						discardedRows := max(0, phaseReadCount-uniqueCount(modernPhase))
						limit := findProviders2RefillLoadCount(quota, len(excludeFinalDestinations()), discardedRows)
						additionalRows = limit - phaseReadCount
					}
					if additionalRows <= 0 {
						if modernPhase && cursor.hasOtherPhase() {
							cursor.skipModernPhase()
							modernPriorityIncomplete = true
							continue
						}
						if native {
							unknown = true
						}
						break
					}
					if backfill {
						observation.enter("load_backfill")
					} else {
						observation.enter("load_primary")
					}
					extraScores, err := cursor.read(session.Ctx, additionalRows)
					if err != nil {
						if session.Ctx.Err() != nil || (!native && !backfill) {
							return err
						}
						unknown = true
					}
					readFailed := err != nil
					unknown = unknown || cursor.sourceIncomplete || 0 < cursor.missingPages
					observation.loaded += len(extraScores)
					if err := readExclusions(requestFilter, extraScores, mode, native, nil); err != nil {
						return err
					}
					noteExitClassRefused(cursor, extraScores)
					filterPool(requestFilter, extraScores, mode, knownHardExclusions)
					if native && cursor.nativeOnly {
						retainNativeClientScores(extraScores, mode)
					}
					for clientId, clientScore := range extraScores {
						if scores[clientId] == nil {
							scores[clientId] = clientScore
						}
					}
					if err := validateQualityPool(quota, scores, priorScores, mode, native); err != nil {
						return err
					}
					if readFailed {
						break
					}
				}
				unknown = unknown || (mode == RankModeQuality && native && validation.unavailable != nil)
				if unknown {
					observation.backfillUnavailable = true
				}
				if native {
					outcome := "exhausted"
					if unknown {
						outcome = "unavailable"
					} else if quota <= len(priorScores)+uniqueCount(false) {
						outcome = "quota"
					}
					observation.nativeSource(mode, backfill, outcome)
				}
				return nil
			}

			// The named providers are read with the level's first pool, as
			// legacy mode reads them with its primary pool.
			namedPending := 0 < len(specClientIds)
			readNamed := func(requestFilter clientScoreRequestFilter, clientScores map[server.Id]*ClientScore) error {
				if !namedPending {
					return readExclusions(requestFilter, clientScores, rankMode, true, nil)
				}
				namedPending = false
				if findProviders2.RequireModernProvider {
					observation.enter("hard_exclusions")
					modernClientIds, err := readFindProviders2NamedModern(session, postQuantumReady, specClientIds, filterTime)
					if err != nil {
						return err
					}
					for _, clientId := range specClientIds {
						if !modernClientIds[clientId] {
							incapableClientIds[clientId] = true
							exclusionReadClientIds[clientId] = true
						}
					}
				}
				if err := readExclusions(requestFilter, clientScores, rankMode, true, specClientIds); err != nil {
					return err
				}
				namedExcludedClientIds := maps.Clone(hardExcludedClientIds)
				if rankMode == RankModeQuality {
					maps.Copy(namedExcludedClientIds, qualityExcludedClientIds)
				}
				maps.Copy(namedExcludedClientIds, incapableClientIds)
				return appendSpecProviders(namedExcludedClientIds)
			}

			// Fills up to n providers from the pool of classes (§6.5), each
			// at its band's tier, plus the overflow band's for an overflow
			// pool. Returns how many it answered.
			fill := func(classes providerCapabilityClassSet, n int, overflow bool, need bool) (int, error) {
				classes = classes.intersect(keepClasses)
				if classes == 0 || n <= 0 {
					return 0, nil
				}
				requestFilter := clientScoreRequestFilter{
					callerNetworkId:            callerNetworkId,
					excludedClientIds:          excludeFinalDestinations(),
					requireModern:              findProviders2.RequireModernProvider,
					capabilityClasses:          classes,
					requirePostQuantumPositive: postQuantumReady,
					now:                        requestTime,
				}
				read := &findProviders2PoolRead{
					ctx:              session.Ctx,
					locationIds:      locationIds,
					locationGroupIds: locationGroupIds,
					clientLocationId: clientLocationId,
					n:                loadCount,
					partition:        partition,
					observation:      &observation.load,
				}
				readFacets := newFindProviders2PoolFacets(classes, findProviders2.ForceMinimum)
				answered := 0
				// the tier of a provider in its band, plus the overflow band's
				answer := func(clientScore *ClientScore, mode RankMode, tier int, band string) {
					provider := findProvidersProviderFromClientScore(clientScore, mode, directory, match)
					provider.Tier = tier + fillTierOffset
					ip, protocol := clientScore.CapabilityLabels()
					provider.Capabilities = &FindProvidersCapabilities{Ip: ip, Protocol: protocol}
					if overflow {
						provider.Tier += findProviders2OverflowBand * backfillTierOffset
						provider.OverflowStep = 1
					}
					providers = append(providers, provider)
					clientIdAnswers[clientScore.ClientId] = &findProviders2SelectAnswer{
						band:     band,
						modern:   clientScore.Modern,
						overflow: overflow,
						need:     need,
					}
					answered++
				}

				observation.enter("load_primary")
				observation.load.privateSource = "primary_legacy"
				loadStartTime := time.Now()
				var clientScores map[server.Id]*ClientScore
				var primaryCursor *clientScoreCursor
				var err error
				if rankMode == RankModeOnline {
					clientScores, primaryCursor, err = loadFindProviders2PoolUnion(false, onlineClientScoreSourceRankMode, read, newFindProviders2PoolFacets(classes, false))
				} else {
					clientScores, primaryCursor, err = loadFindProviders2PoolPreferred(requestSettings.NativeReaderEnabled, findProviders2.ForceMinimum, rankMode, read, readFacets)
				}
				if err != nil {
					if session.Ctx.Err() != nil || findProviders2.ForceMinimum || rankMode == RankModeOnline {
						return answered, err
					}
					observation.backfillUnavailable = true
					if primaryCursor != nil {
						primaryCursor.sourceIncomplete = true
					}
				}
				if clientScores == nil {
					clientScores = map[server.Id]*ClientScore{}
				}
				observation.loaded += len(clientScores)
				loadDuration += time.Since(loadStartTime)
				findProviders2LoadSeconds.Observe(time.Since(loadStartTime).Seconds())
				phaseClientScores, phaseNativeClientScores = clientScores, nil

				if err := readNamed(requestFilter, clientScores); err != nil {
					return answered, err
				}
				noteExitClassRefused(primaryCursor, clientScores)
				filterPool(requestFilter, clientScores, rankMode, hardExcludedClientIds)
				if primaryCursor != nil && primaryCursor.nativeOnly {
					retainNativeClientScores(clientScores, rankMode)
				}
				if err := refillPool(requestFilter, n, clientScores, nil, rankMode, primaryCursor, hardExcludedClientIds, false, !findProviders2.ForceMinimum && rankMode != RankModeOnline); err != nil {
					return answered, err
				}
				observation.enter("select")

				nativeClientScores := map[server.Id]*ClientScore{}
				for clientId, clientScore := range clientScores {
					if (findProviders2.ForceMinimum || clientScore.PassesMinimums[rankMode] || (rankMode == RankModeOnline && clientScore.Online)) &&
						(rankMode != RankModeQuality || qualityReadClientIds[clientId]) {
						nativeClientScores[clientId] = clientScore
					}
				}
				phaseNativeClientScores = nativeClientScores
				drawPools.record(nativeClientScores, n, rankMode)
				// every draw for the answer keeps the payout rule
				// (provider_payout_diversity.go)
				selectNative := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					if rankMode == RankModeOnline {
						return selectOnlineUniformly(candidateClientScores, n)
					}
					return selectProviders(candidateClientScores, rankMode, n)
				}
				answerNative := func(clientId server.Id) {
					clientScore := clientScores[clientId]
					answer(clientScore, rankMode, clientScore.answerTier(rankMode), "native")
				}
				for _, clientId := range payoutRule.draw(providers, nativeClientScores, n, selectNative) {
					answerNative(clientId)
				}
				shortfallPools = append(shortfallPools, findProviders2ShortfallPool{candidateClientScores: nativeClientScores, draw: selectNative, answer: answerNative})
				if !need && !overflow {
					mainClientScores = clientScores
				}

				otherRankMode, ok := backfillRankMode(rankMode)
				if !ok || n <= answered {
					return answered, nil
				}
				remainingCount := func() int {
					return n - answered
				}

				// The online fallback (owner decision 2026-12-06): a force_minimum
				// pool whose forced records answered nothing, the one answer that
				// read no online member, is answered as an Online request draws:
				// the pool's online members of the non-forced union pages, the
				// Online bucket's source first, every member equally likely, in
				// the Online band at twice the offset. Both modes' pages are read,
				// as the Online union reads them, since each is a sample of the
				// target. The pool's classes, every hard exclusion, liveness,
				// capability refusal and request filter hold as in the Online
				// union, and a tcp request is never widened to dualproto classes.
				// A request without force_minimum whose natives and borrowed
				// natives answered nothing already reads these members, in the
				// Online union below, and is unchanged.
				onlineFallback := func() error {
					answeredClientScores := map[server.Id]*ClientScore{}
					for _, provider := range providers {
						answeredClientScores[provider.ClientId] = &ClientScore{ClientId: provider.ClientId}
					}
					onlineClientScores := map[server.Id]*ClientScore{}
					sourceRankModes := []RankMode{onlineClientScoreSourceRankMode}
					if sourceOtherRankMode, ok := backfillRankMode(onlineClientScoreSourceRankMode); ok {
						sourceRankModes = append(sourceRankModes, sourceOtherRankMode)
					}
					for _, sourceRankMode := range sourceRankModes {
						observation.enter("load_backfill")
						observation.load.privateSource = "online_legacy"
						pool, cursor, err := loadFindProviders2PoolUnion(false, sourceRankMode, read, newFindProviders2PoolFacets(classes, false))
						if err != nil {
							if session.Ctx.Err() != nil {
								return err
							}
							observation.backfillUnavailable = true
							if cursor != nil {
								cursor.sourceIncomplete = true
							}
						}
						if pool == nil {
							pool = map[server.Id]*ClientScore{}
						}
						observation.loaded += len(pool)
						if err := readExclusions(requestFilter, pool, RankModeOnline, false, nil); err != nil {
							return err
						}
						noteExitClassRefused(cursor, pool)
						filterPool(requestFilter, pool, RankModeOnline, hardExcludedClientIds)
						priorScores := maps.Clone(answeredClientScores)
						maps.Copy(priorScores, onlineClientScores)
						if err := refillPool(requestFilter, n-answered+len(priorScores), pool, priorScores, RankModeOnline, cursor, hardExcludedClientIds, true, false); err != nil {
							return err
						}
						for clientId, clientScore := range pool {
							if clientScore.Online && answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
								onlineClientScores[clientId] = clientScore
							}
						}
					}
					observation.enter("select")
					drawPools.record(onlineClientScores, remainingCount(), RankModeOnline)
					answerFallback := func(clientId server.Id) {
						clientScore := onlineClientScores[clientId]
						findProviders2OnlineFallbackEvidence.WithLabelValues(rankMode, clientScoreEvidence(clientScore, filterTime).String()).Inc()
						answer(clientScore, RankModeSpeed, 2*backfillTierOffset+clientScore.Tiers[RankModeOnline], "online")
						clientIdAnswers[clientScore.ClientId].fallback = true
					}
					for _, clientId := range payoutRule.draw(providers, onlineClientScores, remainingCount(), selectOnlineUniformly) {
						answerFallback(clientId)
					}
					shortfallPools = append(shortfallPools, findProviders2ShortfallPool{candidateClientScores: onlineClientScores, draw: selectOnlineUniformly, answer: answerFallback})
					return nil
				}
				if findProviders2.ForceMinimum {
					// force_minimum borrows from no other bucket, and falls back
					// to online only when its forced pool answered nothing. A
					// best-available request's caller's country leaves that to
					// the US fill, as it leaves the Online union.
					if answered == 0 && !bestAvailable.homeLevel() {
						if err := onlineFallback(); err != nil {
							return answered, err
						}
					}
					return answered, nil
				}

				// the other bucket's natives, unless they are the Quality pool the
				// request excludes (findProviders2BorrowsNatives): a speed request
				// without it goes from its own natives to the Online union
				otherClientScores := map[server.Id]*ClientScore{}
				var otherCursor *clientScoreCursor
				pastCutoffClientScores := map[server.Id]*ClientScore{}
				if findProviders2BorrowsNatives(findProviders2, otherRankMode) {
					observation.enter("load_backfill")
					observation.load.privateSource = "alternate_legacy"
					var err error
					otherClientScores, otherCursor, err = loadFindProviders2PoolPreferred(requestSettings.NativeReaderEnabled, false, otherRankMode, read, readFacets)
					if err != nil {
						if session.Ctx.Err() != nil {
							return answered, err
						}
						observation.backfillUnavailable = true
						if otherCursor != nil {
							otherCursor.sourceIncomplete = true
						}
					}
					if otherClientScores == nil {
						otherClientScores = map[server.Id]*ClientScore{}
					}
					observation.loaded += len(otherClientScores)
					if err := readExclusions(requestFilter, otherClientScores, otherRankMode, true, nil); err != nil {
						return answered, err
					}
					noteExitClassRefused(otherCursor, otherClientScores)
					filterPool(requestFilter, otherClientScores, otherRankMode, hardExcludedClientIds)
					if otherCursor != nil && otherCursor.nativeOnly {
						retainNativeClientScores(otherClientScores, otherRankMode)
					}
					if err := refillPool(requestFilter, n, otherClientScores, nativeClientScores, otherRankMode, otherCursor, hardExcludedClientIds, true, true); err != nil {
						return answered, err
					}
					observation.backfillClientScores = otherClientScores
					observation.enter("select")

					// Quality borrows only the Speed natives within its cutoffs
					borrowableClientScores := map[server.Id]*ClientScore{}
					for clientId, clientScore := range otherClientScores {
						if !clientScore.PassesMinimums[otherRankMode] ||
							(otherRankMode == RankModeQuality && !qualityReadClientIds[clientId]) {
							continue
						}
						if _, native := nativeClientScores[clientId]; native {
							continue
						}
						if clientIdAnswers[clientId] != nil {
							continue
						}
						if rankMode == RankModeQuality && ClientScoreCutoffTier <= clientScore.Tiers[RankModeQuality] {
							pastCutoffClientScores[clientId] = clientScore
							continue
						}
						borrowableClientScores[clientId] = clientScore
					}
					drawPools.record(borrowableClientScores, remainingCount(), otherRankMode)
					selectOther := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
						return selectProviders(candidateClientScores, otherRankMode, n)
					}
					answerBorrowed := func(clientId server.Id) {
						clientScore := otherClientScores[clientId]
						answer(clientScore, otherRankMode, clientScore.Tiers[otherRankMode]+backfillTierOffset, "borrowed")
					}
					for _, clientId := range payoutRule.draw(providers, borrowableClientScores, remainingCount(), selectOther) {
						answerBorrowed(clientId)
					}
					shortfallPools = append(shortfallPools, findProviders2ShortfallPool{candidateClientScores: borrowableClientScores, draw: selectOther, answer: answerBorrowed})
				}
				// a best-available request's caller's country lends no Online
				// provider: the US fill draws the rest first
				if remainingCount() <= 0 || bestAvailable.homeLevel() {
					return answered, nil
				}

				// then the pool's Online union
				answeredClientScores := map[server.Id]*ClientScore{}
				for _, provider := range providers {
					answeredClientScores[provider.ClientId] = &ClientScore{ClientId: provider.ClientId}
				}
				onlineClientScores := map[server.Id]*ClientScore{}
				for _, source := range []struct {
					mode   RankMode
					scores map[server.Id]*ClientScore
					cursor *clientScoreCursor
				}{
					{mode: rankMode, scores: clientScores, cursor: primaryCursor},
					{mode: otherRankMode, scores: otherClientScores, cursor: otherCursor},
				} {
					pool, cursor := source.scores, source.cursor
					if cursor == nil || cursor.nativeOnly {
						observation.enter("load_backfill")
						observation.load.privateSource = "online_legacy"
						var err error
						pool, cursor, err = loadFindProviders2PoolUnion(false, source.mode, read, newFindProviders2PoolFacets(classes, false))
						if err != nil {
							if session.Ctx.Err() != nil {
								return answered, err
							}
							observation.backfillUnavailable = true
							if cursor != nil {
								cursor.sourceIncomplete = true
							}
						}
						if pool == nil {
							pool = map[server.Id]*ClientScore{}
						}
						observation.loaded += len(pool)
						if err := readExclusions(requestFilter, pool, source.mode, false, nil); err != nil {
							return answered, err
						}
						noteExitClassRefused(cursor, pool)
						filterPool(requestFilter, pool, source.mode, hardExcludedClientIds)
					}
					priorScores := maps.Clone(answeredClientScores)
					maps.Copy(priorScores, onlineClientScores)
					if err := refillPool(requestFilter, n-answered+len(priorScores), pool, priorScores, source.mode, cursor, hardExcludedClientIds, true, false); err != nil {
						return answered, err
					}
					for clientId, clientScore := range pool {
						if clientScore.Online && answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
							onlineClientScores[clientId] = clientScore
						}
					}
				}
				for clientId, clientScore := range pastCutoffClientScores {
					if answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
						onlineClientScores[clientId] = clientScore
					}
				}
				drawPools.record(onlineClientScores, remainingCount(), RankModeOnline)
				answerOnline := func(clientId server.Id) {
					clientScore := onlineClientScores[clientId]
					findProviders2OnlineFallbackEvidence.WithLabelValues(rankMode, clientScoreEvidence(clientScore, filterTime).String()).Inc()
					answer(clientScore, RankModeSpeed, 2*backfillTierOffset+clientScore.Tiers[RankModeOnline], "online")
				}
				for _, clientId := range payoutRule.draw(providers, onlineClientScores, remainingCount(), selectOnline) {
					answerOnline(clientId)
				}
				shortfallPools = append(shortfallPools, findProviders2ShortfallPool{candidateClientScores: onlineClientScores, draw: selectOnline, answer: answerOnline})
				return answered, nil
			}

			// the discovered providers the level holds now, as pruning may
			// revoke any of them
			discoveredCount := func(keep func(*findProviders2SelectAnswer, *FindProvidersProvider) bool) int {
				discovered := 0
				for _, provider := range providers {
					if answer := clientIdAnswers[provider.ClientId]; answer != nil && keep(answer, provider) {
						discovered++
					}
				}
				return discovered
			}
			allDiscovered := func(*findProviders2SelectAnswer, *FindProvidersProvider) bool { return true }

			// 1. the IPv6 need: A, then C; A and C as one pool for any (§6.3)
			ipv6Need := selection.ipv6Need()
			if 0 < count && 0 < ipv6Need {
				for _, pool := range selection.needPools() {
					needCount := ipv6Need - discoveredCount(func(answer *findProviders2SelectAnswer, provider *FindProvidersProvider) bool {
						return answer.need && provider.Capabilities != nil && provider.Capabilities.Ip == ProviderCapabilityIpDualstack
					})
					if needCount <= 0 {
						break
					}
					// a best-available request's caller's country leaves its
					// overflow to the US fill, whose main pool ranks ahead of
					// every overflow provider (§6.6)
					if bestAvailable.homeLevel() && selection.overflowPool(pool) {
						continue
					}
					if _, err := fill(pool, min(needCount, count-discoveredCount(allDiscovered)), selection.overflowPool(pool), true); err != nil {
						return nil, err
					}
				}
			}
			// 2. the requested protocol's classes, as one pool
			if 0 < count {
				if _, err := fill(selection.mainClasses(), count-discoveredCount(allDiscovered), false, false); err != nil {
					return nil, err
				}
			}
			// 3. overflow, for a dualproto request the requested protocol
			// cannot fill: held clients count toward the target, and so do
			// the request's usable dualproto candidates (D7.3, D11.2). A
			// best-available request's caller's country leaves it to the US
			// fill, as above.
			if overflowClasses := selection.overflowClasses(); 0 < count && overflowClasses != 0 && !bestAvailable.homeLevel() {
				eligibleCount := discoveredCount(func(answer *findProviders2SelectAnswer, provider *FindProvidersProvider) bool {
					return !answer.overflow
				})
				if selection.heldCount+eligibleCount < selection.targetCount {
					if _, err := fill(overflowClasses, count-discoveredCount(allDiscovered), true, false); err != nil {
						return nil, err
					}
				}
			}
			// names with no pool to read them with: a family filter that
			// keeps no class, or a count of zero
			if namedPending {
				if err := readNamed(clientScoreRequestFilter{callerNetworkId: callerNetworkId, excludedClientIds: excludeFinalDestinations(), capabilityClasses: keepClasses}, map[server.Id]*ClientScore{}); err != nil {
					return nil, err
				}
			}
			observation.primaryClientScores = mainClientScores

			// climbs a level only while every pool the level read was
			// published without an admitted provider, or holds none that can
			// serve the request
			if !findProviders2.Strict && requestSettings.LocationFallback && 0 < count {
				if cause := observation.climbCause(len(providers)); cause != "" {
					if fallback == nil {
						fallback = newFindProviders2LocationFallback(locationIds, directory, cause)
					}
					if level, ok := fallback.nextLevel(); ok {
						locationIds, locationGroupIds, match = level.locationIds, map[server.Id]bool{}, level.match
						observation.fallbackLevel = match
						if cause == findProviders2LocationFallbackExcluded {
							observation.climbedPastExcluded = true
						}
						specClientIds = nil
						continue
					}
				}
			}
			discovered := discoveredCount(allDiscovered)

			// Climbs a level for the exits the payout rule kept out of a level
			// it left short, as in legacy mode (provider_payout_diversity.go).
			// The answers persist, and the next level draws only that many
			// more; a level short for want of supply alone stays as it was.
			if !findProviders2.Strict && requestSettings.LocationFallback && 0 < count {
				if shortfall := payoutRule.levelShortfall(count - discovered); 0 < shortfall {
					if fallback == nil {
						fallback = newFindProviders2LocationFallback(locationIds, directory, findProviders2LocationFallbackShort)
					}
					if level, ok := fallback.nextLevel(); ok {
						count = discovered + shortfall
						locationIds, locationGroupIds, match = level.locationIds, map[server.Id]bool{}, level.match
						observation.fallbackLevel = match
						specClientIds = nil
						continue
					}
				}
			}

			// Best available's US fill: the caller's own country answered
			// fewer discovered providers than count, so the US draws the rest
			// as one more level. The answers persist, so its draws count every
			// provider the caller's country answered, which it never redraws.
			if bestAvailable.homeFirst() {
				levelClientIds := []server.Id{}
				for _, provider := range providers {
					if clientIdAnswers[provider.ClientId] != nil {
						levelClientIds = append(levelClientIds, provider.ClientId)
					}
				}
				if fillLocationIds, ok := bestAvailable.fill(levelClientIds, count); ok {
					if fallback != nil {
						fallback.record(observation.targetKind, match, 0 < discovered)
						fallback = nil
					}
					locationIds, locationGroupIds, match = fillLocationIds, map[server.Id]bool{}, ""
					specClientIds = nil
					continue
				}
			}

			// The window's shortfall (provider_payout_diversity.go,
			// drawShortfall): with every level and fill drawn, distinct parties
			// ran out before the window's open slots were covered. A party the
			// window and the answer hold one exit of may give one more for each
			// slot left, from the level's pools in the order they drew, past
			// any candidate the level has since refused.
			if short := min(findProviders2WindowOpenCount(findProviders2), count) - len(providers); 0 < short && payoutRule.shortfallAllowed() {
				for _, pool := range shortfallPools {
					if short <= 0 {
						break
					}
					candidateClientScores := map[server.Id]*ClientScore{}
					for clientId, clientScore := range pool.candidateClientScores {
						if !hardExcludedClientIds[clientId] && !incapableClientIds[clientId] && !offlineClientIds[clientId] {
							candidateClientScores[clientId] = clientScore
						}
					}
					for _, clientId := range payoutRule.drawShortfall(providers, candidateClientScores, short, pool.draw) {
						pool.answer(clientId)
						short -= 1
					}
				}
				discovered = discoveredCount(allDiscovered)
			}
			if fallback != nil {
				fallback.record(observation.targetKind, match, 0 < discovered)
			}

			// the answer's metrics, once for the attempt that answered
			borrowedCount := 0
			overflowCount := 0
			needMetCount := 0
			chosenClientIds := []server.Id{}
			for _, provider := range providers {
				answer := clientIdAnswers[provider.ClientId]
				if answer == nil {
					continue
				}
				chosenClientIds = append(chosenClientIds, provider.ClientId)
				if answer.band != "native" {
					borrowedCount++
				}
				if answer.fallback {
					observation.onlineFallback = true
				}
				if answer.overflow {
					overflowCount++
				}
				if answer.need && provider.Capabilities != nil && provider.Capabilities.Ip == ProviderCapabilityIpDualstack {
					needMetCount++
				}
				recordFindProviders2AnsweredModern(rankMode, answer.band, answer.modern)
			}
			if _, ok := backfillRankMode(rankMode); (ok || rankMode == RankModeOnline) && !findProviders2.ForceMinimum {
				findProviders2BackfillProviders.WithLabelValues(rankMode).Observe(float64(borrowedCount))
				findProviders2AnsweredProviders.WithLabelValues(rankMode).Add(float64(discovered))
			}
			if 0 < overflowCount {
				findProviders2SelectOverflow.WithLabelValues(metricRankMode).Inc()
			}
			if 0 < count && 0 < ipv6Need && keepClasses.intersect(newProviderCapabilityClassSet(providerCapabilityClassA, providerCapabilityClassC)) != 0 {
				outcome := "short"
				if ipv6Need <= needMetCount {
					outcome = "met"
				}
				findProviders2SelectIpv6Need.WithLabelValues(metricRankMode, outcome).Inc()
			}
			if len(providers) == 0 {
				observation.drawable = drawPools.hasSurvivor(hardExcludedClientIds, offlineClientIds, incapableClientIds, qualityExcludedClientIds)
			}
			observation.discoveryReturned = discovered
			bestAvailable.record(providers)
			if modernPriorityIncomplete {
				findProviders2ModernPriorityIncomplete.WithLabelValues(metricRankMode).Inc()
			}
			if s := stats.Default(); s.Enabled() && mainClientScores != nil {
				recordFindProviders2Sample(
					s,
					findProviders2,
					rankMode,
					count,
					float64(loadDuration.Nanoseconds())/1e6,
					mainClientScores,
					chosenClientIds,
				)
			}
			if 50*time.Millisecond <= loadDuration && glog.V(1) {
				glog.Infof("[nclm]findproviders2 select load %.2fms (%d)\n", float64(loadDuration)/float64(time.Millisecond), observation.loaded)
			}
			break
		}
	} else {
		observation.enter("hard_exclusions")
		hardExcludedClientIds, err := getProviderRequestExclusions(session.Ctx, specClientIds, rankMode)
		if err != nil {
			return nil, err
		}
		if findProviders2.RequireModernProvider {
			modernClientIds, err := readFindProviders2NamedModern(session, postQuantumReady, specClientIds, requestTime)
			if err != nil {
				return nil, err
			}
			for _, clientId := range specClientIds {
				if !modernClientIds[clientId] {
					hardExcludedClientIds[clientId] = true
				}
			}
		}
		if findProviders2.PostQuantumEncryption {
			capableClientIds, err := readFindProviders2PostQuantumEncryption(session, postQuantumReady, nil, specClientIds, requestTime)
			if err != nil {
				return nil, err
			}
			for _, clientId := range specClientIds {
				if !capableClientIds[clientId] {
					hardExcludedClientIds[clientId] = true
				}
			}
		}
		// the residential lock, as in legacy mode
		if _, err := dropFindProviders2ExitClassRefusals(session.Ctx, findProviders2.ExitClass, slices.Clone(specClientIds), hardExcludedClientIds, nil, requestTime); err != nil {
			return nil, err
		}
		if err := appendSpecProviders(hardExcludedClientIds); err != nil {
			return nil, err
		}
	}

	// the payout rule over the finished answer, for any provider no draw
	// answered, as in legacy mode (provider_payout_diversity.go)
	providers = payoutRule.limit(providers)

	if 0 < len(providers) {
		observation.enter("record_matches")
		providerClientIds := make([]server.Id, 0, len(providers))
		for _, provider := range providers {
			providerClientIds = append(providerClientIds, provider.ClientId)
		}
		now := server.NowUtc()
		RecordProviderSearchMatches(session.Ctx, providerClientIds, now)
		recordProviderAppearances(session.Ctx, providerClientIds, now)
	}
	for _, provider := range providers {
		overflowStep := strconv.Itoa(provider.OverflowStep)
		if provider.Capabilities != nil {
			findProviders2SelectAnswered.WithLabelValues(metricRankMode, overflowStep, provider.Capabilities.Ip, provider.Capabilities.Protocol).Inc()
		}
	}

	result := &FindProviders2Result{
		Providers: providers,
		Select:    selection.echo(),
		// applied to every discovered provider, as in legacy mode
		Carrier: findProviders2.Carrier,
	}
	recordFindProviders2Outcome(findProviders2, callerCountryCode, len(result.Providers))
	observation.complete(len(result.Providers))
	if len(result.Providers) == 0 {
		recordFindProviders2EmptyOutcome(findProviders2, callerCountryCode, observation.answeredTargetKind(), observation.targetCountry, observation.reason)
	}
	return result, nil
}

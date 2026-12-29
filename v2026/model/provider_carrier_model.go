package model

// The mobile carrier filter (the connect drawer's Advanced panel, owner
// 2026-12-07: "filtering by carrier (if we can add carrier to the connection
// meta data)"). A carrier is the autonomous system a provider's exit address
// is announced by, when that network is a mobile carrier's.
//
// Where the facts come from: the egress probe's ingest
// (controller/provider_egress_location_controller.go) holds the address the
// operator's /my-ip-info echo saw through the provider's tunnel. Beside its
// residential class it now stores the address's ASN and organization, as
// GeoLite2 ASN names them, and the ARIN database's mark that the address's
// route is originated only by ASNs bgp.tools tags mobile
// (server.ArinInfo.Mobile, arindbctl ARINDB.md "Output and provenance"). All
// of it is written in one statement with the key and the class
// (SetProviderEgressKeyClassAndCarrier), so it always describes the key
// beside it. The address itself is never stored.
//
// Who reads them: one process-wide listing (providerCarrierListings), read
// at most once per ProviderCarrierSettings.ListingTtl, holds the connected
// public providers whose latest carrier facts, no older than MaxAge, are a
// mobile network's, by carrier and by location, and of them only the modern
// ones. Every lookup answers only modern providers
// (network_client_location_modern_rule.go), so the listing counts and offers
// only modern supply, for every client, as every location list does
// (locationSupply.listed, FP2-MODERN.md "The carrier list"): a carrier listed
// for providers no lookup answers would answer nothing. Its rows come from
// the replica pool, and each is modern as a lookup decides a provider it does
// not draw from the score index (readProviderLookupModernClientIds). From the
// listing:
//   - find-providers2's `carrier` filter keeps the discovered providers the
//     listing holds for the carrier (findProviders2CarrierFilter). The filter
//     reads no database on the request's path, so a request with it costs
//     what one without it costs, and a provider's new facts reach it with the
//     next listing;
//   - /network/find-provider-carriers lists the mobile carriers of a location
//     (FindProviderCarriers).
//
// Privacy (HOSTED-PROXY-RESIDENTIAL-LOCK.md §3.3): no answer ever carries one
// exit's carrier, ASN or address. The listing is aggregate only, and lists a
// carrier in a location only with at least MinListedProviders modern
// providers there, the providers a lookup can answer. The filter matches only
// where the listing lists the carrier for one of the request's targets, and
// answers a provider named by client id without the filter, so no request
// learns whether one provider is on a carrier.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The prefix of a carrier id: "as" and the carrier's autonomous system
// number, in decimal. Clients treat the id as opaque.
const providerCarrierIdPrefix = "as"

// The longest organization name stored (provider_egress_location.egress_asn_org).
const providerEgressAsnOrgMaxLength = 256

var errMalformedCarrier = errors.New("carrier must be a carrier_id from /network/find-provider-carriers.")

// The filter's and the listing's tunables (connect/CODESTYLE.md "Tunables
// live in settings").
type ProviderCarrierSettings struct {
	// Carrier facts older than this match no filter and count in no listing.
	// The egress probe refreshes a provider about every four hours
	// (ProviderEgressProbeRefreshAge), and the residential lock trusts a class
	// as long (ResidentialExitSettings.ClassMaxAge), so the facts written with
	// it expire with it. Non-positive matches and lists nothing.
	MaxAge time.Duration
	// The fewest modern providers a carrier needs in a location for the
	// listing to list it there, and for the filter to match it there: the
	// privacy floor. Less than one is one.
	MinListedProviders int
	// How long one process answers from the listing it read before it reads
	// again. The listing is an aggregate of connected providers, so minutes
	// of age only move a count.
	ListingTtl time.Duration
	// After a failed listing read, how long the process answers from the
	// listing it had, or with the error, before it reads again: one read per
	// this, whatever the request rate.
	ListingFailureBackoff time.Duration
	// The bound of one listing read. The read is the process's, not the
	// request's that started it: a request that ends does not end it.
	ListingReadTimeout time.Duration
}

func DefaultProviderCarrierSettings() *ProviderCarrierSettings {
	return &ProviderCarrierSettings{
		MaxAge:                24 * time.Hour,
		MinListedProviders:    5,
		ListingTtl:            5 * time.Minute,
		ListingFailureBackoff: 30 * time.Second,
		ListingReadTimeout:    30 * time.Second,
	}
}

var providerCarrierSettingsOverride atomic.Pointer[ProviderCarrierSettings]

func GetProviderCarrierSettings() *ProviderCarrierSettings {
	if settings := providerCarrierSettingsOverride.Load(); settings != nil {
		return settings
	}
	return DefaultProviderCarrierSettings()
}

func Testing_SetProviderCarrierSettings(settings *ProviderCarrierSettings) func() {
	previous := providerCarrierSettingsOverride.Swap(settings)
	providerCarrierListings.reset()
	return func() {
		providerCarrierSettingsOverride.Store(previous)
		providerCarrierListings.reset()
	}
}

// ProviderCarrierId is the carrier id of an autonomous system.
func ProviderCarrierId(asn uint32) string {
	return providerCarrierIdPrefix + strconv.FormatUint(uint64(asn), 10)
}

// ParseProviderCarrierId is the autonomous system a carrier id names. An id
// that is not "as" and a positive decimal number without leading zeros is
// refused: a filter the server cannot interpret must never widen to every
// provider.
func ParseProviderCarrierId(carrierId string) (uint32, error) {
	digits, ok := strings.CutPrefix(carrierId, providerCarrierIdPrefix)
	if !ok || digits == "" || digits[0] < '1' || '9' < digits[0] {
		return 0, errMalformedCarrier
	}
	asn, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, errMalformedCarrier
	}
	return uint32(asn), nil
}

// The carrier facts of one probed exit address, stored beside its class
// (SetProviderEgressKeyClassAndCarrier).
type ProviderEgressCarrier struct {
	// the autonomous system GeoLite2 ASN names for the address; 0 when it
	// names none
	Asn uint32
	// the system's organization, as GeoLite2 ASN names it
	AsnOrg string
	// the ARIN database's mark that the address's route is originated only by
	// mobile networks (server.ArinInfo.Mobile)
	Mobile bool
}

// The filter

// One find-providers2 request's carrier filter. A nil filter filters nothing.
// Immutable once built.
type findProviders2CarrierFilter struct {
	// the modern providers on the carrier's mobile network, as the listing
	// holds them; empty when the listing lists the carrier for none of the
	// request's targets, so the filter matches no discovered provider
	carrierClientIds map[server.Id]bool
	// the providers the request names by client id, which the filter never
	// drops, in whichever draw they appear
	namedClientIds map[server.Id]bool
}

// parseFindProviders2Carrier checks a request's carrier before any read, as
// the exit class is checked: 0 for no filter. Over http a malformed id is a
// 400 that says what the field takes.
func parseFindProviders2Carrier(carrier string) (uint32, error) {
	if carrier == "" {
		return 0, nil
	}
	asn, err := ParseProviderCarrierId(carrier)
	if err != nil {
		return 0, fmt.Errorf("400 %w", err)
	}
	return asn, nil
}

// newFindProviders2CarrierFilter is the filter of a request for asn whose
// discovery reads targetLocationIds and targetLocationGroupIds, its targets:
// the location and group specs, with every country a best-available spec
// draws from. namedClientIds are the providers its specs name. Nil for no
// carrier. A listing that cannot be read is the request's error: the filter
// never widens to every provider.
func newFindProviders2CarrierFilter(
	ctx context.Context,
	asn uint32,
	targetLocationIds map[server.Id]bool,
	targetLocationGroupIds map[server.Id]bool,
	namedClientIds []server.Id,
	now time.Time,
) (*findProviders2CarrierFilter, error) {
	if asn == 0 {
		return nil, nil
	}
	listing, err := providerCarrierListings.get(ctx, now)
	if err != nil {
		return nil, err
	}
	listed := false
	for _, targetIds := range []map[server.Id]bool{targetLocationIds, targetLocationGroupIds} {
		for targetId := range targetIds {
			if listing.listed(targetId, asn) {
				listed = true
			}
		}
	}
	carrierClientIds := map[server.Id]bool{}
	if listed {
		// the listing's set, shared read-only
		carrierClientIds = listing.asnClientIds[asn]
	}
	namedClientIdSet := map[server.Id]bool{}
	for _, clientId := range namedClientIds {
		namedClientIdSet[clientId] = true
	}
	return &findProviders2CarrierFilter{
		carrierClientIds: carrierClientIds,
		namedClientIds:   namedClientIdSet,
	}, nil
}

// drop applies the filter to a draw's candidates: it returns those on the
// carrier, and marks every other in refused, and in read when the caller
// keeps one, so the request leaves it out of every draw and does not read it
// again. A named provider is always kept: the filter does not answer whether
// one provider is on a carrier. The candidates' backing array is reused.
func (self *findProviders2CarrierFilter) drop(
	candidateClientIds []server.Id,
	refused map[server.Id]bool,
	read map[server.Id]bool,
) []server.Id {
	if self == nil || len(candidateClientIds) == 0 {
		return candidateClientIds
	}
	return slices.DeleteFunc(candidateClientIds, func(clientId server.Id) bool {
		if self.namedClientIds[clientId] || self.carrierClientIds[clientId] {
			return false
		}
		refused[clientId] = true
		if read != nil {
			read[clientId] = true
		}
		return true
	})
}

// The listing

// One mobile provider as the listing reads it: its carrier, the locations it
// counts in, its city, region and country as the reliability rollup places
// it, and whether it is modern.
type providerCarrierRow struct {
	ClientId    server.Id
	Asn         uint32
	AsnOrg      string
	LocationIds []server.Id
	// modern as a lookup decides a provider it does not draw from the score
	// index (readProviderLookupModernClientIds); one that is not modern counts
	// in no listing: no lookup answers it
	Modern bool
}

// The connected public providers whose carrier facts, observed since $1, are
// a mobile network's, with their locations. It reads only the egress rows
// the partial index provider_egress_location_egress_mobile holds, and each
// one's rollup and public provide key by primary key.
const providerCarrierRowsSql = `
	SELECT
		egress.client_id,
		egress.egress_asn,
		egress.egress_asn_org,
		reliability.city_location_id,
		reliability.region_location_id,
		reliability.country_location_id
	FROM provider_egress_location AS egress
	INNER JOIN network_client_location_reliability AS reliability ON
		reliability.client_id = egress.client_id
	WHERE
		egress.egress_mobile AND
		0 < egress.egress_asn AND
		$1 <= egress.egress_class_observed_at AND
		reliability.connected AND
		reliability.valid AND
		EXISTS (
			SELECT 1
			FROM provide_key
			WHERE
				provide_key.client_id = egress.client_id AND
				provide_key.provide_mode = $2
		)
`

// The groups each location is a member of.
const providerCarrierLocationGroupsSql = `
	SELECT location_id, location_group_id
	FROM location_group_member
`

// The listing's read, injectable for tests: the mobile providers, each
// marked modern or not, and the groups of each location.
var readProviderCarrierRows = readProviderCarrierRowsFromDb

func Testing_SetProviderCarrierRowsRead(read func(ctx context.Context, now time.Time) ([]*providerCarrierRow, map[server.Id][]server.Id, error)) func() {
	previous := readProviderCarrierRows
	readProviderCarrierRows = read
	providerCarrierListings.reset()
	return func() {
		readProviderCarrierRows = previous
		providerCarrierListings.reset()
	}
}

// The connected public mobile providers whose carrier facts are no older than
// MaxAge at now, each marked modern or not, and the groups of each location.
// A failed read of any of them is the listing's error.
func readProviderCarrierRowsFromDb(ctx context.Context, now time.Time) (rows []*providerCarrierRow, locationGroupIds map[server.Id][]server.Id, returnErr error) {
	settings := GetProviderCarrierSettings()
	rows = []*providerCarrierRow{}
	locationGroupIds = map[server.Id][]server.Id{}
	if settings.MaxAge <= 0 {
		return
	}
	minObservedAt := now.UTC().Add(-settings.MaxAge)
	server.HandleError(func() {
		server.ReplicaDb(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, providerCarrierRowsSql, minObservedAt, ProvideModePublic)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var asn int64
					var asnOrg string
					var cityLocationId, regionLocationId, countryLocationId *server.Id
					server.Raise(result.Scan(&clientId, &asn, &asnOrg, &cityLocationId, &regionLocationId, &countryLocationId))
					if asn <= 0 || int64(^uint32(0)) < asn {
						continue
					}
					row := &providerCarrierRow{
						ClientId: clientId,
						Asn:      uint32(asn),
						AsnOrg:   asnOrg,
					}
					for _, locationId := range []*server.Id{cityLocationId, regionLocationId, countryLocationId} {
						if locationId != nil {
							row.LocationIds = append(row.LocationIds, *locationId)
						}
					}
					rows = append(rows, row)
				}
			})
			result, err = conn.Query(ctx, providerCarrierLocationGroupsSql)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var locationId, locationGroupId server.Id
					server.Raise(result.Scan(&locationId, &locationGroupId))
					locationGroupIds[locationId] = append(locationGroupIds[locationId], locationGroupId)
				}
			})
		}, server.OptReadOnly())
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil || len(rows) == 0 {
		return
	}
	// whether each is modern, as a lookup decides a provider it names, read
	// once the replica's connection is released
	postQuantumReady, err := clientScorePostQuantumReadyState.get(ctx, requestEgressIndexSettings().RequestSettingsMaxAge)
	if err != nil {
		return nil, nil, err
	}
	clientIds := make([]server.Id, 0, len(rows))
	for _, row := range rows {
		clientIds = append(clientIds, row.ClientId)
	}
	modernClientIds, err := readProviderLookupModernClientIds(ctx, postQuantumReady, clientIds, now)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		row.Modern = modernClientIds[row.ClientId]
	}
	return
}

// The mobile carriers of every location and location group, as one process
// read them, by their modern providers alone. Immutable once built: requests
// share its maps read-only.
type providerCarrierListing struct {
	minListedProviders int
	// for each location and group id, the modern providers of each carrier
	targetAsnCounts map[server.Id]map[uint32]int
	// each carrier's modern providers
	asnClientIds map[uint32]map[server.Id]bool
	// each carrier's name: the organization most of its modern providers
	// carry
	asnNames map[uint32]string
}

// buildProviderCarrierListing counts each modern provider once in each of its
// locations, and once in each group any of them is a member of. A provider
// that is not modern counts nowhere and names no carrier: no lookup answers
// it.
func buildProviderCarrierListing(rows []*providerCarrierRow, locationGroupIds map[server.Id][]server.Id, settings *ProviderCarrierSettings) *providerCarrierListing {
	listing := &providerCarrierListing{
		minListedProviders: max(1, settings.MinListedProviders),
		targetAsnCounts:    map[server.Id]map[uint32]int{},
		asnClientIds:       map[uint32]map[server.Id]bool{},
		asnNames:           map[uint32]string{},
	}
	asnOrgCounts := map[uint32]map[string]int{}
	for _, row := range rows {
		if !row.Modern {
			continue
		}
		clientIds, ok := listing.asnClientIds[row.Asn]
		if !ok {
			clientIds = map[server.Id]bool{}
			listing.asnClientIds[row.Asn] = clientIds
		}
		if clientIds[row.ClientId] {
			// one row per provider: a repeat counts once
			continue
		}
		clientIds[row.ClientId] = true
		targetIds := map[server.Id]bool{}
		for _, locationId := range row.LocationIds {
			targetIds[locationId] = true
			for _, locationGroupId := range locationGroupIds[locationId] {
				targetIds[locationGroupId] = true
			}
		}
		for targetId := range targetIds {
			asnCounts, ok := listing.targetAsnCounts[targetId]
			if !ok {
				asnCounts = map[uint32]int{}
				listing.targetAsnCounts[targetId] = asnCounts
			}
			asnCounts[row.Asn] += 1
		}
		if org := strings.TrimSpace(row.AsnOrg); org != "" {
			orgCounts, ok := asnOrgCounts[row.Asn]
			if !ok {
				orgCounts = map[string]int{}
				asnOrgCounts[row.Asn] = orgCounts
			}
			orgCounts[org] += 1
		}
	}
	for asn, orgCounts := range asnOrgCounts {
		// the most common name, the least in byte order of a tie
		orgs := slices.Sorted(maps.Keys(orgCounts))
		name := orgs[0]
		for _, org := range orgs {
			if orgCounts[name] < orgCounts[org] {
				name = org
			}
		}
		listing.asnNames[asn] = name
	}
	return listing
}

// Whether the carrier has the providers to be listed for the target.
func (self *providerCarrierListing) listed(targetId server.Id, asn uint32) bool {
	return self.minListedProviders <= self.targetAsnCounts[targetId][asn]
}

// The carriers listed for the target, each with its providers there, most
// providers first.
func (self *providerCarrierListing) carriers(targetId server.Id) []*ProviderCarrier {
	carriers := []*ProviderCarrier{}
	for asn, count := range self.targetAsnCounts[targetId] {
		if count < self.minListedProviders {
			continue
		}
		name := self.asnNames[asn]
		if name == "" {
			name = strings.ToUpper(ProviderCarrierId(asn))
		}
		carriers = append(carriers, &ProviderCarrier{
			CarrierId:     ProviderCarrierId(asn),
			Name:          name,
			ProviderCount: count,
		})
	}
	slices.SortFunc(carriers, func(a, b *ProviderCarrier) int {
		if a.ProviderCount != b.ProviderCount {
			return b.ProviderCount - a.ProviderCount
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.CarrierId, b.CarrierId)
	})
	return carriers
}

// The process's listing, read at most once per ListingTtl: concurrent
// requests for a stale listing wait for one read. Safe for concurrent use.
type providerCarrierListingCache struct {
	stateLock sync.Mutex
	listing   *providerCarrierListing
	readTime  time.Time
	// the last failed read, which holds back the next for the backoff
	failTime time.Time
	failErr  error
	// closed when the read in flight ends; nil while none is
	loading chan struct{}
}

var providerCarrierListings = &providerCarrierListingCache{}

func init() {
	server.OnReset(func() {
		providerCarrierListings.reset()
	})
}

func (self *providerCarrierListingCache) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listing = nil
	self.readTime = time.Time{}
	self.failTime = time.Time{}
	self.failErr = nil
}

// get is the listing as of now: the one read within the ttl, or a new read.
// While a read fails, the listing read before it answers until the next read
// is due; without one, the failure does.
func (self *providerCarrierListingCache) get(ctx context.Context, now time.Time) (*providerCarrierListing, error) {
	settings := GetProviderCarrierSettings()
	for {
		var listing *providerCarrierListing
		var loading chan struct{}
		var err error
		load := false
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.listing != nil && now.Sub(self.readTime) < settings.ListingTtl {
				listing = self.listing
				return
			}
			if self.failErr != nil && now.Sub(self.failTime) < settings.ListingFailureBackoff {
				listing, err = self.listing, self.failErr
				return
			}
			if self.loading != nil {
				loading = self.loading
				return
			}
			self.loading = make(chan struct{})
			load = true
		}()
		switch {
		case listing != nil:
			return listing, nil
		case err != nil:
			return nil, err
		case loading != nil:
			select {
			case <-loading:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case !load:
			continue
		}

		rows, locationGroupIds, readErr := func() ([]*providerCarrierRow, map[server.Id][]server.Id, error) {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settings.ListingReadTimeout)
			defer cancel()
			return readProviderCarrierRows(readCtx, now)
		}()
		var read *providerCarrierListing
		if readErr == nil {
			read = buildProviderCarrierListing(rows, locationGroupIds, settings)
		} else {
			glog.Infof("[carrier]listing read: %s\n", readErr)
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if readErr == nil {
				self.listing = read
				self.readTime = now
				self.failErr = nil
			} else {
				self.failTime = now
				self.failErr = readErr
				read = self.listing
			}
			close(self.loading)
			self.loading = nil
		}()
		if read != nil {
			return read, nil
		}
		return nil, readErr
	}
}

// The route

// One of the two, or neither for best available.
type FindProviderCarriersArgs struct {
	// a country, region or city
	LocationId      *server.Id `json:"location_id,omitempty"`
	LocationGroupId *server.Id `json:"location_group_id,omitempty"`
}

type FindProviderCarriersResult struct {
	// most providers first
	Carriers []*ProviderCarrier `json:"carriers"`
}

// A mobile carrier of a location, aggregate only: never one provider's.
type ProviderCarrier struct {
	// the filter's value (FindProviders2Args.Carrier); opaque to clients
	CarrierId string `json:"carrier_id"`
	// the carrier's organization, as GeoLite2 ASN names it
	Name string `json:"name"`
	// the modern providers on the carrier's mobile network there, at least
	// ProviderCarrierSettings.MinListedProviders
	ProviderCount int `json:"provider_count"`
}

// FindProviderCarriers lists the mobile carriers of a location or a location
// group, or with neither, of best available: the caller's country where
// best-available discovery draws from it, else the US. It counts modern
// providers alone, the only providers a lookup answers, for every client.
// Public, as the location lists are; it reads no credential.
func FindProviderCarriers(args *FindProviderCarriersArgs, clientSession *session.ClientSession) (*FindProviderCarriersResult, error) {
	now := server.NowUtc()
	if args == nil {
		args = &FindProviderCarriersArgs{}
	}
	if args.LocationId != nil && args.LocationGroupId != nil {
		return nil, errors.New("400 Give location_id or location_group_id, not both.")
	}
	var targetId *server.Id
	switch {
	case args.LocationId != nil:
		targetId = args.LocationId
		if keptLocationId, ok := directoryKeptLocationIds()[*args.LocationId]; ok {
			targetId = &keptLocationId
		}
	case args.LocationGroupId != nil:
		targetId = args.LocationGroupId
	default:
		countryLocations := countryCodeLocationIds()
		callerCountryCode := ""
		if clientIp, _, err := clientSession.ParseClientIpPort(); err == nil {
			if ipInfo, err := server.GetIpInfo(clientIp); err == nil {
				callerCountryCode = ipInfo.CountryCode
			}
		}
		bestAvailable := newFindProviders2BestAvailable(
			[]*ProviderSpec{{BestAvailable: true}},
			callerCountryCode,
			countryLocations,
			bestAvailableUsCountries,
		)
		if bestAvailable != nil {
			// one country: the caller's, or the US
			for locationId := range bestAvailable.firstLocationIds(map[server.Id]bool{bestAvailable.usLocationId: true}) {
				targetId = &locationId
			}
		}
	}
	if targetId == nil {
		// no US location to answer best available from
		return &FindProviderCarriersResult{Carriers: []*ProviderCarrier{}}, nil
	}
	listing, err := providerCarrierListings.get(clientSession.Ctx, now)
	if err != nil {
		return nil, err
	}
	return &FindProviderCarriersResult{
		Carriers: listing.carriers(*targetId),
	}, nil
}

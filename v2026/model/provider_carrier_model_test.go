package model

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A carrier id is "as" and a positive decimal ASN without leading zeros;
// anything else is refused, never read as no filter.
func TestParseProviderCarrierIdRefusesWhatItCannotRead(t *testing.T) {
	for carrierId, asn := range map[string]uint32{
		"as1":          1,
		"as64496":      64496,
		"as4294967295": 4294967295,
	} {
		parsed, err := ParseProviderCarrierId(carrierId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, parsed, asn)
		connect.AssertEqual(t, ProviderCarrierId(parsed), carrierId)
	}
	for _, carrierId := range []string{"", "as", "AS64496", "64496", "as0", "as064496", "as-1", "as+1", "as4294967296", " as64496", "as64496 ", "as64496x", "as6449 6"} {
		if _, err := ParseProviderCarrierId(carrierId); err == nil {
			t.Fatalf("carrier id %q was read", carrierId)
		}
	}
}

// A malformed carrier is refused before any read, with the "<status> message"
// error the router answers as a 400, in both modes.
func TestFindProviders2RefusesAMalformedCarrierAsABadRequest(t *testing.T) {
	for _, args := range []*FindProviders2Args{
		{Carrier: "AS64496"},
		{Carrier: "AS64496", Select: &FindProviders2Select{}},
	} {
		_, err := FindProviders2(args, &session.ClientSession{Ctx: context.Background()})
		if err == nil {
			t.Fatalf("a malformed carrier was accepted")
		}
		connect.AssertEqual(t, err.Error(), "400 carrier must be a carrier_id from /network/find-provider-carriers.")
		connect.AssertEqual(t, errors.Is(err, errMalformedCarrier), true)
	}
}

// The filter keeps the discovered candidates on the carrier and every named
// one; the rest leave every draw, read once. A filter whose carrier the
// listing lists for none of the request's targets matches no discovered
// candidate.
func TestFindProviders2CarrierFilterDropsWhatIsNotOnTheCarrier(t *testing.T) {
	onCarrier, offCarrier, named, namedOffCarrier := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	namedClientIds := map[server.Id]bool{named: true, namedOffCarrier: true}

	var none *findProviders2CarrierFilter
	kept := none.drop([]server.Id{onCarrier, offCarrier}, map[server.Id]bool{}, nil)
	connect.AssertEqual(t, kept, []server.Id{onCarrier, offCarrier})

	filter := &findProviders2CarrierFilter{
		carrierClientIds: map[server.Id]bool{onCarrier: true, named: true},
		namedClientIds:   namedClientIds,
	}
	refused, read := map[server.Id]bool{}, map[server.Id]bool{}
	kept = filter.drop([]server.Id{onCarrier, offCarrier, named, namedOffCarrier}, refused, read)
	connect.AssertEqual(t, kept, []server.Id{onCarrier, named, namedOffCarrier})
	connect.AssertEqual(t, refused, map[server.Id]bool{offCarrier: true})
	connect.AssertEqual(t, read, map[server.Id]bool{offCarrier: true})

	unlisted := &findProviders2CarrierFilter{
		carrierClientIds: map[server.Id]bool{},
		namedClientIds:   namedClientIds,
	}
	refused = map[server.Id]bool{}
	kept = unlisted.drop([]server.Id{onCarrier, offCarrier, named}, refused, nil)
	connect.AssertEqual(t, kept, []server.Id{named})
	connect.AssertEqual(t, refused, map[server.Id]bool{onCarrier: true, offCarrier: true})
}

// Synthetic locations: a city in a region in a country, a second city of the
// same region, and a group with the country as a member.
type testCarrierPlaces struct {
	city      server.Id
	otherCity server.Id
	region    server.Id
	country   server.Id
	group     server.Id
}

func newTestCarrierPlaces() *testCarrierPlaces {
	return &testCarrierPlaces{
		city:      server.NewId(),
		otherCity: server.NewId(),
		region:    server.NewId(),
		country:   server.NewId(),
		group:     server.NewId(),
	}
}

// n modern providers of the carrier in the city, and so in the region and the
// country above it.
func (self *testCarrierPlaces) rows(asn uint32, org string, city server.Id, n int) []*providerCarrierRow {
	rows := []*providerCarrierRow{}
	for range n {
		rows = append(rows, &providerCarrierRow{
			ClientId:    server.NewId(),
			Asn:         asn,
			AsnOrg:      org,
			LocationIds: []server.Id{city, self.region, self.country},
			Modern:      true,
		})
	}
	return rows
}

// n providers of the carrier in the city, none of them modern.
func (self *testCarrierPlaces) classicalRows(asn uint32, org string, city server.Id, n int) []*providerCarrierRow {
	rows := self.rows(asn, org, city, n)
	for _, row := range rows {
		row.Modern = false
	}
	return rows
}

func (self *testCarrierPlaces) locationGroupIds() map[server.Id][]server.Id {
	return map[server.Id][]server.Id{self.country: {self.group}}
}

// Stores a provider in the city as the listing's read finds one
// (readProviderCarrierRowsFromDb): its egress row with the carrier facts, nil
// for none, observed age before now; its reliability rollup, connected or
// not; and one provide key of provideMode. Returns its client id.
func (self *testCarrierPlaces) insertProvider(
	ctx context.Context,
	now time.Time,
	address string,
	carrier *ProviderEgressCarrier,
	age time.Duration,
	connected bool,
	provideMode ProvideMode,
) server.Id {
	clientId := server.NewId()
	SetProviderEgressLocation(ctx, &ProviderEgressLocation{
		ClientId:    clientId,
		LocationId:  self.city,
		CountryCode: "us",
		ObservedAt:  now,
	})
	SetProviderEgressKeyClassAndCarrier(ctx, clientId, netip.MustParseAddr(address), ProviderEgressClassResidential, 1_764_000_000, carrier, now.Add(-age))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client_location_reliability (
					client_id,
					update_block_number,
					city_location_id,
					region_location_id,
					country_location_id,
					client_address_hash_count,
					location_count,
					connected
				)
				VALUES ($1, 1, $2, $3, $4, 1, 1, $5)
			`,
			clientId,
			self.city,
			self.region,
			self.country,
			connected,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO provide_key (client_id, provide_mode, secret_key) VALUES ($1, $2, $3)`,
			clientId,
			provideMode,
			make([]byte, 32),
		))
	})
	return clientId
}

// A carrier is listed for a location, and each place above it, only with at
// least the floor of providers there; each provider counts once per place,
// and a group counts its members' providers. The name is the organization
// most of the carrier's providers carry.
func TestProviderCarrierListingListsOnlyAtTheFloor(t *testing.T) {
	places := newTestCarrierPlaces()
	rows := places.rows(64496, "Synthetic Mobile", places.city, 4)
	rows = append(rows, places.rows(64496, "Synthetic Mobile Old Name", places.city, 1)...)
	rows = append(rows, places.rows(64497, "Synthetic Cellular", places.city, 4)...)
	rows = append(rows, places.rows(64497, "Synthetic Cellular", places.otherCity, 2)...)
	listing := buildProviderCarrierListing(rows, places.locationGroupIds(), DefaultProviderCarrierSettings())

	connect.AssertEqual(t, listing.listed(places.city, 64496), true)
	// 4 in the city: under the floor of 5
	connect.AssertEqual(t, listing.listed(places.city, 64497), false)
	connect.AssertEqual(t, listing.listed(places.otherCity, 64497), false)
	// 6 in the region, the country and the group
	for _, target := range []server.Id{places.region, places.country, places.group} {
		connect.AssertEqual(t, listing.listed(target, 64496), true)
		connect.AssertEqual(t, listing.listed(target, 64497), true)
	}
	connect.AssertEqual(t, listing.listed(server.NewId(), 64496), false)

	connect.AssertEqual(t, listing.carriers(places.city), []*ProviderCarrier{
		{CarrierId: "as64496", Name: "Synthetic Mobile", ProviderCount: 5},
	})
	connect.AssertEqual(t, listing.carriers(places.country), []*ProviderCarrier{
		{CarrierId: "as64497", Name: "Synthetic Cellular", ProviderCount: 6},
		{CarrierId: "as64496", Name: "Synthetic Mobile", ProviderCount: 5},
	})
	connect.AssertEqual(t, listing.carriers(places.otherCity), []*ProviderCarrier{})
	connect.AssertEqual(t, len(listing.asnClientIds[64496]), 5)
	connect.AssertEqual(t, len(listing.asnClientIds[64497]), 6)

	// a provider's repeated row counts once
	repeated := append(slices.Clone(rows), rows[0])
	connect.AssertEqual(t, buildProviderCarrierListing(repeated, places.locationGroupIds(), DefaultProviderCarrierSettings()).carriers(places.city), []*ProviderCarrier{
		{CarrierId: "as64496", Name: "Synthetic Mobile", ProviderCount: 5},
	})
}

// Every lookup answers only modern providers, so the listing counts, lists,
// names and filters by modern providers alone (FP2-MODERN.md): a carrier
// whose providers are all classical is listed nowhere, one with the floor of
// modern providers is listed with their count and the name most of them
// carry, whatever its classical providers carry, and one that reaches the
// floor only with its classical providers is not listed.
func TestProviderCarrierListingCountsOnlyModernProviders(t *testing.T) {
	places := newTestCarrierPlaces()
	rows := places.classicalRows(64496, "Synthetic Cellular", places.city, 6)
	rows = append(rows, places.rows(64497, "Synthetic Mobile", places.city, 5)...)
	rows = append(rows, places.classicalRows(64497, "Synthetic Mobile Old Name", places.city, 6)...)
	rows = append(rows, places.rows(64498, "Synthetic Wireless", places.city, 4)...)
	rows = append(rows, places.classicalRows(64498, "Synthetic Wireless", places.city, 3)...)
	listing := buildProviderCarrierListing(rows, places.locationGroupIds(), DefaultProviderCarrierSettings())

	for _, target := range []server.Id{places.city, places.region, places.country, places.group} {
		connect.AssertEqual(t, listing.listed(target, 64496), false)
		connect.AssertEqual(t, listing.listed(target, 64497), true)
		connect.AssertEqual(t, listing.listed(target, 64498), false)
		connect.AssertEqual(t, listing.carriers(target), []*ProviderCarrier{
			{CarrierId: "as64497", Name: "Synthetic Mobile", ProviderCount: 5},
		})
	}
	// the filter keeps the modern providers alone
	connect.AssertEqual(t, len(listing.asnClientIds[64496]), 0)
	connect.AssertEqual(t, len(listing.asnClientIds[64497]), 5)
	connect.AssertEqual(t, len(listing.asnClientIds[64498]), 4)
}

// The process reads the listing once per ttl, however many requests ask at
// once; a failed read holds back the next for the backoff, answering the
// listing it had, or the failure without one.
func TestProviderCarrierListingCacheReadsOncePerTtl(t *testing.T) {
	places := newTestCarrierPlaces()
	settings := DefaultProviderCarrierSettings()
	settings.ListingTtl = time.Minute
	settings.ListingFailureBackoff = 10 * time.Second
	defer Testing_SetProviderCarrierSettings(settings)()

	var stateLock sync.Mutex
	reads := 0
	fail := false
	release := make(chan struct{})
	defer Testing_SetProviderCarrierRowsRead(func(ctx context.Context, now time.Time) ([]*providerCarrierRow, map[server.Id][]server.Id, error) {
		<-release
		stateLock.Lock()
		defer stateLock.Unlock()
		reads += 1
		if fail {
			return nil, nil, errors.New("read failed")
		}
		return places.rows(64496, "Synthetic Mobile", places.city, 5), places.locationGroupIds(), nil
	})()

	t0 := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	cache := &providerCarrierListingCache{}
	// concurrent gets of a missing listing wait for one read
	type got struct {
		listing *providerCarrierListing
		err     error
	}
	results := make(chan got, 8)
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			listing, err := cache.get(context.Background(), t0)
			results <- got{listing: listing, err: err}
		}()
	}
	close(release)
	wait.Wait()
	close(results)
	for result := range results {
		connect.AssertEqual(t, result.err, nil)
		connect.AssertEqual(t, result.listing.listed(places.city, 64496), true)
	}
	connect.AssertEqual(t, reads, 1)

	// within the ttl: no read
	_, err := cache.get(context.Background(), t0.Add(59*time.Second))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, reads, 1)

	// past it: a read, which fails and answers the listing it had
	fail = true
	listing, err := cache.get(context.Background(), t0.Add(time.Minute))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, listing.listed(places.city, 64496), true)
	connect.AssertEqual(t, reads, 2)
	// within the backoff: no read
	_, err = cache.get(context.Background(), t0.Add(time.Minute+9*time.Second))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, reads, 2)
	// past it: a read, which succeeds
	fail = false
	_, err = cache.get(context.Background(), t0.Add(time.Minute+10*time.Second))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, reads, 3)

	// a process that never read a listing answers the failure
	fail = true
	empty := &providerCarrierListingCache{}
	_, err = empty.get(context.Background(), t0)
	connect.AssertEqual(t, err != nil, true)
	_, err = empty.get(context.Background(), t0.Add(time.Second))
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, reads, 4)
}

// A request's filter is listed when the listing lists its carrier for any of
// its targets, locations or groups, and only then: by its modern providers,
// so a carrier with the floor of providers there, none of them modern,
// matches none.
func TestFindProviders2CarrierFilterIsListedForItsTargets(t *testing.T) {
	places := newTestCarrierPlaces()
	defer Testing_SetProviderCarrierRowsRead(func(ctx context.Context, now time.Time) ([]*providerCarrierRow, map[server.Id][]server.Id, error) {
		rows := places.rows(64496, "Synthetic Mobile", places.city, 5)
		rows = append(rows, places.rows(64497, "Synthetic Cellular", places.otherCity, 3)...)
		rows = append(rows, places.classicalRows(64499, "Synthetic Classical", places.city, 5)...)
		return rows, places.locationGroupIds(), nil
	})()
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	ctx := context.Background()

	filter, err := newFindProviders2CarrierFilter(ctx, 0, map[server.Id]bool{places.city: true}, nil, nil, now)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, filter == nil, true)

	for _, c := range []struct {
		asn         uint32
		locationIds map[server.Id]bool
		groupIds    map[server.Id]bool
		// the providers the filter keeps
		listed int
	}{
		{asn: 64496, locationIds: map[server.Id]bool{places.city: true}, listed: 5},
		{asn: 64496, locationIds: map[server.Id]bool{places.otherCity: true}, listed: 0},
		{asn: 64496, locationIds: map[server.Id]bool{places.otherCity: true, places.country: true}, listed: 5},
		{asn: 64496, groupIds: map[server.Id]bool{places.group: true}, listed: 5},
		{asn: 64497, locationIds: map[server.Id]bool{places.otherCity: true, places.region: true}, listed: 0},
		{asn: 64498, locationIds: map[server.Id]bool{places.country: true}, listed: 0},
		{asn: 64499, locationIds: map[server.Id]bool{places.city: true}, listed: 0},
		{asn: 64499, groupIds: map[server.Id]bool{places.group: true}, listed: 0},
	} {
		filter, err := newFindProviders2CarrierFilter(ctx, c.asn, c.locationIds, c.groupIds, nil, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(filter.carrierClientIds), c.listed)
	}

	// a listing that cannot be read fails the request
	defer Testing_SetProviderCarrierRowsRead(func(ctx context.Context, now time.Time) ([]*providerCarrierRow, map[server.Id][]server.Id, error) {
		return nil, nil, errors.New("read failed")
	})()
	_, err = newFindProviders2CarrierFilter(ctx, 64496, map[server.Id]bool{places.city: true}, nil, nil, now)
	connect.AssertEqual(t, err != nil, true)
}

// The listing route lists one target: a location, a group, never both.
func TestFindProviderCarriersRefusesTwoTargets(t *testing.T) {
	locationId, locationGroupId := server.NewId(), server.NewId()
	_, err := FindProviderCarriers(&FindProviderCarriersArgs{LocationId: &locationId, LocationGroupId: &locationGroupId}, &session.ClientSession{Ctx: context.Background()})
	if err == nil {
		t.Fatal("a listing of two targets was answered")
	}
	connect.AssertEqual(t, err.Error(), "400 Give location_id or location_group_id, not both.")
}

// The carrier facts are written in the statement that writes the key and the
// class, so they describe the key beside them: a newer key without facts
// clears them, and an older probe changes nothing. The organization is
// bounded to its column.
func TestSetProviderEgressKeyClassAndCarrierStoresTheCarrierBesideTheClass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := server.NewId()
		now := server.NowUtc()
		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:    clientId,
			LocationId:  server.NewId(),
			CountryCode: "us",
			ObservedAt:  now,
		})
		read := func() (asn int64, org string, mobile bool, egressClass string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT egress_asn, egress_asn_org, egress_mobile, egress_class FROM provider_egress_location WHERE client_id = $1`,
					clientId,
				).Scan(&asn, &org, &mobile, &egressClass))
			})
			return
		}

		longOrg := ""
		for range 300 {
			longOrg += "é"
		}
		ip := netip.MustParseAddr("198.51.100.40")
		SetProviderEgressKeyClassAndCarrier(ctx, clientId, ip, ProviderEgressClassResidential, 1_764_000_000, &ProviderEgressCarrier{Asn: 64496, AsnOrg: longOrg, Mobile: true}, now.Add(-time.Minute))
		asn, org, mobile, egressClass := read()
		connect.AssertEqual(t, asn, int64(64496))
		connect.AssertEqual(t, len([]rune(org)), providerEgressAsnOrgMaxLength)
		connect.AssertEqual(t, mobile, true)
		connect.AssertEqual(t, egressClass, ProviderEgressClassResidential)

		// an older probe changes nothing
		SetProviderEgressKeyClassAndCarrier(ctx, clientId, ip, ProviderEgressClassUnknown, 1_764_000_000, &ProviderEgressCarrier{Asn: 64497, AsnOrg: "Older", Mobile: false}, now.Add(-2*time.Minute))
		asn, _, mobile, egressClass = read()
		connect.AssertEqual(t, asn, int64(64496))
		connect.AssertEqual(t, mobile, true)
		connect.AssertEqual(t, egressClass, ProviderEgressClassResidential)

		// a newer key stored without carrier facts clears them
		SetProviderEgressKeyAndClass(ctx, clientId, ip, ProviderEgressClassUnknown, 1_764_000_000, now)
		asn, org, mobile, egressClass = read()
		connect.AssertEqual(t, asn, int64(0))
		connect.AssertEqual(t, org, "")
		connect.AssertEqual(t, mobile, false)
		connect.AssertEqual(t, egressClass, ProviderEgressClassUnknown)
	})
}

// The listing reads the connected providers that provide publicly, whose
// fresh carrier facts are a mobile network's, each with its rollup's city,
// region and country and whether it is modern, and the groups of each
// location.
func TestProviderCarrierRowsReadConnectedPublicMobileProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultProviderCarrierSettings()
		settings.MaxAge = time.Hour
		defer Testing_SetProviderCarrierSettings(settings)()
		now := server.NowUtc()
		places := newTestCarrierPlaces()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO location_group_member (location_group_id, location_id) VALUES ($1, $2)`,
				places.group,
				places.country,
			))
		})
		provider := func(address string, carrier *ProviderEgressCarrier, age time.Duration, connected bool, provideMode ProvideMode) server.Id {
			return places.insertProvider(ctx, now, address, carrier, age, connected, provideMode)
		}
		mobile := &ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}
		listed := []server.Id{
			provider("198.51.100.60", mobile, time.Minute, true, ProvideModePublic),
			provider("198.51.100.61", &ProviderEgressCarrier{Asn: 64497, AsnOrg: "Synthetic Cellular", Mobile: true}, time.Minute, true, ProvideModePublic),
		}
		// disconnected, network-only, stale, not mobile, without facts
		provider("198.51.100.62", mobile, time.Minute, false, ProvideModePublic)
		provider("198.51.100.63", mobile, time.Minute, true, ProvideModeNetwork)
		provider("198.51.100.64", mobile, 2*time.Hour, true, ProvideModePublic)
		provider("198.51.100.65", &ProviderEgressCarrier{Asn: 64497, AsnOrg: "Synthetic Fixed", Mobile: false}, time.Minute, true, ProvideModePublic)
		provider("198.51.100.66", nil, time.Minute, true, ProvideModePublic)
		// the first measured modern, the second classical, both with
		// resizable windows (no post-quantum marker: the evidence decides)
		for i, clientId := range listed {
			keyExchange := "X25519"
			if i == 0 {
				keyExchange = "X25519MLKEM768"
			}
			server.Raise(RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{
				E2eNegotiated:             true,
				KeyExchange:               keyExchange,
				PostQuantum:               i == 0,
				WindowAdvertised:          true,
				MaxReceiveWindowByteCount: 4 * 1024 * 1024,
				ObservedAt:                now.Add(-time.Minute),
			}))
		}

		rows, locationGroupIds, err := readProviderCarrierRowsFromDb(ctx, now)
		connect.AssertEqual(t, err, nil)
		slices.SortFunc(rows, func(a, b *providerCarrierRow) int {
			return int(a.Asn) - int(b.Asn)
		})
		locationIds := []server.Id{places.city, places.region, places.country}
		connect.AssertEqual(t, rows, []*providerCarrierRow{
			{ClientId: listed[0], Asn: 64496, AsnOrg: "Synthetic Mobile", LocationIds: locationIds, Modern: true},
			{ClientId: listed[1], Asn: 64497, AsnOrg: "Synthetic Cellular", LocationIds: locationIds, Modern: false},
		})
		connect.AssertEqual(t, locationGroupIds[places.country], []server.Id{places.group})
	})
}

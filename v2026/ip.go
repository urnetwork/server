package server

import (
	// "bytes"
	// "encoding/hex"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	// "sync"
	"math"

	// "database/sql/driver"

	// "github.com/jackc/pgx/v5/pgtype"
	// "github.com/oklog/ulid/v2"

	"github.com/urnetwork/glog/v2026"

	mmdb "github.com/oschwald/maxminddb-golang/v2"
	"github.com/oschwald/maxminddb-golang/v2/mmdbdata"
	"github.com/prometheus/client_golang/prometheus"
)

func init() {
	prometheus.MustRegister(arinDatabaseBuildEpochGauge, arinOldDatabaseBuildEpochGauge, arinDatabaseInfoCollector{}, arinLookups, arinLookupErrors)
	for _, slot := range []string{"latest", "old"} {
		arinLookups.WithLabelValues(slot)
		arinLookupErrors.WithLabelValues(slot)
	}

	OnWarmup(WarmupTargetIPDatabase, func() {
		db, _ := ipDb()
		// GeoLite2 must be kept current (connect/GEOMAP.md §3.1), so the
		// build date of the deployed file is logged with its type
		glog.Infof(
			"[ip]ip info database type: %s (build %s)\n",
			db.Metadata.DatabaseType,
			db.Metadata.BuildTime().UTC().Format(time.DateOnly),
		)

		// an unopenable or mistyped latest fails warmup; the old slot never does
		pair, err := arinDbPair()
		if err != nil {
			panic(err)
		}
		glog.Infof(
			"[ip]ARIN latest build %d, old slot %s build %d\n",
			pair.latestIdentity.BuildEpoch,
			pair.oldIdentity.State,
			pair.oldIdentity.loadedBuildEpoch(),
		)
	})
}

var clientIpHashPepper = sync.OnceValue(func() []byte {
	// a scoped file: only the services that hash addresses hold it
	clientKeys := ScopedVault.RequireSimpleResource("client.yml")
	pepper := clientKeys.RequireString("client_ip_hash_pepper")
	return []byte(pepper)
})

func ClientIpHash(clientIp string) ([32]byte, error) {
	addr, err := netip.ParseAddr(clientIp)
	if err != nil {
		return [32]byte{}, err
	}
	return ClientIpHashForAddr(addr), nil
}

func ClientIpHashForAddr(addr netip.Addr) [32]byte {
	if addr.Is4() {
		// for ipv4, use the /29 network
		addr = netip.PrefixFrom(addr, 29).Masked().Addr()
	} else if addr.Is6() {
		// for ipv6, use the /56 network
		addr = netip.PrefixFrom(addr, 56).Masked().Addr()
	}
	h := sha256.New()
	h.Write(addr.AsSlice())
	h.Write(clientIpHashPepper())
	clientIpHash := h.Sum(nil)
	return [32]byte(clientIpHash)
}

// ClientIpHashForAddrPrefix is ClientIpHashForAddr with caller-chosen network
// prefixes instead of the fixed /29-v4 & /56-v6 bucketing. The `/verify` head
// routable-IP score (sn/VALIDATOR.md §8.1, D27) uses this because its "distinct
// IP" granularity is a subnet-configurable parameter (default /29 v4, /48 v6).
// Same keyed (peppered) hash, so raw egress ips are never stored.
func ClientIpHashForAddrPrefix(addr netip.Addr, v4Prefix int, v6Prefix int) [32]byte {
	addr = addr.Unmap()
	if addr.Is4() {
		addr = netip.PrefixFrom(addr, v4Prefix).Masked().Addr()
	} else if addr.Is6() {
		addr = netip.PrefixFrom(addr, v6Prefix).Masked().Addr()
	}
	h := sha256.New()
	h.Write(addr.AsSlice())
	h.Write(clientIpHashPepper())
	return [32]byte(h.Sum(nil))
}

// IpVersionForAddr is 4 or 6 for an address after unmapping the v4-mapped
// v6 form, and 0 for an invalid address. This is the "observed family" of a
// connection (connect/IPV6.md A3): what the packets actually arrived on.
func IpVersionForAddr(addr netip.Addr) int {
	addr = addr.Unmap()
	switch {
	case addr.Is4():
		return 4
	case addr.Is6():
		return 6
	default:
		return 0
	}
}

// ClientAddressIpVersion is IpVersionForAddr over a resolved client address
// ("ip:port", bracketed v6, or the malformed unbracketed v6 form). 0 when
// the address does not parse.
func ClientAddressIpVersion(clientAddress string) int {
	addrPort, err := ParseClientAddress(clientAddress)
	if err != nil {
		return 0
	}
	return IpVersionForAddr(addrPort.Addr())
}

func SplitClientAddress(clientAddress string) (host string, port int, err error) {
	columnCount := strings.Count(clientAddress, ":")
	bracketCount := strings.Count(clientAddress, "[")

	var portStr string
	if 1 < columnCount && bracketCount == 0 {
		// malformed ipv6. extract the address from the address:port string
		groups := malformedIPV6WithPort.FindStringSubmatch(clientAddress)
		if len(groups) != 3 {
			err = fmt.Errorf("Could not split malformed ipv6 client address.")
		} else {
			host = groups[1]
			portStr = groups[2]
		}
	} else {
		host, portStr, err = net.SplitHostPort(clientAddress)
	}
	if err != nil {
		// the client address might be just an ip
		_, parsedErr := netip.ParseAddr(clientAddress)
		if parsedErr == nil {
			host = clientAddress
			port = 0
			err = nil
		}
		return
	}
	port, err = strconv.Atoi(portStr)
	return
}

func ParseClientAddress(clientAddress string) (addrPort netip.AddrPort, err error) {
	var host string
	var port int
	host, port, err = SplitClientAddress(clientAddress)
	if err != nil {
		return
	}
	var addr netip.Addr
	addr, err = netip.ParseAddr(host)
	if err != nil {
		return
	}
	addrPort = netip.AddrPortFrom(addr, uint16(port))
	return
}

/*
func ParseClientAddress(clientAddress string) (ip string, port int, err error) {
	// ipv4:port
	// [ipv6]:port
	// ipv6:port

	ipv4 := regexp.MustCompile("^([0-9\\.]+):(\\d+)$")
	ipv6 := regexp.MustCompile("^\\[([0-9a-f:]+)\\]:(\\d+)$")
	// ip not properly escaped with [...]
	badIpv6 := regexp.MustCompile("^([0-9a-f:]+):(\\d+)$")

	groups := ipv4.FindStringSubmatch(clientAddress)
	if groups != nil {
		ip = groups[1]
		port, _ = strconv.Atoi(groups[2])
		return
	}

	groups = ipv6.FindStringSubmatch(clientAddress)
	if groups != nil {
		ip = groups[1]
		port, _ = strconv.Atoi(groups[2])
		return
	}

	groups = badIpv6.FindStringSubmatch(clientAddress)
	if groups != nil {
		ip = groups[1]
		port, _ = strconv.Atoi(groups[2])
		return
	}

	err = fmt.Errorf("Client address does not match ipv4 or ipv6 spec: %s", clientAddress)
	return
}
*/

// matches the first group to the IPV6 address when the input is <ipv6>:<port>
// example: 2001:5a8:4683:4e00:3a76:dcec:7cb:f180:40894
var malformedIPV6WithPort = regexp.MustCompile(`^(.+):(\d+)$`)

// Scrubbing

var errorIpv4 = regexp.MustCompile(`[0-9]+(?:\.[0-9]+){3,3}`)
var errorIpv4Port = regexp.MustCompile(`[0-9]+(?:\.[0-9]+){3,3}:[0-9]+`)
var errorIpv6 = regexp.MustCompile(`[0-9]+(?::[0-9]+){,15}(?:::[0-9]+)?`)
var errorIpv6Port = regexp.MustCompile(`[0-9]+(?::[0-9]+){,15}(?:::[0-9]+)?:[0-9]+`)

func ScrubIpPort(s string) string {
	s = errorIpv4Port.ReplaceAllString(s, `ipv4:port`)
	s = errorIpv4.ReplaceAllString(s, `ipv4`)
	s = errorIpv6Port.ReplaceAllString(s, `ipv6:port`)
	s = errorIpv6.ReplaceAllString(s, `ipv6`)
	return s
}

// Packaged ip metadata

type schemaType string

const (
	schemaTypeGeoLite2City schemaType = "GeoLite2-City"
	schemaTypeArinDb       schemaType = "urnetwork arindb"
)

// The resource the GeoLite2 City database is deployed as.
const GeoLite2CityResourcePath = "mmdb/geolite2.mmdb"

// MaxMind GeoLite2 City (connect/GEOMAP.md §3), the one packaged source of
// location. It carries no ip-quality verdicts: hosting and proxy come only
// from the egress prober, and the foreign check from our own ARIN build
// (`arinDbPair`).
var ipDb = sync.OnceValues(loadIpDb)

// Opens the deployed GeoLite2 City file of the config resources.
func loadIpDb() (*mmdb.Reader, schemaType) {
	path, err := Config.ResourcePath(GeoLite2CityResourcePath)
	if err != nil {
		panic(err)
	}
	return openIpDb(path)
}

// Whether this process reads GeoLite2 City, decided once per process
// (ipDbOpens).
var ipDbDeployed = sync.OnceValue(ipDbOpens)

// Whether ipDb opens: the deployed file is there and is GeoLite2 City. When
// it is not, ipDb panics, and panics again at every lookup, since a
// sync.OnceValues replays its panic. The failure is logged here, with its
// cause.
func ipDbOpens() bool {
	return HandleError(func() {
		ipDb()
	}) == nil
}

// Whether this process has a GeoLite2 City database to answer from. A caller
// that can do without a location, such as the lag.dev extender places, asks
// this first rather than recover from a panic at every lookup. The api fails
// its warmup without the database (WarmupTargetIPDatabase), so this answers
// false only in a process that does not warm it up, such as the taskworker.
func IpInfoDatabaseDeployed() bool {
	return ipDbDeployed()
}

// Opens the database at path and refuses any type but GeoLite2 City.
// geoLite2CityRecord describes that one record shape, and the struct decoder
// skips keys it does not know, so another type would not fail a lookup: it
// would answer every address empty, or with different data if it shares the
// GeoIP2 layout. Refusing it here fails the deploy at warmup instead.
func openIpDb(path string) (*mmdb.Reader, schemaType) {
	db, err := mmdb.Open(path)
	if err != nil {
		panic(err)
	}
	if databaseType := db.Metadata.DatabaseType; schemaType(databaseType) != schemaTypeGeoLite2City {
		db.Close()
		panic(fmt.Errorf("ip database %s has type \"%s\"; only \"%s\" is supported", path, databaseType, schemaTypeGeoLite2City))
	}
	return db, schemaTypeGeoLite2City
}

// An explicitly selected GeoLite2 file. Build tools use this reader so their
// country correlation shares the runtime decoder without changing global config.
// Concurrent lookups are safe; Close requires all readers to have stopped.
type IpInfoDatabase struct {
	db *mmdb.Reader
}

// Opens a GeoLite2-City file and validates its complete search tree/data section.
func OpenIpInfoDatabase(path string) (*IpInfoDatabase, error) {
	db, err := mmdb.Open(path)
	if err != nil {
		return nil, err
	}
	if schemaType(db.Metadata.DatabaseType) != schemaTypeGeoLite2City {
		db.Close()
		return nil, fmt.Errorf("expected GeoLite2-City database, got %q", db.Metadata.DatabaseType)
	}
	if err := db.Verify(); err != nil {
		db.Close()
		return nil, fmt.Errorf("invalid GeoLite2 database: %w", err)
	}
	return &IpInfoDatabase{db: db}, nil
}

// Returns the provider's build time, independent of when the file was downloaded.
func (self *IpInfoDatabase) BuildTime() time.Time { return self.db.Metadata.BuildTime() }

// Closes the explicitly owned file; it never closes the process-wide runtime DB.
func (self *IpInfoDatabase) Close() error { return self.db.Close() }

// Reads the selected source without deployment-specific IP overrides.
func (self *IpInfoDatabase) GetIpInfo(addr netip.Addr) (*IpInfo, error) {
	return lookupIpInfo(self.db, schemaTypeGeoLite2City, addr.Unmap())
}

// Partitions a source prefix at GeoLite2 boundaries, including unknown regions.
// A containing GeoLite2 range is clipped to the requested prefix. This prevents
// assigning an entire ARIN allocation the country of its first address.
func (self *IpInfoDatabase) NetworksWithin(prefix netip.Prefix) iter.Seq2[netip.Prefix, error] {
	return func(yield func(netip.Prefix, error) bool) {
		for result := range self.db.NetworksWithin(prefix, mmdb.IncludeNetworksWithoutData()) {
			if err := result.Err(); err != nil {
				yield(netip.Prefix{}, err)
				return
			}
			network := result.Prefix()
			if network.Bits() < prefix.Bits() {
				network = prefix.Masked()
			}
			if !yield(network, nil) {
				return
			}
		}
	}
}

type IpInfo struct {
	// continent code is lowercase
	ContinentCode string
	Continent     string
	// country code is lowercase
	CountryCode string
	Country     string
	// the first subdivision. GeoLite2 lists subdivisions largest first
	// (England, then Barnet), so this is the one a location is filed under
	Region string
	// every subdivision, largest first. Regions[i] names subdivision i and is
	// empty when that subdivision has no English name
	Regions   []string
	City      string
	Longitude float64
	Latitude  float64
	// the radius around the coordinates within which MaxMind places the
	// address with 67% confidence, from a few km to 1000 for an address
	// located only to its country. It is the genesis confidence of
	// connect/GEOMAP.md §5. 0 when unknown
	AccuracyRadiusKm int
	Timezone         string
	// GeoNames ids of the city, the first subdivision (`Region`) and the
	// country; 0 when the record has no such place
	CityGeonameId    uint32
	RegionGeonameId  uint32
	CountryGeonameId uint32
}

// The part of a GeoLite2 City record that IpInfo keeps, for the library's
// struct decoder (https://dev.maxmind.com/geoip/docs/databases/city-and-country/).
// The decoder skips every key without a field here -- postal, registered and
// represented country, and every language but `en` of each `names` map --
// without decoding it. An integer stored at another unsigned width than the
// field's still decodes, and one too large for its field is an error. So is
// every other wrong type, a place (or `names`) that is not a map included:
// maxminddb-golang v2.5.0 and later reject it, where v2.4.1 did not reliably.
// Only a corrupt file has one; every record of the 2026-11-22 GeoLite2 City
// file decodes (see TestIpInfoDecodeGeoLite2CityRejectsMalformedRecords).
type geoLite2CityRecord struct {
	City struct {
		GeonameId uint32        `maxminddb:"geoname_id"`
		Names     geoLite2Names `maxminddb:"names"`
	} `maxminddb:"city"`
	Continent struct {
		Code  string        `maxminddb:"code"`
		Names geoLite2Names `maxminddb:"names"`
	} `maxminddb:"continent"`
	Country struct {
		GeonameId uint32        `maxminddb:"geoname_id"`
		IsoCode   string        `maxminddb:"iso_code"`
		Names     geoLite2Names `maxminddb:"names"`
	} `maxminddb:"country"`
	Location struct {
		AccuracyRadius uint16  `maxminddb:"accuracy_radius"`
		Latitude       float64 `maxminddb:"latitude"`
		Longitude      float64 `maxminddb:"longitude"`
		TimeZone       string  `maxminddb:"time_zone"`
	} `maxminddb:"location"`
	// largest first
	Subdivisions []struct {
		GeonameId uint32        `maxminddb:"geoname_id"`
		Names     geoLite2Names `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
}

// A `names` map with only the English name decoded.
type geoLite2Names struct {
	En string `maxminddb:"en"`
}

// test/simulation ip overrides
//
// `ip_overrides` in settings (config or site settings.yml) defines subnets
// whose ip info is served from configuration instead of the packaged mmdb
// databases. Local simulation environments (e.g. sim-latency) use this to
// give fake testing subnets a location; production settings do not define
// the key, so the packaged databases serve every lookup.
//
//	ip_overrides:
//	  - subnet: "198.18.0.0/16"
//	    country_code: "zz"
//	    country: "Sim"
//	    region: "Sim"
//	    city: "Sim"
//
// optional fields: continent, continent_code, latitude, longitude, timezone,
// accuracy_radius_km, city_geoname_id, region_geoname_id, country_geoname_id.
// `hosting`, `privacy` and `virtual` are still accepted so that existing
// settings keep loading, but they are ignored: no ip lookup yields those
// verdicts any more (the egress prober is their only source). An overridden
// subnet also short-circuits `GetArinInfo` with a non-foreign org, so an
// overridden address never scores as foreign either. Malformed entries panic
// at first lookup: an override is only ever present deliberately, and a
// silently skipped entry would make a simulation quietly wrong.
type ipOverride struct {
	prefix netip.Prefix
	ipInfo IpInfo
}

var ipOverrides = sync.OnceValue(func() []*ipOverride {
	settingsObj, ok := GetSettings()["ip_overrides"]
	if !ok {
		return []*ipOverride{}
	}
	overrides := parseIpOverrides(settingsObj)
	if 0 < len(overrides) {
		glog.Infof("[ip]%d ip override subnets active\n", len(overrides))
	}
	return overrides
})

func parseIpOverrides(settingsObj any) []*ipOverride {
	entries, ok := settingsObj.([]any)
	if !ok {
		panic(fmt.Errorf("ip_overrides must be a list"))
	}
	overrides := []*ipOverride{}
	for _, entryObj := range entries {
		entry, ok := entryObj.(map[string]any)
		if !ok {
			panic(fmt.Errorf("ip_overrides entry must be a map"))
		}
		stringValue := func(key string) string {
			if v, ok := entry[key]; ok {
				if s, ok := v.(string); ok {
					return s
				}
				panic(fmt.Errorf("ip_overrides %s must be a string", key))
			}
			return ""
		}
		floatValue := func(key string) float64 {
			if v, ok := entry[key]; ok {
				switch f := v.(type) {
				case float64:
					return f
				case int:
					return float64(f)
				}
				panic(fmt.Errorf("ip_overrides %s must be a number", key))
			}
			return 0
		}
		intValue := func(key string) int {
			if v, ok := entry[key]; ok {
				if i, ok := v.(int); ok && 0 <= i {
					return i
				}
				panic(fmt.Errorf("ip_overrides %s must be a non-negative integer", key))
			}
			return 0
		}
		uint32Value := func(key string) uint32 {
			if v, ok := entry[key]; ok {
				if i, ok := v.(int); ok && 0 <= i && uint64(i) <= math.MaxUint32 {
					return uint32(i)
				}
				panic(fmt.Errorf("ip_overrides %s must be an integer from 0 to %d", key, uint64(math.MaxUint32)))
			}
			return 0
		}

		prefix, err := netip.ParsePrefix(stringValue("subnet"))
		if err != nil {
			panic(fmt.Errorf("ip_overrides subnet %q: %w", stringValue("subnet"), err))
		}

		region := stringValue("region")
		regions := []string{}
		if region != "" {
			regions = []string{region}
		}
		overrides = append(overrides, &ipOverride{
			prefix: prefix,
			ipInfo: IpInfo{
				ContinentCode:    strings.ToLower(stringValue("continent_code")),
				Continent:        stringValue("continent"),
				CountryCode:      strings.ToLower(stringValue("country_code")),
				Country:          stringValue("country"),
				Region:           region,
				Regions:          regions,
				City:             stringValue("city"),
				Longitude:        floatValue("longitude"),
				Latitude:         floatValue("latitude"),
				AccuracyRadiusKm: intValue("accuracy_radius_km"),
				Timezone:         stringValue("timezone"),
				CityGeonameId:    uint32Value("city_geoname_id"),
				RegionGeonameId:  uint32Value("region_geoname_id"),
				CountryGeonameId: uint32Value("country_geoname_id"),
			},
		})
	}
	return overrides
}

func ipOverrideFor(addr netip.Addr) *IpInfo {
	for _, override := range ipOverrides() {
		if override.prefix.Contains(addr) {
			// copy so callers cannot mutate the shared template
			ipInfo := override.ipInfo
			ipInfo.Regions = slices.Clone(ipInfo.Regions)
			return &ipInfo
		}
	}
	return nil
}

func GetIpInfoFromString(ip string) (*IpInfo, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil, err
	}
	return GetIpInfo(addr)
}

func GetIpInfoFromIp(ip net.IP) (*IpInfo, error) {
	if ipv4 := ip.To4(); ipv4 != nil {
		addr := netip.AddrFrom4([4]byte(ipv4))
		return GetIpInfo(addr)
	} else if ipv6 := ip.To16(); ipv6 != nil {
		addr := netip.AddrFrom16([16]byte(ipv6))
		return GetIpInfo(addr)
	} else {
		return nil, fmt.Errorf("Unknown ip size.")
	}
}

// Resolves addr from the `ip_overrides` settings when a subnet there covers
// it, and from GeoLite2 otherwise.
//
// An address GeoLite2 has no record for (reserved, private or unannounced
// space) is not an error. The result is an empty IpInfo, as it was with the
// databases before, and callers read its empty CountryCode as unknown;
// GetLocationForIp, which cannot classify an empty location, errors then.
func GetIpInfo(addr netip.Addr) (*IpInfo, error) {
	if ipInfo := ipOverrideFor(addr); ipInfo != nil {
		return ipInfo, nil
	}

	ipDb, schemaType := ipDb()
	return lookupIpInfo(ipDb, schemaType, addr)
}

// Reads addr from db, opened as schemaType by openIpDb.
func lookupIpInfo(db *mmdb.Reader, schemaType schemaType, addr netip.Addr) (*IpInfo, error) {
	switch schemaType {
	case schemaTypeGeoLite2City:
		// a record-less address leaves the record empty, and an empty
		// record is an empty IpInfo
		var record geoLite2CityRecord
		if err := db.Lookup(addr).Decode(&record); err != nil {
			return nil, err
		}
		ipInfo := &IpInfo{
			ContinentCode:    strings.ToLower(record.Continent.Code),
			Continent:        record.Continent.Names.En,
			CountryCode:      strings.ToLower(record.Country.IsoCode),
			Country:          record.Country.Names.En,
			City:             record.City.Names.En,
			Longitude:        record.Location.Longitude,
			Latitude:         record.Location.Latitude,
			AccuracyRadiusKm: int(record.Location.AccuracyRadius),
			Timezone:         record.Location.TimeZone,
			CityGeonameId:    record.City.GeonameId,
			CountryGeonameId: record.Country.GeonameId,
		}
		if 0 < len(record.Subdivisions) {
			regions := make([]string, len(record.Subdivisions))
			for i, subdivision := range record.Subdivisions {
				regions[i] = subdivision.Names.En
			}
			// the region and its id always describe the same subdivision,
			// even when that subdivision has no English name
			ipInfo.Region = regions[0]
			ipInfo.Regions = regions
			ipInfo.RegionGeonameId = record.Subdivisions[0].GeonameId
		}
		return ipInfo, nil
	default:
		return nil, fmt.Errorf("Unknown schema type: %s", schemaType)
	}
}

// GeoLite2 ASN (lag.dev/PLAN.md A3): the autonomous system an address is
// announced by, which lag.dev shows as the visitor's network and compares
// between an extender's two address families to place it (A4). It is a
// config mmdb deployed beside GeoLite2 City (`mmdb/geolite2.mmdb`), and
// optional: a deployment without it answers my-ip-info without `asn`.
//
// This product includes GeoLite2 data created by MaxMind, available from
// https://www.maxmind.com.

// The resource the database is deployed as, resolved like the City database.
const GeoLite2AsnResourcePath = "mmdb/geolite2-asn.mmdb"

// The one database type the reader decodes. The record shape below is this
// type's, and the struct decoder would read another type's records as empty
// rather than fail, so another type is refused when the file is opened.
const GeoLite2AsnDatabaseType = "GeoLite2-ASN"

// An autonomous system (lag.dev/PLAN.md A3), as GeoLite2 ASN names it. Both
// fields are always written, so a reader never tests for a missing name.
type IpAsn struct {
	Number       uint32 `json:"number"`
	Organization string `json:"organization"`
}

// The part of a GeoLite2 ASN record the answer keeps.
type geoLite2AsnRecord struct {
	AutonomousSystemNumber       uint32 `maxminddb:"autonomous_system_number"`
	AutonomousSystemOrganization string `maxminddb:"autonomous_system_organization"`
}

// The deployed database, opened once per process, or nil when there is none.
var ipAsnDb = sync.OnceValue(loadIpAsnDb)

// Opens the deployed GeoLite2 ASN file. An absent or unusable file is logged
// and leaves the answer without `asn`, rather than failing the process: the
// City database is what my-ip-info cannot do without.
func loadIpAsnDb() *mmdb.Reader {
	path, err := Config.ResourcePath(GeoLite2AsnResourcePath)
	if err != nil {
		glog.Infof("[ip]no GeoLite2 ASN database (%s); my-ip-info answers without asn, and lag.dev places an extender whose two address families are in two countries by its IPv6 address\n", err)
		return nil
	}
	db, err := openIpAsnDb(path)
	if err != nil {
		glog.Errorf("[ip]GeoLite2 ASN database not used: %s\n", err)
		return nil
	}
	glog.Infof(
		"[ip]ip asn database type: %s (build %s)\n",
		db.Metadata.DatabaseType,
		db.Metadata.BuildTime().UTC().Format(time.DateOnly),
	)
	return db
}

// Opens the database at path and refuses any type but GeoLite2 ASN.
func openIpAsnDb(path string) (*mmdb.Reader, error) {
	db, err := mmdb.Open(path)
	if err != nil {
		return nil, err
	}
	if databaseType := db.Metadata.DatabaseType; databaseType != GeoLite2AsnDatabaseType {
		db.Close()
		return nil, fmt.Errorf("ip asn database %s has type %q; only %q is supported", path, databaseType, GeoLite2AsnDatabaseType)
	}
	return db, nil
}

// The autonomous system of addr in db, or nil when db is nil, the address has
// no record, or the record has no number.
func lookupIpAsn(db *mmdb.Reader, addr netip.Addr) *IpAsn {
	if db == nil || !addr.IsValid() {
		return nil
	}
	var record geoLite2AsnRecord
	if err := db.Lookup(addr.Unmap().WithZone("")).Decode(&record); err != nil {
		return nil
	}
	if record.AutonomousSystemNumber == 0 {
		return nil
	}
	return &IpAsn{
		Number:       record.AutonomousSystemNumber,
		Organization: record.AutonomousSystemOrganization,
	}
}

// The autonomous system of an address, or nil when it is unknown
// (lag.dev/PLAN.md A3, A4, A7).
func GetIpAsn(addr netip.Addr) *IpAsn {
	return lookupIpAsn(ipAsnDb(), addr)
}

// Whether this process has a GeoLite2 ASN database to answer from.
func IpAsnDatabaseDeployed() bool {
	return ipAsnDb() != nil
}

// Testing_UseIpAsnDatabase makes GetIpAsn read the GeoLite2 ASN database at
// path, or no database for an empty path, until restore is called, which
// puts the process's reader back and closes the one opened here.
func Testing_UseIpAsnDatabase(path string) (restore func(), err error) {
	var db *mmdb.Reader
	if path != "" {
		db, err = openIpAsnDb(path)
		if err != nil {
			return nil, err
		}
	}
	previous := ipAsnDb
	ipAsnDb = sync.OnceValue(func() *mmdb.Reader {
		return db
	})
	return func() {
		ipAsnDb = previous
		if db != nil {
			db.Close()
		}
	}, nil
}

var HostLatituteLongitude = sync.OnceValues(func() (latitude float64, longitude float64) {
	settings := GetSettings()

	if s, ok := settings["latitude"]; ok {
		if v, ok := s.(float64); ok {
			latitude = v
		}
	}
	if s, ok := settings["longitude"]; ok {
		if v, ok := s.(float64); ok {
			longitude = v
		}
	}
	return
})

func DistanceMillis(
	lat1 float64,
	lon1 float64,
	lat2 float64,
	lon2 float64,
) float64 {
	km := DistanceKm(lat1, lon1, lat2, lon2)
	lightKmPerMillisecond := 299.792458
	millis := km / lightKmPerMillisecond
	return millis
}

// from https://github.com/umahmood/haversine
func DistanceKm(
	lat1 float64,
	lon1 float64,
	lat2 float64,
	lon2 float64,
) float64 {
	degreesToRadians := func(d float64) float64 {
		return d * math.Pi / 180.0
	}

	lat1 = degreesToRadians(lat1)
	lon1 = degreesToRadians(lon1)
	lat2 = degreesToRadians(lat2)
	lon2 = degreesToRadians(lon2)

	diffLat := lat2 - lat1
	diffLon := lon2 - lon1

	a := math.Pow(math.Sin(diffLat/2), 2) + math.Cos(lat1)*math.Cos(lat2)*
		math.Pow(math.Sin(diffLon/2), 2)

	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))

	earthRadiusKm := 6371.0
	km := c * earthRadiusKm

	return km
}

// The dual-database canary (arindbctl/ARINDB.md, "Dual-database canary"). A
// release directory carries the new build as arin.mmdb and a byte copy of the
// previously selected release as arin-old.mmdb, each with its manifest. Every
// process that classifies addresses opens both once, and stamps each
// connection with the facts of both; the score export chooses which one
// Quality follows. The old file is opened only beside the resolved latest and
// is never resolved on its own: the resolver picks the highest version
// directory holding the requested name, so an independent lookup could pair
// this release's latest with another release's old file.
const (
	arinDatabaseResource = "arindb/arin.mmdb"
	arinManifestName     = "manifest.json"
	arinOldDatabaseName  = "arin-old.mmdb"
	arinOldManifestName  = "manifest-old.json"
)

// The state of one slot of the pair a process opened.
const (
	// not opened yet, as in a Taskworker before its first score publication
	ArinDatabaseUnopened = "unopened"
	// valid, and for the old slot strictly older than the latest
	ArinDatabaseLoaded = "loaded"
	// no file: the old slot beside the latest, or the latest resource itself
	ArinDatabaseMissing = "missing"
	// the old file is the latest build again
	ArinDatabaseIdentical = "identical"
	// present but unusable; only an invalid latest fails a process
	ArinDatabaseInvalid = "invalid"
)

// One database of the pair. The hash is the SHA-256 that arindbctl recorded
// in the slot's manifest when it built or copied the bytes; the runtime never
// rehashes whole files. The epoch is the MMDB metadata's build epoch.
type ArinDatabaseIdentity struct {
	State      string
	Path       string
	BuildEpoch int64
	// "" when no manifest names one
	Sha256 string
}

// The latest database and the old one beside it. Both stay memory mapped for
// the process lifetime and opening reads only metadata; processes on one host
// share the read-only mapping. Immutable once published, so lookups are safe
// for concurrent use.
type arinDatabasePair struct {
	latest         *mmdb.Reader
	latestIdentity ArinDatabaseIdentity
	// nil unless the old slot is loaded
	old         *mmdb.Reader
	oldIdentity ArinDatabaseIdentity
}

// What the runtime and arindbctl read from an arindbctl manifest.
type ArinDatabaseManifest struct {
	// the recorded SHA-256 of arin.mmdb, lowercase hex
	Sha256 string
	// the build time; its second is the database's MMDB build epoch
	BuiltAt time.Time
}

var arinManifestSha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Reads the arin.mmdb hash and build time of the manifest at path. A missing
// or malformed hash or build time is an error, never an empty identity.
func ReadArinDatabaseManifest(path string) (ArinDatabaseManifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return ArinDatabaseManifest{}, err
	}
	defer file.Close()
	// a manifest is a few kilobytes; a bound keeps a wrong file from being read whole
	content, err := io.ReadAll(io.LimitReader(file, 16*1024*1024))
	if err != nil {
		return ArinDatabaseManifest{}, err
	}
	var document struct {
		BuiltAt *time.Time        `json:"built_at"`
		Sha256  map[string]string `json:"sha256"`
	}
	if err := json.Unmarshal(content, &document); err != nil {
		return ArinDatabaseManifest{}, fmt.Errorf("unreadable ARIN manifest %s: %w", path, err)
	}
	hash := document.Sha256["arin.mmdb"]
	if !arinManifestSha256Pattern.MatchString(hash) {
		return ArinDatabaseManifest{}, fmt.Errorf("ARIN manifest %s names no arin.mmdb SHA-256", path)
	}
	if document.BuiltAt == nil || document.BuiltAt.IsZero() {
		return ArinDatabaseManifest{}, fmt.Errorf("ARIN manifest %s has no build time", path)
	}
	return ArinDatabaseManifest{Sha256: hash, BuiltAt: document.BuiltAt.UTC()}, nil
}

// Opens path as the runtime opens every ARIN database, the type checked
// before any lookup. The caller owns the reader.
func openArinDatabase(path string) (*mmdb.Reader, error) {
	db, err := mmdb.Open(path)
	if err != nil {
		return nil, err
	}
	if schemaType(db.Metadata.DatabaseType) != schemaTypeArinDb {
		db.Close()
		return nil, fmt.Errorf("expected ARIN database, got %q", db.Metadata.DatabaseType)
	}
	return db, nil
}

// The build epoch of the ARIN database at path, opened with the runtime's
// decoder and closed again. arindbctl judges a previous release with it.
func ReadArinDatabaseBuildEpoch(path string) (int64, error) {
	db, err := openArinDatabase(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	return db.Metadata.BuildTime().Unix(), nil
}

// Opens the pair of the resolved latest path. Only the latest can fail: an
// unopenable or mistyped latest is an error, as it always was. Every old-slot
// problem leaves the old slot unloaded and is logged, and a latest without a
// readable manifest still serves with an unknown hash.
func openArinDatabasePair(latestPath string) (*arinDatabasePair, error) {
	latest, err := openArinDatabase(latestPath)
	if err != nil {
		return nil, err
	}
	pair := &arinDatabasePair{
		latest: latest,
		latestIdentity: ArinDatabaseIdentity{
			State:      ArinDatabaseLoaded,
			Path:       latestPath,
			BuildEpoch: latest.Metadata.BuildTime().Unix(),
		},
	}
	dir := filepath.Dir(latestPath)
	if manifest, err := ReadArinDatabaseManifest(filepath.Join(dir, arinManifestName)); err == nil {
		pair.latestIdentity.Sha256 = manifest.Sha256
	}
	pair.old, pair.oldIdentity = openArinOldDatabase(dir, pair.latestIdentity)
	return pair, nil
}

// The old slot of release directory dir, judged against its latest. It is
// loaded only when it opens as an ARIN database, manifest-old.json names its
// hash with a build time in the database's build second, and it is strictly
// older than the latest. The same epoch and hash is the latest again; an equal
// epoch with any other hash, or a newer epoch, is invalid.
func openArinOldDatabase(dir string, latest ArinDatabaseIdentity) (*mmdb.Reader, ArinDatabaseIdentity) {
	path := filepath.Join(dir, arinOldDatabaseName)
	identity := ArinDatabaseIdentity{State: ArinDatabaseMissing, Path: path}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		glog.Infof("[ip]no old ARIN database beside %s; the canary is unavailable in this process\n", latest.Path)
		return nil, identity
	}
	invalid := func(db *mmdb.Reader, reason string) (*mmdb.Reader, ArinDatabaseIdentity) {
		if db != nil {
			db.Close()
		}
		identity.State = ArinDatabaseInvalid
		glog.Errorf("[ip]old ARIN database %s is invalid and unused: %s\n", path, reason)
		return nil, identity
	}
	db, err := openArinDatabase(path)
	if err != nil {
		return invalid(nil, err.Error())
	}
	identity.BuildEpoch = db.Metadata.BuildTime().Unix()
	manifest, err := ReadArinDatabaseManifest(filepath.Join(dir, arinOldManifestName))
	if err != nil {
		return invalid(db, err.Error())
	}
	identity.Sha256 = manifest.Sha256
	if builtAt := manifest.BuiltAt.Unix(); builtAt != identity.BuildEpoch {
		return invalid(db, fmt.Sprintf("manifest build time %d differs from build epoch %d", builtAt, identity.BuildEpoch))
	}
	switch {
	case identity.BuildEpoch == latest.BuildEpoch && latest.Sha256 != "" && identity.Sha256 == latest.Sha256:
		db.Close()
		identity.State = ArinDatabaseIdentical
		glog.Infof("[ip]old ARIN database %s is the latest build again; the canary is unavailable in this process\n", path)
		return nil, identity
	case identity.BuildEpoch == latest.BuildEpoch:
		return invalid(db, fmt.Sprintf("build epoch %d equals the latest's with a different or unknown hash", identity.BuildEpoch))
	case latest.BuildEpoch < identity.BuildEpoch:
		return invalid(db, fmt.Sprintf("build epoch %d is not older than the latest's %d", identity.BuildEpoch, latest.BuildEpoch))
	}
	identity.State = ArinDatabaseLoaded
	return db, identity
}

// Published once this process has opened its pair, or failed to open the
// latest. Gauges and diagnostics load it at read time and never open anything.
var arinServingPair atomic.Pointer[arinDatabasePair]

// The pair of the selected resource, opened once per process. A pair never
// follows a later Config selection: a restart is the only point at which a
// process reads a new database.
var arinDbPair = sync.OnceValues(loadArinDatabasePair)

func loadArinDatabasePair() (*arinDatabasePair, error) {
	unopened := ArinDatabaseIdentity{State: ArinDatabaseUnopened}
	path, err := Config.ResourcePath(arinDatabaseResource)
	if err != nil {
		state := ArinDatabaseInvalid
		if errors.Is(err, ErrResourceNotFound) {
			state = ArinDatabaseMissing
		}
		arinServingPair.Store(&arinDatabasePair{latestIdentity: ArinDatabaseIdentity{State: state}, oldIdentity: unopened})
		return nil, err
	}
	pair, err := openArinDatabasePair(path)
	if err != nil {
		arinServingPair.Store(&arinDatabasePair{latestIdentity: ArinDatabaseIdentity{State: ArinDatabaseInvalid, Path: path}, oldIdentity: unopened})
		return nil, err
	}
	arinServingPair.Store(pair)
	return pair, nil
}

// The pair this process published, unopened when it has none yet.
func servingArinDatabaseIdentities() (latest ArinDatabaseIdentity, old ArinDatabaseIdentity) {
	pair := arinServingPair.Load()
	if pair == nil {
		unopened := ArinDatabaseIdentity{State: ArinDatabaseUnopened}
		return unopened, unopened
	}
	return pair.latestIdentity, pair.oldIdentity
}

// The identities of this process's pair, opening it on first use without any
// lookup. Taskworker learns which pair it compares this way at its first score
// publication. An unopenable latest is the error; the old slot never is.
func ArinDatabaseIdentities() (latest ArinDatabaseIdentity, old ArinDatabaseIdentity, err error) {
	if _, err := arinDbPair(); err != nil {
		latest, old = servingArinDatabaseIdentities()
		return latest, old, err
	}
	latest, old = servingArinDatabaseIdentities()
	return latest, old, nil
}

// The epoch of a loaded slot, 0 for any other state.
func (self ArinDatabaseIdentity) loadedBuildEpoch() int64 {
	if self.State != ArinDatabaseLoaded {
		return 0
	}
	return self.BuildEpoch
}

// The pair opens once per process and never follows a later Config
// selection, so the selected resource does not say which databases a process
// classifies with. Pushed with the process's own labels, these make fleet
// adoption and artifact age measurable without host access. They read the
// published pair at scrape time and never open one.
var arinDatabaseBuildEpochGauge = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Name:      "arin_database_build_epoch_seconds",
	Help:      "Build epoch of the latest ARIN database the process opened; 0 until it opens",
}, func() float64 {
	latest, _ := servingArinDatabaseIdentities()
	return float64(latest.loadedBuildEpoch())
})

var arinOldDatabaseBuildEpochGauge = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Name:      "arin_old_database_build_epoch_seconds",
	Help:      "Build epoch of the old ARIN database the process opened beside the latest; 0 when it is not loaded",
}, func() float64 {
	_, old := servingArinDatabaseIdentities()
	return float64(old.loadedBuildEpoch())
})

// Pair lookups, and those that failed, by slot. A latest failure fails the connection's
// location write, so its provider never reaches the score cohort and the
// canary's comparison cannot see it: a release whose records fail to decode
// shows here, and as a cohort that shrinks against its recent size. An old
// failure leaves that connection's old facts unavailable.
var arinLookups = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Name:      "arin_lookups_total",
	Help:      "ARIN pair lookups, by slot; with urnetwork_arin_lookup_errors_total, the share that failed",
}, []string{"slot"})

var arinLookupErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Name:      "arin_lookup_errors_total",
	Help:      "ARIN pair lookups that failed, by slot: a latest failure fails the connection's location write, an old failure leaves its old facts unavailable",
}, []string{"slot"})

var arinDatabaseInfoDesc = prometheus.NewDesc(
	"urnetwork_arin_database_info",
	"1 for each ARIN slot the process holds, latest and old, with its state and manifest SHA-256 (none when unknown)",
	[]string{"slot", "state", "sha256"},
	nil,
)

// Both slots on every scrape, whatever their state, so an absent old file
// reads as a state rather than as a missing series.
type arinDatabaseInfoCollector struct{}

func (arinDatabaseInfoCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- arinDatabaseInfoDesc
}

func (arinDatabaseInfoCollector) Collect(ch chan<- prometheus.Metric) {
	latest, old := servingArinDatabaseIdentities()
	for _, slot := range []struct {
		name     string
		identity ArinDatabaseIdentity
	}{
		{name: "latest", identity: latest},
		{name: "old", identity: old},
	} {
		hash := slot.identity.Sha256
		if hash == "" {
			hash = "none"
		}
		ch <- prometheus.MustNewConstMetric(arinDatabaseInfoDesc, prometheus.GaugeValue, 1, slot.name, slot.identity.State, hash)
	}
}

type ArinInfo struct {
	schemaType      schemaType
	OrgCountryCodes []string
	// Explicit exceptions. A successful lookup without a record has neither.
	Risk                 bool
	NonQuality           bool
	ClassifierVersion    uint32
	QualityPolicyVersion uint32
	QualityState         string
	// The address's route is originated only by ASNs bgp.tools tags as
	// mobile networks (`origin_mobile`, written by the subscriber
	// augmentation from its pinned tag snapshot, arindbctl ARINDB.md
	// "Output and provenance"). Independent of the classification: it never
	// changes risk or subscriber state. False for an address without the
	// field, which every database before it is.
	Mobile bool
	// Metadata of the database actually queried, even when no record matched.
	// Explicit IP overrides do not query a database and retain zero here.
	DatabaseBuildEpoch int64
}

// Legacy records list parent registrations first and the direct owner last.
// Unknown countries and absent records do not create a risk exception.
func arinRegistrationRisk(countries []string, associatedCountry string) bool {
	if len(countries) == 0 || associatedCountry == "" {
		return false
	}
	registeredCountry := strings.ToLower(strings.TrimSpace(countries[len(countries)-1]))
	return registeredCountry != "" && registeredCountry != strings.ToLower(associatedCountry)
}

func (self *ArinInfo) UnmarshalMaxMindDB(d *mmdbdata.Decoder) error {
	switch self.schemaType {
	case schemaTypeArinDb:
		return self.unmarshalArinDb(d)
	default:
		return fmt.Errorf("Unknown schema type: %s", self.schemaType)
	}
}

func (self *ArinInfo) unmarshalArinDb(d *mmdbdata.Decoder) error {
	var hasRisk, hasNonQuality bool
	mapIter, _, err := d.ReadMap()
	if err != nil {
		return err
	}
	for key, err := range mapIter {
		if err != nil {
			return err
		}

		switch string(key) {
		case "risk":
			hasRisk = true
			self.Risk, err = d.ReadBool()
		case "non_quality":
			hasNonQuality = true
			self.NonQuality, err = d.ReadBool()
		case "classifier_version":
			self.ClassifierVersion, err = d.ReadUint32()
		case "quality_policy_version":
			self.QualityPolicyVersion, err = d.ReadUint32()
		case "quality_state":
			self.QualityState, err = d.ReadString()
		case "origin_mobile":
			self.Mobile, err = d.ReadBool()
		case "org_country_codes":
			iter, n, err := d.ReadSlice()
			if err != nil {
				return err
			}
			orgCountryCodes := make([]string, 0, n)
			for range iter {
				countryCode, err := d.ReadString()
				if err != nil {
					return err
				}
				orgCountryCodes = append(orgCountryCodes, strings.ToLower(countryCode))
			}
			self.OrgCountryCodes = orgCountryCodes
		default:
			// glog.Infof("[ip]decode skip key \"%s\"\n", key)
			if err := d.SkipValue(); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
	}

	if self.ClassifierVersion > 1 {
		return fmt.Errorf("unsupported ARIN classifier version: %d", self.ClassifierVersion)
	}
	if self.QualityPolicyVersion != 0 && self.QualityPolicyVersion != 2 {
		return fmt.Errorf("unsupported ARIN quality policy version: %d", self.QualityPolicyVersion)
	}
	if self.QualityPolicyVersion == 2 {
		if self.ClassifierVersion != 1 || !hasRisk || !hasNonQuality || !slices.Contains([]string{"subscriber", "excluded", "unknown", "ambiguous"}, self.QualityState) || self.NonQuality != (self.QualityState != "subscriber") {
			return fmt.Errorf("inconsistent ARIN subscriber classification")
		}
	} else if self.QualityState != "" {
		return fmt.Errorf("unversioned ARIN subscriber classification")
	}
	return nil
}

// Legacy false exception bits, missing records and manual location overrides
// never establish subscriber access. Risk remains an independent veto.
func (self *ArinInfo) QualityVerified() bool {
	return self != nil && self.DatabaseBuildEpoch > 0 && self.ClassifierVersion == 1 && self.QualityPolicyVersion == 2 && self.QualityState == "subscriber" && !self.NonQuality && !self.Risk
}

func GetArinInfoFromString(ip string) (*ArinInfo, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil, err
	}
	return GetArinInfo(addr)
}

func GetArinInfoFromIp(ip net.IP) (*ArinInfo, error) {
	if ipv4 := ip.To4(); ipv4 != nil {
		addr := netip.AddrFrom4([4]byte(ipv4))
		return GetArinInfo(addr)
	} else if ipv6 := ip.To16(); ipv6 != nil {
		addr := netip.AddrFrom16([16]byte(ipv6))
		return GetArinInfo(addr)
	} else {
		return nil, fmt.Errorf("Unknown ip size.")
	}
}

// Reads addr from the latest database. An unopenable latest panics, on every
// call, as it fails warmup.
func GetArinInfo(addr netip.Addr) (*ArinInfo, error) {
	if ipInfo := ipOverrideFor(addr); ipInfo != nil {
		// org matches the override country, so the net type is never foreign
		return &ArinInfo{
			OrgCountryCodes: []string{ipInfo.CountryCode},
		}, nil
	}

	pair, err := arinDbPair()
	if err != nil {
		panic(err)
	}
	return getArinInfoFromDatabase(pair.latest, schemaTypeArinDb, addr)
}

// Reads addr from both databases of the pair. The latest is GetArinInfo, with
// its error. The old facts are nil when the old slot is not loaded, when its
// lookup fails, or when an override answered without querying a database: an
// old-slot failure never fails the latest lookup or the caller's write.
func GetArinInfoPair(addr netip.Addr) (latest *ArinInfo, old *ArinInfo, err error) {
	if ipInfo := ipOverrideFor(addr); ipInfo != nil {
		return &ArinInfo{
			OrgCountryCodes: []string{ipInfo.CountryCode},
		}, nil, nil
	}

	pair, pairErr := arinDbPair()
	if pairErr != nil {
		panic(pairErr)
	}
	return getArinInfoPairFromDatabases(pair, addr)
}

// The pair lookup over opened readers.
func getArinInfoPairFromDatabases(pair *arinDatabasePair, addr netip.Addr) (latest *ArinInfo, old *ArinInfo, err error) {
	arinLookups.WithLabelValues("latest").Inc()
	latest, err = getArinInfoFromDatabase(pair.latest, schemaTypeArinDb, addr)
	if err != nil {
		arinLookupErrors.WithLabelValues("latest").Inc()
		return nil, nil, err
	}
	if pair.old != nil {
		arinLookups.WithLabelValues("old").Inc()
		oldInfo, oldErr := getArinInfoFromDatabase(pair.old, schemaTypeArinDb, addr)
		if oldErr != nil {
			arinLookupErrors.WithLabelValues("old").Inc()
			// the connection's old facts are unavailable, and nothing else
			if glog.V(1) {
				glog.Infof("[ip]old ARIN lookup failed; old facts unavailable: %s\n", oldErr)
			}
		} else {
			old = oldInfo
		}
	}
	return latest, old, nil
}

// Bind successful no-record lookups to the same database generation as hits.
func getArinInfoFromDatabase(db *mmdb.Reader, schema schemaType, addr netip.Addr) (*ArinInfo, error) {
	r := db.Lookup(addr)
	arinInfo := ArinInfo{
		schemaType:         schema,
		DatabaseBuildEpoch: db.Metadata.BuildTime().Unix(),
	}
	err := r.Decode(&arinInfo)
	if err != nil {
		return nil, err
	}
	if arinInfo.ClassifierVersion == 0 && len(arinInfo.OrgCountryCodes) != 0 {
		ipInfo, err := GetIpInfo(addr)
		if err != nil {
			return nil, err
		}
		arinInfo.Risk = arinRegistrationRisk(arinInfo.OrgCountryCodes, ipInfo.CountryCode)
	}
	return &arinInfo, nil
}

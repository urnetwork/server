package model

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"maps"

	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/yamlerror"
)

func base32Encoder() *base32.Encoding {
	return base32.HexEncoding.WithPadding(base32.NoPadding)
}

// The proxy.yml secrets, ordered in precedence: the first signs and any one
// verifies. A blank entry is skipped, since anyone can compute an HMAC under an
// empty key and so sign any proxy id.
func loadProxySigningSecrets() [][]byte {
	proxy := server.Vault.RequireSimpleResource("proxy.yml")
	secretStrs := proxy.RequireStringList("secrets")
	var secrets [][]byte
	for _, secretStr := range secretStrs {
		if strings.TrimSpace(secretStr) == "" {
			continue
		}
		secrets = append(secrets, []byte(secretStr))
	}
	return secrets
}

// Memoized: every proxy request verifies a signed proxy id.
var proxySigningSecrets = sync.OnceValue(loadProxySigningSecrets)

// The secret proxy ids are signed with, the first of the secrets. Without one
// no id is signed.
func loadProxySigningSecret() []byte {
	secrets := proxySigningSecrets()
	if len(secrets) == 0 {
		panic(errors.New("proxy.yml has no non-blank secret to sign proxy ids with"))
	}
	return secrets[0]
}

var proxySigningSecret = sync.OnceValue(loadProxySigningSecret)

type ServerProxyConfig struct {
	// host -> block -> service -> port
	Hosts   map[string]map[string]map[string]int `yaml:"hosts"`
	Secrets []string                             `yaml:"secrets"`
	Wg      ServerProxyConfigWg                  `yaml:"wg"`
}

type ServerProxyConfigWg struct {
	PublicKey  string `yaml:"public_key"`
	PrivateKey string `yaml:"private_key"`
}

// BlockServicePorts gives the ports, service -> port, of a (host, block) that
// proxy clients already have. Hosts says where new proxies go, so a host that
// takes no more of them is not in it, though it still runs, or another host
// serves its clients under its name (ProxyAliasHosts). A block has the same
// ports on every host, so for a (host, block) that is not listed they are those
// of the listed hosts with the block. A service whose port differs between
// those hosts is left out, since nothing says which one is right. Empty when no
// listed host has the block. It does not say that the host runs: its own word
// does (AnnounceProxyWgSecretCapability, AnnounceProxyOpenVpnCapability).
func (self *ServerProxyConfig) BlockServicePorts(proxyHost string, block string) map[string]int {
	if servicePorts, ok := self.Hosts[proxyHost][block]; ok {
		return servicePorts
	}
	blockServicePorts := map[string]int{}
	differing := map[string]bool{}
	for _, hostBlocks := range self.Hosts {
		for service, port := range hostBlocks[block] {
			if blockPort, ok := blockServicePorts[service]; ok && blockPort != port {
				differing[service] = true
			}
			blockServicePorts[service] = port
		}
	}
	for service := range differing {
		delete(blockServicePorts, service)
	}
	return blockServicePorts
}

var LoadServerProxyConfig = sync.OnceValue(func() ServerProxyConfig {
	proxyConfig, err := decodeServerProxyConfig(server.Vault.RequireBytes("proxy.yml"))
	if err != nil {
		panic(err)
	}
	return proxyConfig
})

// The error names the file and the line, and nothing of the file, which holds
// secrets.
func decodeServerProxyConfig(proxyConfigBytes []byte) (ServerProxyConfig, error) {
	var proxyConfig ServerProxyConfig
	if err := yaml.Unmarshal(proxyConfigBytes, &proxyConfig); err != nil {
		return ServerProxyConfig{}, yamlerror.Decode("proxy.yml", proxyConfigBytes, &proxyConfig, err)
	}
	return proxyConfig, nil
}

// the signed proxy id is intended to use in the proxy hostname,
// to make it hard to guess a proxy id (160 bits of entropy),
// and to allow the server to fast reject a request
// the returned length is <63 alphanumeric characters
func SignProxyId(proxyId server.Id) string {
	proxyIdBytes := proxyId.Bytes()

	secret := proxySigningSecret()

	h := hmac.New(sha1.New, secret)
	h.Write(proxyIdBytes)
	signature := h.Sum(nil)

	e := base32Encoder()
	var b []byte
	b = append(b, proxyIdBytes...)
	b = append(b, signature...)
	return e.EncodeToString(b)
}

func ParseSignedProxyId(signedProxyId string) (proxyId server.Id, returnErr error) {
	e := base32Encoder()
	b, err := e.DecodeString(strings.ToUpper(signedProxyId))

	if err != nil {
		returnErr = err
		return
	}

	if len(b) < 16 {
		returnErr = fmt.Errorf("Invalid input length")
		return
	}

	proxyId, returnErr = server.IdFromBytes(b[0:16])
	if returnErr != nil {
		return
	}
	signature := b[16:]

	// validate the signature with all known secrets
	ok := func() bool {
		for _, secret := range proxySigningSecrets() {
			h := hmac.New(sha1.New, secret)
			h.Write(b[0:16])
			checkSignature := h.Sum(nil)
			if hmac.Equal(signature, checkSignature) {
				return true
			}
		}
		return false
	}()
	if !ok {
		returnErr = fmt.Errorf("Invalid signature")
		return
	}

	return
}

func EncodeProxyId(proxyId server.Id) string {
	proxyIdBytes := proxyId.Bytes()

	e := base32Encoder()
	var b []byte
	b = append(b, proxyIdBytes...)
	return e.EncodeToString(b)
}

func ParseEncodedProxyId(encodedProxyId string) (proxyId server.Id, returnErr error) {
	e := base32Encoder()
	b, err := e.DecodeString(strings.ToUpper(encodedProxyId))

	if err != nil {
		returnErr = err
		return
	}

	if len(b) < 16 {
		returnErr = fmt.Errorf("Invalid input length")
		return
	}

	proxyId, returnErr = server.IdFromBytes(b[0:16])
	return
}

func RequireEncodedProxyId(encodedProxyId string) server.Id {
	proxyId, err := ParseEncodedProxyId(encodedProxyId)
	if err != nil {
		panic(err)
	}
	return proxyId
}

type ProxyDeviceMode int

const (
	ProxyDeviceModeDevice ProxyDeviceMode = 1
)

type ProxyDeviceConnection struct {
	ProxyId    server.Id `json:"proxy_id"`
	ClientId   server.Id `json:"client_id"`
	InstanceId server.Id `json:"instance_id"`
}

type ProxyDeviceConfig struct {
	ProxyDeviceConnection
	ProxyDeviceMode ProxyDeviceMode `json:"proxy_device_mode"`
	LockSubnets     []netip.Prefix  `json:"lock_subnets"`
	HttpRequireAuth bool            `json:"http_require_auth"`

	InitialDeviceState *ProxyDeviceState `json:"initial_device_state"`

	// UniqueExit marks a proxy pinned to one unique exit
	// (proxy_unique_exit_model.go): its device follows the proxy's exit
	// assignment and confirms it through its own tunnel.
	UniqueExit bool `json:"unique_exit,omitempty"`
	// UniqueExitStrict marks a unique-exit proxy in strict mode: its device
	// starts with its gate closed and carries traffic only while its last
	// confirm matched the pinned address (proxy/proxy_unique_exit.go).
	UniqueExitStrict bool `json:"unique_exit_strict,omitempty"`
	// ExitClass is the class every exit of the proxy must have
	// (proxy_exit_class_model.go): its device's local authority sets it on
	// every discovery the device makes, so no window of the proxy can draw an
	// exit outside it. Empty for any.
	ExitClass string `json:"exit_class,omitempty"`
	// LocationFixed marks a proxy that keeps the location it was created with:
	// an agent key with locations opened it (agent_key_client.go). Its device
	// takes no other from the device rpc
	// (proxy/proxy_device_fixed_location.go).
	LocationFixed bool `json:"location_fixed,omitempty"`
}

type ProxyDeviceState struct {
	Location *sdk.ConnectLocation `json:"location"`
	// StrictLocation keeps the proxy's exits in Location: its device's local
	// authority makes every discovery strict (FindProviders2Args.Strict), so a
	// city or region is never answered from the level above it. Unset, as
	// every proxy before the field, allows it.
	StrictLocation bool `json:"strict_location,omitempty"`

	PerformanceProfile *sdk.PerformanceProfile `json:"performance_profile"`

	DnsResolverSettings *connect.DnsResolverSettings `json:"dns_resolver_settings"`
}

// the config mirror carries a ttl (pg proxy_device_config is the row of
// record and GetProxyDeviceConfig falls back to it); without one these keys
// are unevictable under volatile-ttl and accumulate per removed/idle proxy
const proxyDeviceConfigMirrorTtl = 72 * time.Hour

func proxyDeviceConfigKey(proxyId server.Id) string {
	return fmt.Sprintf("{pd_%s}c", proxyId)
}

// Set for proxyDeviceConfigRemovedHold when the proxy's config is removed
// (removeProxyDeviceConfigMirrors). A mirror write of the proxy writes nothing
// while it is set.
func proxyDeviceConfigRemovedKey(proxyId server.Id) string {
	return fmt.Sprintf("{pd_%s}r", proxyId)
}

// The mirror and the removal mark, in one {pd_<proxyId>} slot.
func proxyDeviceConfigMirrorKeys(proxyId server.Id) []string {
	return []string{proxyDeviceConfigKey(proxyId), proxyDeviceConfigRemovedKey(proxyId)}
}

// A writer writes the mirror after the transaction or read its config comes
// from, and a removal of the config could delete the row and the mirror in
// between. Its write then put the removed config back in the mirror for the
// mirror's ttl. So a mirror write lands within proxyDeviceConfigMirrorWriteWindow
// of the moment its writer began that transaction or read, or writes nothing
// (the mirror is a cache: GetProxyDeviceConfig reads the row when it is
// missing), and a removal marks the proxy for the window and a minute more, for
// the clocks of different hosts. A write whose config was read before a
// removal lands while the mark is set, or not at all.
const proxyDeviceConfigMirrorWriteWindow = 5 * time.Minute

const proxyDeviceConfigRemovedHold = proxyDeviceConfigMirrorWriteWindow + time.Minute

// Writes the mirror unless the proxy's config was removed or the write is past
// its window (ARGV[3], unix milli, against the Redis clock). Returns 1 when
// written.
const proxyDeviceConfigMirrorSetLua = `
local mirror_key = KEYS[1]
local removed_key = KEYS[2]

local config_json = ARGV[1]
local ttl_ms = ARGV[2]
local not_after_ms = tonumber(ARGV[3])

if redis.call('EXISTS', removed_key) == 1 then
	return 0
end
local now = redis.call('TIME')
if not_after_ms < tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000) then
	return 0
end
redis.call('SET', mirror_key, config_json, 'PX', ttl_ms)
return 1
`

// Deletes the mirror and marks the proxy's config removed.
const proxyDeviceConfigMirrorRemoveLua = `
redis.call('DEL', KEYS[1])
redis.call('SET', KEYS[2], 1, 'PX', ARGV[1])
return 1
`

// MigrateProxyDeviceConfig backfills the redis proxy-device-config state from
// postgres for proxies whose proxy_device_config rows predate the redis layer.
// The db is the source of truth, so existing redis keys are overwritten.
//
// Each proxy's key has its own {pd_<proxyId>} hash tag (one key per proxy), so
// the writes are issued individually rather than pipelined.
func MigrateProxyDeviceConfig(ctx context.Context, blockSize int) {
	for b := 0; true; b += 1 {
		proxyDeviceConfigJsons := map[server.Id]string{}

		readTime := server.NowUtc()
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					proxy_id,
					config_json
				FROM proxy_device_config
				ORDER BY proxy_id
				LIMIT $1
				OFFSET $2
				`,
				blockSize,
				b*blockSize,
			)
			server.WithPgResult(result, err, func() {
				i := 0
				for result.Next() {
					if (i+1)%1000 == 0 {
						glog.Infof("[migrate][proxy-device-config][b%d][%d/]\n", b, i+1)
					}

					var proxyId server.Id
					var configJson string
					server.Raise(result.Scan(&proxyId, &configJson))
					proxyDeviceConfigJsons[proxyId] = configJson
					i += 1
				}
			})
		})

		proxyIds := slices.Collect(maps.Keys(proxyDeviceConfigJsons))

		if len(proxyIds) == 0 {
			break
		}

		out := make(chan server.Id)
		for _, proxyId := range proxyIds {
			go server.HandleError(func() {
				defer func() {
					select {
					case <-ctx.Done():
					case out <- proxyId:
					}
				}()

				setProxyDeviceConfigMirror(ctx, proxyId, []byte(proxyDeviceConfigJsons[proxyId]), readTime)

			})
		}

		for i := range len(proxyIds) {
			select {
			case <-ctx.Done():
			case <-out:
				if (i+1)%10 == 0 {
					glog.Infof("[migrate][proxy-device-config][b%d][%d/%d]\n", b, i+1, len(proxyIds))
				}
			}
		}

		glog.Infof("[migrate][proxy-device-config][b%d]done (%d proxies)\n", b, len(proxyIds))
	}
}

func GetProxyDeviceConnection(ctx context.Context, proxyId server.Id) (proxyDeviceConnection *ProxyDeviceConnection) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				client_id,
				instance_id
			FROM proxy_device_config
			WHERE proxy_id = $1
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var clientId server.Id
				var instanceId server.Id
				server.Raise(result.Scan(&clientId, &instanceId))
				proxyDeviceConnection = &ProxyDeviceConnection{
					ProxyId:    proxyId,
					ClientId:   clientId,
					InstanceId: instanceId,
				}
			}
		})
	})
	return
}

// Creates the config in its own transaction, then its redis mirror.
// auth-client writes the config in the client's own transaction instead (see
// createProxyDeviceConfigInTx).
func CreateProxyDeviceConfig(ctx context.Context, proxyDeviceConfig *ProxyDeviceConfig) (returnErr error) {

	var proxyDeviceConfigJson []byte
	var networkId *server.Id

	readTime := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		proxyDeviceConfigJson, returnErr = createProxyDeviceConfigInTx(ctx, tx, proxyDeviceConfig)
		if returnErr != nil {
			return
		}
		result, err := tx.Query(ctx, `SELECT network_id FROM network_client WHERE client_id = $1`, proxyDeviceConfig.ClientId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				networkId = &id
			}
		})
	})

	if returnErr != nil {
		return returnErr
	}

	// the client is now one of its network's proxies
	if networkId != nil {
		bumpNetworkProxyListRevision(ctx, *networkId)
	}

	setProxyDeviceConfigMirror(ctx, proxyDeviceConfig.ProxyId, proxyDeviceConfigJson, readTime)

	return nil
}

// Assigns the config a new proxy id and instance id and writes its row in the
// caller's transaction. Returns the json for the redis mirror, which the
// caller writes after the commit.
func createProxyDeviceConfigInTx(
	ctx context.Context,
	tx server.PgTx,
	proxyDeviceConfig *ProxyDeviceConfig,
) (proxyDeviceConfigJson []byte, returnErr error) {
	proxyDeviceConfig.ProxyId = server.NewId()
	proxyDeviceConfig.InstanceId = server.NewId()

	proxyDeviceConfigJson, returnErr = json.Marshal(proxyDeviceConfig)
	if returnErr != nil {
		return
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO proxy_device_config (
			proxy_id,
			client_id,
			instance_id,
			config_json
		)
		VALUES ($1, $2, $3, $4)
		`,
		proxyDeviceConfig.ProxyId,
		proxyDeviceConfig.ClientId,
		proxyDeviceConfig.InstanceId,
		proxyDeviceConfigJson,
	))
	return
}

// The mirror is a cache: GetProxyDeviceConfig falls back to the
// proxy_device_config row when it is missing. readTime is when the writer began
// the transaction or read the json comes from; the write lands only within
// proxyDeviceConfigMirrorWriteWindow of it, and never once the config was
// removed (proxyDeviceConfigRemovedKey). written is false when it wrote nothing.
func setProxyDeviceConfigMirror(ctx context.Context, proxyId server.Id, proxyDeviceConfigJson []byte, readTime time.Time) (written bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		result, err := r.Eval(
			ctx,
			proxyDeviceConfigMirrorSetLua,
			proxyDeviceConfigMirrorKeys(proxyId),
			proxyDeviceConfigJson,
			proxyDeviceConfigMirrorTtl.Milliseconds(),
			readTime.Add(proxyDeviceConfigMirrorWriteWindow).UnixMilli(),
		).Int()
		server.Raise(err)
		written = result == 1
	})
	return
}

// Deletes the proxies' mirrors and marks their configs removed, after the rows'
// delete commits, so that no mirror write already on its way restores a removed
// config. Each proxy's keys share its {pd_<proxyId>} slot, and a plain pipeline
// routes each script to its node. A failure raises: a silently failed delete
// would leave a stale mirror serving a removed config for up to the mirror ttl.
func removeProxyDeviceConfigMirrors(ctx context.Context, proxyIds []server.Id) {
	if len(proxyIds) == 0 {
		return
	}
	server.Redis(ctx, func(r server.RedisClient) {
		for chunk := range slices.Chunk(proxyIds, removeRedisCleanupChunkCount) {
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for _, proxyId := range chunk {
					pipe.Eval(ctx, proxyDeviceConfigMirrorRemoveLua, proxyDeviceConfigMirrorKeys(proxyId), proxyDeviceConfigRemovedHold.Milliseconds())
				}
				return nil
			})
			server.Raise(err)
		}
	})
}

func RemoveProxyDeviceConfig(ctx context.Context, proxyId server.Id) {
	var released []releasedProxyEgress
	server.Tx(ctx, func(tx server.PgTx) {
		// A proxy allocation is a verification identity input. Capture the
		// exact client/ip pair in the same transaction that releases the row so
		// its Redis indexes can be removed immediately after commit.
		released = nil
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM proxy_device_config
			WHERE proxy_id = $1
			`,
			proxyId,
		))

		// (cascade) remove the proxy's wg peer rows and their change rows with
		// the config, so a removed config never leaves a stale peer for the
		// instance startup restore. Orphans from any other path are caught by
		// the daily SweepOrphanNetworkClientData safety net.
		result, err := tx.Query(
			ctx,
			`
			DELETE FROM proxy_client
			WHERE proxy_id = $1
			RETURNING client_id, client_ipv4
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var item releasedProxyEgress
				server.Raise(result.Scan(&item.ClientID, &item.IPv4))
				released = append(released, item)
			}
		})

		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM proxy_client_change
			WHERE proxy_id = $1
			`,
			proxyId,
		))
	})
	clearReleasedProxyEgress(ctx, released)

	removeProxyDeviceConfigMirrors(ctx, []server.Id{proxyId})
}

func GetProxyDeviceConfig(ctx context.Context, proxyId server.Id) *ProxyDeviceConfig {
	var proxyDeviceConfigJson string

	proxyAdmissionRedis(ctx, func(r server.RedisClient) {
		proxyDeviceConfigJson, _ = r.Get(ctx, proxyDeviceConfigKey(proxyId)).Result()
	})

	// the redis mirror carries proxyDeviceConfigMirrorTtl, so this pg fallback
	// is load-bearing for idle proxies whose mirror expired (not just legacy
	// rows from before the redis set)
	if proxyDeviceConfigJson == "" {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					config_json
				FROM proxy_device_config
				WHERE
					proxy_id = $1
				`,
				proxyId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&proxyDeviceConfigJson))
				}
			})
		})
	}

	if proxyDeviceConfigJson == "" {
		return nil
	}

	var proxyDeviceConfig ProxyDeviceConfig
	err := json.Unmarshal([]byte(proxyDeviceConfigJson), &proxyDeviceConfig)
	if err != nil {
		return nil
	}
	// the hosted proxy device applies this config's initial state at every
	// creation
	proxyDeviceConfig.normalizeStoredPerformanceProfile()
	proxyDeviceConfig.normalizeStoredLocation(ctx)
	return &proxyDeviceConfig
}

func GetProxyDeviceConfigForClient(ctx context.Context, clientId server.Id, instanceId server.Id) *ProxyDeviceConfig {
	var proxyDeviceConfigJson string

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				config_json
			FROM proxy_device_config
			WHERE
				client_id = $1 AND
				instance_id = $2
			`,
			clientId,
			instanceId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&proxyDeviceConfigJson))
			}
		})
	})

	if proxyDeviceConfigJson == "" {
		return nil
	}

	var proxyDeviceConfig ProxyDeviceConfig
	err := json.Unmarshal([]byte(proxyDeviceConfigJson), &proxyDeviceConfig)
	if err != nil {
		return nil
	}
	proxyDeviceConfig.normalizeStoredPerformanceProfile()
	proxyDeviceConfig.normalizeStoredLocation(ctx)
	return &proxyDeviceConfig
}

type connectCountry struct {
	LocationId  server.Id
	Country     string
	CountryCode string
}

// The countries are read once per process. A test env starts each test on a
// new database, so the read is reset with the env, as the other location
// caches are.
func init() {
	server.OnReset(func() {
		countryCodeConnectCountries = onceRead(loadCountryCodeConnectCountries)
	})
}

// Keeps the value of the first read that succeeds. sync.OnceValue keeps a read
// that panicked too, and panics again at every later call. A read runs under
// its caller's context, so it ends when that caller's time does.
func onceRead[T any](read func(context.Context) T) func(context.Context) T {
	var stateLock sync.Mutex
	var value T
	done := false
	return func(ctx context.Context) T {
		stateLock.Lock()
		defer stateLock.Unlock()
		if !done {
			value = read(ctx)
			done = true
		}
		return value
	}
}

// county code is lower
var countryCodeConnectCountries = onceRead(loadCountryCodeConnectCountries)

// Reads every country location, keyed by its lowercase country code.
func loadCountryCodeConnectCountries(ctx context.Context) map[string]*connectCountry {
	m := map[string]*connectCountry{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				location_id,
				location_name,
				country_code
			FROM location
			WHERE location_type = $1
			`,
			LocationTypeCountry,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var c connectCountry
				server.Raise(result.Scan(
					&c.LocationId,
					&c.Country,
					&c.CountryCode,
				))
				m[c.CountryCode] = &c
			}
		})
	})

	return m
}

func GetConnectLocationForCountryCode(ctx context.Context, countryCode string) *sdk.ConnectLocation {
	normalCountryCode := strings.ToLower(countryCode)
	c, ok := countryCodeConnectCountries(ctx)[normalCountryCode]
	if !ok {
		return nil
	}

	return &sdk.ConnectLocation{
		ConnectLocationId: &sdk.ConnectLocationId{
			LocationId: server.ToSdkId(c.LocationId),
		},
		Name:         c.Country,
		LocationType: sdk.LocationTypeCountry,

		Country:     c.Country,
		CountryCode: c.CountryCode,

		CityLocationId:    nil,
		RegionLocationId:  nil,
		CountryLocationId: server.ToSdkId(c.LocationId),
	}
}

// The connect location of a stored city, region or country.
func connectLocationOfLocation(location *Location) *sdk.ConnectLocation {
	name := location.Country
	switch location.LocationType {
	case LocationTypeCity:
		name = location.City
	case LocationTypeRegion:
		name = location.Region
	}
	connectLocation := &sdk.ConnectLocation{
		ConnectLocationId: &sdk.ConnectLocationId{
			LocationId: server.ToSdkId(location.LocationId),
		},
		Name:         name,
		LocationType: location.LocationType,

		City:        location.City,
		Region:      location.Region,
		Country:     location.Country,
		CountryCode: location.CountryCode,
	}
	var zero server.Id
	if location.CityLocationId != zero {
		connectLocation.CityLocationId = server.ToSdkId(location.CityLocationId)
	}
	if location.RegionLocationId != zero {
		connectLocation.RegionLocationId = server.ToSdkId(location.RegionLocationId)
	}
	if location.CountryLocationId != zero {
		connectLocation.CountryLocationId = server.ToSdkId(location.CountryLocationId)
	}
	return connectLocation
}

// The location a proxy request names: the place its location names
// (proxyLocationPlace), or the country its country code names. nil when it
// names neither, and when its location names a place that is not found.
func proxyConfigLocation(ctx context.Context, proxyConfig *ProxyConfig) *sdk.ConnectLocation {
	if proxyConfig == nil || proxyConfig.InitialDeviceState == nil {
		return nil
	}
	if place, named := proxyLocationPlace(ctx, proxyConfig.InitialDeviceState.Location); named {
		return place
	}
	return GetConnectLocationForCountryCode(ctx, proxyConfig.InitialDeviceState.CountryCode)
}

// The place a proxy's location names, as a location a device connects to: a
// device finds providers by the connect location id alone. A location that has
// one is returned as it is. One without it names the place of its city, region
// or country location id, by its location type, else the country of its
// country code. A city or region that comes without its id is not widened to
// its country. named is whether the location names a place at all, and place is
// nil when the place it names is not found.
func proxyLocationPlace(ctx context.Context, location *sdk.ConnectLocation) (place *sdk.ConnectLocation, named bool) {
	if location == nil {
		return nil, false
	}
	if id := location.ConnectLocationId; id != nil &&
		(id.ClientId != nil || id.LocationId != nil || id.LocationGroupId != nil || id.BestAvailable) {
		return location, true
	}

	var placeId *sdk.Id
	country := false
	switch location.LocationType {
	case sdk.LocationTypeCity:
		placeId = location.CityLocationId
	case sdk.LocationTypeRegion:
		placeId = location.RegionLocationId
	case sdk.LocationTypeCountry:
		placeId = location.CountryLocationId
		country = true
	default:
		placeId = cmp.Or(location.CityLocationId, location.RegionLocationId, location.CountryLocationId)
		country = location.City == "" && location.Region == ""
	}

	if placeId != nil {
		if stored := GetLocation(ctx, server.RequireIdFromBytes(placeId.Bytes())); stored != nil {
			place = connectLocationOfLocation(stored)
		}
	} else if country {
		if location.CountryCode == "" {
			return nil, location.Name != "" || location.Country != ""
		}
		place = GetConnectLocationForCountryCode(ctx, location.CountryCode)
	}
	if place != nil {
		place.Stable = location.Stable
		place.StrongPrivacy = location.StrongPrivacy
		place.ExcludeLocationIds = location.ExcludeLocationIds
	}
	return place, true
}

// Reads back a stored initial location as the place it names, so that the
// device connects to it. A location whose place is not found reads back as it
// is. The stored config is not rewritten.
func (self *ProxyDeviceConfig) normalizeStoredLocation(ctx context.Context) {
	if self.InitialDeviceState == nil {
		return
	}
	if place, _ := proxyLocationPlace(ctx, self.InitialDeviceState.Location); place != nil {
		self.InitialDeviceState.Location = place
	}
}

type ProxyClient struct {
	ChangeId       int64     `json:"change_id,omitempty"`
	CreateTime     time.Time `json:"create_time"`
	ProxyId        server.Id `json:"proxy_id"`
	ClientId       server.Id `json:"client_id"`
	InstanceId     server.Id `json:"instance_id"`
	SocksProxyUrl  string    `json:"socks_proxy_url"`
	HttpProxyUrl   string    `json:"http_proxy_url"`
	HttpsProxyUrl  string    `json:"https_proxy_url"`
	ApiBaseUrl     string    `json:"api_base_url"`
	AuthToken      string    `json:"auth_token"`
	ProxyHost      string    `json:"proxy_host"`
	Block          string    `json:"block"`
	HttpProxyPort  int       `json:"http_proxy_port"`
	HttpsProxyPort int       `json:"https_proxy_port"`
	SocksProxyPort int       `json:"socks_proxy_port"`
	ApiPort        int       `json:"api_port"`

	WgConfig *WgConfig `json:"wg_config"`

	// the live OpenVPN profiles, public fields only, in the proxies list;
	// never stored (network_client_proxy_openvpn_model.go)
	OpenVpnProfiles []*OpenVpnProfile `json:"openvpn_profiles,omitempty"`

	// the rows of proxy_client_wg_peer, for a proxy host and the proxies list;
	// never part of any json (network_client_proxy_wg_peer_model.go)
	wgPeers []*ProxyWgPeer
	// the rows of proxy_client_openvpn_profile, for a proxy host, from the
	// same read as wgPeers; never part of any json
	openvpnProfiles []*ProxyOpenVpnProfileKey
	// whether the read loaded them: a read that did not says nothing about the
	// proxy's profiles
	openvpnProfilesLoaded bool
	// the profile a create made, every field, for its answer only
	createdOpenVpnProfile *OpenVpnProfile
	// when the read that loaded them began; zero when none did
	wgPeersReadTime time.Time
}

// Printed, a proxy client names the proxy and nothing that opens it: neither its
// auth token nor a WireGuard key or secret. See fmt.Stringer.
func (self ProxyClient) String() string {
	return fmt.Sprintf("proxy client %s", self.ProxyId)
}

// See fmt.GoStringer.
func (self ProxyClient) GoString() string {
	return self.String()
}

// A WireGuard config. The answer that makes it has every field; a config
// without a secret also keeps them in the proxy's json, which the proxies list
// shows. Of a config with a secret the list shows the public fields only.
// The list's port is 0 when proxy.yml doesn't tell the port of the proxy's host
// (serverProxyConfigOfHost). Printed, it names its peer and no key that opens
// it.
type WgConfig struct {
	WgProxyPort      int        `json:"wg_proxy_port"`
	ClientPrivateKey string     `json:"client_private_key"`
	ClientPublicKey  string     `json:"client_public_key"`
	ProxyPublicKey   string     `json:"proxy_public_key"`
	ClientIpv4       netip.Addr `json:"client_ipv4"`
	Config           string     `json:"config"`
	// the shared secret, in the answer that makes the config and nowhere else
	PresharedKey WgSecret `json:"preshared_key,omitempty"`
	// the config has a shared secret
	HasPresharedKey bool `json:"has_preshared_key,omitempty"`
	// when the config before this one stops working, in the list
	PreviousExpireTime *time.Time `json:"previous_expire_time,omitempty"`
}

// See fmt.Stringer.
func (self WgConfig) String() string {
	return fmt.Sprintf("wg config of %s at %s", self.ClientPublicKey, self.ClientIpv4)
}

// See fmt.GoStringer.
func (self WgConfig) GoString() string {
	return self.String()
}

type CreateProxyClientOptions struct {
	HttpsRequireAuth bool
	// EnableSocks / EnableWg gate the Pro-only proxy features (pro.yml features).
	// When false the client is issued no SOCKS url / no WireGuard config, so it
	// never receives credentials for a feature its plan does not include. Callers
	// derive these from model.Pro().FeatureAllowed, which folds in the
	// enforce_features rollout switch.
	EnableSocks bool
	EnableWg    bool
	// WgPresharedKey, with EnableWg, gives the WireGuard config a shared
	// secret. WgPresharedKeyHosts are then the hosts the proxy may be placed
	// on: the blocks that set secrets (proxyWgSecretCreateHosts). With none the
	// create fails.
	WgPresharedKey      bool
	WgPresharedKeyHosts map[string]map[string]map[string]int
	// EnableOpenVpn gives the proxy an OpenVPN profile on the transport,
	// placed on one of OpenVpnHosts, the blocks that serve OpenVPN with the
	// issuer's trust (proxyOpenVpnCreatePlan)
	EnableOpenVpn    bool
	OpenVpnIssuer    *proxy.OpenVpnIssuer
	OpenVpnHosts     map[string]map[string]map[string]int
	OpenVpnTransport string
}

// The server's proxy config has no hosts (proxy.yml has no hosts block), so
// no proxy client can be created.
var errNoProxyHosts = errors.New("No proxy hosts available")

// Creates the proxy client in its own transaction, then wakes the proxy hosts
// of its block. auth-client writes the proxy client in the client's own
// transaction instead (see createProxyClientInTx).
func CreateProxyClient(
	ctx context.Context,
	proxyId server.Id,
	clientId server.Id,
	instanceId server.Id,
	opts CreateProxyClientOptions,
) (
	proxyClient *ProxyClient,
	returnErr error,
) {
	serverProxyConfig := LoadServerProxyConfig()
	proxyAliasHosts := LoadProxyAliasHosts()

	server.Tx(ctx, func(tx server.PgTx) {
		proxyClient, returnErr = createProxyClientInTx(
			ctx,
			tx,
			serverProxyConfig,
			proxyAliasHosts,
			proxyId,
			clientId,
			instanceId,
			opts,
		)
	})

	if returnErr == nil {
		publishProxyClient(ctx, proxyClient)

		// The API controller feeds a newly allocated WireGuard egress with the
		// canonical verify.yml settings. The taskworker periodically re-feeds
		// all live allocations with those same settings. This model layer must
		// not create an unkeyed default entry beside that keyed namespace.
	}

	return
}

// Writes the proxy client's rows in the caller's transaction: a random host
// and block, a free client ipv4 when wireguard is enabled, and the change row
// that the proxy hosts poll. A block with no free ipv4 panics with
// server.PgRetry, so the transaction retries with a new host, block and start.
// An error returns before anything is written. The caller publishes the proxy
// client after the commit (see publishProxyClient). proxyAliasHosts are the
// alias hosts of the vault's proxy_sizing.yml (LoadProxyAliasHosts).
func createProxyClientInTx(
	ctx context.Context,
	tx server.PgTx,
	serverProxyConfig ServerProxyConfig,
	proxyAliasHosts ProxyAliasHosts,
	proxyId server.Id,
	clientId server.Id,
	instanceId server.Id,
	opts CreateProxyClientOptions,
) (
	proxyClient *ProxyClient,
	returnErr error,
) {
	signedProxyId := SignProxyId(proxyId)

	hostBlockServicePorts := serverProxyConfig.Hosts
	if opts.EnableWg && opts.WgPresharedKey {
		// never a host that cannot set the secret
		hostBlockServicePorts = opts.WgPresharedKeyHosts
	}
	if opts.EnableOpenVpn {
		// never a host that does not serve OpenVPN
		hostBlockServicePorts = opts.OpenVpnHosts
	}
	hosts := slices.Collect(maps.Keys(hostBlockServicePorts))
	if len(hosts) == 0 {
		returnErr = errNoProxyHosts
		return
	}
	proxyHost := hosts[mathrand.IntN(len(hosts))]

	blockServicePorts := hostBlockServicePorts[proxyHost]

	blocks := slices.Collect(maps.Keys(blockServicePorts))
	block := blocks[mathrand.IntN(len(blocks))]

	servicePorts := blockServicePorts[block]

	socksProxyPort := servicePorts["socks"]
	httpProxyPort := servicePorts["http"]
	httpsProxyPort := servicePorts["https"]
	apiPort := servicePorts["api"]
	wgPort := servicePorts["wg"]

	// SOCKS is a Pro-only feature. A client whose plan does not include it is
	// issued no SOCKS url, so it never gets SOCKS credentials.
	socksProxyUrl := ""
	if opts.EnableSocks {
		socksProxyUrl = fmt.Sprintf("socks5h://%s:%d", proxyHost, socksProxyPort)
	} else {
		socksProxyPort = 0
	}

	httpProxyUrl := fmt.Sprintf(
		"http://%s:%d",
		proxyHost,
		httpProxyPort,
	)

	var httpsProxyUrl string
	if opts.HttpsRequireAuth {
		// use the encoded proxy id for the url, since the signed proxy id will be passed in auth
		httpsProxyUrl = fmt.Sprintf(
			"https://%s:%d",
			proxyHost,
			httpsProxyPort,
		)
	} else {
		httpsProxyUrl = fmt.Sprintf(
			"https://%s.%s:%d",
			strings.ToLower(signedProxyId),
			proxyHost,
			httpsProxyPort,
		)
	}

	apiBaseUrl := fmt.Sprintf(
		"https://api.%s:%d",
		proxyHost,
		apiPort,
	)

	proxyClient = &ProxyClient{
		CreateTime:     server.NowUtc(),
		ProxyId:        proxyId,
		ClientId:       clientId,
		InstanceId:     instanceId,
		SocksProxyUrl:  socksProxyUrl,
		HttpProxyUrl:   httpProxyUrl,
		HttpsProxyUrl:  httpsProxyUrl,
		ApiBaseUrl:     apiBaseUrl,
		AuthToken:      signedProxyId,
		ProxyHost:      proxyHost,
		Block:          block,
		HttpProxyPort:  httpProxyPort,
		HttpsProxyPort: httpsProxyPort,
		SocksProxyPort: socksProxyPort,
		ApiPort:        apiPort,
	}

	// set exactly for a config with a secret
	sealedPresharedKey := ""
	if opts.EnableWg {
		clientIpv4 := allocateProxyClientIpv4InTx(ctx, tx, serverProxyConfig, proxyAliasHosts, proxyHost, block)
		wgConfig, err := newProxyWgConfig(
			proxyHost,
			wgPort,
			serverProxyConfig.Wg.PublicKey,
			clientIpv4,
			opts.WgPresharedKey,
		)
		if err != nil {
			returnErr = err
			return
		}
		proxyClient.WgConfig = wgConfig
		if opts.WgPresharedKey {
			sealedPresharedKey, err = sealProxyWgSecret(proxyId, wgConfig.ClientPublicKey, wgConfig.PresharedKey)
			if err != nil {
				returnErr = err
				return
			}
		}
	}

	var clientIpv4 *int64
	var clientPublicKey *string
	if proxyClient.WgConfig != nil {
		b := Ipv4ToInt(proxyClient.WgConfig.ClientIpv4)
		clientIpv4 = &b
		clientPublicKey = &proxyClient.WgConfig.ClientPublicKey
	}

	proxyClientJson, err := proxyClientStoredJson(proxyClient)
	if err != nil {
		returnErr = err
		return
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO proxy_client (
			proxy_id,
			client_id,
			instance_id,
			proxy_host,
			block,
			client_ipv4,
			client_public_key,
			proxy_client_json
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`,
		proxyId,
		clientId,
		instanceId,
		proxyClient.ProxyHost,
		proxyClient.Block,
		clientIpv4,
		clientPublicKey,
		proxyClientJson,
	))

	if sealedPresharedKey != "" {
		insertProxyWgPeerInTx(
			ctx,
			tx,
			proxyId,
			proxyClient.ProxyHost,
			proxyClient.Block,
			proxyClient.WgConfig,
			sealedPresharedKey,
			proxyClient.CreateTime,
		)
	}

	if opts.EnableOpenVpn {
		profile, err := insertProxyOpenVpnProfileInTx(
			ctx,
			tx,
			opts.OpenVpnIssuer,
			proxyId,
			proxyClient.ProxyHost,
			proxyClient.Block,
			servicePorts[ProxyOpenVpnService],
			opts.OpenVpnTransport,
			proxyClient.CreateTime,
		)
		if err != nil {
			returnErr = err
			return
		}
		proxyClient.createdOpenVpnProfile = profile
	}

	proxyClient.ChangeId = insertProxyClientChangeInTx(ctx, tx, proxyClient.ProxyHost, proxyClient.Block, proxyId)
	proxyClient.setCreatedWgPeers()

	return
}

// The json a proxy client is stored as. A config with a shared secret is not in
// it: neither its secret nor its private key is kept, and a proxy host of an
// older release, which reads only the json, sees no peer to add.
func proxyClientStoredJson(proxyClient *ProxyClient) ([]byte, error) {
	stored := *proxyClient
	// a list's view, never stored
	stored.OpenVpnProfiles = nil
	if stored.WgConfig != nil && stored.WgConfig.HasPresharedKey {
		stored.WgConfig = nil
	}
	return json.Marshal(&stored)
}

func parseProxyClientJson(proxyClientJson string) (*ProxyClient, error) {
	var proxyClient ProxyClient
	if err := json.Unmarshal([]byte(proxyClientJson), &proxyClient); err != nil {
		return nil, err
	}
	return &proxyClient, nil
}

// Wakes the proxy hosts of the proxy client's block. The hosts also poll the
// change rows, so a lost wakeup only delays the proxy client until their next
// poll.
func publishProxyClient(ctx context.Context, proxyClient *ProxyClient) {
	server.Redis(ctx, func(r server.RedisClient) {
		r.SPublish(
			ctx,
			ProxyClientChannel(proxyClient.ProxyHost, proxyClient.Block),
			proxyClient.ProxyId.String(),
		)
	})
}

// GetProxyClientsSince reads the proxy clients of a (host, block) from its
// change rows at or after `changeId`: the set every proxy instance restores as
// WireGuard clients at startup (changeId 0), re-reads on every reconcile, and
// polls for new clients. Only proxies whose client is active are returned. A
// deactivated client is never reactivated (nothing sets network_client.active
// back to true, and auth requires it), so its proxy is dead for good, yet its
// proxy_client row stays until the hosted proxy reap deletes it; on Main on
// 2026-11-05 about 760k of the 823k configured WireGuard clients were such
// proxies. maxChangeId is the newest change read, delivered or not, so a
// caller moves past changes it can never deliver.
//
// Each change row is a primary-key range read of (proxy_host, block,
// change_id), joined by primary key to proxy_client and network_client.
func GetProxyClientsSince(
	ctx context.Context,
	proxyHost string,
	block string,
	changeId int64,
) (
	proxyClients map[server.Id]*ProxyClient,
	maxChangeId int64,
	returnErr error,
) {
	proxyClients = map[server.Id]*ProxyClient{}
	maxChangeId = changeId
	server.Db(ctx, func(conn server.PgConn) {
		readTime := server.NowUtc()
		result, err := conn.Query(
			ctx,
			`
			SELECT
				proxy_client_change.change_id,
				proxy_client_change.proxy_id,
				proxy_client.proxy_client_json,
				network_client.client_id IS NOT NULL AS active
			FROM proxy_client_change
			LEFT JOIN proxy_client ON
				proxy_client.proxy_id = proxy_client_change.proxy_id
			LEFT JOIN network_client ON
				network_client.client_id = proxy_client.client_id AND
				network_client.active
			WHERE
				proxy_client_change.proxy_host = $1 AND
				proxy_client_change.block = $2 AND
				$3 <= proxy_client_change.change_id
			`,
			proxyHost,
			block,
			changeId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var rowChangeId int64
				var proxyId server.Id
				var proxyClientJson *string
				var active bool
				server.Raise(result.Scan(&rowChangeId, &proxyId, &proxyClientJson, &active))
				maxChangeId = max(maxChangeId, rowChangeId)
				if proxyClientJson == nil || !active {
					// removed, or its client is deactivated: never deliverable
					continue
				}

				var proxyClient ProxyClient
				err := json.Unmarshal([]byte(*proxyClientJson), &proxyClient)
				if err == nil {
					proxyClients[proxyId] = &proxyClient
				} else {
					returnErr = errors.Join(returnErr, err)
				}
			}
		})
		// read after the clients, so a new config committed in between is the
		// one that counts
		if changeId <= 0 {
			setProxyClientWgPeers(proxyClients, loadBlockProxyWgPeersInConn(ctx, conn, proxyHost, block), readTime)
			setProxyClientOpenVpnProfiles(proxyClients, loadBlockProxyOpenVpnProfilesInConn(ctx, conn, proxyHost, block))
		} else {
			setProxyClientWgPeers(proxyClients, loadProxyWgPeersInConn(ctx, conn, true, slices.Collect(maps.Keys(proxyClients))), readTime)
			setProxyClientOpenVpnProfiles(proxyClients, loadProxyOpenVpnProfilesInConn(ctx, conn, slices.Collect(maps.Keys(proxyClients))))
		}
	})
	return
}

// GetActiveProxyTunnelClients reads the WireGuard and OpenVPN proxy clients of a
// (host, block): the rows with a client ipv4 or a profile whose client is
// active. A host serving an alias (ProxyAliasHosts) reads the alias's clients
// with it, instead of its change rows, which also hold every client without
// either. The read uses the (proxy_host, block, client_ipv4) unique index and
// the profiles' (proxy_host, block) index. maxChangeId is the (host, block)'s
// newest change from before the clients were read, 0 without one:
// GetProxyClientsSince from there has the changes the read may have missed. As
// in a host's reads of its own changes, one is left out: a change with a smaller
// id whose transaction was still open. The next read of all clients has it.
func GetActiveProxyTunnelClients(
	ctx context.Context,
	proxyHost string,
	block string,
) (
	proxyClients map[server.Id]*ProxyClient,
	maxChangeId int64,
	returnErr error,
) {
	proxyClients = map[server.Id]*ProxyClient{}
	server.Db(ctx, func(conn server.PgConn) {
		// the end of the primary key's (proxy_host, block) range
		result, err := conn.Query(
			ctx,
			`
			SELECT COALESCE(MAX(change_id), 0)
			FROM proxy_client_change
			WHERE proxy_host = $1 AND block = $2
			`,
			proxyHost,
			block,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&maxChangeId))
			}
		})

		readTime := server.NowUtc()
		result, err = conn.Query(
			ctx,
			`
			SELECT
				proxy_client.proxy_id,
				proxy_client.proxy_client_json
			FROM proxy_client
			INNER JOIN network_client ON
				network_client.client_id = proxy_client.client_id AND
				network_client.active
			WHERE
				proxy_client.proxy_host = $1 AND
				proxy_client.block = $2 AND
				proxy_client.client_ipv4 IS NOT NULL
			UNION ALL
			SELECT
				proxy_client.proxy_id,
				proxy_client.proxy_client_json
			FROM proxy_client
			INNER JOIN network_client ON
				network_client.client_id = proxy_client.client_id AND
				network_client.active
			WHERE
				proxy_client.proxy_id IN (
					SELECT proxy_client_openvpn_profile.proxy_id
					FROM proxy_client_openvpn_profile
					WHERE
						proxy_client_openvpn_profile.proxy_host = $1 AND
						proxy_client_openvpn_profile.block = $2
				)
			`,
			proxyHost,
			block,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var proxyClientJson string
				server.Raise(result.Scan(&proxyId, &proxyClientJson))

				var proxyClient ProxyClient
				err := json.Unmarshal([]byte(proxyClientJson), &proxyClient)
				if err == nil {
					proxyClients[proxyId] = &proxyClient
				} else {
					returnErr = errors.Join(returnErr, err)
				}
			}
		})
		setProxyClientWgPeers(proxyClients, loadBlockProxyWgPeersInConn(ctx, conn, proxyHost, block), readTime)
		setProxyClientOpenVpnProfiles(proxyClients, loadBlockProxyOpenVpnProfilesInConn(ctx, conn, proxyHost, block))
	})
	return
}

func GetProxyIdsSince(ctx context.Context, proxyHost string, block string, changeId int64) (proxyIds []server.Id, maxChangeId int64) {
	maxChangeId = changeId
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				change_id,
				proxy_id
			FROM proxy_client_change
			WHERE
				proxy_host = $1 AND
				block = $2 AND
				$3 <= change_id
			`,
			proxyHost,
			block,
			changeId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var changeId int64
				var proxyId server.Id
				server.Raise(result.Scan(&changeId, &proxyId))
				proxyIds = append(proxyIds, proxyId)
				maxChangeId = max(maxChangeId, changeId)
			}
		})
	})
	return
}

func GetProxyClient(ctx context.Context, proxyId server.Id) (proxyClient *ProxyClient, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		readTime := server.NowUtc()
		result, err := conn.Query(
			ctx,
			`
			SELECT
				proxy_client.proxy_client_json
			FROM proxy_client
			WHERE proxy_client.proxy_id = $1
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var proxyClientJson string
				server.Raise(result.Scan(&proxyClientJson))

				var proxyClient_ ProxyClient
				returnErr = json.Unmarshal([]byte(proxyClientJson), &proxyClient_)
				if returnErr == nil {
					proxyClient = &proxyClient_
				}
			}
		})
		if proxyClient != nil {
			setProxyClientWgPeers(
				map[server.Id]*ProxyClient{proxyId: proxyClient},
				loadProxyWgPeersInConn(ctx, conn, true, []server.Id{proxyId}),
				readTime,
			)
			setProxyClientOpenVpnProfiles(
				map[server.Id]*ProxyClient{proxyId: proxyClient},
				loadProxyOpenVpnProfilesInConn(ctx, conn, []server.Id{proxyId}),
			)
		}
	})
	return
}

func GetProxyClients(ctx context.Context, proxyIds ...server.Id) (proxyClients map[server.Id]*ProxyClient, returnErr error) {
	proxyClients = map[server.Id]*ProxyClient{}

	server.Tx(ctx, func(tx server.PgTx) {
		server.CreateTempTableInTx(ctx, tx, "temp_proxy_id(proxy_id uuid)", proxyIds...)

		result, err := tx.Query(
			ctx,
			`
			SELECT
				proxy_client.proxy_id,
				proxy_client.proxy_client_json
			FROM proxy_client
			INNER JOIN temp_proxy_id ON temp_proxy_id.proxy_id = proxy_client.proxy_id
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var proxyClientJson string
				server.Raise(result.Scan(&proxyId, &proxyClientJson))

				var proxyClient ProxyClient
				err := json.Unmarshal([]byte(proxyClientJson), &proxyClient)
				if err == nil {
					proxyClients[proxyId] = &proxyClient
				} else {
					returnErr = errors.Join(returnErr, err)
				}
			}
		})
	})
	return
}

func Ipv4ToInt(addr netip.Addr) int64 {
	return int64(binary.BigEndian.Uint32(addr.AsSlice()))
}

func IntToIpv4(ipv4 int64) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(ipv4))
	return netip.AddrFrom4(b)
}

// 10m per (host, block)
const ProxyClientIpv4Count = 10_000_000

// reset the entire table proxy_client_ipv4 with a randomized list of client ips that avoid popular subnets
// this generates `ProxyClientIpv4Count` ipv4s in a random order
func ResetProxyClientIpv4(ctx context.Context) {
	subnets := func(subnetStrs ...string) []netip.Prefix {
		var prefixes []netip.Prefix
		for _, subnetStr := range subnetStrs {
			prefix := netip.MustParsePrefix(subnetStr)
			prefixes = append(prefixes, prefix)
		}
		return prefixes
	}

	containsAny := func(prefixes []netip.Prefix, addr netip.Addr) bool {
		for _, prefix := range prefixes {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}

	ipv4Subnets := subnets(
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
	)

	commonIpv4Subnets := subnets(
		"192.168.1.0/24",
		"192.168.0.0/24",
		"10.0.0.0/24",
		"192.168.2.0/24",
		"192.168.100.0/24",
		"192.168.86.0/24",
		"192.168.4.0/22",
		"192.168.50.0/24",
		"192.168.68.0/24",
		"192.168.85.0/24",
		"192.168.178.0/24",
		"192.168.179.0/24",
		"192.168.88.0/24",
		"192.168.8.0/24",
		"192.168.31.0/24",
		"10.8.0.0/24",
		"10.6.0.0/24",
		"100.64.0.0/10",
		"172.17.0.0/16",
		"10.252.0.0/24",
		"172.16.0.0/16",
		"192.168.10.0/24",
		"192.168.11.0/24",
		"192.168.15.0/24",
		"192.168.123.0/24",
		"192.168.254.0/24",
		"10.1.1.0/24",
		"10.1.10.0/24",
		"10.90.90.0/24",
		"192.168.168.0/24",
		"192.168.99.0/24",
		"192.168.115.0/24",
		"10.74.0.0/24",
		"172.28.0.0/24",
		"192.168.201.0/24",
	)

	var addrs []netip.Addr
	for _, prefix := range ipv4Subnets {
		for addr := range connect.AddrsInPrefix(prefix) {
			if !containsAny(commonIpv4Subnets, addr) {
				addrs = append(addrs, addr)
			}
		}
	}

	mathrand.Shuffle(len(addrs), func(i int, j int) {
		addrs[i], addrs[j] = addrs[j], addrs[i]
	})

	if len(addrs) < ProxyClientIpv4Count {
		panic(fmt.Errorf("must have at least %d ipv4 addresses (found %d)", ProxyClientIpv4Count, len(addrs)))
	}

	addrs = addrs[:ProxyClientIpv4Count]

	server.Tx(ctx, func(tx server.PgTx) {
		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			batch.Queue(
				"DELETE FROM proxy_client_ipv4",
			)

			for i, addr := range addrs {
				if (i+1)%10000 == 0 {
					glog.Infof("[reset][%d/%d]%.2f%% queued\n", i+1, len(addrs), (100.0*float64(i+1))/float64(len(addrs)))
				}
				batch.Queue(
					`
					INSERT INTO proxy_client_ipv4 (
						sequence_id,
						client_ipv4
					)
					VALUES ($1, $2)
					`,
					i,
					Ipv4ToInt(addr),
				)
			}
		})
	})

	glog.Infof("[reset][%d/%d]done\n", len(addrs), len(addrs))
}

func ProxyClientChannel(proxyHost string, block string) string {
	return fmt.Sprintf("proxy_client_%s_%s", proxyHost, block)
}

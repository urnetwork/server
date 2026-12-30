//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M12-05 runs the compute block and existing API mounts on the world's
// Postgres, Redis and metadata clusters. The ledger has a controllable clock.
// Enrollment, service tokens and authorization retain wall time.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

const worldBlockComputeLedger = "compute"

// The compute-only additions to the services and stores the base World owns.
type computeLedgerWorld struct {
	*World
	clock    *sidecartest.FakeClock
	env      *core.Env
	redis    *computeLedgerRedis
	settings *computemodel.ComputeLedgerSettings
	origin   string
}

// The ledger tells its day by the Redis master's TIME (§16.4), which a case's clock does not move. A case that moves the
// clock across midnight sets followsClock, and TIME then answers that clock's time; every other command is Redis's own.
type computeLedgerRedis struct {
	operator.Redis
	clock        *sidecartest.FakeClock
	followsClock atomic.Bool
}

// Gives the ledger's scripts the world's time where they ask Redis for its own.
func (self *computeLedgerRedis) RunScript(ctx context.Context, script *operator.RedisScript, keys []string, args []string) (*operator.RedisReply, error) {
	if self.followsClock.Load() && strings.Contains(script.Source, computeLedgerRedisTime) {
		now := self.clock.Now().UnixMicro()
		script = &operator.RedisScript{Name: fmt.Sprintf("%s at %d", script.Name, now),
			Source: strings.ReplaceAll(script.Source, computeLedgerRedisTime, fmt.Sprintf("{'%d', '%d'}", now/1_000_000, now%1_000_000))}
	}
	return self.Redis.RunScript(ctx, script, keys, args)
}

const computeLedgerRedisTime = "redis.call('TIME')"

// The clock of the API, which asks the broker questions and takes its answers from Redis. Its time is the ledger's, which
// stands until the case moves it; a wait ends once that time has come, or once it has passed on the wall, since the
// broker answers in the time it takes.
type computeSellerClock struct {
	*sidecartest.FakeClock
}

func (self *computeSellerClock) After(timeout time.Duration) <-chan time.Time {
	fired := make(chan time.Time, 1)
	fire := sync.OnceFunc(func() { fired <- self.Now() })
	self.FakeClock.AfterFunc(timeout, fire)
	sidecar.RealClock{}.AfterFunc(timeout, fire)
	return fired
}

// The API's Redis. The broker dates its answers by a clock of its own, the wall's or one that the case moves, and the
// API's time is the ledger's: the API reads each answer at the ledger's time, as old as it is in Redis, as two computers
// whose clocks agree do.
type computeSellerRedis struct {
	operator.Redis
	clock *sidecartest.FakeClock
}

// What is left of a key's time in Redis, in milliseconds.
var computeSellerLeftScript = &operator.RedisScript{Name: "compute seller fixture's time left", Source: "return redis.call('PTTL', KEYS[1])"}

func (self *computeSellerRedis) Get(ctx context.Context, key string) ([]byte, bool, error) {
	value, found, err := self.Redis.Get(ctx, key)
	_, kind, _ := strings.Cut(computeservice.ComputeSalesRedisKey(sidecar.Id{}), "}")
	// the brokers' mark that one of them answers at all ends as an answer's key does, and holds none
	if err != nil || !found || !strings.HasSuffix(key, "}"+kind) || key == computeservice.ComputeSalesAnsweringRedisKey() {
		return value, found, err
	}
	answer := struct {
		AtMs    int64            `json:"at_ms"`
		UntilMs map[string]int64 `json:"until_ms"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&answer); err != nil {
		return nil, false, fmt.Errorf("the broker's answer on sales: %w", err)
	}
	left, err := self.Redis.RunScript(ctx, computeSellerLeftScript, []string{key}, nil)
	if err != nil || left.Integer <= 0 {
		// it ended meanwhile
		return nil, false, err
	}
	age := max(computeservice.DefaultComputeSalesSettings().ShowMaxAge.Milliseconds()-left.Integer, 0)
	ahead := self.clock.Now().UnixMilli() - age - answer.AtMs
	answer.AtMs += ahead
	for service := range answer.UntilMs {
		answer.UntilMs[service] += ahead
	}
	value, err = json.Marshal(&answer)
	return value, err == nil, err
}

// The process env of the API over host's stores, with a seller's waits.
func newComputeSellerEnv(host *sidecar.ServiceHost, clock *sidecartest.FakeClock) (*core.Env, error) {
	sellerHost := *host
	sellerHost.Clock = &computeSellerClock{FakeClock: clock}
	sellerHost.Redis = &computeSellerRedis{Redis: host.Redis, clock: clock}
	return core.NewProcessEnv("api", &sellerHost)
}

// Starts the broker through RunHost and wires the production API mounts to the
// same database and authorization log. T3's API fixture installs its own
// authorization consumers, so also install the API process's projection part
// to publish the cache that the compute API mounts consult.
func newComputeLedgerWorld(t testing.TB) *computeLedgerWorld {
	t.Helper()
	return newComputeLedgerWorldOnDomain(t, "")
}

// A case with a native HTTPS listener can name its authority as the domain.
func newComputeLedgerWorldOnDomain(t testing.TB, domain string) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.CaseClose = caseCloseRunning.Load()
	// what evs has yet to purge as it stops, over a minute's wait, is nothing a case here reads
	settings.EvsPurgeDrainTimeout = time.Second
	configureComputeLedgerWorld(settings, domain)
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute: %v", err)
	}
	return world
}

// Enables the ordinary compute routes before the shared World creates its API and devices.
func configureComputeLedgerWorld(settings *WorldSettings, domain string) {
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
	if settings.T3 == nil {
		settings.T3 = sidecart3.DefaultT3WorldSettings()
	}
	if settings.T3.Sidecar == nil {
		settings.T3.Sidecar = sidecart3.DefaultT3SidecarSettings()
	}
	if domain != "" {
		settings.T3.Domain = domain
		settings.T3.Sidecar.ApiOrigin = "https://api." + domain
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + domain
	}
	settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, worldBlockComputeLedger)
}

// Prepares the compute block on the shared World so its caller can choose which engine starts.
func attachComputeLedgerWorld(t testing.TB, world *World) *computeLedgerWorld {
	t.Helper()
	ready := false
	defer func() {
		if !ready {
			world.Close()
		}
	}()
	clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
	apiHost := sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres:      true,
		Blobs:         world.clusters(),
		Clock:         clock,
		ServiceTokens: world.t3.ServiceTokens(),
	})
	redis := &computeLedgerRedis{Redis: apiHost.Redis, clock: clock}
	apiHost.Redis = redis
	env, err := core.NewProcessEnv("api", apiHost)
	if err != nil {
		t.Fatal(err)
	}
	sellerEnv, err := newComputeSellerEnv(apiHost, clock)
	if err != nil {
		t.Fatal(err)
	}
	previousEnv := operator.GlobalEnv()
	operator.SetGlobalEnv(sellerEnv)
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(previousEnv) })

	// The projection and its signed log must use wall time like T3's clients.
	projectionHost := *apiHost
	projectionHost.Clock = sidecar.RealClock{}
	parts := controller.ApiRoutesInstallParts(&projectionHost, &controller.ApiRoutesInstallDeps{
		Clusters: func(context.Context) (sidecar.BlobStore, func(), error) {
			return world.clusters(), func() {}, nil
		},
	})
	for _, part := range parts {
		if part.Name == controller.InstallPartApiAuthorization {
			world.closes = append(world.closes, part.Install(world.t3.Context()))
			break
		}
	}
	if controller.ApiAuthorizationCache() == nil {
		t.Fatal("the API process did not install its authorization cache")
	}

	self := &computeLedgerWorld{World: world, clock: clock, env: env, redis: redis, settings: computemodel.DefaultComputeLedgerSettings()}
	apiOrigin := world.t3.Api().ServiceOrigin(worldBlockComputeLedger)
	parsed, err := url.Parse(apiOrigin)
	if err != nil {
		t.Fatal(err)
	}
	port := 443
	if text := parsed.Port(); text != "" {
		port, err = strconv.Atoi(text)
		if err != nil {
			t.Fatal(err)
		}
	}
	hosts := &sidecar.SidecarHostList{Hosts: []sidecar.SidecarHostListEntry{{
		Host:        parsed.Hostname(),
		Tcp:         port,
		Service:     sidecar.SidecarHostServiceCompute,
		Requirement: sidecar.SidecarHostWithCompute,
	}}}
	self.origin = hosts.ComputeUrl()
	if self.origin != apiOrigin {
		t.Fatalf("compute host list points to %q, want %q", self.origin, apiOrigin)
	}
	block := &worldBlock{world: world, name: worldBlockComputeLedger, service: worldBlockComputeLedger, run: self.runCompute}
	world.blocks = append(world.blocks, block)
	ready = true
	return self
}

// The compute block's settings, its server ended as the other blocks' are: without production's ten seconds in which a
// peer retires the connections it keeps, which every case would wait at its close.
func worldComputeHostSettings() *computehost.HostSettings {
	settings := computehost.DefaultHostSettings()
	settings.Run = defaultE2eHostsSettings().Run
	return settings
}

// Starts each broker run on the same stores with a fresh authorization cache.
func (self *computeLedgerWorld) runCompute(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockComputeLedger)
	if err != nil {
		return err
	}
	defer closeCache()
	return computehost.RunHost(ctx, worldComputeHostSettings(), worldComputeAdmissions(&computehost.HostDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Clusters:  self.clusters(),
		Env:       self.env,
		SecretFile: func(name string) ([]byte, error) {
			return nil, fmt.Errorf("%w: compute world did not supply %s", server.ErrResourceNotFound, name)
		},
		ServiceTokens:  self.t3.ServiceTokens(),
		StatusListener: listeners.status,
		WarpStatus:     &router.WarpStatusState{},
	}), 0)
}

// Points a device's broker client at the world's host table.
func (self *computeLedgerWorld) configureDevice(_ string, settings *sidecar.SidecarSettings) {
	settings.Infer.ComputeServiceUrl = self.origin
}

// Waits for the API's real projection cache to install the device's authorized
// log position before ledger requests run.
func (self *computeLedgerWorld) awaitApiProjection(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	self.awaitProjection(ctx, "API", controller.ApiAuthorizationCache(), device)
}

// Waits for a process's projection cache to install the device's authorized log position. A process that has not read
// the network yet answers its first request unavailable. The callback is armed before the read.
func (self *computeLedgerWorld) awaitProjection(ctx context.Context, process string, cache *sidecar.AclGateCache, device *sidecart3.T3Device) {
	self.t.Helper()
	networkId := device.Sidecar().Identity().NetworkId
	version := device.Follower().Client().Pin().GetVersion()
	installed := make(chan struct{}, 1)
	remove := cache.AddInstallCallback(func(id sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
		if id == networkId && version <= snapshot.Pin.GetVersion() {
			select {
			case installed <- struct{}{}:
			default:
			}
		}
	})
	defer remove()
	cache.Changed(networkId)
	for {
		snapshot, status := cache.State(networkId)
		if status == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() {
			return
		}
		select {
		case <-installed:
		case <-ctx.Done():
			self.t.Fatalf("%s projection for %s did not reach version %d from %d (%v): %v", process, networkId, version, computeLedgerSnapshotVersion(snapshot), status, ctx.Err())
		}
	}
}

// Reads the last installed generation for a failed projection wait.
func computeLedgerSnapshotVersion(snapshot *sidecar.AclGateSnapshot) uint64 {
	if snapshot == nil {
		return 0
	}
	return snapshot.Pin.GetVersion()
}

// Enrolls real devices and waits for API's projection to authorize them.
func (self *computeLedgerWorld) addNetwork(ctx context.Context, name string, devices int, configure func(string, *sidecar.SidecarSettings)) *WorldNetwork {
	self.t.Helper()
	network, err := self.AddNetwork(ctx, name, devices, configure)
	if err != nil {
		self.t.Fatal(err)
	}
	self.awaitApiProjection(ctx, network.Clients[len(network.Clients)-1])
	return network
}

// Gets the enrolled device's compute API client.
func (self *computeLedgerWorld) client(device *sidecart3.T3Device) *sidecar.ComputeClient {
	self.t.Helper()
	client, err := device.Sidecar().ComputeClient()
	if err != nil {
		self.t.Fatal(err)
	}
	return client
}

// The device's charges by operation, every page read.
func (self *computeLedgerWorld) chargesByOperation(ctx context.Context, device *sidecart3.T3Device) map[sidecar.Id]*sidecar.ComputeChargeRow {
	self.t.Helper()
	charges := map[sidecar.Id]*sidecar.ComputeChargeRow{}
	for cursor := ""; ; {
		page, err := self.client(device).Charges(ctx, cursor)
		if err != nil {
			self.t.Fatal(err)
		}
		for _, row := range page.Charges {
			if _, repeated := charges[row.Charge.ChargeId]; repeated {
				self.t.Fatalf("the operation %s was charged twice", row.Charge.ChargeId)
			}
			charges[row.Charge.ChargeId] = row.Charge
		}
		if page.NextCursor == "" {
			return charges
		}
		cursor = page.NextCursor
	}
}

// Sends a catalog request signed by the device. The broker's device client
// constructs its own HTTPS transport, so this sends the wire request through
// T3's existing loopback load balancer using the device's real credentials.
func (self *computeLedgerWorld) catalog(ctx context.Context, device *sidecart3.T3Device, audience string) (int, *protocol.InferCatalogAnswer) {
	self.t.Helper()
	origin := device.Settings.Infer.ComputeServiceUrl
	if origin != self.origin {
		self.t.Fatalf("the device's broker origin is %q, want %q", origin, self.origin)
	}
	target := origin + "/v1/catalog"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	if audience != "" {
		token, err := device.Sidecar().ServiceToken(ctx, self.t3.Api().ServiceOrigin(audience), nil)
		if err != nil {
			self.t.Fatalf("mint %s service token: %v", audience, err)
		}
		signer, err := device.Sidecar().DpopSigner()
		if err != nil {
			self.t.Fatal(err)
		}
		tokenDigest := sha256.Sum256([]byte(token))
		proof, err := signer(request.Method, target, base64.RawURLEncoding.EncodeToString(tokenDigest[:]))
		if err != nil {
			self.t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("DPoP", proof)
	}
	response, err := self.apiClient().Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	limit := sidecar.DefaultInferSettings().ComputeServiceAnswerMaxByteCount
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		self.t.Fatal(err)
	}
	if limit < len(body) {
		self.t.Fatalf("catalog response exceeds %d bytes", limit)
	}
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, nil
	}
	answer := &protocol.InferCatalogAnswer{}
	if err := proto.Unmarshal(body, answer); err != nil {
		self.t.Fatalf("decode compute catalog: %v", err)
	}
	return response.StatusCode, answer
}

// The broker serves the stored catalog to an enrolled device under the correct
// audience, and its normal API ledger mount answers to that same device.
func TestComputeWorldStartsTheComputeBlock(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		device := world.addNetwork(ctx, "compute-owner", 1, world.configureDevice).Owner()
		if _, err := device.Sidecar().ComputeServiceClient(); err != nil {
			t.Fatalf("configure the device's broker client: %v", err)
		}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		catalog := computeservice.NewComputeCatalogStore(db, nil)
		published := world.clock.Now()
		version := &computeservice.ComputeCatalogVersion{
			Version: 1, PublishedTime: published, ExposureTime: published,
			Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: published.UnixMilli()},
		}
		if err := catalog.Publish(ctx, version); err != nil {
			t.Fatalf("publish catalog fixture: %v", err)
		}
		for _, audience := range []string{"", WorldBlockEvs} {
			status, _ := world.catalog(ctx, device, audience)
			if status != http.StatusUnauthorized {
				t.Fatalf("catalog with audience %q returned %d, want 401", audience, status)
			}
		}
		status, answer := world.catalog(ctx, device, worldBlockComputeLedger)
		if status != http.StatusOK || answer.GetVersion() != version.Version || answer.GetPublishedMs() != published.UnixMilli() || answer.GetBrokerTimeMs() == 0 {
			t.Fatalf("catalog returned status %d and answer %v", status, answer)
		}
		balance, err := world.client(device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != 0 || balance.Version != 0 || !balance.MayBuy {
			t.Fatalf("enrolled owner's initial balance returned %+v, %v", balance, err)
		}
	})
}

// Requires a refusal from the real compute API, with the expected wire code.
func requireComputeRefusal(t testing.TB, err error, status int, code string) {
	t.Helper()
	var refused *sidecar.SidecarApiError
	if !errors.As(err, &refused) || refused.Status != status || refused.Code != code {
		t.Fatalf("compute API returned %v, want %d %s", err, status, code)
	}
}

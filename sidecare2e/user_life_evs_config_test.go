//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The private resources a stock EVS child needs to join LIFE-6's existing World.
package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/evshost"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/quotahost"
	"github.com/urnetwork/sidecar"
)

// sidecar.yml's format 2 line for a stock EVS binary, which may be of the time when a gate still opened the format to its
// networks. Today's reads purge and drop alone.
const life6EvsFormat2Line = "  format2: {enabled: true, percent: 100, purge: on, drop: on}"

// The authorization features that the older builds of LIFE-6 implement at most: the pinned EVS revisions and each `ur`.
// None of them can judge the log of a network that has another one on: such an evs answers it 503.
const life6OlderAuthFeatures = sidecar.AuthFeatureAgentRepos | sidecar.AuthFeatureComputePolicy | sidecar.AuthFeatureListeners |
	sidecar.AuthFeatureEnclaves | sidecar.AuthFeatureImplicitTagOwners

// Has what this process starts until the test's end, its devices and its services, implement no feature that came after
// the older builds. A feature goes on only once every service knows it (DESIGN-COMPUTE §16.6), so a network that such
// builds serve was made without the later ones. Before the world's settings, which say what the services implement.
func useLife6OlderAuthFeatures(t testing.TB) {
	t.Helper()
	t.Cleanup(sidecar.RemoveAuthFeaturesImplementedForTest(sidecar.AuthFeaturesImplemented() &^ life6OlderAuthFeatures))
}

type life6EvsProcessFixture struct {
	home         string
	env          []string
	quotaUrl     string
	quotaStartup *life6EvsQuotaStartup
	clockAddress string
}

// Writes one private boot profile for all three stock EVS processes. The World still owns and cleans its stores.
func newLife6EvsProcessFixture(ctx context.Context, t testing.TB, world *World, clusters []*server.FileClusterConfig) *life6EvsProcessFixture {
	t.Helper()
	home := t.TempDir()
	vault, config, site := filepath.Join(home, "vault"), filepath.Join(home, "config"), filepath.Join(home, "site")
	for _, directory := range []string{vault, config, site} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(directory, filename string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, filename), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jsonBytes := func(value any) []byte {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}

	redis, err := server.Vault.SimpleResource(server.DefaultRedisVaultResourceName)
	if err != nil {
		t.Fatal(err)
	}
	redisDb := server.RedisDb()
	redisAddress, err := netip.ParseAddrPort(redis.RequireString("authority"))
	if err != nil || !redisAddress.Addr().IsLoopback() || redis.RequireInt("db") != redisDb || redisDb <= 0 || redis.RequireBool("cluster") {
		t.Fatal("the EVS child must use the World's leased private Redis database")
	}
	redisGuardEnv := life6EvsRedisGuardEnv(t, redisAddress)
	// Independently obtain a real acknowledgement for the same family on the lease the child will use.
	pattern := fmt.Sprintf("__keyspace@%d__:%s", redisDb, sidecar.AclVersionKeyPattern)
	_, _, unsubscribe, err := server.SubscribeKeyEventsWithSettings(ctx, server.DefaultRedisKeyEventSubscriptionSettings(), pattern)
	if err != nil {
		t.Fatal("the World's private Redis did not acknowledge its ACL version subscription")
	}
	unsubscribe()
	t.Log("The World's private Redis acknowledged its ACL version subscription.")
	redisBytes, err := redis.BytesE()
	if err != nil {
		t.Fatal(err)
	}
	write(vault, server.DefaultRedisVaultResourceName, redisBytes)

	redisPool, err := server.Config.SimpleResource("redis.yml")
	if err != nil {
		t.Fatal(err)
	}
	write(config, "redis.yml", []byte(fmt.Sprintf("min_connections: %d\nmax_connections: %d\n",
		redisPool.RequireInt("min_connections"), redisPool.RequireInt("max_connections"))))

	clusterConfig := map[string]map[string]any{}
	for _, cluster := range clusters {
		if cluster == nil || !strings.HasPrefix(cluster.Bucket, "sidecar-t3-") || len(cluster.Endpoints) != 1 {
			t.Fatal("the EVS child must use the World's owned local buckets")
		}
		address, err := netip.ParseAddrPort(cluster.Endpoints[0])
		if err != nil || !address.Addr().IsLoopback() {
			t.Fatal("the EVS child's cluster endpoint is outside the private stack")
		}
		clusterConfig[cluster.ClusterId] = map[string]any{
			"kind": cluster.Kind, "first": cluster.First, "endpoints": cluster.Endpoints,
			"access_key": cluster.AccessKey, "secret_key": cluster.SecretKey,
			"bucket": cluster.Bucket, "tls": cluster.Tls, "region": cluster.Region,
		}
		blob, err := world.T3().Host().Blobs.Cluster(cluster.ClusterId)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := blob.PutIfNoneMatch(ctx, "sentinel/_", []byte("private EVS rollout sentinel"), nil); err != nil {
			t.Fatalf("provision the readiness sentinel in the test bucket: %v", err)
		}
	}
	clusterBytes := jsonBytes(map[string]any{"clusters": clusterConfig})
	if parsed, err := server.ParseFileClusterConfigs(clusterBytes); err != nil || len(parsed) != 2 {
		t.Fatal("the EVS child needs the World's valid metadata and segment bucket config")
	}
	write(vault, "file-clusters-"+evshost.HostFileClustersService+".yml", clusterBytes)

	issuer := world.T3().Api().Settings().AuthOrigin
	if issuer == "" {
		issuer = world.apiOrigin()
	}
	publicKeys := oauth.PublicJwks(oauth.SignerKeySetService).Keys
	if issuer == "" || len(publicKeys) == 0 {
		t.Fatal("the World's signed service-token verifier has no public keys")
	}
	write(vault, oauth.ServiceJwksResourceName, jsonBytes(&oauth.PublicJwksDocument{Issuer: issuer, Keys: publicKeys}))
	receiptKey := make([]byte, 32)
	if _, err := rand.Read(receiptKey); err != nil {
		t.Fatal(err)
	}
	write(vault, evshost.HostReceiptKeysFileName, jsonBytes(map[string]any{
		"keys": []map[string]any{{"key_id": 1, "key": receiptKey, "issue_from_ms": time.Now().Add(-time.Hour).UnixMilli()}},
	}))
	bearer := world.bearer(server.InternalGateCallerEvs)
	if bearer == "" {
		t.Fatal("the private quota API has no EVS credential")
	}
	write(vault, server.InternalGateCredentialFileName(server.InternalGateCallerEvs), []byte("current: "+bearer+"\n"))

	write(config, evshost.BlockConfigFileName, []byte(fmt.Sprintf("instance_format: %d\n", sidecar.EvsRepoFormat2)))
	write(config, "sidecar.yml", []byte(worldSidecarYaml(
		world.urnetworkEdge, world.Settings().Push, world.Settings().AclContractGate, append(slices.Clone(world.Settings().SidecarYamlLines), life6EvsFormat2Line),
	)(nil)))
	api, err := url.Parse(world.apiOrigin())
	if err != nil || api.Scheme != "https" {
		t.Fatal("the World's internal API has no authenticated namespace")
	}
	domain, ok := strings.CutPrefix(api.Hostname(), "api.")
	if !ok || domain != "sidecart3.example" {
		t.Fatal("the EVS child needs the World's reserved fixture domain")
	}
	quotaStartup := &life6EvsQuotaStartup{}
	return &life6EvsProcessFixture{
		home:         home,
		quotaUrl:     startLife6EvsQuota(t, world, api, quotaStartup),
		quotaStartup: quotaStartup,
		clockAddress: startLife6EvsClock(t),
		env: append([]string{
			"PATH=/usr/bin:/bin", "WARP_HOME=" + home, "WARP_VAULT_HOME=" + vault,
			"WARP_CONFIG_HOME=" + config, "WARP_SITE_HOME=" + site, "WARP_ENV=local",
			"WARP_DOMAIN=" + domain, "WARP_SERVICE=evs", "WARP_BLOCK=evs-1", "WARP_HOST_IPV4=127.0.0.1",
		}, redisGuardEnv...),
	}
}

// Carries the test-env.sh launcher's existing Redis attestation through the stock child's explicit environment.
func life6EvsRedisGuardEnv(t testing.TB, redisAddress netip.AddrPort) []string {
	t.Helper()
	root := os.Getenv("WARP_TEST_ENV_PORTABLE_ROOT")
	usePortable := os.Getenv("WARP_TEST_ENV_USE_PORTABLE_RESOURCES")
	allowUnmanaged := os.Getenv("WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES")
	redisAuthority := os.Getenv("WARP_TEST_ENV_PORTABLE_REDIS_AUTHORITY")
	attestedEndpoints := strings.Split(os.Getenv("WARP_TEST_ENV_ATTESTED_ADDRS"), ",")
	redisIndex := slices.Index(attestedEndpoints, redisAddress.String())
	if !filepath.IsAbs(root) || usePortable != "1" || allowUnmanaged != "1" ||
		redisAuthority != redisAddress.String() || server.Testing_LoopbackTunnelPort(redisAddress.Port()) || redisIndex < 0 {
		t.Fatal("the EVS child needs the private launcher's attested Redis endpoint")
	}
	return []string{
		"WARP_TEST_ENV_PORTABLE_ROOT=" + root,
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES=" + usePortable,
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES=" + allowUnmanaged,
		"WARP_TEST_ENV_ATTESTED_ADDRS=" + attestedEndpoints[redisIndex],
	}
}

// Exposes only the existing private internal gate over loopback for the stock quota client.
func startLife6EvsQuota(t testing.TB, world *World, api *url.URL, startup *life6EvsQuotaStartup) string {
	t.Helper()
	transport := world.apiClient().Transport
	quotaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, server.InternalGatePathPrefix) {
			http.NotFound(w, r)
			return
		}
		request := r.Clone(r.Context())
		request.RequestURI = ""
		request.URL.Scheme, request.URL.Host, request.Host = api.Scheme, api.Host, api.Host
		status := http.StatusBadGateway
		if r.Method == http.MethodGet && r.URL.Path == quotahost.QuotaApiOverLimitPath {
			startup.requested()
			defer func() { startup.record(status) }()
		}
		reply, err := transport.RoundTrip(request)
		if err != nil {
			http.Error(w, "private internal gate unavailable", http.StatusBadGateway)
			return
		}
		defer reply.Body.Close()
		status = reply.StatusCode
		for name, values := range reply.Header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(reply.StatusCode)
		_, _ = io.Copy(w, reply.Body)
	}))
	t.Cleanup(quotaServer.Close)
	return quotaServer.URL
}

// The native chrony check talks UDP to the same wall clock, as the private T3 file-cluster clock does.
func startLife6EvsClock(t testing.TB) string {
	t.Helper()
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		socket.Close()
		<-done
	})
	timestamp := func(now time.Time) uint64 {
		return uint64(now.Unix()+2208988800)<<32 | (uint64(now.Nanosecond())<<32)/uint64(time.Second)
	}
	go func() {
		defer close(done)
		var request [128]byte
		for {
			size, peer, err := socket.ReadFrom(request[:])
			if err != nil {
				return
			}
			if size != 48 || request[0]&0x3f != 4<<3|3 {
				continue
			}
			received := timestamp(time.Now())
			var reply [48]byte
			reply[0], reply[1] = 4<<3|4, 2
			copy(reply[12:16], "T3T3")
			binary.BigEndian.PutUint64(reply[16:24], received)
			copy(reply[24:32], request[40:48])
			binary.BigEndian.PutUint64(reply[32:40], received)
			binary.BigEndian.PutUint64(reply[40:48], timestamp(time.Now()))
			_, _ = socket.WriteTo(reply[:], peer)
		}
	}()
	return socket.LocalAddr().String()
}

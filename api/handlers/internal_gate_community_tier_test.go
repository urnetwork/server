package handlers

// The gate hosts' tier fact beside api's local_store marker (owner decision of 2026-12-08; storage-community-gates,
// D-ACL-26, §8.9), end to end over api's real internal routes with Community's rule on: sockets' source as its block
// builds it (socketshost.HostDeps.SetGateApiSources), its tier read through the block's quota from api's limits route
// (quotahost.NewBlockQuota, model.NetworkQuotaLimits), as smtpedge's is. connect's and dns's read it from
// Postgres (model.AclGateCommunityTier); their own tests hold their sources to it. Pro without a compute plan keeps
// its own storage as Community does (§11.13.1), so its load ends the same way.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/quotahost"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/socketshost"
)

// One load the cache reported.
type internalGateCommunityTierLoad struct {
	networkId sidecar.Id
	pin       *bridge.AuthPin
	err       error
}

// The sockets block's own sources over the world's api (HostDeps.SetGateApiSources), its tier read through the block's
// quota from api's limits route on the sockets bearer.
func newInternalGateTestSocketsDeps(tb testing.TB, world *internalGateTestWorld) *socketshost.HostDeps {
	tb.Helper()
	bearer := world.bearers[server.InternalGateCallerSockets]
	digest := sha256.Sum256([]byte(bearer))
	caller := string(server.InternalGateCallerSockets)
	verifier, err := server.NewInternalGateVerifier([]byte(caller + ": {class: " + caller + ", sha256: [" + hex.EncodeToString(digest[:]) + "]}\n"))
	if err != nil {
		tb.Fatal(err)
	}
	quotaApi := httptest.NewServer(router.NewRouter(world.ctx, NewQuotaServiceHandlers(nil, &QuotaServiceDeps{Verifier: verifier}).Routes()))
	tb.Cleanup(quotaApi.Close)
	tb.Cleanup(server.Vault.PushSimpleResource(server.InternalGateCredentialFileName(server.InternalGateCallerSockets), []byte("current: "+bearer+"\n")))
	quota, err := quotahost.NewBlockQuota(world.ctx, server.InternalGateCallerSockets, quotaApi.URL, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { quota.Drain(context.Background()) })
	deps := &socketshost.HostDeps{Quota: quota}
	if err := deps.SetGateApiSources(world.server.URL, bearer, nil, 1<<20); err != nil {
		tb.Fatal(err)
	}
	return deps
}

// A Community network's gate load ends as a local store, where api's marker failed every load before: api answers
// the marker for it, and the limits the block's quota reads say it keeps its own storage. So does a new Pro network's,
// whose devices hold its log. A compute plan's network, whose log api holds, loads to its tip as before. With no quota
// to read the limits the marker fails the load, the closed direction.
func TestGateHostReadsACommunityNetworkAsALocalStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		world := newInternalGateTestWorld(t, 2, 2)
		tb.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
		// the world's log is at api, in its own store
		tb.Cleanup(model.Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return networkId == world.networkId, nil
		}))
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             world.networkId,
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: model.Gib,
			BalanceByteCount:      model.Gib,
			NetRevenue:            model.UsdToNanoCents(5),
			Paid:                  true,
			Pro:                   true,
		})
		model.Testing_SetNetworkComputePlan(ctx, world.networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
		communityId := sidecar.Id(server.NewId())
		proId := sidecar.Id(server.NewId())
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             server.Id(proId),
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: model.Gib,
			BalanceByteCount:      model.Gib,
			Pro:                   true,
		})
		requireTier := func(networkId server.Id, tier model.NetworkTier) {
			t.Helper()
			if got := model.NetworkTierOfFresh(ctx, networkId); got != tier {
				t.Fatalf("%s's tier is %s, want %s", networkId, got, tier)
			}
		}
		requireTier(world.networkId, model.NetworkTierPro)
		requireTier(server.Id(communityId), model.NetworkTierFree)
		requireTier(server.Id(proId), model.NetworkTierPro)

		deps := newInternalGateTestSocketsDeps(tb, world)

		loads := make(chan internalGateCommunityTierLoad, 64)
		gateSettings := sidecar.DefaultAclGateSettings()
		gateSettings.PollInterval = 0
		gateSettings.FailureBackoff = 0
		gateSettings.Log = sidecar.NewNoopLogger()
		gateSettings.OnLoad = func(networkId sidecar.Id, pin *bridge.AuthPin, err error) {
			select {
			case loads <- internalGateCommunityTierLoad{networkId: networkId, pin: pin, err: err}:
			default:
			}
		}
		load := func(cache *sidecar.AclGateCache, networkId sidecar.Id) internalGateCommunityTierLoad {
			t.Helper()
			cache.Changed(networkId)
			deadline := time.After(time.Minute)
			for {
				select {
				case load := <-loads:
					if load.networkId == networkId {
						return load
					}
				case <-deadline:
					t.Fatalf("the cache never loaded %s", networkId)
				}
			}
		}

		cache := sidecar.NewAclGateCache(world.ctx, deps.Source, world.world.Clock(), gateSettings)
		defer cache.Close()
		ownNetworks := map[string]sidecar.Id{"Community": communityId}
		if server.SidecarMgC1Linked() {
			ownNetworks["new Pro"] = proId
		}
		for name, networkId := range ownNetworks {
			if own := load(cache, networkId); own.err != nil || own.pin != nil {
				t.Fatalf("the %s network's load: %v, %v", name, own.err, own.pin)
			}
			if snapshot, status := cache.State(networkId); status != sidecar.AclGateLocalStore || snapshot != nil {
				t.Fatalf("the %s network's state: %v", name, status)
			}
		}
		hosted := load(cache, sidecar.Id(world.networkId))
		if hosted.err != nil || hosted.pin == nil || hosted.pin.GetVersion() != world.tip.GetVersion() || !bytes.Equal(hosted.pin.GetChain(), world.tip.GetChain()) {
			t.Fatalf("the compute plan's network's load: %v, %v", hosted.err, hosted.pin)
		}
		if snapshot, status := cache.State(sidecar.Id(world.networkId)); status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil {
			t.Fatalf("the compute plan's network's state: %v", status)
		}
		cache.CloseAndWait()

		// the tier read at each marker: with no quota there is none, and the marker fails the load
		deps.Quota = nil
		closed := sidecar.NewAclGateCache(world.ctx, deps.Source, world.world.Clock(), gateSettings)
		defer closed.Close()
		if unread := load(closed, communityId); unread.err == nil {
			t.Fatal("a marker no tier read confirms loaded")
		}
		if _, status := closed.State(communityId); status == sidecar.AclGateLocalStore {
			t.Fatal("a marker no tier read confirms answered a local store")
		}
	})
}

package handlers

// The gate hosts' tier fact beside api's local_store marker (owner decision of 2026-12-08; storage-community-gates,
// D-ACL-26, §8.9), end to end over api's real internal routes with Community's rule on: sockets' source as its block
// builds it (socketshost.HostDeps.SetGateApiSources), its tier read through the block's quota from api's limits route
// (quotahost.NewBlockQuota, model.NetworkQuotaLimits), as smtpedge's is. connect's and dns's read the tier from
// Postgres (model.AclGateCommunityTier); their own tests hold their sources to it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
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

// A Community network's gate load ends as a local store, where api's marker failed every load before: api answers
// the marker for it, and the tier the block's quota reads says Community. So does the load of a Pro network whose store
// is its own devices' (owner, 2026-12-22), its limits saying log_local. A Pro network whose log api holds loads
// to its tip as before. With no quota to read the tier the marker fails the load, the closed direction.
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
		communityId, localProId := sidecar.Id(server.NewId()), sidecar.Id(server.NewId())
		for _, networkId := range []server.Id{world.networkId, server.Id(localProId)} {
			model.AddTransferBalance(ctx, &model.TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(-time.Hour),
				EndTime:               now.Add(30 * 24 * time.Hour),
				StartBalanceByteCount: model.Gib,
				BalanceByteCount:      model.Gib,
				NetRevenue:            model.UsdToNanoCents(5),
				Paid:                  true,
				Pro:                   true,
			})
		}
		requireTier := func(networkId server.Id, tier model.NetworkTier) {
			t.Helper()
			if got := model.NetworkTierOfFresh(ctx, networkId); got != tier {
				t.Fatalf("%s's tier is %s, want %s", networkId, got, tier)
			}
		}
		requireTier(world.networkId, model.NetworkTierPro)
		requireTier(server.Id(localProId), model.NetworkTierPro)
		requireTier(server.Id(communityId), model.NetworkTierFree)

		// api's limits route on the sockets bearer, which the block's quota reads
		bearer := world.bearers[server.InternalGateCallerSockets]
		digest := sha256.Sum256([]byte(bearer))
		caller := string(server.InternalGateCallerSockets)
		verifier, err := server.NewInternalGateVerifier([]byte(caller + ": {class: " + caller + ", sha256: [" + hex.EncodeToString(digest[:]) + "]}\n"))
		if err != nil {
			t.Fatal(err)
		}
		quotaApi := httptest.NewServer(router.NewRouter(world.ctx, NewQuotaServiceHandlers(nil, &QuotaServiceDeps{Verifier: verifier}).Routes()))
		tb.Cleanup(quotaApi.Close)
		tb.Cleanup(server.Vault.PushSimpleResource(server.InternalGateCredentialFileName(server.InternalGateCallerSockets), []byte("current: "+bearer+"\n")))
		quota, err := quotahost.NewBlockQuota(world.ctx, server.InternalGateCallerSockets, quotaApi.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer quota.Drain(context.Background())
		deps := &socketshost.HostDeps{Quota: quota}
		if err := deps.SetGateApiSources(world.server.URL, bearer, nil, 1<<20); err != nil {
			t.Fatal(err)
		}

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
		if community := load(cache, communityId); community.err != nil || community.pin != nil {
			t.Fatalf("the Community network's load: %v, %v", community.err, community.pin)
		}
		if snapshot, status := cache.State(communityId); status != sidecar.AclGateLocalStore || snapshot != nil {
			t.Fatalf("the Community network's state: %v", status)
		}
		// a Pro network whose store is its own devices' reads the same, by its limits' log_local
		if model.GetNetworkStoragePlan(ctx, server.Id(localProId)).PlanRules {
			if localPro := load(cache, localProId); localPro.err != nil || localPro.pin != nil {
				t.Fatalf("the load of the Pro network whose store is its own devices': %v, %v", localPro.err, localPro.pin)
			}
			if snapshot, status := cache.State(localProId); status != sidecar.AclGateLocalStore || snapshot != nil {
				t.Fatalf("the state of the Pro network whose store is its own devices': %v", status)
			}
		}
		pro := load(cache, sidecar.Id(world.networkId))
		if pro.err != nil || pro.pin == nil || pro.pin.GetVersion() != world.tip.GetVersion() || !bytes.Equal(pro.pin.GetChain(), world.tip.GetChain()) {
			t.Fatalf("the Pro network's load: %v, %v", pro.err, pro.pin)
		}
		if snapshot, status := cache.State(sidecar.Id(world.networkId)); status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil {
			t.Fatalf("the Pro network's state: %v", status)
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

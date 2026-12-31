package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The listen facts carry §20.7's tls_endpoints, which a Community network's live tls/ names are counted against at
// ValidateListen (D-TLS-16, D-SOCK-19; storage-community-tls): no limit while the limits ship dark; enforced, the
// grant activation check's own reading, the lower of the tier's and what the standing allows, probation's one where
// no standing read is installed; and a standing that cannot be read fails the facts, so the listen is unavailable and
// never passed uncounted. Pro without a compute plan keeps its own storage too, so its facts carry its own tier's count
// beside its tier, which the sockets service holds its publishes' lifetime to. With a compute plan its log is at api and
// its endpoints are counted at grant activation, so its facts carry none and never read the standing for it. In a binary
// that links no compute plans every Pro network's log is at api, and its facts are those.
func TestTlsCommunityListenFactsCarryTlsEndpoints(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "tlsfacts"+networkId.String(), server.NewId())
		testDnsScopeSource(t, networkId)
		t.Cleanup(Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 3}))
		endpoints := func() (int64, error) {
			facts, err := GetTlsListenFacts(ctx, networkId, server.NowUtc())
			if err != nil {
				return 0, err
			}
			if facts.Tier != string(NetworkTierFree) {
				t.Fatalf("the network's tier is %s", facts.Tier)
			}
			return facts.TlsEndpoints, nil
		}

		restore := Testing_SetEnforceSidecarLimits(false)
		limit, err := endpoints()
		restore()
		if err != nil || limit != -1 {
			t.Fatalf("dark limits: %d, %v; want no limit", limit, err)
		}

		t.Cleanup(Testing_SetEnforceSidecarLimits(true))
		restore = Testing_SetTlsEndpointStandingLimit(nil)
		limit, err = endpoints()
		restore()
		if err != nil || limit != 1 {
			t.Fatalf("no standing read: %d, %v; want probation's 1", limit, err)
		}

		standing := int64(-1)
		standingErr := error(nil)
		t.Cleanup(Testing_SetTlsEndpointStandingLimit(func(ctx context.Context, id server.Id) (int64, error) {
			if id != networkId {
				return 0, errors.New("another network's standing was read")
			}
			return standing, standingErr
		}))
		if limit, err := endpoints(); err != nil || limit != 3 {
			t.Fatalf("a standing with no cap: %d, %v; want the tier's 3", limit, err)
		}
		standing = 1
		if limit, err := endpoints(); err != nil || limit != 1 {
			t.Fatalf("a standing of 1: %d, %v", limit, err)
		}
		standing = 20
		if limit, err := endpoints(); err != nil || limit != 3 {
			t.Fatalf("a standing past the tier's: %d, %v; want the tier's 3", limit, err)
		}
		standingErr = errors.New("the standing could not be read")
		if _, err := endpoints(); !errors.Is(err, standingErr) {
			t.Fatalf("a standing read that fails: %v", err)
		}

		// the same network at Pro, which keeps its own storage: its own tier's count, and its standing read still failing
		t.Cleanup(Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 20}))
		now := server.NowUtc()
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:             networkId,
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: 10 * Tib,
			BalanceByteCount:      10 * Tib,
			NetRevenue:            UsdToNanoCents(5),
			Pro:                   true,
		})
		networkDowngradeGraceSnapshotLocal.forget(networkId)
		if tier := NetworkTierOfFresh(ctx, networkId); tier != NetworkTierPro {
			t.Fatalf("the network's tier is %s", tier)
		}
		if networkStoragePlanRulesLinked() {
			if _, err := GetTlsListenFacts(ctx, networkId, now); !errors.Is(err, standingErr) {
				t.Fatalf("at Pro a standing read that fails: %v", err)
			}
			standing, standingErr = -1, nil
			testDnsScopeSourceUnread(t, ctx)
			facts, err := GetTlsListenFacts(ctx, networkId, now)
			if err != nil || facts.Tier != string(NetworkTierPro) || facts.TlsEndpoints != 20 || !facts.ScopeLabelsLocal {
				t.Fatalf("at Pro with its own storage the facts answered %+v, %v; want Pro's 20 and labels kept elsewhere", facts, err)
			}
		}

		// with a compute plan, or on Pro where there is none, and its log here, its standing read failing again
		defer Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) { return true, nil })()
		testDnsScopeSource(t, networkId)
		standingErr = errors.New("the standing could not be read")
		Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
		facts, err := GetTlsListenFacts(ctx, networkId, now)
		if err != nil || facts.Tier != string(NetworkTierPro) || facts.TlsEndpoints != -1 || facts.ScopeLabelsLocal {
			t.Fatalf("with its log at api the facts answered %+v, %v; want no limit and no standing read", facts, err)
		}
	})
}

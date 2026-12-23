//go:build sidecar_pending

package model

// model.NetworkLogLocal (storage-log-adopt-server; owner decision 816; question storage-plan-upgrade-before-adoption):
// off by its switch every log is api's; on, a free network's log is local, in a grace while network_acl_head stands,
// and a paid network's is local while api holds no entry 0 and a sidecar enrolled while it was Community. By plan:
// network_log_local_plan_test.go.

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

func testNetworkLogLocalSidecar(t testing.TB, ctx context.Context, networkId server.Id, createTime time.Time) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, $4, 'active', $5)
			`,
			server.NewId(),
			networkId,
			bridge.TestSigningKey("network log local").PublicKey(),
			SidecarIdentityAlgDouble,
			createTime,
		))
	})
}

func testNetworkLogLocalPro(ctx context.Context, networkId server.Id, startTime time.Time, endTime time.Time) {
	AddTransferBalance(ctx, &TransferBalance{
		NetworkId:             networkId,
		StartTime:             startTime,
		EndTime:               endTime,
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
}

func TestNetworkLogLocal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		hasGenesis := map[server.Id]bool{}
		defer Testing_SetNetworkLogHasGenesis(func(_ context.Context, networkId server.Id) (bool, error) {
			return hasGenesis[networkId], nil
		})()

		free := server.NewId()
		Testing_CreateNetwork(ctx, free, "log-local-free", server.NewId())
		testNetworkLogLocalSidecar(t, ctx, free, now.Add(-time.Hour))

		// off, every log is api's
		local, inGrace, err := NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, false)
		connect.AssertEqual(t, inGrace, false)
		connect.AssertEqual(t, ConfigLogAppendLocalCheck(ctx, free), nil)
		connect.AssertEqual(t, ConfigLogBaseOneLocalCheck(ctx, free), nil)

		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()

		// a free network: local, outside a grace until a head stands
		local, inGrace, err = NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, true)
		connect.AssertEqual(t, inGrace, false)
		if refusal := ConfigLogReadLocalCheck(ctx, free); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Fatalf("a free network's read outside a grace: %v", refusal)
		}
		chain := sha256.Sum256([]byte("head"))
		if _, err := AdvanceNetworkAclHead(ctx, free, 3, chain[:], false); err != nil {
			t.Fatal(err)
		}
		local, inGrace, err = NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, true)
		connect.AssertEqual(t, inGrace, true)
		connect.AssertEqual(t, ConfigLogReadLocalCheck(ctx, free), nil)
		if refusal := ConfigLogAppendLocalCheck(ctx, free); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Fatalf("a free network's append in its grace: %v", refusal)
		}

		// a paid network whose sidecar enrolled while it was Community: local until entry 0 lands at api
		upgraded := server.NewId()
		Testing_CreateNetwork(ctx, upgraded, "log-local-upgraded", server.NewId())
		testNetworkLogLocalSidecar(t, ctx, upgraded, now.Add(-2*time.Hour))
		testNetworkLogLocalPro(ctx, upgraded, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		UpdateProNetwork(ctx, upgraded)
		local, inGrace, err = NetworkLogLocal(ctx, upgraded)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, true)
		connect.AssertEqual(t, inGrace, false)
		if refusal := ConfigLogBaseOneLocalCheck(ctx, upgraded); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Fatalf("base 1 of a network with a Community-enrolled sidecar: %v", refusal)
		}
		hasGenesis[upgraded] = true
		local, _, err = NetworkLogLocal(ctx, upgraded)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, false)

		// a compute plan's network whose sidecars all enrolled on it: api's from base 1
		paid := server.NewId()
		Testing_CreateNetwork(ctx, paid, "log-local-paid", server.NewId())
		testNetworkLogLocalPlan(ctx, paid, now.Add(-2*time.Hour))
		testNetworkLogLocalSidecar(t, ctx, paid, now.Add(-time.Hour))
		UpdateProNetwork(ctx, paid)
		local, inGrace, err = NetworkLogLocal(ctx, paid)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, false)
		connect.AssertEqual(t, inGrace, false)
		connect.AssertEqual(t, ConfigLogBaseOneLocalCheck(ctx, paid), nil)
	})
}

// sidecar.yml's community_local is what every reader follows: off by default, on with a push and no restart, and unknown
// to a process that has not read the file once, which then answers a Community network unavailable, never a guess, and
// goes on serving a network whose log is api's either way.
func TestNetworkLogLocalFollowsSidecarYml(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		free, upgraded, hosted := server.NewId(), server.NewId(), server.NewId()
		defer Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return networkId == hosted, nil
		})()
		Testing_CreateNetwork(ctx, free, "log-switch-free", server.NewId())
		testNetworkLogLocalSidecar(t, ctx, free, now.Add(-time.Hour))
		for name, networkId := range map[string]server.Id{"log-switch-upgraded": upgraded, "log-switch-hosted": hosted} {
			Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-2*time.Hour))
			testNetworkLogLocalPro(ctx, networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour))
			UpdateProNetwork(ctx, networkId)
		}
		expect := func(when string, networkId server.Id, want bool, wantErr error) {
			t.Helper()
			local, _, err := NetworkLogLocal(ctx, networkId)
			if local != want || !errors.Is(err, wantErr) {
				t.Errorf("%s: local %t, %v, want %t, %v", when, local, err, want, wantErr)
			}
		}

		// what a hold on the Community network, which has nothing hosted, finds to copy
		source := NewAbuseHoldSoftStateSource(sidecartest.NewFakeHost(ctx, sidecartest.NewFakeClock(now), nil, nil, nil).ServiceHost(), nil)
		expectHold := func(when string, wantErr error) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				repoIds, err := source.NetworkRepoIds(ctx, tx, free, now)
				if len(repoIds) != 0 || !errors.Is(err, wantErr) {
					t.Errorf("%s: a hold finds %v, %v, want %v", when, repoIds, err, wantErr)
				}
			})
		}

		defer server.Testing_PushSidecarConfig("sidecar:\n  push: {enabled: true}\n")()
		if settings := GetNetworkLogLocalSettings(); settings.CommunityLocal || settings.Unknown {
			t.Fatalf("a file that does not name the switch reads %+v", settings)
		}
		expect("off", free, false, nil)

		on := server.Testing_RereadSidecarConfig("sidecar:\n  community_local: {enabled: true}\n")
		expect("on, a Community network", free, true, nil)
		expectHold("on", nil)
		expect("on, a network upgraded before its adoption", upgraded, true, nil)
		expect("on, a hosted network", hosted, false, nil)
		if refusal := ConfigLogAppendLocalCheck(ctx, free); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Errorf("on, a Community network's append: %v", refusal)
		}
		on()

		// a first read of a broken file
		defer server.Testing_PushSidecarConfig("sidecar: [\n")()
		if settings := GetNetworkLogLocalSettings(); settings.CommunityLocal || !settings.Unknown {
			t.Fatalf("a broken first read reads %+v", settings)
		}
		expect("unknown, a Community network", free, false, ErrNetworkLogLocalUnknown)
		expectHold("unknown", ErrHoldPlacementSnapshotUnavailable)
		expect("unknown, a network upgraded before its adoption", upgraded, false, ErrNetworkLogLocalUnknown)
		expect("unknown, a hosted network", hosted, false, nil)
		for name, refusal := range map[string]error{
			"append": ConfigLogAppendLocalCheck(ctx, free), "read": ConfigLogReadLocalCheck(ctx, free), "base 1": ConfigLogBaseOneLocalCheck(ctx, free),
		} {
			if refusal == nil || refusal.(*ConfigLogError).Status != http.StatusServiceUnavailable {
				t.Errorf("unknown, a Community network's %s: %v", name, refusal)
			}
		}
		if reach := readAbuseProductionReach(ctx, free, now); reach.storeHeld || reach.tierKnown || reach.storeErr == nil {
			t.Errorf("unknown, a production reads %+v", reach)
		}
	})
}

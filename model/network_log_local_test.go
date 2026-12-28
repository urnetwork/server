//go:build sidecar_pending

package model

// model.NetworkLogLocal (storage-log-adopt-server; owner decision 816; question storage-plan-upgrade-before-adoption):
// the log of a network that keeps its own storage is local, in a grace while network_acl_head stands and the person
// moved it home, api's until they do, and a hosted network's is local while api holds no entry 0 and a sidecar enrolled
// while it kept its own storage, as Community or on Pro without a compute plan. No setting turns the rule off. By plan:
// network_log_local_plan_test.go.

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"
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

		// a free network: local from its first day, outside a grace until a head stands
		local, inGrace, err := NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, true)
		connect.AssertEqual(t, inGrace, false)
		if refusal := ConfigLogReadLocalCheck(ctx, free); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Fatalf("a free network's read outside a grace: %v", refusal)
		}
		for what, refusal := range map[string]error{"an append": ConfigLogAppendLocalCheck(ctx, free), "base 1": ConfigLogBaseOneLocalCheck(ctx, free)} {
			testingRefusedAsLocalStore(t, what, refusal)
		}
		chain := sha256.Sum256([]byte("head"))
		if _, err := AdvanceNetworkAclHead(ctx, free, 3, chain[:], false); err != nil {
			t.Fatal(err)
		}
		// api holds its log: it stays there until the person moved it home
		local, inGrace, err = NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, false)
		connect.AssertEqual(t, inGrace, false)
		connect.AssertEqual(t, ConfigLogAppendLocalCheck(ctx, free), nil)
		connect.AssertEqual(t, ConfigLogBaseOneLocalCheck(ctx, free), nil)
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true})()
		testingLogMoved(t, ctx, free)
		local, inGrace, err = NetworkLogLocal(ctx, free)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, true)
		connect.AssertEqual(t, inGrace, true)
		connect.AssertEqual(t, ConfigLogReadLocalCheck(ctx, free), nil)
		if refusal := ConfigLogAppendLocalCheck(ctx, free); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
			t.Fatalf("a free network's append in its grace: %v", refusal)
		}

		// a hosted network whose sidecar enrolled while it kept its own storage, as Community and on Pro: local until
		// it is adopted at api
		for _, proBefore := range []bool{false, true} {
			upgraded := server.NewId()
			Testing_CreateNetwork(ctx, upgraded, "log-local-upgraded-"+upgraded.String(), server.NewId())
			if proBefore {
				testNetworkLogLocalPro(ctx, upgraded, now.Add(-3*time.Hour), now.Add(30*24*time.Hour))
			}
			testNetworkLogLocalSidecar(t, ctx, upgraded, now.Add(-2*time.Hour))
			testNetworkLogLocalPro(ctx, upgraded, now.Add(-time.Hour), now.Add(30*24*time.Hour))
			Testing_SetNetworkComputePlan(ctx, upgraded, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
			UpdateProNetwork(ctx, upgraded)
			local, inGrace, err = NetworkLogLocal(ctx, upgraded)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, local, true)
			connect.AssertEqual(t, inGrace, false)
			if refusal := ConfigLogBaseOneLocalCheck(ctx, upgraded); refusal == nil || refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
				t.Fatalf("base 1 of a network whose sidecar enrolled before its compute plan (Pro before: %t): %v", proBefore, refusal)
			}
			// its adoption: entry 0 stands, and the head that ends the write marks the log as here
			hasGenesis[upgraded] = true
			chain := sha256.Sum256([]byte("log local upgraded"))
			if _, err := AdvanceNetworkAclHead(ctx, upgraded, 1, chain[:], false); err != nil {
				t.Fatal(err)
			}
			local, _, err = NetworkLogLocal(ctx, upgraded)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, local, false)
		}

		// a compute plan's network whose sidecars all enrolled on the plan: api's from base 1, though the plan has
		// renewed since and its row holds the new period alone
		paid := server.NewId()
		Testing_CreateNetwork(ctx, paid, "log-local-paid", server.NewId())
		testNetworkLogLocalPro(ctx, paid, now.Add(-3*time.Hour), now.Add(30*24*time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
				NetworkId:          paid,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          now.Add(-3 * time.Hour),
				EndTime:            now.Add(-time.Hour),
				SubscriptionMarket: SubscriptionMarketComputeTier,
				TransactionId:      "log-local-paid-1",
			}))
		})
		Testing_SetNetworkComputePlan(ctx, paid, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
		testNetworkLogLocalSidecar(t, ctx, paid, now.Add(-2*time.Hour))
		UpdateProNetwork(ctx, paid)
		local, inGrace, err = NetworkLogLocal(ctx, paid)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, local, false)
		connect.AssertEqual(t, inGrace, false)
		connect.AssertEqual(t, ConfigLogBaseOneLocalCheck(ctx, paid), nil)
	})
}

// Nothing in sidecar.yml turns the rule off: a file that names a switch for it, one that names none and a broken one all
// leave a Community network's log, and that of a network upgraded before its adoption, with its own devices, and a
// hosted network's at api.
func TestNetworkLogLocalFollowsNoSwitch(t *testing.T) {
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
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
			UpdateProNetwork(ctx, networkId)
		}
		chain := sha256.Sum256([]byte("log switch hosted"))
		if _, err := AdvanceNetworkAclHead(ctx, hosted, 1, chain[:], false); err != nil {
			t.Fatal(err)
		}

		// what a hold on the Community network, which has nothing hosted, finds to copy
		source := NewAbuseHoldSoftStateSource(sidecartest.NewFakeHost(ctx, sidecartest.NewFakeClock(now), nil, nil, nil).ServiceHost(), nil)
		for when, yml := range map[string]string{
			"a file that names no switch": "sidecar:\n  push: {enabled: true}\n",
			"a switch that is on":         "sidecar:\n  community_local: {enabled: true}\n",
			"a switch that is off":        "sidecar:\n  community_local: {enabled: false}\n",
			"a broken first read":         "sidecar: [\n",
		} {
			restore := server.Testing_PushSidecarConfig(yml)
			for networkId, want := range map[server.Id]bool{free: true, upgraded: true, hosted: false} {
				local, _, err := NetworkLogLocal(ctx, networkId)
				if local != want || err != nil {
					t.Errorf("%s: local %t, %v, want %t", when, local, err, want)
				}
			}
			for name, refusal := range map[string]error{
				"append": ConfigLogAppendLocalCheck(ctx, free), "read": ConfigLogReadLocalCheck(ctx, free), "base 1": ConfigLogBaseOneLocalCheck(ctx, free),
			} {
				testingRefusedAsLocalStore(t, when+", a Community network's "+name, refusal)
			}
			connect.AssertEqual(t, ConfigLogAppendLocalCheck(ctx, hosted), nil)
			server.Tx(ctx, func(tx server.PgTx) {
				if repoIds, err := source.NetworkRepoIds(ctx, tx, free, now); len(repoIds) != 0 || err != nil {
					t.Errorf("%s: a hold finds %v, %v", when, repoIds, err)
				}
			})
			restore()
		}
	})
}

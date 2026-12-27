//go:build sidecar_pending

package controller

// §7.9's Community answers through the controller (storage-log-adopt-server; owner decision 816; D-EVS-80): on a free
// network the log's POSTs and its read answer 409 local_store, the read served again in a grace; an upgraded network
// whose sidecar enrolled while it was Community takes no base 1 and appends nothing, and no adoption either while its
// store is its own devices', Pro's; on a compute plan POST /network/config/adopt takes its local log, from its owner's
// untagged device, which the run admits; after it the routes are api's, and a second adoption is refused.

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// api takes a local log over for a compute plan's network and a Team's alone: a network that keeps its own storage,
// Community's or Pro's without a compute plan, is answered local_store before its log is read.
func TestNetworkConfigAdoptOnEveryPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestConfigLogSequencer(t, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()))
		start := server.NowUtc().Add(-time.Hour)
		for _, plan := range []struct {
			name    string
			pro     bool
			compute bool
			team    bool
		}{
			{name: "Community"},
			{name: "Pro", pro: true},
			{name: "a compute plan", pro: true, compute: true},
			{name: "Team", pro: true, team: true},
		} {
			clientSession, _ := newSidecarBindTestClient(t, ctx, "adopt-"+strings.ReplaceAll(server.NewId().String()[24:], "-", ""))
			networkId := clientSession.ByJwt.NetworkId
			if plan.pro {
				model.AddTransferBalance(ctx, &model.TransferBalance{
					NetworkId:             networkId,
					StartTime:             start,
					EndTime:               start.AddDate(0, 1, 0),
					StartBalanceByteCount: 1024,
					BalanceByteCount:      1024,
					Pro:                   true,
				})
			}
			if plan.compute {
				model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, start)
			}
			if plan.team {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE network_id = $1`, networkId))
				})
			}
			// a log nothing can take: where api would take one, it is refused for its own faults
			_, err := NetworkConfigAdopt(&NetworkConfigAdoptArgs{Genesis: []byte("no genesis"), Entries: [][]byte{[]byte("no entry")}}, clientSession)
			if err == nil {
				t.Fatalf("%s: a log of no entries was taken", plan.name)
			}
			if _, code := configLogRefusal(err); (code == model.ConfigLogCodeLocalStore) != (!plan.compute && !plan.team) {
				t.Errorf("%s: %v", plan.name, err)
			}
		}
	})
}

func TestConfigLogLocalStoreAndAdopt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		clientSession, userId := newSidecarBindTestClient(t, ctx, "config-log-local")
		networkId := clientSession.ByJwt.NetworkId
		keys := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
			t.Fatal(err)
		}

		// the device's local store holds the log
		world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.Id(keys.sidecarId))
		blobs := sidecartest.NewFakeBlobs(world.Clock(), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
		localCluster, err := blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		local := sidecartest.ConfigSequencerAdmission{Core: sidecartest.NewConfigLogFixtureSequencer(world.Clock(), localCluster, &sidecartest.ConfigLogMemoryControl{}, nil)}
		if err := world.Start(local); err != nil {
			t.Fatal(err)
		}
		if _, err := world.PostMemberAdmit(local); err != nil {
			t.Fatal(err)
		}
		projection, err := local.ReadConfigProjection(ctx, world.NetworkId(), 0)
		if err != nil {
			t.Fatal(err)
		}
		adopt := &NetworkConfigAdoptArgs{Genesis: projection.SignedGenesis, Entries: projection.Entries, Rows: projection.Rows, ConfigPushes: world.ConfigPushes(0, 1)}
		// with api's marks that a log is here: before a first base is written, and beside the head an adoption ends with
		settings := model.DefaultConfigLogSettings()
		settings.Clock = world.Clock()
		settings.ClaimHosted = model.ClaimNetworkLogHosted
		installTestConfigLogSequencerWith(t, settings, model.AdvanceNetworkAclHead)

		requireLocalStore := func(what string, err error) {
			t.Helper()
			if status, code := configLogRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
				t.Errorf("%s: %v", what, err)
			}
		}

		// Community: every log route answers local_store, and api adopts nothing
		signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
		_, err = NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: world.MemberAdmit()}, clientSession)
		requireLocalStore("a Community network's statement", err)
		_, err = NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, clientSession)
		requireLocalStore("a Community network's base 1", err)
		_, err = NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
		requireLocalStore("a Community network's read outside a grace", err)
		_, err = NetworkConfigAdopt(adopt, clientSession)
		requireLocalStore("a Community network's adoption", err)

		// in a grace api serves its copy, and still appends nothing
		chain := sha256.Sum256([]byte("grace"))
		if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc())
		})
		_, err = NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
		if status, code := configLogRefusal(err); code == model.ConfigLogCodeLocalStore {
			t.Errorf("a read in a grace: %d %s", status, code)
		}
		_, err = NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: world.MemberAdmit()}, clientSession)
		requireLocalStore("a statement in a grace", err)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_log_hosted WHERE network_id = $1`, networkId))
		})

		// upgraded to a compute plan: the sidecar enrolled while Community, so base 1 waits for the adoption
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             networkId,
			StartTime:             now,
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: 1024,
			BalanceByteCount:      1024,
			Pro:                   true,
		})
		model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now)
		model.UpdateProNetwork(ctx, networkId)
		_, err = NetworkConfigAdopt(adopt, clientSession)
		requireLocalStore("the adoption of a Pro network whose store is its own devices'", err)
		// a compute plan hosts its store
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, 'adopt-plan', $4, $5, $6, $4)
			`, networkId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe), now,
				now.Add(30*24*time.Hour), int16(sidecarmodel.ComputeTierStateActive)))
		})
		_, err = NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, clientSession)
		requireLocalStore("an upgraded network's base 1 before its adoption", err)

		// another device's genesis is refused, with nothing written
		stranger := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.NewId())
		_, _, strangerGenesis, _ := stranger.BaseOne()
		_, err = NetworkConfigAdopt(&NetworkConfigAdoptArgs{Genesis: strangerGenesis, Entries: adopt.Entries, Rows: adopt.Rows, ConfigPushes: adopt.ConfigPushes}, clientSession)
		if status, _ := configLogRefusal(err); status != http.StatusForbidden {
			t.Errorf("an adoption under another device's genesis: %v", err)
		}

		pin, err := NetworkConfigAdopt(adopt, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if pin.N != projection.Tip.GetVersion() || string(pin.Chain) != string(projection.Tip.GetChain()) {
			t.Fatalf("adopted %+v, the local tip is %v", pin, projection.Tip)
		}
		read, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
		if err != nil || string(read.Genesis) != string(projection.SignedGenesis) || len(read.Entries) != len(projection.Entries) {
			t.Fatalf("the adopted log reads back otherwise: %v", err)
		}
		// the same adoption again answers it; another is refused
		again, err := NetworkConfigAdopt(adopt, clientSession)
		if err != nil || again.N != pin.N {
			t.Errorf("the same adoption again: %v", err)
		}
		prefix := *adopt
		prefix.Entries = adopt.Entries[:len(adopt.Entries)-1]
		if _, err := NetworkConfigAdopt(&prefix, clientSession); err == nil {
			t.Errorf("a second adoption was taken")
		}
	})
}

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
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestConfigLogLocalStoreAndAdopt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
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
		installTestConfigLogSequencer(t, world.Clock())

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
		_, err = NetworkConfigProjection(&NetworkConfigProjectionArgs{}, clientSession)
		if status, code := configLogRefusal(err); code == model.ConfigLogCodeLocalStore {
			t.Errorf("a read in a grace: %d %s", status, code)
		}
		_, err = NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: world.MemberAdmit()}, clientSession)
		requireLocalStore("a statement in a grace", err)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, networkId))
		})

		// upgraded: the sidecar enrolled while Community, so base 1 waits for the adoption
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             networkId,
			StartTime:             now,
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: 1024,
			BalanceByteCount:      1024,
			Pro:                   true,
		})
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

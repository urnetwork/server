//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8 before the move: a hosted log stays with every function it had after the plan ends (owner decision 1188), until
// the person moved it home.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// Sam cancels Pro and has not moved his log home: no window starts, no limit holds, his laptop reads that its storage
// stays, and it writes and reads as before.
func TestE2eUserHome8LogStays(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "HOME-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		world, _ := newUserHome8World(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		sam := journey.open(ctx, "sam", "Sam's hosted notebook.\n")
		laptop := sam.Owner()
		store := openUserHome8Store(t, world)
		store.subscribe(ctx, sam)
		store.cancel(ctx, sam, server.NowUtc().Add(-time.Hour))
		requireUserHomeDowngradeExit(ctx, t, sam.NetworkId, model.NetworkTierPro)
		journey.count(ctx, sam)
		journey.pass(ctx)
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}

		journey.requireNoGrace(ctx, sam)
		requireUserHomeDowngradeStays(ctx, t, world, sam.NetworkId, laptop)
		const path, text = "after-the-plan.txt", "Sam's hosted notebook goes on after the plan."
		written := requireUserHomeDowngradeWrite(ctx, t, sam.repo, path, text)
		requireUserHomeDowngradeRead(ctx, t, sam.repo, path, text, written, laptop.Sidecar().Identity().SidecarId)
		requireUserHomeDowngradeRead(ctx, t, sam.repo, userHome8FilePath, sam.text, sam.ack, laptop.Sidecar().Identity().SidecarId)

		closing.expect(&caseNetwork{
			network: sam.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop"},
			files: []*caseRepoFile{
				{repo: sam.repo, path: userHome8FilePath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(sam.text)}}},
				{repo: sam.repo, path: path, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(text)}}},
			},
			statements: []string{"repo_create by laptop", "repo_grant by laptop"},
		})
		closing.finish(ctx, t)
	})
}

// After the plan ended and before the move, no limit holds the hosted store, and the device reads that its storage stays
// where it is.
func requireUserHomeDowngradeStays(ctx context.Context, t testing.TB, world *World, networkId server.Id, device *sidecart3.T3Device) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(model.NetworkTierFree) ||
		limits.StorageRule != sidecar.QuotaStorageRuleStays || limits.StorageHosted == nil || !*limits.StorageHosted || limits.Limits["storage"] != -1 {
		t.Fatalf("read where the storage is after the plan: HTTP %d, %s, %v", status, body, err)
	}
	if refusal, err := worldStorageOverLimit(ctx, networkId); err != nil || refusal != nil {
		t.Fatalf("a hosted log that stays is over its limit after the plan: %v, %v", refusal, err)
	}
}

// Records that the person moved each hosted log home, from which on alone a downgrade's window starts.
func (self *userHome8Journey) logsMovedHome(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		for _, network := range self.networks {
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, network.NetworkId, server.NowUtc())
		}
	})
}

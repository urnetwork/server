//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

// The part of the taskworker that keeps a world's repos keyed: DESIGN 10.6's reconciler, composed as
// taskworker/gkm_reconciler.go composes it and on production's settings. It hints pending to a repo's writers when an
// entry shrinks or grows its key holders and again while the repo's write gate stays closed, so a repo whose writers
// write nothing after a device or a member left still gets a new key, and deposits to it go. It runs on a host of its
// own over the world's clusters and Redis: a gate cache over the world's log, which every sync of the world waits on, a
// write budget that reports beside every block's, and a hint writer that resolves sidecar ids through api's internal
// route on the world's gkm bearer, as the world's gkm block does. No sweep runs, since a world has no task queue.

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

type worldGkmReconciler struct {
	reconciler *gkmservice.GkmReconciler
	budget     *evsservice.WriteBudgetClient
	closeGate  func()
	cancel     context.CancelFunc
}

// Starts the reconciler, which runs until the world closes. A world whose keys are the T3World's fake, or that runs no
// gkm, has none, as a deployment without gkm has none.
func (self *World) startGkmReconciler() error {
	if self.settings.FakeGkm || !slices.Contains(self.settings.Blocks, WorldBlockGkm) {
		return nil
	}
	ctx, cancel := context.WithCancel(self.t3.Context())
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{
		Blobs:         self.t3.Host().Blobs,
		ClockCheck:    sidecartest.NewFakeClockCheck(nil),
		ServiceTokens: self.t3.ServiceTokens(),
	})
	budget, err := evsservice.NewWriteBudget(ctx, host, nil, nil)
	if err != nil {
		cancel()
		return fmt.Errorf("the write budget: %w", err)
	}
	host.Budget = budget
	// as the gkm block's: with no resolver every hint by sidecar id is lost
	var resolver pushservice.PushClientResolver
	if self.settings.GkmHintResolver {
		resolver, err = server.NewSidecarIdentityClientsResolver(&server.SidecarIdentityClientsResolverArgs{
			ApiUrl:     self.apiOrigin(),
			Bearer:     self.bearer(server.InternalGateCallerGkm),
			HttpClient: self.apiClient(),
		})
	}
	if err == nil {
		host.Push, err = pushservice.NewHintWriter(host.Redis, nil, resolver, host.Metrics)
	}
	if err != nil {
		budget.Close()
		cancel()
		return fmt.Errorf("the hint writer: %w", err)
	}
	cache, closeGate, err := self.t3.AddGate("gkm-reconciler")
	if err != nil {
		budget.Close()
		cancel()
		return fmt.Errorf("the gate: %w", err)
	}
	reconciler, err := gkmservice.NewGkmReconciler(ctx, host, self.settings.GkmReconciler, &gkmservice.GkmReconcilerDeps{
		State: gkmservice.NewAclGkmReconcilerState(cache),
	})
	if err != nil {
		closeGate()
		budget.Close()
		cancel()
		return err
	}
	self.gkmReconciler = &worldGkmReconciler{reconciler: reconciler, budget: budget, closeGate: closeGate, cancel: cancel}
	self.closes = append(self.closes, self.gkmReconciler.close)
	return nil
}

// Ends the reconciler, its gate and its budget.
func (self *worldGkmReconciler) close() {
	self.reconciler.Close()
	self.closeGate()
	self.budget.Close()
	self.cancel()
}

// How long the parts of TestE2eWorldTurnsAQuietReposKey take.
type worldGkmReconcilerCase struct {
	// how long the repo stands still before the removal: past every wait a device began while the repo was made, since
	// one that ends after the removal turns the key with no hint
	QuietTime time.Duration
	// from the removal until every device left holds the new key: a hinted device's wait, and its rotation
	KeyTimeout time.Duration
	Timeout    time.Duration
}

func defaultWorldGkmReconcilerCase() *worldGkmReconcilerCase {
	device := sidecar.DefaultGkmSettings()
	wait := device.PendingCommitDelay + device.PendingCommitJitter
	return &worldGkmReconcilerCase{QuietTime: wait + 5*time.Second, KeyTimeout: wait + 10*time.Second, Timeout: 3 * time.Minute}
}

// Files that nobody writes to again get a new key once a device is removed, as in production: the reconciler asks their
// writers for it, and the device that left opens nothing written later, whoever writes it.
func TestE2eWorldTurnsAQuietReposKey(t *testing.T) {
	settings := defaultWorldGkmReconcilerCase()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, DefaultWorldSettings())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "w", 3, nil)
		if err != nil {
			world.FailProgress(t, "the network", err, nil)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the shared repo", err, nil)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoId)
		generation := func(device *sidecart3.T3Device) uint64 {
			t.Helper()
			key, err := device.Gkm.CurrentRepoKey(ctx, repoId)
			if err != nil {
				t.Fatalf("%s's key of the repo: %v", device.Name, err)
			}
			return key.Generation()
		}
		owner, other, leaver := network.Clients[0], network.Clients[1], network.Clients[2]
		before := generation(owner)
		still := time.NewTicker(time.Second)
		defer still.Stop()
		for quietUntil := time.Now().Add(settings.QuietTime); time.Now().Before(quietUntil); {
			select {
			case <-still.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for _, device := range network.Clients {
				if turned := generation(device); turned != before {
					t.Fatalf("%s's key of the repo is generation %d, not %d, with nobody gone and nothing written", device.Name, turned, before)
				}
			}
		}
		if _, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: leaver.Sidecar().Identity().SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		}); err != nil {
			world.FailProgress(t, "the third device's removal", err, nil)
		}
		started := time.Now()
		for _, device := range []*sidecart3.T3Device{owner, other} {
			awaitPassiveVaultWithinT3(t, ctx, settings.KeyTimeout, device.Name+"'s new key of the repo", func(ctx context.Context) (bool, error) {
				return before < generation(device), nil
			})
		}
		t.Logf("the key turned %s after the removal, with nothing written", time.Since(started).Round(time.Millisecond))
		if leaver.Sidecar().GkmHeldKey(repoId, generation(owner)) != nil {
			t.Fatal("the removed device holds the new key")
		}
	})
}

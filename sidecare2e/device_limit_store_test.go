//go:build linux && sidecar_e2e && sidecar_localstack && sidecar_native_s5 && sidecar_pending && sidecar_testhooks

package sidecare2e

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

// Dana's NAS holds her network's storage and her laptop works with it: every device her plan has a place for. The NAS
// restarts, and meanwhile another device takes its place. The NAS connects all the same, as the one device past the
// limit, so her laptop reads what the NAS holds and what is pushed there from then on. Nobody loses their place for it,
// and nobody else gets in (decision 1560, DESIGN 20.8).
func TestE2eNetworkStoreReturnsAtTheDeviceLimit(t *testing.T) {
	const limit = 2
	// a device that is held off asks again once it is registered as the storage's, or else each minute
	const returnTimeout = 2 * time.Minute
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = false
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		nas, laptop := world.Nas, world.Laptop
		defer func() {
			if t.Failed() {
				t.Logf("the NAS:\n%s\nthe laptop:\n%s", nas.recentLog(), laptop.recentLog())
			}
		}()
		connected := func(want int64) {
			t.Helper()
			userRecoveryWaitWithin(ctx, t, returnTimeout, fmt.Sprintf("%d connected devices", want), func() (bool, error) {
				count, err := worldDeviceConnectedCount(ctx, server.Id(world.NetworkId()))
				if err == nil && count != want {
					err = fmt.Errorf("%d are", count)
				}
				return err == nil, err
			})
		}
		online := func(native *userVariantNative) {
			t.Helper()
			userRecoveryWaitWithin(ctx, t, returnTimeout, "the "+native.Name+" to be online", func() (bool, error) {
				status, err := native.run(ctx, "status")
				if err != nil || !strings.Contains(status, string(sidecar.SidecarStateOnline)) {
					return false, fmt.Errorf("ur status: %v\n%s", err, status)
				}
				return true, nil
			})
		}
		journey := &userStore1Journey{world: world, git: git, tools: userStore1Tools(t, world.binary), author: "Dana", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, "notes")
		clone := journey.clone(ctx, t, nas)
		clone.commit(ctx, t, "notes.txt", "Start the notes\n", "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		journey.awaitRepo(ctx, t, laptop)
		connected(limit)

		// the plan has no place left, and the NAS's goes to another device while it restarts
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(limit, 0)()
		others := &controlPlaneClients{world: world.World, root: "Bearer " + world.Credential}
		defer others.close()
		nas.Stop()
		connected(limit - 1)
		tablet, err := others.start(ctx, "tablet")
		if err != nil {
			t.Fatal(err)
		}
		if err := others.enroll(ctx, tablet); err != nil {
			t.Fatalf("the tablet does not get the place the NAS left: %v", err)
		}
		if err := tablet.AwaitState(ctx, sidecar.SidecarStateOnline); err != nil {
			t.Fatalf("the tablet has a place and does not connect: %v", err)
		}
		connected(limit)

		// the NAS comes back past the limit, and the laptop has the storage again
		started := time.Now()
		nas.Start(ctx, t)
		connected(limit + 1)
		online(nas)
		t.Logf("the NAS connected %s after its start, with every place taken", time.Since(started).Round(100*time.Millisecond))
		clone.commit(ctx, t, "notes.txt", "Start the notes\nGo on\n", "Go on")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		journey.awaitRepo(ctx, t, laptop)
		if have, want := journey.clone(ctx, t, laptop).head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("the laptop's new clone from the NAS is at %s, not %s", have, want)
		}

		// nobody else gets in, and the tablet and the laptop keep their places
		phone, err := others.start(ctx, "phone")
		if err != nil {
			t.Fatal(err)
		}
		if err := others.enroll(ctx, phone); !controlPlaneClientsRefused(err, limit, limit+1) {
			t.Errorf("one more device with %d of %d places taken: %v, not a refusal by the plan's limit", limit+1, limit, err)
		}
		online(laptop)
		if state := tablet.Sidecar().Status().State; state != sidecar.SidecarStateOnline {
			t.Errorf("the tablet is %s once the NAS is back", state)
		}
		connected(limit + 1)
	})
}

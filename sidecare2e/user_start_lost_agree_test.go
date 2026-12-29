//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's witness: a server that keeps a removal from a device is found out by another device of the network, whose
// log's head it compares with its own at each start (DESIGN 6.4; owner decision 129), not only an hour later.

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's phone and laptop agree about her network's log as soon as the laptop is added, and again each time the laptop's
// app opens, with the intervals the apps ship with. With chaos api refuses what the laptop asks first of the log at one of
// those starts.
func TestE2eUserStart4DevicesAgreeAtEachStart(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	requireUserSdkFixture(t)
	runUserStart4Agree(t, run, newCaseClose(t, "START-4", nil), nil)
}

// The case, held to its close by closing. leak nil leaves the relay to the devices' own comparisons.
func runUserStart4Agree(t *testing.T, run *userVariantRun, closing *caseClose, leak func(ctx context.Context, t testing.TB, laptop *userSdkPhone, phone *userSdkPhone)) {
	const laptopStartCount = 3
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana opens an app on each of her devices"
	closing.leaveOut("the case has no effect but the two admissions, which the log's record holds once each", sidecartest.CaseCheckOnce)
	closing.leaveOut("a device keeps when another agreed with it in its status, which no screen shows until a day has passed without", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { settings.NetworkCount = 0 })
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatalf("open Dana's network: %v", err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		// the desktop runs no comparison of its own: only the apps answer one
		desktop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		if at := phone.app.Core().Status().WitnessedAt; !at.IsZero() {
			t.Fatalf("a device agreed with the phone at %s, before there was one that answers", at)
		}
		agree := func(laptop *userSdkPhone, when string, since time.Time) {
			t.Helper()
			for _, device := range []struct {
				name string
				core *sidecar.Sidecar
			}{{name: "laptop", core: laptop.app.Core()}, {name: "phone", core: phone.app.Core()}} {
				userRevokeWait(ctx, t, fmt.Sprintf("the %s to agree with Dana's other device %s", device.name, when), func() (bool, error) {
					at := device.core.Status().WitnessedAt
					return since.Before(at), fmt.Errorf("it last agreed at %s, and the start was at %s", at, since)
				})
			}
		}
		since := time.Now()
		laptop := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId)
		defer func() { laptop.close(t) }()
		userFindAdmitPhone(ctx, t, desktop, laptop.app)
		laptopId, laptopClientId := laptop.app.Core().Identity().SidecarId, laptop.app.Core().Identity().ClientId
		agree(laptop, "as the laptop is added", since)
		// Dana's vault, which the first of her devices to stand makes, is the last entry that adding the laptop leaves
		awaitWorldMemberVault(ctx, t, desktop.Follower(), network.MemberId())
		// A device counts another as a witness at the pin it holds itself (DESIGN.md 6.4), so an app that closes before it
		// read the newest entry is no witness as it opens again until it caught up. None of the starts below is one.
		level := func(laptop *userSdkPhone, when string) {
			t.Helper()
			userRevokeWait(ctx, t, "Dana's devices to hold the same log "+when, func() (bool, error) {
				newest := desktop.Follower().Status().Pin
				for _, device := range []*userSdkPhone{phone, laptop} {
					if pin := device.app.Core().ConfigFollower().Status().Pin; newest == nil || !proto.Equal(newest, pin) {
						return false, fmt.Errorf("the desktop holds %v and an app %v", newest, pin)
					}
				}
				return true, nil
			})
		}
		for start := range laptopStartCount {
			level(laptop, fmt.Sprintf("before the laptop's app closes (%d)", start+1))
			if err := laptop.app.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the laptop's app: %v", err)
			}
			over := run.Disturb(t, world, uint64(start), laptopStartCount, sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: "/network/config/projection",
				Status: http.StatusServiceUnavailable, Count: 1, Match: userAskedBy(laptopClientId)})
			since = time.Now()
			laptop.app = openUserSdkApp(t, laptop)
			userBot4AwaitReopened(ctx, t, laptop.app, laptopId)
			agree(laptop, fmt.Sprintf("as its app opens again (%d)", start+1), since)
			over()
		}
		if leak != nil {
			leak(ctx, t, laptop, phone)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: desktop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "desktop", phone.app.Core().Identity().SidecarId: "phone", laptopId: "laptop",
			},
			// each device files what it is with the network
			draws:      map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{"sidecar_admit by desktop", "sidecar_admit by desktop"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

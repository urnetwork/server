//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's witness: a server that keeps a removal from a device is found out by another device of the network, whose
// log's head it compares with its own at each start (DESIGN 6.4; owner decision 129), not only an hour later.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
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

// The case, held to its close by closing. leak nil leaves the devices to their own comparisons; what any other sends goes
// over the relay, the network's direct links being off.
func runUserStart4Agree(t *testing.T, run *userVariantRun, closing *caseClose, leak func(ctx context.Context, t testing.TB, laptop *userSdkPhone, phone *userSdkPhone)) {
	const laptopStartCount = 3
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana opens an app on each of her devices"
	closing.leaveOut("the case has no effect but the two admissions, which the log's record holds once each", sidecartest.CaseCheckOnce)
	closing.leaveOut("a device keeps when another agreed with it in its status, which no screen shows until a day has passed without", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			if leak != nil {
				// the case saves a setting right after the network's first base, and api takes one base a minute (DESIGN 7.9)
				settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = -1
			}
		})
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
		if leak != nil {
			// the devices of a network reach each other directly unless it turns that off (owner decision 296)
			off := false
			if _, err := desktop.Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{DirectLinks: &off}, sidecar.SidecarActConfirmed); err != nil {
				t.Fatalf("turn the network's direct links off: %v", err)
			}
		}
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
		// A device counts another as a witness at the pin it holds itself (DESIGN.md 6.4), and compares again an hour later:
		// one that is behind, or that writes an entry meanwhile, is none until then. Dana's devices write of themselves, the
		// first to stand her vault, and each app that it is an admin of it (11.12). None of the starts below is within that.
		vaultId := awaitWorldMemberVault(ctx, t, desktop.Follower(), network.MemberId())
		settled := func(when string, devices ...*userSdkPhone) {
			t.Helper()
			userRevokeWait(ctx, t, "Dana's devices to hold the same log, with nothing left to write "+when, func() (bool, error) {
				newest, admins := desktop.Follower().Status().Pin, desktop.Follower().Client().State().Repo(vaultId).GetAdmins()
				for _, device := range devices {
					core := device.app.Core()
					if pin := core.ConfigFollower().Status().Pin; newest == nil || !proto.Equal(newest, pin) {
						return false, fmt.Errorf("the desktop holds %v and an app %v", newest, pin)
					}
					if !slices.ContainsFunc(admins, func(admin *protocol.AclRepoAdminRow) bool {
						return bytes.Equal(admin.GetSidecarId(), core.Identity().SidecarId.Bytes())
					}) {
						return false, fmt.Errorf("the vault's admins are %v, without %s", admins, core.Identity().SidecarId)
					}
				}
				return true, nil
			})
		}
		settled("before the laptop is added", phone)

		since := time.Now()
		laptop := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId)
		defer func() { laptop.close(t) }()
		laptopId, laptopClientId := laptop.app.Core().Identity().SidecarId, laptop.app.Core().Identity().ClientId
		// the phone hears of the laptop first, and the laptop writes nothing before they compared
		hold := func(method string, path string) *sidecart3.T3ApiFaultRun {
			t.Helper()
			held, err := world.T3().Api().AddFault(sidecart3.T3ApiFault{Method: method, PathPrefix: path, Status: http.StatusServiceUnavailable, Match: userAskedBy(laptopClientId)})
			if err != nil {
				t.Fatal(err)
			}
			return held
		}
		reads, writes := hold(http.MethodGet, "/network/config/projection"), hold(http.MethodPost, "/network/config/delta")
		before := desktop.Follower().Status().Pin.GetVersion()
		go func() {
			// ends with ctx too, and the laptop then stands no sooner. The phone is told of no entry that api doesn't hold yet
			_, _ = phone.app.Core().ConfigFollower().Client().WaitPast(ctx, before)
			reads.Stop()
		}()
		userFindAdmitPhone(ctx, t, desktop, laptop.app)
		agree(laptop, "as the laptop is added", since)
		writes.Stop()
		for start := range laptopStartCount {
			settled(fmt.Sprintf("before the laptop's app closes (%d)", start+1), phone, laptop)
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

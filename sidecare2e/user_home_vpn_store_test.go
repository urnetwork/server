//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-3's move as a phone's VPN component lives through it: the component ran on the phone's own island, and the phone
// joins the store Sam's NAS keeps. That store has a log of its own, so the component leaves the island's rules, floor and
// keys behind and carries the phone's programs to a device of the store it joined.

package sidecare2e

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The component's state for the phone's network, once it enforces a verified log. A move between two stores of one
// network is no fork of either, so nothing of it reads as an alarm.
func awaitHome3Vpn(ctx context.Context, t testing.TB, path *net1PhonePath, networkId sidecar.Id, where string) {
	t.Helper()
	path.awaitEnforcing(ctx, t, networkId, where)
	if status := path.status(networkId); status.HeadAlarm != "" {
		t.Errorf("the phone's VPN component on %s raised %+v", where, status)
	}
}

// Sam's phone has its VPN on while it is alone on its island, where it reaches nothing of her laptop's. Her NAS becomes
// the store, the laptop joins it and serves a page there, and the phone joins with its VPN on: the phone's programs open
// the page by its address and find the laptop by its name, and with chaos they still do while the NAS is off and once the
// phone's own network was cut.
func TestE2eUserHome3PhoneVpnMovesOver(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	settings := home3Settings()
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("HOME-3"))
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, networkId := world.Laptop, world.NetworkId()
		served := startNet1Server(ctx, t, closing.currentCapture().CanaryText("the laptop's page"))

		path := startNet1PhonePath(ctx, t, world)
		awaitHome3Vpn(ctx, t, path, networkId, "its island")

		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, laptop)
		address := exposeNet1(ctx, t, laptop, served)
		open := func(ctx context.Context) error {
			body, err := served.get(ctx, path.tun.DialContext, "http://"+address.String()+"/")
			if err == nil && string(body) != served.page {
				err = fmt.Errorf("the page has %d bytes that are not the laptop's", len(body))
			}
			return err
		}
		opens := func(what string) {
			t.Helper()
			if err := s5Wait(ctx, func() error {
				openCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
				defer cancel()
				return open(openCtx)
			}); err != nil {
				t.Fatalf("the phone opens the laptop's page %s: %v; its VPN component: %+v\n%s", what, err, path.status(networkId), laptop.recentLogs())
			}
		}

		// the store has the laptop, and the phone's island doesn't
		closedCtx, cancelClosed := context.WithTimeout(ctx, home2ClosedDial)
		err := open(closedCtx)
		cancelClosed()
		if err == nil {
			t.Error("a phone on its own island opens the page of a laptop in the NAS's store")
		}

		joinHome3Phone(ctx, t, world)
		opens("once it joined")
		awaitHome3Vpn(ctx, t, path, networkId, "the NAS's store")
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, laptop.Binding.SidecarId, "server"))
		holdNet1Names(ctx, t, path.tun.DialContext, "server."+net1Zone(ctx, t, world.Phone), address)
		showUserNet(closing, userVariantPhone, "the laptop's page", served.page, served.page)

		if run.Chaos {
			// what the component holds of the log is enough to go on with
			world.Nas.Stop()
			opens("while the NAS is off")
			world.Nas.Start(ctx, t)
			run.AddFaults(1)
			opens("with the NAS back")
			if world.Ingress.SetOffline(userVariantPhone, true) == 0 {
				t.Fatal("the phone had no connection for the cut to end")
			}
			world.Ingress.SetOffline(userVariantPhone, false)
			opens("after its own network came back")
			run.AddFaults(1)
		}
		path.close()

		phone := world.Phone.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.ConfigFollower().Client(), community: true, reached: true,
			deviceNames: map[sidecar.Id]string{
				world.Nas.Binding.SidecarId: "nas", laptop.Binding.SidecarId: "laptop", phone.Identity().SidecarId: "phone",
			},
			statements: []string{
				"indexer_set by nas", "sidecar_admit by nas", "bridge_address by laptop", "bridge_map by laptop", "bridge_map by laptop",
				"sidecar_admit by nas", "delegation by phone",
			},
		})
		closing.finish(ctx, t)
	})
	run.Complete()
}

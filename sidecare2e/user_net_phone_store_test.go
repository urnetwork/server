//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-1's phone whose network's store changes under its VPN (owner decision 816; GAP 9 (c)): the phone keeps an island
// of its own, and its VPN component runs on that island's log. Then Dana makes her NAS the store and joins the phone to
// it, which is another log of the same network. The component follows her there: it lets go of the posture it held, sets
// itself up again in the NAS's log and opens what her other devices serve, with nothing for her to turn off and on.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Whether the component holds a network's own rules, which is when it carries packets for it.
func net1PhoneEnforces(path *net1PhonePath, networkId sidecar.Id) error {
	if status := path.status(networkId); status == nil || status.Posture != "enforcing_doc" && status.Posture != "enforcing_nodoc" {
		return fmt.Errorf("the VPN component's network is %+v", status)
	}
	return nil
}

// NET-1 with a phone whose network moves its store to another computer: what this file's head tells.
func TestE2eUserNet1PhoneJoinsAnotherStore(t *testing.T) {
	run := newUserVariantRun(t, "NET-1", userVariantStore)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Phone, settings.Laptop = false, false
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		networkId := sidecar.Id(world.Network.NetworkId)

		// the phone by itself, its VPN on: the component enforces the island's rules
		phone := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, phone)
		world.standAppOn(ctx, t, phone, sidecar.StorageModeIsland)
		core := phone.app.Core()
		island := bytes.Clone(core.ConfigFollower().Client().VerifiedState().GenesisSha256())
		path := startNet1PhonePath(ctx, t, world)
		if err := s5Wait(ctx, func() error { return net1PhoneEnforces(path, networkId) }); err != nil {
			t.Fatalf("the VPN on the phone's own island: %v", err)
		}

		// the NAS becomes the store of her other devices, and her server serves a page on it
		world.OpenNas(ctx, t)
		server := world.AddNative(ctx, t, "server")
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("net1 page of the store's server"))
		address := exposeNet1(ctx, t, server, served)
		page := "http://" + address.String() + "/"
		open := func(ctx context.Context) error {
			openCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
			defer cancel()
			body, err := served.get(openCtx, path.tun.DialContext, page)
			if err == nil && string(body) != served.page {
				err = fmt.Errorf("the page has %d bytes that are not the server's", len(body))
			}
			return err
		}
		closedCtx, cancelClosed := context.WithTimeout(ctx, home2ClosedDial)
		if _, err := served.get(closedCtx, path.tun.DialContext, page); err == nil {
			t.Error("a phone on its own island opens a page of the NAS's store")
		}
		cancelClosed()

		// she joins the phone to the NAS's store, the VPN on all the while
		var fault *userVariantFaultRun
		if run.Chaos {
			disturbed := userVariantFault{Device: userVariantPhone, Count: 1}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		world.JoinApp(ctx, t, phone)
		world.StandPhone(ctx, t)
		joined := core.ConfigFollower().Client().VerifiedState()
		if bytes.Equal(joined.GenesisSha256(), island) {
			t.Fatal("CONTROL FAILED: the phone follows the log of its own island still")
		}
		world.NameDevice(ctx, t, server.Binding.SidecarId, server.Name)
		if err := s5Wait(ctx, func() error {
			// the setup it kept named the island's log: this one holds a Delegation of its own
			if _, _, ok := core.ConfigFollower().Client().VerifiedState().ForwardingKey(core.Identity().SidecarId); !ok {
				return errors.New("the store's log holds no forwarding key of the phone's")
			}
			return net1PhoneEnforces(path, networkId)
		}); err != nil {
			t.Fatalf("the VPN in the store the phone joined: %v", err)
		}
		if err := s5Wait(ctx, func() error { return open(ctx) }); err != nil {
			t.Fatalf("the phone opens the server's page in the store it joined: %v; its VPN component: %+v\n%s", err, path.status(networkId), server.recentLogs())
		}
		holdNet1Names(ctx, t, path.tun.DialContext, net1Zone(ctx, t, phone), address)
		showUserNet(closing, userVariantPhone, "the server's page", served.page, served.page)

		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the phone's met the fault")
			}
			run.AddFaults(acted)
		}
		path.close()
		// the phone joined the store after the server had served its page there
		closeNet1Pair(ctx, t, world, closing, []string{"sidecar_admit by nas", "delegation by phone"}, server)
	})
	run.Complete()
}

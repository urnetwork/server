//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-6 on Community, where each device keeps its own store and a list is asked for live.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// One of Dana's apps on Community, an island of its own.
type net6Island struct {
	*userSdkPhone
	name  string
	askAt time.Time
}

// The app's id in its network.
func (self *net6Island) sidecarId() sidecar.Id {
	return self.app.Core().Identity().SidecarId
}

// The listeners view as the app shows it, with its own device in it.
func (self *net6Island) list(t testing.TB) *sidecar.ListenersAppList {
	t.Helper()
	raw, err := self.app.Listeners().List(`{"include_own_view":true}`)
	if err != nil {
		t.Fatalf("the %s lists the network's listeners: %v", self.name, err)
	}
	list := &sidecar.ListenersAppList{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		t.Fatal(err)
	}
	return list
}

// The device's row in the list, nil without one.
func net6IslandRow(list *sidecar.ListenersAppList, id sidecar.Id) *sidecar.ListenersAppDevice {
	for _, device := range list.Devices {
		if device.Sidecar == id.String() {
			return device
		}
	}
	return nil
}

// Refresh on the row of id, or the section's own with "", once a host would dump again for this device.
func (self *net6Island) refresh(t testing.TB, ctx context.Context, id string) error {
	t.Helper()
	select {
	case <-time.After(time.Until(self.askAt.Add(sidecar.DefaultListenersSettings().AskMinInterval))):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	err := self.app.Listeners().Refresh(id)
	self.askAt = time.Now()
	return err
}

// The row this device shows of host after a Refresh that host answered.
func (self *net6Island) ask(t testing.TB, ctx context.Context, host *net6Island) *sidecar.ListenersAppDevice {
	t.Helper()
	if err := self.refresh(t, ctx, host.sidecarId().String()); err != nil {
		t.Fatalf("the %s asks the %s: %v", self.name, host.name, err)
	}
	row := net6IslandRow(self.list(t), host.sidecarId())
	if row == nil || !row.AskedLive {
		t.Fatalf("the %s shows no live answer of the %s: %+v", self.name, host.name, row)
	}
	return row
}

// NET-6 on Community: each device keeps its own store, so nothing of a list is stored where another reads it. Dana's
// phone asks her desktop live, with no pairing between the two, and shows what it answers.
func runUserNet6Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "NET-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		release := userParRelease(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.KeepsSignIn = true
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
				func(settings *sidecar.SidecarSettings) {
					release(settings)
					settings.Storage.Format2 = true
				})
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), world.World.HostsSettings().CaseTimeout)
		defer cancel()
		phone := &net6Island{userSdkPhone: world.Phone, name: "phone"}
		desktop := &net6Island{userSdkPhone: world.AddPhone(ctx, t), name: "desktop"}
		for _, island := range []*net6Island{phone, desktop} {
			client := island.app.Core().EvsClient()
			userRecoveryWait(ctx, t, "the "+island.name+" to stand on its own store", func() (bool, error) {
				admitted, known := client.Format2Gate()
				return admitted, fmt.Errorf("it takes format 2: %t, known: %t", admitted, known)
			})
		}
		// what Dana acknowledges on the desktop is a file of her vault there, which the app makes by itself
		awaitWorldMemberVault(ctx, t, desktop.app.Core().ConfigFollower(), world.Network.MemberId())
		for _, island := range []*net6Island{phone, desktop} {
			island.app.SetDisclosureLocale("en")
			island.app.SetForwardingDevice(island.device)
			component, err := island.app.Core().Listeners()
			if err != nil {
				t.Fatalf("the %s has no listeners: %v", island.name, err)
			}
			userRecoveryWait(ctx, t, "the "+island.name+"'s app to host its list", func() (bool, error) { return component.Status().Bound, nil })
		}

		dev := startNet6Program(t, ctx, "the desktop's dev server", net6DevPort)
		docs := net6QuietTcp(t, "the docs server Dana hides", "0.0.0.0:3001")
		loopback := net6QuietTcp(t, "the server on loopback", "127.0.0.1:3002")

		// 1. The desktop answers from the first ask on, and says nothing of its list before Dana's two acts there.
		if row := phone.ask(t, ctx, desktop); row.Waiting != "disclosure" || len(row.Entries) != 0 {
			t.Errorf("before Dana acknowledged publishing her phone shows of the desktop %+v", row)
		}
		if notice := net6DisclosureView(t, desktop.app); !notice.Asks || notice.Covered || notice.Summary == "" {
			t.Errorf("the desktop's notice: %+v", notice)
		}
		if err := desktop.app.AckDisclosure(net6Disclosure); err != nil {
			t.Fatalf("Dana acknowledges publishing on the desktop: %v", err)
		}
		unconfirmed := net6AskUnconfirmed(func() *sidecar.ListenersAppDevice { return phone.ask(t, ctx, desktop) })
		if unconfirmed.Waiting != "device" || len(unconfirmed.Entries) != 0 {
			t.Errorf("before Dana confirmed the desktop's first list her phone shows %s", userBot4Json(t, unconfirmed))
		}
		own := net6IslandRow(desktop.list(t), desktop.sidecarId())
		if own == nil || net6PortEntry(own, net6DevPort) == nil || net6PortEntry(own, 3002) == nil {
			t.Fatalf("the desktop's own first list: %+v", own)
		}
		if err := desktop.app.Listeners().Hide(3001, "tcp", true); err != nil {
			t.Fatalf("Dana hides the docs server: %v", err)
		}
		if err := desktop.app.Listeners().Confirm(); err != nil {
			t.Fatalf("Dana confirms the desktop's first list: %v", err)
		}

		// 2. The phone's Refresh shows the dev server, with no pairing. An island's rules admit no other island, so the
		// badge offers no page, and what Dana hid and what is on loopback stay the desktop's.
		row := phone.ask(t, ctx, desktop)
		entry := net6PortEntry(row, net6DevPort)
		if entry == nil || entry.Desc != "node" || net6PortEntry(row, 3001) != nil || net6PortEntry(row, 3002) != nil {
			t.Fatalf("the phone shows of the desktop %s", userBot4Json(t, row))
		}
		if entry.Badge == "reachable" || entry.OpenUrl != "" && entry.Badge == "no_address" {
			t.Errorf("with no pairing the phone offers the dev server as %+v", entry)
		}
		// Dana names it in her own words, which no service of URnetwork's may ever hold.
		closing.Plant(closing.currentCapture(), "the label", net6Label)
		if err := desktop.app.Listeners().Label(net6DevPort, "tcp", net6Label, ""); err != nil {
			t.Fatalf("Dana labels the dev server: %v", err)
		}
		row = phone.ask(t, ctx, desktop)
		if entry := net6PortEntry(row, net6DevPort); entry == nil || entry.Desc != net6Label {
			t.Errorf("after the label the phone shows of the desktop %s", userBot4Json(t, row))
		}
		list := phone.list(t)
		if list.Lists != sidecar.ListenersAppListsOwn {
			t.Errorf("the phone says it shows %q lists", list.Lists)
		}
		peers := phone.app.Core().ConfigFollower().Client().VerifiedState().SidecarIds()
		if len(peers) != 1 || peers[0] != phone.sidecarId() {
			t.Errorf("the phone's island admitted %v", peers)
		}
		screens := closing.Screens()
		screens.Showed("phone", "the desktop's list", userBot4Json(t, row))
		screens.Says("phone", "the desktop's list", net6Label, `"asked_live":true`)

		// Dana's laptop runs the stock `ur` on an island of its own. Once it is online, opening the section finds it by the
		// account's own list of devices, and it says it waits for her to acknowledge publishing.
		laptop := world.AddNative(ctx, t, userVariantLaptop)
		started := time.Now()
		var found *sidecar.ListenersAppDevice
		for deadline := started.Add(defaultNet6HomeSettings().ShowTimeout); found == nil || found.Waiting == ""; {
			opened := time.Now()
			err := phone.refresh(t, ctx, "")
			if found = net6IslandRow(phone.list(t), laptop.Binding.SidecarId); deadline.Before(opened) {
				t.Logf("the section's last Refresh: %v", err)
				break
			}
		}
		if !phone.space.GetApi().HasNetworkCredential() {
			t.Error("the phone holds no sign-in to list the account's devices with")
		}
		if found == nil || found.Waiting != "disclosure" || len(found.Entries) != 0 {
			t.Errorf("the phone's section shows of the laptop %s\n%s", userBot4Json(t, found), laptop.recentLogs())
		}
		t.Logf("the section showed the laptop %v after it started", time.Since(started).Round(time.Second))

		if run.Chaos {
			// the phone's network goes away: the desktop's row says so, and Refresh answers again once it is back
			world.Ingress.SetOffline(userVariantPhone, true)
			if err := phone.refresh(t, ctx, desktop.sidecarId().String()); err == nil {
				t.Error("with no network the desktop answered the phone")
			}
			world.Ingress.SetOffline(userVariantPhone, false)
			for _, island := range []*net6Island{phone, desktop} {
				awaitUserSdkState(ctx, t, island.app, sidecar.SidecarStateOnline, "")
			}
			run.AddFaults(1)
			// The ask of the outage may reach the desktop only now, and a repeat within the interval is answered from that
			// one's dump, so the phone asks anew before the server stops.
			if row := phone.ask(t, ctx, desktop); net6PortEntry(row, net6DevPort) == nil {
				t.Errorf("once the phone is back it shows of the desktop %s", userBot4Json(t, row))
			}
		}

		// 3. The dev server stops, and the next Refresh shows it gone.
		dev.stop()
		if row := phone.ask(t, ctx, desktop); net6PortEntry(row, net6DevPort) != nil {
			t.Errorf("after the dev server stopped the phone shows %s", userBot4Json(t, row))
		}
		if lines := dev.linesOf("accepted"); len(lines) != 0 {
			t.Errorf("the dev server was contacted %d times", len(lines))
		}
		docs.check(t)
		loopback.check(t)

		// The two islands share nothing: the desktop's log holds what Dana did there, and URnetwork's stores hold neither.
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{phone.sidecarId(), laptop.Binding.SidecarId})
		closing.expect(&caseNetwork{
			network: world.Network, client: desktop.app.Core().ConfigFollower().Client(), community: true, reached: true,
			deviceNames: map[sidecar.Id]string{desktop.sidecarId(): "desktop"},
			statements:  []string{"repo_create(vault) by desktop"},
		})
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log of the islands to %d", tip)
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The entry of device at port over TCP, whoever sees it.
func net6PortEntry(device *sidecar.ListenersAppDevice, port uint16) *sidecar.ListenersAppEntry {
	for _, entry := range device.Entries {
		if entry.Proto == "tcp" && entry.Port == uint32(port) {
			return entry
		}
	}
	return nil
}

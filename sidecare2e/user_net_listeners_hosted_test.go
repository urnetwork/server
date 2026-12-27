//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NET-6 on hosted: a dev server on the laptop, opened on the phone.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const (
	net6NewPort  = 5173
	net6WirePort = 51820
	net6Label    = "harbor preview"
	net6Agent    = "cleo-agent"
	net6Page     = "page of a dev server"
)

// NET-6: open a laptop's dev server on the phone. Dana's laptop runs one on 3000, her desktop one on the same port, and
// Cleo is of the same network. Each act is a person's, and the design decides the times: a list is written ten seconds
// after a change and at most once a minute, a hide at once.
func TestE2eUserNet6(t *testing.T) {
	run := newUserVariantRun(t, "NET-6", userVariantHosted, userVariantIsland)
	if run.Variant == userVariantIsland {
		runUserNet6Island(t, run)
		return
	}
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "NET-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines,
			"  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		// what the store has yet to purge as it stops is nothing a list's reader sees
		worldSettings.EvsPurgeDrainTimeout = time.Second
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		home := newNet6Home(t, ctx, world, closing)
		defer home.bridges.Close()
		laptop, phone, desktop, cleo := home.laptop, home.phone, home.desktop, home.cleo
		screens := closing.Screens()

		// The laptop's programs: the dev server, one she will hide, one on loopback alone and WireGuard, whose port is in
		// the ephemeral range. Whatever touches the last three is a probe. The desktop has a dev server on 3000 too.
		dev := startNet6Program(t, ctx, "the laptop's dev server", net6DevPort)
		laptop.runs(dev, net6DevPort)
		quiet := []*net6Quiet{
			net6QuietTcp(t, "the docs server Dana hides", "0.0.0.0:3001"), net6QuietTcp(t, "the server on loopback", "127.0.0.1:3002"),
			net6QuietUdp(t, "WireGuard", fmt.Sprintf("0.0.0.0:%d", net6WirePort)),
		}
		laptop.runs(&net6Program{name: "the docs server Dana hides", port: 3001}, 3001)
		laptop.sockets.hold(3002, 3002)
		laptop.sockets.hold(net6WirePort, net6WirePort)
		desk := startNet6Program(t, ctx, "the desktop's dev server", 3100)
		desktop.runs(desk, net6DevPort)
		page := func(program *net6Program, viewer *net6Machine) string {
			return program.name + " serves /" + viewer.name
		}

		// 1. Nothing is published before Dana has read what publishing means, nor before she has seen the first list. What
		// the laptop keeps to her own devices it tells her phone, when it asks, from the start.
		phone.refresh(t, ctx, laptop)
		if row := phone.row(t, laptop); row.Waiting != "disclosure" || len(row.Entries) != 1 || net6OwnEntry(row, "tcp", 3002) == nil {
			t.Errorf("before Dana acknowledged publishing her phone shows of the laptop %s", userBot4Json(t, row))
		}
		terminal := laptop.terminal(t, ctx)
		transcript, err := terminal.planConverse(t, ctx, []userPlanStep{
			{prompt: `type "I understand" to acknowledge it`, answer: sidecar.HarnessDisclosureAcknowledgment},
			{prompt: "Publish this device's list to the network?", answer: "y", act: func(shown string) {
				for _, line := range []string{":3000 (node)", ":3001 (", "127.0.0.1:3002 ("} {
					if !strings.Contains(shown, line) {
						t.Errorf("the laptop's first list lacks %q: %q", line, shown)
					}
				}
				if strings.Contains(shown, fmt.Sprint(net6WirePort)) {
					t.Errorf("the laptop's first list shows a port of the ephemeral range: %q", shown)
				}
				row := net6AskUnconfirmed(func() *sidecar.ListenersAppDevice {
					cleo.refresh(t, ctx, laptop)
					return cleo.row(t, laptop)
				})
				if row.Waiting != "device" || len(row.Entries) != 0 {
					t.Errorf("before Dana confirmed the laptop's first list Cleo's computer shows %s", userBot4Json(t, row))
				}
			}},
		}, "listeners")
		if err != nil {
			t.Fatalf("Dana publishes the laptop's list: %v\n%s", err, transcript)
		}
		screens.Showed("Dana's laptop", "ur listeners", transcript)
		screens.Says("Dana's laptop", "ur listeners", "dana-laptop", "3000 (node)", "this device only")
		// The desktop publishes in its app, with no second reading of the notice.
		if err := desktop.app.Listeners().Confirm(); err != nil {
			t.Fatalf("Dana confirms the desktop's first list: %v", err)
		}
		deskShows := phone.watchRow(t, ctx, desktop, "the desktop's dev server", func(device *sidecar.ListenersAppDevice) bool {
			entry := net6ShownEntry(device, "tcp", net6DevPort)
			return entry != nil && entry.Badge == "reachable"
		})

		row, took := phone.awaitRow(t, ctx, laptop, "the laptop's dev server", func(device *sidecar.ListenersAppDevice) bool {
			entry := net6ShownEntry(device, "tcp", net6DevPort)
			return entry != nil && entry.Badge == "reachable"
		})
		entry := net6ShownEntry(row, "tcp", net6DevPort)
		if entry.Desc != "node" || entry.Rule != "listeners rule" || entry.Address != row.Address+":3000" || row.Name != laptop.name || row.Whose != "own" {
			t.Errorf("the phone shows the laptop's dev server as %+v of %+v", entry, row)
		}
		if net6ShownEntry(row, "tcp", 3001) == nil || net6ShownEntry(row, "tcp", 3002) != nil || net6ShownEntry(row, "udp", net6WirePort) != nil {
			t.Errorf("the phone shows of the laptop %+v", row.Entries)
		}
		t.Logf("the phone listed %s (%s) %v after Dana confirmed", entry.Address, entry.Desc, took.Round(time.Second))
		laptopAddress, err := netip.ParseAddr(row.Address)
		if err != nil {
			t.Fatalf("the laptop's address on the phone: %v", err)
		}
		for _, viewer := range []*net6Machine{phone, desktop, cleo} {
			net1AwaitTarget(t, ctx, home.bridges, viewer.itBridgeDevice, laptop.itBridgeDevice, laptopAddress)
		}
		if dev.count("accepted") != 0 || len(laptop.dialer.Dials()) != 0 {
			t.Errorf("listing the dev server connected to it: %q", dev.linesOf(""))
		}
		if got := phone.open(t, ctx, entry); got != page(dev, phone) {
			t.Errorf("the phone opened %q", got)
		}

		// 2. The desktop's port 3000 is another address's.
		t.Logf("the phone listed the desktop's dev server %v after Dana confirmed", deskShows().Round(time.Second))
		row = phone.row(t, desktop)
		deskEntry := net6ShownEntry(row, "tcp", net6DevPort)
		if deskEntry.Address == entry.Address || len(row.Entries) != 1 {
			t.Errorf("the two dev servers on port 3000 show as %s and %s", entry.Address, deskEntry.Address)
		}
		deskAddress, err := netip.ParseAddr(row.Address)
		if err != nil {
			t.Fatalf("the desktop's address on the phone: %v", err)
		}
		net1AwaitTarget(t, ctx, home.bridges, phone.itBridgeDevice, desktop.itBridgeDevice, deskAddress)
		if got := phone.open(t, ctx, deskEntry); got != page(desk, phone) {
			t.Errorf("the desktop's entry on the phone opened %q", got)
		}
		laptopPort := netip.AddrPortFrom(laptopAddress, net6DevPort)
		net6Browse(t, ctx, desktop.discovery, desktop.changes, laptopPort, "node :3000")
		net6SdkBrowse(t, ctx, desktop.app, laptop.itBridgeDevice, laptopPort, "node :3000")

		// Dana labels the dev server and WireGuard and hides the docs. The hide takes the labels along at once, and with
		// chaos the store is away as she does it.
		terminal.confirm(t, ctx, "Label 3000", "listeners", "label", "3000", net6Label)
		terminal.confirm(t, ctx, "Label 51820/udp", "listeners", "label", "51820/udp", "wireguard")
		if run.Chaos {
			home.stopStore(t, ctx)
		}
		if words := terminal.planRun(t, ctx, "listeners", "hide", "3001"); strings.TrimSpace(words) != "hidden     3001" {
			t.Errorf("ur listeners hide 3001 said %q", words)
		}
		docsUrl := "http://" + netip.AddrPortFrom(laptopAddress, 3001).String()
		cleo.refused(t, ctx, "the server Dana had just hidden", docsUrl)
		if run.Chaos {
			if err := world.Start(WorldBlockEvs); err != nil {
				t.Fatalf("bring the store back: %v", err)
			}
			run.AddFaults(1)
		}
		row, _ = cleo.awaitRow(t, ctx, laptop, "the relabeled dev server", func(device *sidecar.ListenersAppDevice) bool {
			entry := net6ShownEntry(device, "tcp", net6DevPort)
			return entry != nil && entry.Desc == net6Label
		})
		wire := net6ShownEntry(row, "udp", net6WirePort)
		if wire == nil || wire.Desc != "wireguard" || !slices.Equal(net6Ports(row), []string{"tcp/3000", "udp/51820"}) {
			t.Errorf("after the labels and the hide Cleo's computer shows %s", userBot4Json(t, row))
		}
		cleo.refresh(t, ctx, laptop)
		if row = cleo.row(t, laptop); !slices.Equal(net6Ports(row), []string{"tcp/3000", "udp/51820"}) || slices.ContainsFunc(row.Entries, net6OwnBadge) {
			t.Errorf("Cleo's Refresh brought what only Dana's own devices see: %s", userBot4Json(t, row))
		}
		phone.refresh(t, ctx, laptop)
		row = phone.row(t, laptop)
		hidden, loopback := net6OwnEntry(row, "tcp", 3001), net6OwnEntry(row, "tcp", 3002)
		if hidden == nil || !hidden.Hidden || loopback == nil || loopback.Badge != "this_device_only" ||
			!slices.Equal(net6Ports(row), []string{"tcp/3000", "tcp/3001", "tcp/3002", "udp/51820"}) {
			t.Errorf("Dana's phone shows of the laptop's own view %s", userBot4Json(t, row))
		}
		screens.Showed("Dana's phone", "the laptop's list", userBot4Json(t, row))
		screens.Says("Dana's phone", "the laptop's list", net6Label, `"badge":"this_device_only"`, `"hidden":true`)
		net6Browse(t, ctx, desktop.discovery, desktop.changes, laptopPort, net6Label+" :3000")
		net6SdkBrowse(t, ctx, desktop.app, laptop.itBridgeDevice, laptopPort, net6Label+" :3000")

		// Cleo's computer may reach it, her agent reads the same, and the page opens.
		cleoEntry := net6ShownEntry(cleo.row(t, laptop), "tcp", net6DevPort)
		if cleoEntry.Badge != "reachable" || cleo.row(t, laptop).Whose != "member" {
			t.Errorf("Cleo's computer shows the dev server as %+v", cleoEntry)
		}
		if got := cleo.open(t, ctx, cleoEntry); got != page(dev, cleo) {
			t.Errorf("Cleo opened %q", got)
		}
		cleo.requireAgentReads(t, ctx, laptop, "reachable")

		// A server Dana starts now is on her phone within the minute. Nobody presses Refresh until it shows.
		added := startNet6Program(t, ctx, "the laptop's second server", net6NewPort)
		laptop.runs(added, net6NewPort)
		addedShows := phone.watchRow(t, ctx, laptop, "the new server", func(device *sidecar.ListenersAppDevice) bool {
			entry := net6ShownEntry(device, "tcp", net6NewPort)
			return entry != nil && entry.Desc == "node" && entry.Badge == "reachable"
		})

		// An administrator narrows the rule to Dana's own devices: Cleo's badge and Cleo's Open change together.
		home.saveListenersRule(t, ctx, "sidecar:"+phone.SidecarId().String(), "sidecar:"+desktop.SidecarId().String())
		cleoEntry = net6ShownEntry(cleo.row(t, laptop), "tcp", net6DevPort)
		if cleoEntry == nil || cleoEntry.Badge != "blocked" || cleoEntry.Rule != "narrowed" {
			t.Errorf("after the rule was narrowed Cleo's computer shows the dev server as %+v", cleoEntry)
		}
		devUrl := entry.OpenUrl
		cleo.refused(t, ctx, "the dev server the rule keeps from her", devUrl)
		cleo.requireAgentReads(t, ctx, laptop, "blocked")
		entry = net6ShownEntry(phone.row(t, laptop), "tcp", net6DevPort)
		if entry.Badge != "reachable" {
			t.Errorf("after the rule was narrowed Dana's phone shows the dev server as %+v", entry)
		}
		if got := phone.open(t, ctx, entry); got != page(dev, phone) {
			t.Errorf("after the rule was narrowed the phone opened %q", got)
		}

		t.Logf("a new server showed on the phone after %v", addedShows().Round(time.Second))

		// Dana shows the docs again.
		terminal.confirm(t, ctx, "Unhide 3001?", "listeners", "unhide", "3001")
		if words := terminal.planRun(t, ctx, "listeners", "refresh"); !strings.HasPrefix(words, "refreshed  this device") {
			t.Errorf("ur listeners refresh said %q", words)
		}

		// 3. The dev server stops. Cleo's Refresh shows it gone, and so do the phone and the desktop's browser.
		dev.stop()
		cleo.refresh(t, ctx, laptop)
		if row = cleo.row(t, laptop); !slices.Equal(net6Ports(row), []string{"tcp/3001", "tcp/5173", "udp/51820"}) {
			t.Errorf("after the dev server stopped Cleo's Refresh shows %s", userBot4Json(t, row))
		}
		phone.refresh(t, ctx, laptop)
		if row = phone.row(t, laptop); net6ShownEntry(row, "tcp", net6DevPort) != nil {
			t.Errorf("after the dev server stopped the phone's Refresh shows %s", userBot4Json(t, row))
		}
		net6Browse(t, ctx, desktop.discovery, desktop.changes, laptopPort, "")
		phone.refused(t, ctx, "a server that had stopped", devUrl)

		// The laptop goes to sleep: the desktop still shows its list, with its age and that it is offline.
		laptop.stopWire()
		laptop.t3.Close()
		if err := desktop.app.Listeners().Refresh(laptop.SidecarId().String()); err == nil {
			t.Error("the desktop's Refresh of a sleeping laptop said it was answered")
		}
		row, _ = desktop.awaitRow(t, ctx, laptop, "the laptop asleep", func(device *sidecar.ListenersAppDevice) bool {
			return !device.Online && device.Badge == "offline"
		})
		updated, listed := sidecar.ListenersAppTime(row.Updated)
		if age := time.Since(updated); !listed || age < 0 || 5*time.Minute < age {
			t.Errorf("the desktop shows the sleeping laptop's list from %q", row.Updated)
		}
		words := desktop.terminal(t, ctx).planRun(t, ctx, "listeners", "--device="+laptop.name)
		screens.Showed("Dana's desktop", "the sleeping laptop", words)
		screens.Says("Dana's desktop", "the sleeping laptop", laptop.name, "list ", "offline")

		// Nothing was ever probed: each program heard the taps on it and no more.
		for _, program := range []*net6Program{dev, desk, added} {
			program.stop()
			if accepted, served := program.count("accepted"), program.count("served"); accepted != served {
				t.Errorf("%s accepted %d connections and served %d pages", program.name, accepted, served)
			}
		}
		for _, each := range quiet {
			each.check(t)
		}
		effects := closing.Effects()
		effects.Did(net6Page, dev.name+": served /dana-phone 1")
		effects.Did(net6Page, dev.name+": served /cleo-computer 1")
		effects.Did(net6Page, dev.name+": served /dana-phone 2")
		effects.Did(net6Page, desk.name+": served /dana-phone 1")
		effects.Read(net6Page, func(context.Context) ([]string, error) {
			keys := []string{}
			for _, program := range []*net6Program{dev, desk, added} {
				counts := map[string]int{}
				for _, line := range program.linesOf("served") {
					counts[line]++
					keys = append(keys, fmt.Sprintf("%s: %s %d", program.name, line, counts[line]))
				}
			}
			return keys, nil
		})
		closing.Plant(world.T3().Net().Capture(), "the label", net6Label)
		closing.expect(&caseNetwork{
			network: home.team.T3Network, client: phone.t3.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				laptop.SidecarId(): "Dana's laptop", phone.SidecarId(): "Dana's phone", desktop.SidecarId(): "Dana's desktop", cleo.SidecarId(): "Cleo's computer",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by Dana's laptop", "sidecar_admit by Dana's laptop", "sidecar_admit by Dana's laptop",
				"member_admit by Dana's laptop", "sidecar_admit by Dana's laptop", "repo_create(vault) by Dana's laptop",
				"bridge_address by Dana's laptop", "bridge_address by Dana's desktop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Cleo's agent asks for the lists over MCP: the dev server with the badge her own screen shows, its label as the
// laptop's word, and nothing of what Dana keeps to her own devices.
func (self *net6Machine) requireAgentReads(t testing.TB, ctx context.Context, host *net6Machine, badge string) {
	t.Helper()
	session, _, _, end := userEnc3Mcp(ctx, t, self.t3, net6Agent)
	defer end()
	reply := struct {
		Data sidecar.ListenersToolResult `json:"data"`
	}{}
	userEnc3McpResult(ctx, t, session, sidecar.ListenersToolName, map[string]any{"sidecar": host.name}, "127.0.0.1", &reply)
	if len(reply.Data.Devices) != 1 || reply.Data.Devices[0].SidecarId != host.SidecarId().String() || reply.Data.Included {
		t.Errorf("Cleo's agent reads %+v", reply.Data)
		return
	}
	entries := reply.Data.Devices[0].Entries
	index := slices.IndexFunc(entries, func(entry *sidecar.ListenersToolEntry) bool { return strings.HasSuffix(entry.Address, ":3000") })
	kept := slices.ContainsFunc(entries, func(entry *sidecar.ListenersToolEntry) bool {
		return strings.HasSuffix(entry.Address, ":3001") || strings.HasSuffix(entry.Address, ":3002")
	})
	if kept || index < 0 || entries[index].Badge != badge || entries[index].Description != net6Label || entries[index].DescriptionWriter != host.name {
		shown, _ := json.Marshal(entries)
		t.Errorf("Cleo's agent reads the laptop's list, which her screen shows %s, as %s", badge, shown)
	}
}

// Takes the store's service away and holds a phone to hearing so.
func (self *net6Home) stopStore(t testing.TB, ctx context.Context) {
	t.Helper()
	evs, err := self.phone.t3.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("take the store away: %v", err)
	}
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = evs.Repo(self.vaultId).ReadHead(step, &sidecar.EvsReadArgs{Path: "net6-absent", Fresh: true}, &strings.Builder{})
	if refusal, ok := sidecar.EvsErrorOf(err); !ok || refusal.Status != http.StatusServiceUnavailable {
		t.Fatalf("with the store away the phone's read answered %v", err)
	}
}

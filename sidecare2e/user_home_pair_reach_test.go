//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What a pairing opens between two Community islands (HOME-2's step 2; BOT-5's "on islands, only paired ones"; DESIGN.md's
// D-ACL-29): Sam's phone opens a service of her laptop, by its address through the phone's own VPN component and by its
// name, and talks to the laptop's agent over device SSH. Each stands on what the laptop signed for the phone, and the
// phone for the laptop (DESIGN.md 7.9's PairedReach and PairedSshKey). Before they pair and once they are unpaired the
// phone reaches neither.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	home2Service = "workshop"
	home2Agent   = "sam-trip"
	home2Ask     = "Plan the trip to the coast."
	home2Answer  = "I plan two days at the coast."
	home2Steer   = "Make it three days, Rosa is free on Friday."
	home2Steered = "Three days then, with Rosa from Friday."
	// how long a dial that must fail is given
	home2ClosedDial = 5 * time.Second
	// how long what a pairing opens or ends may take to reach the phone's VPN component and the other device: the phone
	// hands the paired set as it pairs, and again some seconds later while the laptop has not filed the pairing yet
	home2ReachNotice = 2 * time.Minute
)

// Sam compares the number on both and says yes on each.
func (self *home2Islands) pair(ctx context.Context, t testing.TB) {
	t.Helper()
	self.open(ctx, t)
	terminal, pairing, _ := self.offer(ctx, t)
	if result := self.confirm(ctx, t, pairing, true); !result.Ok {
		t.Fatalf("the phone's confirmation: %+v", result)
	}
	terminal.Answer("yes")
	if words := terminal.Finish(); !strings.Contains(words, "paired with ") {
		t.Fatalf("the laptop does not say it is paired: %q", words)
	}
	self.awaitRow(ctx, t, "the pairing on the phone", func(row *sdk.SidecarPairing) bool {
		return row != nil && row.State == sidecar.IslandPairingPaired
	})
}

// Sam unpairs on the phone, and the laptop takes it.
func (self *home2Islands) unpair(ctx context.Context, t testing.TB) {
	t.Helper()
	userVariantResult(ctx, t, "unpair on the phone", func(callback sdk.SidecarResultCallback) { self.pairings().Unpair(self.laptopId, callback) })
	self.awaitRow(ctx, t, "the laptop to take the unpairing", func(row *sdk.SidecarPairing) bool {
		return row != nil && row.State == sidecar.IslandPairingEnded && !row.HandOffPending
	})
}

// Waits home2ReachNotice at most until check passes. A failure shows what the laptop's daemon said.
func awaitHome2Reach(ctx context.Context, t testing.TB, islands *home2Islands, what string, check func(ctx context.Context) error) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, home2ReachNotice)
	defer cancel()
	if err := s5Wait(wait, func() error { return check(wait) }); err != nil {
		t.Fatalf("%s: %v\n%s", what, err, islands.laptop.recentLogs())
	}
}

// With chaos, the phone loses its network and gets it back while Sam uses the laptop from it, and check passes again.
func (self *home2Islands) cutPhone(ctx context.Context, t testing.TB, run *userVariantRun, what string, check func(ctx context.Context) error) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if self.world.Ingress.SetOffline(userVariantPhone, true) == 0 {
		t.Fatal("the phone had no connection for the cut to end")
	}
	self.world.Ingress.SetOffline(userVariantPhone, false)
	awaitHome2Reach(ctx, t, self, what, check)
	run.AddFaults(1)
}

// The phone of the paired two opens a page of the laptop's by the laptop's address, through its VPN component alone, and
// a service of the laptop's by its name.
func TestE2eUserHome2PairedService(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	closing := newCaseClose(t, "HOME-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Laptop = true
		settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		islands, laptop, phone := newHome2Islands(t, world), world.Laptop, world.Phone
		served, echo := startNet1Server(ctx, t, closing.currentCapture().CanaryText("the laptop's page")), newUserHomeEcho(t)
		address := exposeNet1(ctx, t, laptop, served)
		if output, err := laptop.run(ctx, "socket", "listen", home2Service, echo.Address); err != nil {
			t.Fatalf("ur socket listen on the laptop: %v\n%s", err, output)
		}
		path := startNet1PhonePath(ctx, t, world)
		page := "http://" + address.String() + "/"
		open := func(ctx context.Context, timeout time.Duration) error {
			openCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			body, err := served.get(openCtx, path.tun.DialContext, page)
			if err == nil && string(body) != served.page {
				err = fmt.Errorf("the page has %d bytes that are not the laptop's", len(body))
			}
			return err
		}
		dial := func() (userHomeStream, error) {
			socket, err := phone.app.GetSockets().DialPaired(islands.laptopId, home2Service, (20 * time.Second).Milliseconds())
			if err != nil {
				return nil, err
			}
			return &userHomeAppStream{socket: socket}, nil
		}

		// two islands that are not paired: no address, no name
		if err := open(ctx, home2ClosedDial); err == nil {
			t.Error("a phone paired with nothing opens the laptop's page")
		}
		stream, err := dial()
		requireUserHome10Denied(t, "a dial of a laptop the phone is not paired with", stream, err)

		islands.pair(ctx, t)
		awaitHome2Reach(ctx, t, islands, "the paired phone opens the laptop's page", func(ctx context.Context) error {
			if err := open(ctx, defaultUserNetSettings().DialTimeout); err != nil {
				return fmt.Errorf("%w; the phone's VPN component: %+v", err, path.status(world.NetworkId()))
			}
			return nil
		})
		awaitHome2Reach(ctx, t, islands, "the paired phone opens the laptop's service", func(ctx context.Context) error {
			dialed, err := dial()
			if err != nil {
				return err
			}
			stream = dialed
			return nil
		})
		opened := stream
		userVariantCleanup(t, func() { opened.Close() })
		if err := sayUserHome(stream, "phone: hello"); err != nil {
			t.Errorf("use the laptop's service: %v", err)
		}
		closing.Screens().Showed("phone", "the laptop's page", served.page)
		closing.Screens().Says("phone", "the laptop's page", served.page)

		// the page opens again on what the laptop signed before
		islands.cutPhone(ctx, t, run, "the phone opens the page after its network came back", func(ctx context.Context) error {
			return open(ctx, defaultUserNetSettings().DialTimeout)
		})

		// one unpairing ends both ways in
		islands.unpair(ctx, t)
		awaitHome2Reach(ctx, t, islands, "the unpaired phone's route to end", func(ctx context.Context) error {
			if err := open(ctx, home2ClosedDial); err == nil {
				return errors.New("it still opens the laptop's page")
			}
			return nil
		})
		stream, err = dial()
		requireUserHome10Denied(t, "a dial of the laptop once unpaired", stream, err)
		finishHome2Reach(ctx, t, islands, closing, "delegation by phone", "sidecar_admit by phone", "sidecar_revoke by phone")
	})
	run.Complete()
}

// The phone of the paired two finds the laptop among Sam's harnesses and steers its bot, over the SSH the laptop's daemon
// answers at its address. The phone registered its key before they paired, so the pairing carries it, and the laptop its
// own after, which the phone learns as it next asks the laptop's reach.
func TestE2eUserHome2PairedAgent(t *testing.T) {
	binary := os.Getenv(userSite3DeskBinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur whose local model a case scripts via %s (testdata/native_model/build.sh)", userSite3DeskBinaryEnv)
	}
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	closing := newCaseClose(t, "HOME-2", nil)
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Laptop = true
		// Sam's session on the laptop stands open for the whole case
		settings.TerminalTimeout = 8 * time.Minute
		settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), settings.TerminalTimeout)
		defer cancel()
		islands, laptop, phone := newHome2Islands(t, world), world.Laptop, world.Phone
		capture := closing.currentCapture()
		closing.Plant(capture, "what Sam asked", home2Ask)
		closing.Plant(capture, "what Sam asked", home2Steer)
		model := home2LaptopModel(ctx, t, laptop)
		// a run is claimed in its member's vault, which on an island whose devices all run ur only an install's yes makes
		installHome1Harness(ctx, t, laptop)

		// Sam registers the phone's key between the two Delegations of the phone's forwarding, since a key is reviewed on a
		// configuration that stands still: the app files one as it enrolls, and one more for the VPN component that the
		// case starts then, which holds nothing of the network (DESIGN 18.6)
		if err := s5Wait(ctx, func() error {
			core := phone.app.Core()
			if _, _, ok := core.ConfigFollower().Client().VerifiedState().ForwardingKey(core.Identity().SidecarId); !ok {
				return errors.New("the phone's app has not delegated its forwarding")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		device := newUserBot5Device(ctx, t, phone.app, laptop.Binding.SidecarId)
		// the app's shell says that the tunnel runs once its VPN component is up: a harness is dialed over no other
		path := startNet1PhonePath(ctx, t, world)
		path.device.SetTunnelStarted(true)
		// the phone's role runs again for its VPN component, and lists nothing until its configuration stands again
		if err := s5Wait(ctx, func() error {
			if status := path.status(world.NetworkId()); status == nil || status.Posture != "enforcing_doc" && status.Posture != "enforcing_nodoc" {
				return fmt.Errorf("the phone's VPN component's network is %+v", status)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view, target := device.view, device.harness
		listed := func() *sidecar.RemoteHarnessListEntry {
			list := userBot4Decode[sidecar.RemoteHarnessList](t, func() (string, error) { return view.Harnesses(`{"live":true}`) })
			at := slices.IndexFunc(list.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool { return entry.Id == target })
			if at < 0 {
				return nil
			}
			return list.Harnesses[at]
		}
		if entry := listed(); entry != nil {
			t.Errorf("a phone paired with nothing lists the laptop: %+v", entry)
		}
		if err := view.Manage(target); err == nil {
			t.Error("a phone paired with nothing manages the laptop's bots")
		}

		islands.pair(ctx, t)
		// Sam lets her own devices reach the laptop's bots
		registering := laptop.Terminal(ctx, t, "harness", "register-key")
		registering.Await("[y/N] ")
		registering.Answer("yes")
		registering.Finish()
		stall := computetest.NewScriptedStall(1)
		if err := model.Script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: home2Ask}, Text: []string{home2Answer, " I look for a train."}, Stall: stall},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: home2Steer}, Text: []string{home2Steered}},
		); err != nil {
			t.Fatal(err)
		}
		terminal := laptop.Terminal(ctx, t, "harness", "--agent="+home2Agent, "--model="+computetest.ScriptedModelDefaultName)
		terminal.Await("Type to prompt")
		terminal.Answer(home2Ask)
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("the laptop's bot did not begin: %s", terminal.screen())
		}

		agentId := ""
		reached := func(context.Context) error {
			entry := listed()
			if entry == nil {
				return errors.New("its list does not name the laptop")
			}
			at := slices.IndexFunc(entry.Agents, func(agent sidecar.HarnessManageAgent) bool { return agent.Name == home2Agent })
			if at < 0 {
				return fmt.Errorf("the laptop's row is %s", userBot4Json(t, entry))
			}
			agentId = entry.Agents[at].Id.String()
			return nil
		}
		awaitHome2Reach(ctx, t, islands, "the paired phone reaches the laptop's bot", reached)
		device.manage(ctx, t, agentId)
		islands.cutPhone(ctx, t, run, "the phone reaches the laptop's bot after its network came back", reached)
		if err := view.Steer(agentId, home2Steer); err != nil {
			t.Fatalf("steer the laptop's bot from the phone: %v\n%s", err, laptop.recentLogs())
		}
		stall.Release()
		heard := ""
		device.await(ctx, t, "the steered bot on the phone", func(events []*sidecar.HarnessEvent, _ []string) bool {
			at := slices.IndexFunc(events, func(event *sidecar.HarnessEvent) bool {
				heard = userBot4Json(t, event)
				return strings.Contains(heard, home2Steered) && strings.Contains(heard, `"assistant"`)
			})
			return 0 <= at
		})
		terminal.Await(home2Steered)
		closing.Screens().Showed("laptop", "Sam's session", terminal.screen())
		closing.Screens().Says("laptop", "Sam's session", home2Ask, home2Steer, home2Steered)
		closing.Screens().Showed("phone", "the laptop's bot", heard)
		closing.Screens().Says("phone", "the laptop's bot", home2Steered)
		if left := model.Remaining(); left != 0 {
			t.Errorf("the laptop's bot left %d turns", left)
		}

		// once unpaired the laptop is nobody the phone knows
		islands.expectWindowsEnd(ctx, t, closing)
		view.Unmanage(target)
		islands.unpair(ctx, t)
		if entry := listed(); entry != nil {
			t.Errorf("the unpaired phone still lists the laptop: %+v", entry)
		}
		if err := view.Manage(target); err == nil {
			t.Error("the unpaired phone manages the laptop's bots")
		}
		terminal.Answer("/quit")
		terminal.End()
		finishHome2Reach(ctx, t, islands, closing, "delegation by phone", "key_register by phone", "sidecar_admit by phone",
			"sidecar_revoke by phone")
	})
	run.Complete()
}

// The phone reaches the laptop's harness from clients of its own, each a window's, which end with the link. The laptop's
// daemon may still have something to send to one that ended, and gets no contract for it. Call it while the link stands:
// api then still holds those clients' rows.
func (self *home2Islands) expectWindowsEnd(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	phoneClientId := self.world.Phone.app.Core().Identity().ClientId
	ids := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT client_id FROM network_client WHERE network_id = $1 AND source_client_id = $2
		`, server.Id(self.world.NetworkId()), server.Id(phoneClientId))
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				ids = append(ids, clientId.String())
			}
		})
	})
	if len(ids) == 0 {
		t.Fatal("api holds no window client of the phone, over which it reached the laptop's bot")
	}
	// a daemon's own line, its level first
	pattern := `^E \[s\]` + self.laptop.Binding.ClientId.String() + `->\[\]\.\.\.(` + strings.Join(ids, "|") +
		`) s\([0-9a-f-]+\) exit could not create contract\.$`
	if err := closing.Surprises().Expect("the laptop still had something to send to a window of the phone that ended, or had sent it all",
		sidecartest.CaseSurpriseError, pattern, 0, len(ids)); err != nil {
		t.Fatal(err)
	}
}

// The laptop's daemon again with a local model that the case scripts, on the ur that takes one.
func home2LaptopModel(ctx context.Context, t testing.TB, laptop *userVariantNative) *computetest.ScriptedModel {
	t.Helper()
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	capabilities, err := model.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	described, err := json.Marshal(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(laptop.dir, "model.sock")
	serveSiteDesktopModel(t, model, socket)
	laptop.Stop()
	laptop.profile.env = append(slices.Clone(laptop.profile.env), "UR_E2E_MODEL_SOCKET="+socket, "UR_E2E_MODEL_DEVICE="+string(described))
	laptop.env = laptop.profile.env
	laptop.Start(ctx, t)
	laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	return model
}

// The body of a device's question where its network's log stands (NetworkLogMoveStepState), which names no log and no move.
const homeLogStateQuestion = `{"step":"state","entries":null,"rows":null}`

// Those of api's calls that tell it something of a network whose log is in a store of its own, or get a log from it. Two
// may be made and do neither: a VPN component's read of the network's log, as on any plan, where api's refusal is what
// tells it that the network is on Community (DESIGN.md 18.6), and the question whether the hosted store took this
// network's log, which a store asks before it appends to a log it may have handed over (7.9's upgrade row).
func homeLogCallsPastQuestions(calls []userVariantCall) []userVariantCall {
	return slices.DeleteFunc(slices.Clone(calls), func(call userVariantCall) bool {
		switch call.Path {
		case "/network/config/projection":
			return call.Method == http.MethodGet && (call.Status == http.StatusConflict || call.Status == 0)
		case "/network/config/adopt":
			return call.Method == http.MethodPost && call.ByteCount == int64(len(homeLogStateQuestion))
		}
		return false
	})
}

// URnetwork's servers hold nothing of either island.
func (self *home2Islands) serversHoldNothingOfReach(ctx context.Context, t testing.TB) {
	t.Helper()
	ingress := self.world.Ingress
	if calls := append(ingress.Calls("", "evs", ""), ingress.Calls("", "gkm", "")...); len(calls) != 0 {
		t.Errorf("an island's content went to the hosted services: %+v", calls)
	}
	for _, path := range []string{"/network/config", "/network/statements"} {
		if calls := homeLogCallsPastQuestions(ingress.Calls("", "api", path)); len(calls) != 0 {
			t.Errorf("a pairing went to api's %s: %+v", path, calls)
		}
	}
	if tip := self.world.HostedTip(ctx, t); tip != 0 {
		t.Errorf("api holds a log to %d", tip)
	}
}

// The two islands share nothing: the phone's log holds what Sam did there, and URnetwork's stores hold neither.
func finishHome2Reach(ctx context.Context, t testing.TB, islands *home2Islands, closing *caseClose, statements ...string) {
	t.Helper()
	islands.serversHoldNothingOfReach(ctx, t)
	laptop := islands.laptop
	closing.keepsItsOwnStore(islands.world.Network, []sidecar.Id{laptop.Binding.SidecarId})
	closing.expect(&caseNetwork{
		network: islands.world.Network, client: islands.world.Phone.app.Core().ConfigFollower().Client(), community: true, reached: true,
		deviceNames: map[sidecar.Id]string{islands.phoneId: "phone", laptop.Binding.SidecarId: laptop.Name},
		statements:  statements,
	})
	closing.finish(ctx, t)
}

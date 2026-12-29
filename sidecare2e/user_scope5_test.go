//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-5: a person manages her machines from two desktops, and neither takes
// anything over from the other (DESIGN-COMPUTE §12.9, §22.4, §26.6). A machine
// that one began to make is finished there alone, and the other signs in to the
// cloud itself and starts its own from the first step. Each runs the bundled
// shell, and each publishes its listeners once she has seen that desktop's own
// first list.
//
// The interrupted machine is an indexer's VM on the fake Google Cloud. The rule
// that keeps a create on its device reads no kind (sidecar/cloud_wizard.go
// prepareCreate), and that fixture's VMs give no evidence an enclave could be
// admitted on.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// See INTEGRATION.md, SCOPE-5, step 1.
func TestE2eUserScope5(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := newUserVariantRun(t, "SCOPE-5", "default")
	closing := newCaseClose(t, "SCOPE-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		sam := newUserEnc5SamWith(ctx, t, world, space, "sam-desktops", 2, false, nil)
		laptop := sam.openLaptop(ctx, t)
		tower := sam.openComputer(ctx, t, sam.network.Clients[1], "tower")
		barriers := world.T3().Net().Barriers()
		hold := func(step string) (reached func(create *userEnc5Create), release func()) {
			t.Helper()
			site := "cloud.create." + step
			if err := barriers.Arm(site, "", 0); err != nil {
				t.Fatal(err)
			}
			return func(create *userEnc5Create) {
					t.Helper()
					live, cancel := create.live(ctx)
					defer cancel()
					if err := barriers.AwaitHeld(live, site, ""); err != nil {
						t.Fatalf("the create did not reach %s: %v, %v", site, err, context.Cause(live))
					}
				}, func() {
					t.Helper()
					if err := barriers.Release(site); err != nil {
						t.Fatal(err)
					}
				}
		}
		instances := func() []string {
			found := []string{}
			for _, resource := range sam.gcp.Resources() {
				if name, ok := strings.CutPrefix(resource, "instance:"); ok {
					found = append(found, name)
				}
			}
			slices.Sort(found)
			return found
		}
		machineOf := func(maker *userEnc5Device, create *userEnc5Create) *userEnc5Machine {
			return &userEnc5Machine{sam: sam, cloud: sidecar.CloudGcp, maker: maker, stack: create.stack, id: userEnc5Id(t, create.stack), create: create}
		}

		// His laptop made the VM and waits for it to start when he closes the lid and goes to his tower.
		laptop.signInGoogle(ctx, t)
		reached, release := hold(sidecar.CloudStepBoot)
		begun := laptop.create(ctx, t, laptop.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp)).PlanId)
		first := machineOf(laptop, begun)
		reached(begun)
		firstInvite := sam.awaitStartup(ctx, t, sidecar.CloudGcp, first.id, "")

		// The tower reads that there is one, and holds no key for it and no sign-in to the cloud. It can't go on with it,
		// before he signed in there or after, and nothing it was refused reached Google.
		refused := func(when string) {
			t.Helper()
			called := len(sam.gcp.Calls())
			failed := tower.resume(first.stack).failed(ctx, t, sidecar.CloudCodeInvalid)
			closing.Screens().Showed("tower", "the laptop's create", failed.Message)
			if len(sam.gcp.Calls()) != called {
				t.Errorf("the create the tower couldn't take over reached Google %s", when)
			}
		}
		userEnc5Await(ctx, t, "the tower reads the laptop's create", func() bool {
			_, err := tower.resource(ctx, t, first.stack)
			return userEnc5Code(err) != sidecar.CloudCodeUnknownStack
		})
		resource, err := tower.resource(ctx, t, first.stack)
		if userEnc5Code(err) != sidecar.CloudCodeSignIn && (resource == nil || resource.Code != sidecar.CloudCodeSignIn) {
			t.Errorf("the tower reads a machine it has no key for: %+v, %v", resource, err)
		}
		closing.Screens().Showed("tower", "the laptop's machine", userScope5Shown(t, resource, err))
		if held := tower.inventory(ctx, t); held[first.stack.String()] != nil {
			t.Errorf("the tower keeps a key for the laptop's machine: %+v", held)
		}
		refused("before his sign-in")

		// His own create there stops at the sign-in with no machine made, and starts from its first step once he signed in.
		unsigned := tower.create(ctx, t, tower.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp)).PlanId)
		unsigned.failed(ctx, t, sidecar.CloudCodeSignIn)
		second := machineOf(tower, unsigned)
		if second.id == first.id || !slices.Equal(instances(), []string{userEnc5Instance(first.id)}) {
			t.Errorf("the tower's create without a sign-in is %v beside %v, on machines %v", second.id, first.id, instances())
		}
		opened := tower.browser.count()
		tower.signInGoogle(ctx, t)
		if tower.browser.count() == opened {
			t.Error("the tower signed in with no page opened there")
		}
		refused("after his sign-in")
		stall := ""
		if qualification.Chaos {
			steps := []string{sidecar.CloudStepCreate, sidecar.CloudStepEnroll, sidecar.CloudStepAdmit}
			stall = steps[qualification.Seed%uint64(len(steps))]
		}
		unstall := func() {}
		if stall != "" {
			// the tower stalls in turn, and the laptop can't take that one over either
			reached, release := hold(stall)
			unstall = func() {
				t.Helper()
				reached(second.create)
				laptop.resume(second.stack).failed(ctx, t, sidecar.CloudCodeInvalid)
				sam.keepCreate(second.create)
				release()
				qualification.AddFaults(1)
			}
		}
		second.create = tower.resume(second.stack)
		if stall == sidecar.CloudStepCreate {
			unstall()
		}
		secondInvite := sam.awaitStartup(ctx, t, sidecar.CloudGcp, second.id, "")
		if secondInvite == firstInvite {
			t.Error("the tower's machine started with the laptop's invite")
		}
		second.vm = sam.boot(ctx, t, sidecar.CloudGcp, second.stack, secondInvite)
		if stall == sidecar.CloudStepEnroll || stall == sidecar.CloudStepAdmit {
			unstall()
		}
		tower.approve(ctx, t, second.vm)
		second.finish(ctx, t)
		sam.awaitProviders(ctx, t, second, 1)

		// The laptop's stands where he left it, and he finishes it there.
		release()
		sam.keepCreate(begun)
		first.vm = sam.boot(ctx, t, sidecar.CloudGcp, first.stack, firstInvite)
		laptop.approve(ctx, t, first.vm)
		first.finish(ctx, t)
		sam.awaitProviders(ctx, t, first, 1)
		both := []string{userEnc5Instance(first.id), userEnc5Instance(second.id)}
		slices.Sort(both)
		if made := instances(); !slices.Equal(made, both) {
			t.Errorf("Google holds the machines %v, wanted %v", made, both)
		}

		// Either machine is managed from the other desktop once he signs in to it there, with that desktop's own key.
		sam.requireSignInHere(ctx, t, laptop, second, tower, first)
		for _, machine := range []*userEnc5Machine{first, second} {
			closing.Effects().Did(userScope5Machine, userEnc5Instance(machine.id))
			resource, err := machine.maker.resource(ctx, t, machine.stack)
			closing.Screens().Showed(machine.maker.name, "its own machine", userScope5Shown(t, resource, err))
			closing.Screens().Says(machine.maker.name, "its own machine", `"state":"running"`, userEnc5Project)
			machine.delete(ctx, t, machine.maker)
			closing.Effects().Undid(userScope5Machine, userEnc5Instance(machine.id))
		}
		if left := sam.gcp.Resources(); len(left) != 0 {
			t.Errorf("Google Cloud still holds %v after Sam deleted both machines", left)
		}
		// the invites the two machines enrolled by are api's own to mint and to take
		for _, body := range []string{"api response body", "api request body"} {
			if err := closing.currentCapture().ExpectCredential("cloud_invite", sidecartest.PrivacyClassHandler, body); err != nil {
				t.Fatal(err)
			}
		}
		sam.requirePrivate(t, laptop, tower)

		closing.Effects().Read(userScope5Machine, func(context.Context) ([]string, error) { return instances(), nil })
		closing.Plant(closing.currentCapture(), "the project at his cloud", userEnc5Project)
		closing.Screens().SaysError("tower", "the laptop's machine", "this device keeps no Google Cloud credential for the stack", "sign in on it")
		closing.Screens().SaysError("tower", "the laptop's create", "create resumes on", "the device that began it")
		closing.expect(&caseNetwork{
			network: sam.network.T3Network, client: laptop.core.ConfigFollower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.core.Identity().SidecarId: "laptop", tower.core.Identity().SidecarId: "tower",
				first.vm.id: "the laptop's machine", second.vm.id: "the tower's machine"},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, reached: true,
			statements: []string{"sidecar_admit by laptop", "sidecar_admit by tower", "indexer_set by tower", "sidecar_admit by laptop", "indexer_set by laptop",
				"sidecar_revoke by laptop", "sidecar_revoke by tower"},
		})
		closing.finish(ctx, t)
		qualification.Complete()
	})
}

// The effect the close counts: a machine at Google, by its name there.
const userScope5Machine = "cloud machine"

// What the app shows of a machine: its card, or why it has none.
func userScope5Shown(t testing.TB, resource *sdk.SidecarCloudResource, err error) string {
	t.Helper()
	if err != nil {
		return err.Error()
	}
	encoded, err := json.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// What one desktop's own system shows of its sockets: both desktops run in this
// process, and each lists the service opened for it alone.
type userScope5Sockets struct {
	sidecar.ListenersDiscoverer
	port uint16
}

// The sockets of the case's port alone.
func (self *userScope5Sockets) Dump(ctx context.Context) ([]*sidecar.ListenersSocket, error) {
	sockets, err := self.ListenersDiscoverer.Dump(ctx)
	return slices.DeleteFunc(sockets, func(socket *sidecar.ListenersSocket) bool { return socket.Port != self.port }), err
}

// One of Dana's desktops, with a service of hers that every device could reach.
type userScope5Desktop struct {
	*userToolDesk
	name string
	port uint16
	id   sidecar.Id
}

// Has the desktop list its sockets as ur daemon does, a service of hers among
// them.
func openUserScope5Desktop(t testing.TB, name string, desk *userToolDesk) *userScope5Desktop {
	t.Helper()
	service, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	self := &userScope5Desktop{userToolDesk: desk, name: name, port: uint16(service.Addr().(*net.TCPAddr).Port), id: desk.core.Identity().SidecarId}
	discoverer, err := sidecar.NewListenersDiscoverer(nil)
	if err != nil {
		t.Fatal(err)
	}
	unbind, err := desk.core.BindListenersDaemon(&sidecar.ListenersDaemonHostArgs{
		Discoverer: &userScope5Sockets{ListenersDiscoverer: discoverer, port: self.port}, InterfaceAddresses: func() []netip.Addr { return nil },
	})
	if err != nil {
		discoverer.Close()
		t.Fatalf("list the sockets of Dana's %s: %v", name, err)
	}
	t.Cleanup(unbind)
	for _, method := range sidecar.NewDaemonListeners(nil).Methods() {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// The device as this desktop's list shows it, with no terminal to ask on; nil
// where it lists none.
func (self *userScope5Desktop) lists(ctx context.Context, t testing.TB, device sidecar.Id) *sidecar.ListenersAppDevice {
	t.Helper()
	list := &sidecar.ListenersAppList{}
	if printed := self.mustRun(ctx, "listeners", "--json"); json.Unmarshal([]byte(printed), list) != nil {
		t.Fatalf("ur listeners on the %s: %s", self.name, printed)
	}
	for _, listed := range list.Devices {
		if listed.Sidecar == device.String() {
			return listed
		}
	}
	return nil
}

// Waits until this desktop's list shows the device as wanted.
func (self *userScope5Desktop) awaitLists(ctx context.Context, t testing.TB, what string, device sidecar.Id, wanted func(*sidecar.ListenersAppDevice) bool) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, fmt.Sprintf("the %s to list %s", self.name, what), func(step context.Context) (bool, error) {
		listed := self.lists(step, t, device)
		return listed != nil && wanted(listed), nil
	})
}

// Holds that the computer publishes no listener, for reason.
func (self *userScope5Desktop) requireWithheld(t testing.TB, reason protocol.ListenersWithheld) {
	t.Helper()
	component, err := self.core.Listeners()
	if err != nil {
		t.Fatal(err)
	}
	if status := component.Status(); status.Confirmed || status.Withheld != reason || status.ListedCount != 0 {
		t.Errorf("the %s publishes %+v, wanted it withheld for %s", self.name, status, reason)
	}
}

// See INTEGRATION.md, SCOPE-5, step 2: the bundled shell from both desktops, and
// each desktop's own first list.
func TestE2eUserScope5Desktops(t *testing.T) {
	qualification := newUserVariantRun(t, "SCOPE-5", "default")
	closing := newCaseClose(t, "SCOPE-5", nil)
	settings := newUserEncSettings("dana-scope5")
	settings.ConfigureWorld = closing.join
	settings.Timeout, settings.ComputerCount, settings.SaysRoomImage = 8*time.Minute, 2, true
	settings.Computer = func(device *sidecar.SidecarSettings) {
		device.Listeners = sidecar.DefaultListenersSettings()
		device.Listeners.PublishDelay, device.Listeners.PublishMinInterval = 100*time.Millisecond, time.Second
		device.Listeners.AcknowledgmentRecheckInterval = time.Second
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, publish = "harbor-bench", "Publish this device's list to the network?"
		world.public.expectImportWindows(closing)
		computer := world.network.Clients[1]
		tower := openUserToolDesk(ctx, t, world.World, computer, world.desk.cli.executable)
		openUserEncCommands(t, tower)
		room, _ := world.create(ctx, t, name, false)
		world.expectRoomEnds(closing, room)
		userEncShowed(closing, "phone", "the create's card", world.takeCards(t, userImportCreateCard)[0].Text, map[string]string{"enclave's name": name})
		world.requireHostKey(ctx, t, room)

		// Her shell and a command from each desktop, over that desktop's own key. Her interrupt reaches what runs there.
		prompt := "$ "
		if os.Getuid() == 0 {
			prompt = "# "
		}
		desks, names := []*userToolDesk{world.desk, tower}, []string{"laptop", "tower"}
		par15RegisterSsh(t, ctx, world.desk.core, tower.core)
		for index, desk := range desks {
			word := "lily-" + strconv.Itoa(index)
			relay := &userScope4{userEncWorld: world, relays: map[sidecar.Id]*userTeeRelay{room.at().SidecarId: {
				ctx: ctx, binding: room.binding, phoneId: desk.core.Identity().SidecarId, enclave: room.at().SidecarId,
			}}}
			desk.core.UseEnclaveSshDialForTest(t, relay.dial)
			if qualification.Chaos && uint64(index) == qualification.Seed%uint64(len(desks)) {
				relay.lose.Store(true)
				if ended := desk.cli.converse(ctx, []userFlAnswer{userScope4Connect()}, "ssh", name, "echo "+word); ended.err == nil {
					t.Errorf("a command over a lost link: %s", ended.output)
				}
				qualification.AddFaults(1)
			}
			command := desk.cli.converse(ctx, []userFlAnswer{userScope4Connect()}, "ssh", name, "echo orchid-$((40+2)); exit 7")
			if command.err == nil || !strings.Contains(command.output, "orchid-42") {
				t.Errorf("a command from desktop %d ended with %v, wanted its own code\n%s", index, command.err, command.output)
			}
			closing.Screens().Showed(names[index], "ur ssh", command.output)
			closing.Screens().Says(names[index], "ur ssh", name, "orchid-42")
			shell := desk.cli.converseSized(ctx, &pty.Winsize{Rows: 40, Cols: 100}, []userFlAnswer{userScope4Connect(),
				{until: prompt, reply: "echo $TERM-$((40+2)) >" + word + "; stty size >>" + word + "; cat " + word},
				{until: prompt, reply: "echo up-$((1+1)); sleep 600"}, {until: "up-2", reply: "\x03"}, {until: prompt, reply: "exit"}}, "enclave", "ssh", name)
			if shell.err != nil && !strings.Contains(shell.err.Error(), "exit status 130") || !strings.Contains(shell.output, "-42") || !strings.Contains(shell.output, "40 100") {
				t.Errorf("her shell from desktop %d: %v\n%s", index, shell.err, shell.output)
			}
		}

		// Nothing else of SSH's is offered: no forwarding, no file transfer, no editor's or client's files.
		help := world.desk.cli.converse(ctx, nil, "ssh", "--help")
		for _, absent := range []string{"forward", "sftp", "scp", "editor", "known-hosts", "config", " -L", " -R", " -D", "-J"} {
			if strings.Contains(strings.ToLower(help.output), strings.ToLower(absent)) {
				t.Errorf("ur ssh offers %q:\n%s", absent, help.output)
			}
		}
		for _, args := range [][]string{
			{"ssh", "agent"}, {"ssh", "config"}, {"ssh", "known-hosts"},
			{"ssh", "-L", "8000:127.0.0.1:8000", name}, {"ssh", "-R", "8000:127.0.0.1:8000", name}, {"ssh", "-D", "1080", name},
			{"ssh", "--sftp", name}, {"sftp", name}, {"scp", name + ":lily-0", "."}, {"enclave", "edit", name},
		} {
			if ended := tower.cli.converse(ctx, nil, args...); ended.err == nil || strings.Contains(ended.output, "Connect as") {
				t.Errorf("ur %s ran: %s", strings.Join(args, " "), ended.output)
			}
		}

		// Neither desktop publishes what listens on it before she read what publishing means.
		laptop := openUserScope5Desktop(t, "laptop", world.desk)
		second := openUserScope5Desktop(t, "tower", tower)
		for _, desktop := range []*userScope5Desktop{laptop, second} {
			desktop.lists(ctx, t, desktop.id)
			desktop.requireWithheld(t, protocol.ListenersWithheld_LISTENERS_WITHHELD_DISCLOSURE)
		}

		// On her laptop she reads it and then that desktop's own list, and says yes to both.
		confirmed := laptop.cli.converse(ctx, []userFlAnswer{
			{question: "listeners:publish", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}, {question: publish, reply: "y"},
		}, "listeners")
		shown, _, asked := strings.Cut(confirmed.output, publish)
		if confirmed.err != nil || !asked || !strings.Contains(shown, ":"+strconv.Itoa(int(laptop.port))) || strings.Contains(shown, ":"+strconv.Itoa(int(second.port))) {
			t.Fatalf("the laptop's first list: %v\n%s", confirmed.err, confirmed.output)
		}
		listsPort := func(port uint16) func(*sidecar.ListenersAppDevice) bool {
			return func(device *sidecar.ListenersAppDevice) bool {
				return device.Withheld == nil && slices.ContainsFunc(device.Entries, func(entry *sidecar.ListenersAppEntry) bool { return entry.Port == uint32(port) })
			}
		}
		second.awaitLists(ctx, t, "the laptop's service", laptop.id, listsPort(laptop.port))

		// The tower has her acknowledgment and asks for its own list all the same, which her no leaves unpublished.
		awaitPassiveVaultT3(t, ctx, "the tower to read Dana's acknowledgment", func(step context.Context) (bool, error) {
			list, err := tower.core.ComputeDisclosures(step, "")
			if err != nil {
				return false, err
			}
			return slices.ContainsFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool { return view.Id == net6Disclosure && view.Covered }), nil
		})
		laptop.awaitLists(ctx, t, "the tower as waiting", second.id, func(device *sidecar.ListenersAppDevice) bool {
			return device.Waiting == "device" && len(device.Entries) == 0
		})
		second.requireWithheld(t, protocol.ListenersWithheld_LISTENERS_WITHHELD_DEVICE)
		declined := second.cli.converse(ctx, []userFlAnswer{{question: publish, reply: "n"}}, "listeners")
		if declined.err != nil || !strings.Contains(declined.output, "not confirmed: this device publishes nothing yet") || !strings.Contains(declined.output, ":"+strconv.Itoa(int(second.port))) {
			t.Errorf("the tower's first list, declined: %v\n%s", declined.err, declined.output)
		}
		second.requireWithheld(t, protocol.ListenersWithheld_LISTENERS_WITHHELD_DEVICE)
		if listed := laptop.lists(ctx, t, second.id); listed == nil || len(listed.Entries) != 0 {
			t.Errorf("the laptop lists the tower's services before she confirmed them there: %+v", listed)
		}
		accepted := second.cli.converse(ctx, []userFlAnswer{{question: publish, reply: "y"}}, "listeners")
		if accepted.err != nil {
			t.Fatalf("the tower's first list, confirmed: %v\n%s", accepted.err, accepted.output)
		}
		for name, first := range map[string]string{"laptop": confirmed.output, "tower": accepted.output} {
			closing.Screens().Showed(name, "its own first list", first)
			closing.Screens().Says(name, "its own first list", publish)
		}
		laptop.awaitLists(ctx, t, "the tower's service", second.id, listsPort(second.port))
		for _, desktop := range []*userScope5Desktop{laptop, second} {
			if again := desktop.cli.converse(ctx, nil, "listeners"); again.err != nil {
				t.Errorf("the %s asks again about a list she confirmed: %v\n%s", desktop.name, again.err, again.output)
			}
		}

		if removed := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval to remove " + name, reply: "y"}}, "enclave", "rm", name); removed.err != nil {
			t.Fatalf("remove %s: %v\n%s", name, removed.err, removed.output)
		}
		world.takeCards(t, userImportDeleteCard)
		world.requireGone(ctx, t, room)
		world.requirePrivate(t, map[string]string{"SCOPE-5 command": "echo orchid", "SCOPE-5 enclave name": name})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}

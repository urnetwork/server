//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Access asked for at a blocked port (DESIGN-UI BR4, Q-UI-30), as its people drive it: a stock `ur` on each laptop, Dana's
// desktop app and `ur tun` on hers, and Ben's phone.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Names the `ur` of both laptops, which carries a compute policy as a release's does (testdata/release_policy/build.sh). The
// words that a person reads before their computer publishes its list are the policy's (DESIGN-COMPUTE 2.8, 5.4, 26.6). The
// suite's own `ur` is a source build: it carries none, and fetches none for a person who only looks at the list.
const userNet3BinaryEnv = "UR_NET3_UR"

// The person's desktop app on their computer, paired with its `ur daemon` as a sign-in in the app does it. Bridge is of the
// network the app is paired with, and shows nothing in an app that is paired with none. The app has a space of its own,
// since the person's phone is another device.
func openNet3Desktop(ctx context.Context, t testing.TB, closing *caseClose, person *userNetPerson, native *userVariantNative) *sdk.Sidecar {
	t.Helper()
	app := openHomeDesktop(ctx, t, native)
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), person.Phone.space.GetApiUrl(), person.Phone.space.GetPlatformUrl(), strategy)
	userVariantCleanup(t, space.Close)
	sdk.SetNetworkSpaceStorageForTest(t, space, t.TempDir())
	device := signInUserSdkDevice(ctx, t, space, person.Phone.root)
	userVariantCleanup(t, device.Close)
	// the pairing gives the computer a new client, which its Binding does not follow
	expectNet1Repaired(t, closing, native.Name, native.Binding.ClientId)
	s12SdkResult(ctx, t, "pair the "+native.Name+"'s app with its daemon", func(callback sdk.SidecarResultCallback) { app.EnrollWithDevice(device, callback) })
	return app
}

// Bridge in Dana's desktop app, on what is blocked for her laptop.
type net3AccessPage struct {
	*sdk.SidecarBridgeViewController
	person *casePerson
	target sidecar.Id
}

// Gives the case's computers a network of their own until the test ends, as each has that reaches anything: an interface
// with an address. The worker has none. A laptop that claimed no address in the network's block has none on its `ur tun`
// either (DESIGN 17.4), so what a program sends into it goes out under the laptop's own address, and Linux sends it as
// 0.0.0.0, which nothing answers, where the laptop has no address at all.
func giveNet3Uplink(ctx context.Context, t testing.TB) {
	t.Helper()
	const uplink = "net3-uplink"
	ip := func(arguments ...string) {
		t.Helper()
		if output, err := exec.CommandContext(ctx, "ip", arguments...).CombinedOutput(); err != nil {
			t.Fatalf("ip %s: %v %s", strings.Join(arguments, " "), err, output)
		}
	}
	ip("tuntap", "add", "dev", uplink, "mode", "tun")
	t.Cleanup(func() {
		if output, err := exec.Command("ip", "link", "del", uplink).CombinedOutput(); err != nil {
			t.Errorf("ip link del %s: %v %s", uplink, err, output)
		}
	})
	ip("addr", "add", "192.0.2.10/24", "dev", uplink)
	ip("link", "set", uplink, "up")
}

// Opens Bridge in app on what is blocked, as the person signed in to api.
func openNet3Access(t testing.TB, person *casePerson, app *sdk.Sidecar, api *sdk.Api, target sidecar.Id) *net3AccessPage {
	t.Helper()
	self := &net3AccessPage{SidecarBridgeViewController: app.OpenBridgeViewController(api), person: person, target: target}
	t.Cleanup(self.Close)
	self.Start()
	self.OpenEndpoints(sdk.SidecarBridgeFilterBlocked)
	return self
}

// The person reads all of what Bridge tells others and accepts it. The page reads the lists as they are when it opens, and
// follows them only for a person who accepted this text (DESIGN-UI BR1, UI-109).
func (self *net3AccessPage) accept(ctx context.Context, t testing.TB) {
	t.Helper()
	live := func(what string, stands func(live *sdk.SidecarBridgeLive) bool, parts ...string) *sdk.SidecarBridgeLive {
		t.Helper()
		var shown *sdk.SidecarBridgeLive
		self.person.sees(ctx, t, "laptop", what, func() (string, error) {
			snapshot := self.GetSnapshot()
			shown = snapshot.Live
			text, err := json.Marshal(shown)
			if err == nil && (shown == nil || !stands(shown)) {
				// a page whose device was enrolled anew reads nothing any more, which its lists' read says
				err = fmt.Errorf("the page is at %s, its lists read as %+v", text, snapshot.Read)
			}
			return string(text), err
		}, parts...)
		return shown
	}
	review := live("what Bridge tells others", func(live *sdk.SidecarBridgeLive) bool {
		return live.StateId == sdk.SidecarBridgeLiveReview && live.Disclosure != nil
	}, fmt.Sprintf(`"id":%q`, sdk.SidecarBridgeDisclosureId))
	self.OpenDisclosure(review.Disclosure.Version)
	opened := live("all of what Bridge tells others", func(live *sdk.SidecarBridgeLive) bool {
		return live.Disclosure != nil && live.CanAcknowledge
	}, `"can_acknowledge":true`)
	self.AcknowledgeDisclosure(opened.Disclosure.Version)
	live("that Bridge follows the network", func(live *sdk.SidecarBridgeLive) bool {
		return live.StateId == sdk.SidecarBridgeLiveOn
	}, fmt.Sprintf(`"state_id":%q`, sdk.SidecarBridgeLiveOn))
}

// Opens a blocked port of the target once the list has it.
func (self *net3AccessPage) openPort(ctx context.Context, t testing.TB, port int) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		snapshot := self.GetSnapshot()
		for i := range snapshot.EndpointRows.Len() {
			row := snapshot.EndpointRows.Get(i)
			if row.DeviceId == self.target.String() && row.Port == int64(port) && row.BadgeId == "blocked" {
				self.OpenEntry(row.Key)
				return nil
			}
		}
		// what it shows in place of the port: a device whose list hasn't come, or ports that aren't blocked
		devices, err := json.Marshal(snapshot.DeviceRows)
		return errors.Join(fmt.Errorf("Bridge shows no blocked port %d: %d blocked of %d endpoints, read as %+v, following %+v, devices %s",
			port, snapshot.BlockedCount, snapshot.EndpointCount, snapshot.Read, snapshot.Live, devices), err)
	}); err != nil {
		t.Fatal(err)
	}
}

// What the person reads of their access to the open port, once it stands as state.
func (self *net3AccessPage) reads(ctx context.Context, t testing.TB, port int, state string, parts ...string) *sdk.SidecarBridgeAccess {
	t.Helper()
	var access *sdk.SidecarBridgeAccess
	self.person.sees(ctx, t, "laptop", fmt.Sprintf("access to port %d, %s", port, state), func() (string, error) {
		snapshot := self.GetSnapshot()
		if snapshot.Entry == nil || snapshot.Entry.Port != int64(port) || snapshot.Access == nil || snapshot.Access.StateId != state {
			return "", fmt.Errorf("the page is at %+v with access %+v", snapshot.Entry, snapshot.Access)
		}
		if snapshot.Rule != nil && snapshot.Rule.CanAdd {
			return "", fmt.Errorf("the page offers the rule itself: %+v", snapshot.Rule)
		}
		access = snapshot.Access
		text, err := json.Marshal(access)
		return string(text), err
	}, append([]string{fmt.Sprintf(`"state_id":%q`, state)}, parts...)...)
	return access
}

// NET-3, a port that Dana finds blocked in her app, on a laptop that is on the network with `ur tun`. She may not change the
// Team's rules, so the page names Ben, whose laptop it is, before she asks, and says that it is for an hour. She asks, and it
// waits until Ben says yes on his phone. Then the page says until when she has access, and her laptop reaches the port with
// nobody asked again. That is for the one port. The other she asks for as well, he says no, and the page doesn't let her ask
// again at once.
func TestE2eUserNet3Access(t *testing.T) {
	requireNet1Tun(t)
	run := newUserVariantRun(t, "NET-3", userVariantHosted)
	binary := os.Getenv(userNet3BinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur that carries a compute policy via %s (testdata/release_policy/build.sh)", userNet3BinaryEnv)
	}
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	closing := newCaseClose(t, "NET-3", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-3"))
		defer cancel()
		acme := newUserNetTeam(ctx, t, world, closing, "acme")
		// The app on the Owner's phone makes the repo that everybody's lists go to: only who may write the Team's
		// configuration can (DESIGN-COMPUTE 26.6), and the Owner's desk runs neither an app nor a daemon here.
		acme.owner(ctx, t, "ana")
		ben := acme.join(ctx, t, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		dana := acme.join(ctx, t, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		target, laptop := ben.computer(ctx, t, "ben-laptop"), dana.computer(ctx, t, userVariantLaptop)
		acme.nameDevices(ctx, t, target, laptop)
		const databasePort, notesPort, open = 5432, 5433, 8080
		acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{
			fmt.Sprintf(`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"], "ip": ["tcp:%d"] }`, open),
		}), laptop, target)
		for _, native := range []*userVariantNative{laptop, target} {
			awaitUserNetListing(ctx, t, native, []string{"(enforcing_doc)", "  block      100."})
		}

		// Ben opens two services at his laptop's address and has the network see its list. No rule of the Team's reaches
		// either port, so each waits for the yes of the laptop's owner (DESIGN 16.6, 17.8), and he gives it on his phone.
		database, notes := newUserNetService(t, "ben's database", "orders"), newUserNetService(t, "ben's notes", "notes")
		for port, service := range map[int]*userNetService{databasePort: database, notesPort: notes} {
			mapping := target.Terminal(ctx, t, "bridge", "expose", fmt.Sprintf(":%d=127.0.0.1:%d", port, service.Port()))
			awaitUserNetPending(t, mapping)
			opens := &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "expose", Reads: []string{
				fmt.Sprintf("target_port: %d", service.Port()), fmt.Sprintf("local_port: %d", port),
				"asked by sidecar " + target.Binding.SidecarId.String(),
			}}
			ben.approve(ctx, t, "phone", ben.Phone.app, opens)
			closing.Screens().Says("phone", "approval", opens.Reads...)
			exposed := mapping.Finish()
			if !regexp.MustCompile(fmt.Sprintf(`exposed    100\.[0-9.]+:%d, rule [0-9a-f]+`, port)).MatchString(exposed) {
				t.Fatalf("ben maps port %d: %q\n%s", port, exposed, target.recentLogs())
			}
		}
		publishing := target.Terminal(ctx, t, "listeners")
		publishing.Await(`type "I understand" to acknowledge it`)
		publishing.Answer(sidecar.HarnessDisclosureAcknowledgment)
		publishing.Await("Publish this device's list to the network?")
		publishing.Answer("y")
		publishing.Finish()

		// 1. Her app shows the database's port as blocked, who decides and for how long, before she asks anybody.
		// The app is signed in to her account through an api of its own: the space of a device has its client's token alone.
		desktop := openNet3Desktop(ctx, t, closing, dana, laptop)
		// A port is blocked only for a computer that is on the network. One without `ur tun` reaches no port of another
		// device whatever the rules say, and the page shows each as "not from here" (DESIGN-COMPUTE 26.7).
		giveNet3Uplink(ctx, t)
		if words, err := laptop.run(ctx, "tun"); err != nil || !strings.Contains(words, "carries network ") {
			t.Fatalf("ur tun: %v %q\n%s", err, words, laptop.recentLogs())
		}
		account := userSdkAccountApi(ctx, t, dana.Phone.space, dana.Phone.root)
		page := openNet3Access(t, dana.casePerson, desktop, account, target.Binding.SidecarId)
		page.accept(ctx, t)
		page.openPort(ctx, t, databasePort)
		benId := ben.Member.MemberId.String()
		access := page.reads(ctx, t, databasePort, sdk.SidecarBridgeAccessNone, benId, `"can_ask":true`)
		if access.Deciders.Len() != 1 || access.DeciderCount != 1 || access.Count != 1 || access.AdminToo || access.RoleIds.Len() != 0 {
			t.Fatalf("the page does not name Ben alone: %+v", access)
		}
		if decider := access.Deciders.Get(0); decider.MemberId != benId || decider.You || decider.ForId != sdk.SidecarBridgeAccessForOwner {
			t.Fatalf("the page says of who decides: %+v", decider)
		}
		if access.Hours != 1 || access.ForMillis != time.Hour.Milliseconds() || access.LimitMillis < access.ForMillis {
			t.Fatalf("the access is not for an hour: %+v", access)
		}

		// She asks, with a word to him.
		var fault *userVariantFaultRun
		if run.Chaos {
			// the store loses or refuses one call of the laptop that asks
			disturbed := userVariantFault{Device: laptop.Name, Service: "evs", Count: 1}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		reason := world.World.T3().Net().Capture().CanaryText("why dana asks")
		asked := time.Now()
		page.AskAccess(reason)
		if waits := page.reads(ctx, t, databasePort, sdk.SidecarBridgeAccessWaiting, benId, `"can_ask":false`); waits.AskedMillis == 0 || waits.UntilMillis == 0 {
			t.Fatalf("the request that waits says no times: %+v", waits)
		}

		// 2. Ben reads the port, the laptop that asks and her word on his phone, and says yes. The page says it by itself.
		card := func(port int, more ...string) *casePersonCard {
			return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "forward", Reads: append([]string{
				fmt.Sprintf("sealed_detail.target_port: %d", port), "asked by sidecar " + laptop.Binding.SidecarId.String(),
			}, more...)}
		}
		ben.approve(ctx, t, "phone", ben.Phone.app, card(databasePort, reason))
		closing.Screens().Says("phone", "approval", card(databasePort, reason).Reads...)
		granted := page.reads(ctx, t, databasePort, sdk.SidecarBridgeAccessGranted, `"can_ask":false`)
		if length := time.UnixMilli(granted.UntilMillis).Sub(asked); length < 55*time.Minute || 65*time.Minute < length {
			t.Fatalf("the access ends %s after it was asked, not an hour: %+v", length, granted)
		}
		hearUserNetLog(ctx, t, closing, acme.desk().Follower().Client())
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the laptop's met the fault")
			}
			run.AddFaults(acted)
		}

		// The database answers her laptop with nobody asked again, until the access ends.
		local, timeout := userNetFreePort(t), acme.settings.DialTimeout
		words, err := laptop.run(ctx, "bridge", "forward", fmt.Sprintf("%s:%d:%d", target.Name, databasePort, local))
		if err != nil || strings.Contains(words, "approval pending") {
			t.Fatalf("reach the database after the yes: %v %q\n%s", err, words, laptop.recentLogs())
		}
		forward := readUserNetForward(t, words)
		if forward.Until.After(time.UnixMilli(granted.UntilMillis)) {
			t.Fatalf("the way to the database is open until %s, the access until %s", forward.Until, time.UnixMilli(granted.UntilMillis))
		}
		userNetReach(ctx, t, database, fmt.Sprintf("127.0.0.1:%d", local), "select 1", timeout).close()

		// 3. The other port stays blocked: the yes was for the one. She asks for it, and he says no.
		page.openPort(ctx, t, notesPort)
		page.reads(ctx, t, notesPort, sdk.SidecarBridgeAccessNone, benId, `"can_ask":true`)
		page.AskAccess("")
		page.reads(ctx, t, notesPort, sdk.SidecarBridgeAccessWaiting, benId)
		ben.decline(ctx, t, "phone", ben.Phone.app, card(notesPort))
		closing.Screens().Says("phone", "approval", card(notesPort).Reads...)
		refused := page.reads(ctx, t, notesPort, sdk.SidecarBridgeAccessRefused, `"can_ask":false`)
		if refused.AgainMillis <= time.Now().UnixMilli() {
			t.Fatalf("a refusal says no time to ask again: %+v", refused)
		}

		if words, err := laptop.run(ctx, "tun", "down"); err != nil || !strings.Contains(words, "down, its routes removed") {
			t.Fatalf("ur tun down: %v %q", err, words)
		}
		// his no leaves nothing in the network's log, nor do the tunnel and the text that she accepted
		closing.expect(acme.expected("bridge_address by ben-laptop", "bridge_map by ben-laptop", "bridge_map by ben-laptop", "grant_activate by laptop"))
		closing.finish(ctx, t)
	})
	run.Complete()
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-18: installs of ur that were cut short or removed by hand, and what uninstall.sh takes away and names there.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userOffBroken = "ur doesn't run here; removing what it knows by path"
	userOffSafely = "revoke this device from another of your devices, then delete the folder"
)

// Cuts the installed ur short, as a disk that filled or a copy that stopped leaves it. The daemon that runs keeps the
// file it was started from.
func (self *userOffComputer) CutShort(t testing.TB) {
	t.Helper()
	name, err := self.Resolve(self.UrPath())
	if err != nil {
		t.Fatal(err)
	}
	data, err := self.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(self.Host(name)); err != nil {
		t.Fatal(err)
	}
	if err := self.WriteFile(name, data[:len(data)/2], 0o755); err != nil {
		t.Fatal(err)
	}
	if result, err := self.Run(t.Context(), &computer.Command{Argv: []string{"/bin/sh", "-c", "ur --version"}, Env: self.Env}); err != nil || result.Exit == 0 {
		t.Fatalf("%s: half a ur still runs: %+v %v", self.Name, result, err)
	}
}

// Takes ur off the computer as somebody does by hand, the command and its releases, with all that led to them left.
func (self *userOffComputer) LoseUr(t testing.TB) {
	t.Helper()
	self.Do(t.Context(), t, 0, "sudo", "rm", "-rf", "/usr/local/bin/ur", userOffScriptFolder)
}

// Turns on the gateway of ur's daemon for one harness, so that `ur install-daemon` gives its port a socket unit.
func (self *userOffComputer) OpenGateway(ctx context.Context, t testing.TB, harness string) {
	t.Helper()
	earlier := self.awaitSpool(ctx, t)
	if err := self.call(ctx, sidecar.DaemonMethodGatewayGrants, &sidecar.GatewayGrantsParams{Action: sidecar.GatewayGrantsActionMake, Harness: harness}, nil); err != nil {
		t.Fatalf("%s: make a gateway grant: %v", self.Name, err)
	}
	self.Do(ctx, t, 0, "ur", "install-daemon")
	self.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	self.AwaitGateway(ctx, t, func(status *sidecar.GatewayServerStatus) bool { return status.Serving })
	self.awaitSpool(ctx, t, earlier...)
}

// Waits until the daemon has opened its record's spool, which each run of it does once: that starts an epoch, a key pair
// whose private half goes into the keychain, and ends those of the runs before, earlier among them. Answers the epoch.
func (self *userOffComputer) awaitSpool(ctx context.Context, t testing.TB, earlier ...string) []string {
	t.Helper()
	epochs := []string{}
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		epochs = epochs[:0]
		// a file the daemon takes away during the look fails it, and the next look is whole
		files, err := self.Files(self.State())
		if err != nil {
			return err
		}
		for name := range files {
			if strings.Contains(name, "/ingest/spool-epoch/") {
				epochs = append(epochs, name)
			}
		}
		if len(epochs) != 1 || slices.Contains(earlier, epochs[0]) {
			return fmt.Errorf("the spool's epochs are %q, after %q", epochs, earlier)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", self.Name, err)
	}
	return epochs
}

// A native host's manifest as ur writes it for a browser, naming the launcher given: Firefox's, whose add-on has no id
// that a release could name yet, or another program's under the same name.
func (self *userOffComputer) PutManifest(t testing.TB, folder string, launcher string) string {
	t.Helper()
	data, err := json.MarshalIndent(map[string]any{"name": "network.ur.ur", "description": "URnetwork: the sidecar daemon, for URnetwork's extension", "path": launcher,
		"type": "stdio", "allowed_origins": []string{"chrome-extension://" + strings.Repeat("abcdefgh", 4) + "/"}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	name := folder + "/network.ur.ur.json"
	if err := self.WriteFile(name, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return name
}

// Dana removes a device from her phone as lost, by its list: the preview names it, and her yes signs the removal. The
// phone then lists it as revoked.
func (self *userOffComputer) RevokeLost(ctx context.Context, t testing.TB) {
	t.Helper()
	sidecarId := self.Binding.SidecarId
	approvals := self.World.Phone.app.GetApprovals()
	device := userStart2Device(self.World.Phone.app, sidecarId)
	if device == nil {
		t.Fatal("the phone does not list the device it removes")
	}
	callback, plans := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(device.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	var plan *sdk.SidecarRevokePlan
	select {
	case result := <-plans:
		if plan = result.Result; result.Error != nil || plan == nil || plan.Code != "" || plan.SidecarId == nil || plan.SidecarId.String() != sidecarId.String() {
			t.Fatalf("preview the removal on the phone: %v %+v", result.Error, plan)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	userVariantResult(ctx, t, "remove the device", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
	self.AwaitShown(ctx, t, sdk.SidecarDeviceRevoked)
	self.World.Signed(self, "sidecar_revoke by "+userOffPhone)
}

// ur was cut short on two of Dana's computers, and somebody removed it by hand on a third. uninstall.sh takes away what
// it knows by path and nothing else, names the four files that may still hold ur's entries, and keeps ur's data whatever
// its flags; she removes each device from her phone.
func TestE2eUserInst18(t *testing.T) {
	run := newUserVariantRun(t, "INST-18", "default")
	closing := newCaseClose(t, "INST-18", nil)
	kit := newReleaseKit(t, 118)
	// a release that has the extension's id, so ur itself writes the manifests of Chromium's browsers
	release := kit.promote(t, userDocRelease(t, kit, releaseKitFirst, &computetest.FakeReleaseUrArgs{ChromeIds: []string{userDocExtension}}))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.WriteNote(ctx, tb, privacy)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		harnesses := []string{".claude.json", ".claude/settings.json", ".codex/config.toml", ".codex/hooks.json"}
		for i, test := range []struct {
			name  string
			flags string
			lose  func(on *userOffComputer, t testing.TB)
			// what else than the units, the manifests and the links goes, and the plan's line for the program
			folder string
			plan   string
		}{
			{name: "debian", lose: (*userOffComputer).CutShort, folder: userOffScriptFolder, plan: "Its ur was cut short."},
			{name: "debian with --purge", flags: " -s -- --purge", lose: (*userOffComputer).CutShort, folder: userOffScriptFolder, plan: "Its ur was cut short."},
			{name: "debian without its ur", lose: (*userOffComputer).LoseUr, plan: "Remove /usr/local/bin/git-remote-ur, a link to a ur that is gone."},
		} {
			command := userOffUninstall + test.flags
			on := world.SetUp(ctx, tb, test.name, computetest.FakeInstallByScript, "claude", "codex")
			on.AwaitKeys(ctx, tb)
			on.OpenGateway(ctx, tb, "codex")
			units, listening := on.Home()+"/.config/systemd/user", "/run/user/1000/units/ur@default.socket.listening"
			launcher := on.State() + "/native-host/ur-native-host"
			// what ur put there by path, and the manifest of the one browser it writes none for yet
			ours := []string{units + "/ur@default.service", units + "/default.target.wants/ur@default.service", units + "/ur@default.socket", units + "/sockets.target.wants/ur@default.socket",
				on.PutManifest(tb, on.Home()+"/.mozilla/native-messaging-hosts", launcher)}
			for _, browser := range []string{"google-chrome", "chromium", "microsoft-edge", "BraveSoftware/Brave-Browser"} {
				ours = append(ours, on.Home()+"/.config/"+browser+"/NativeMessagingHosts/network.ur.ur.json")
			}
			for _, file := range slices.Concat(ours, userOffScriptLinks, []string{listening, launcher}) {
				if !on.Exists(file) {
					tb.Fatalf("%s: ur did not write %s", on.Name, file)
				}
			}
			// another program's: a manifest under the same name with its own launcher, and a unit of a tool named ur
			others := []string{on.PutManifest(tb, on.Home()+"/.config/vivaldi/NativeMessagingHosts", "/opt/other/native-host/ur-native-host"), units + "/ur@other.service", on.Home() + "/bin/ur"}
			for _, file := range others[1:] {
				if err := on.WriteFile(file, []byte("[Service]\nExecStart=/opt/other/bin/tool\n"), 0o755); err != nil {
					tb.Fatal(err)
				}
			}
			test.lose(on, tb)
			if err := closing.Surprises().Expect("Dana's phone was opening a session with "+on.Name+" as its ur was cut short", sidecartest.CaseSurpriseError,
				`\[tls\]`+caseRedisId+` client c=false `+on.Binding.ClientId.String()+caseHandshakeUnanswered, 0, 2); err != nil {
				tb.Fatal(err)
			}
			on.CutUninstall(ctx, tb, run, uint64(i), 3)

			before := userOffTree(tb, on)
			data := lookUserOffState(tb, on)
			steps := len(on.RootSteps())
			// without a ur that runs there is no data question: this script never deletes it
			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", command}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"})
			tb.Logf("%s:\n%s\nas root: %q", on.Name, screen, on.RootSteps()[steps:])
			if !strings.Contains(screen, userOffBroken) || !strings.Contains(screen, test.plan) || strings.Contains(screen, userOffDataQuestion) {
				tb.Errorf("%s: the script does not say ur doesn't run and what of it goes, or asks to delete its data", on.Name)
			}

			for _, file := range slices.Concat(ours, userOffScriptLinks, []string{userOffScriptFolder, listening}) {
				if on.Exists(file) {
					tb.Errorf("%s: %s is still there", on.Name, file)
				}
			}
			on.RequireNoDaemon(ctx, tb)
			requireUserOffScriptSteps(tb, on, on.RootSteps()[steps:])
			// nothing went or changed that is not ur's, the harnesses' files among it
			mine := slices.Concat(ours, userOffScriptLinks, []string{on.Home() + "/.local/state/ur/update.json", on.Home() + "/.local/state/ur/update.lock", on.Home() + "/.cache/ur/update"})
			for _, change := range userOffChanges(before, userOffTree(tb, on)) {
				file, went := strings.CutPrefix(change, "gone ")
				if !went || !slices.Contains(mine, file) && (test.folder == "" || file != test.folder && !strings.HasPrefix(file, test.folder+"/")) {
					tb.Errorf("%s: %s", on.Name, change)
				}
			}
			requireUserOffAsItWas(tb, on, data)
			for file := range data.files {
				if strings.HasPrefix(file, on.State()+"/harness/") && !on.Exists(file) {
					tb.Errorf("%s: %s, a record of the entries still there, is gone", on.Name, file)
				}
			}

			_, kept, _ := strings.Cut(screen, "\nKept:\n")
			for _, file := range harnesses {
				harness, _, _ := strings.Cut(strings.Trim(strings.TrimSuffix(file, ".json"), "."), "/")
				if !strings.Contains(kept, on.Home()+"/"+file+" may still hold ur's entries for "+harness+".") {
					tb.Errorf("%s: the summary does not name %s", on.Name, file)
				}
			}
			if !strings.Contains(kept, "Install ur again and run ur uninstall, or remove the entries named ur.") || !strings.Contains(kept, on.State()+" (") ||
				userOffSize.FindString(kept) == "" || !strings.Contains(kept, userOffSafely) {
				tb.Errorf("%s: the summary does not say how to clear them, or how to remove the data safely:\n%s", on.Name, kept)
			}
			on.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)
			on.Showed("uninstall.sh", screen, userOffBroken, on.Home()+"/.codex/hooks.json may still hold ur's entries for codex.", userOffSafely)

			// only the data is left now: the script names it and how to remove it, and has nothing to ask
			on.PutAway(tb, others[2])
			again := requireUserOffQuiet(ctx, tb, on, command)
			if !strings.Contains(again, on.State()+" (") || !strings.Contains(again, userOffSafely) {
				tb.Errorf("%s: with only the data left the script says:\n%s", on.Name, again)
			}
			on.Showed("uninstall.sh once more", again, userOffSafely)

			on.RevokeLost(ctx, tb)
			if tb.Failed() {
				tb.FailNow()
			}
		}
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}

// Removes a file of the test's own.
func (self *userOffComputer) PutAway(t testing.TB, name string) {
	t.Helper()
	if err := os.Remove(self.Host(name)); err != nil {
		t.Fatal(err)
	}
}

// Runs uninstall.sh where nothing is left to remove: no question, no sudo and no change.
func requireUserOffQuiet(ctx context.Context, t testing.TB, on *userOffComputer, command string) string {
	t.Helper()
	tree, steps := userOffFiles(t, on, on.Home(), nil), len(on.RootSteps())
	screen := on.At(ctx, t, 0, []string{"/bin/sh", "-c", command})
	if changes := userOffChanges(tree, userOffFiles(t, on, on.Home(), nil)); len(changes) != 0 || len(on.RootSteps()) != steps || strings.Contains(screen, "[y/N]") {
		t.Errorf("%s: with only the data left the script changed %q, ran %q as root or asked:\n%s", on.Name, changes, on.RootSteps()[steps:], screen)
	}
	return screen
}

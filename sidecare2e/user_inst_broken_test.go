//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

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

// A native host's manifest as ur writes it for a browser, naming the launcher given. The ids shipped are none yet, so
// `ur install-daemon` writes no manifest, and the test lays out the one a release that has them would.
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
func revokeUserOff(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) {
	t.Helper()
	approvals := app.GetApprovals()
	device := userStart2Device(app, sidecarId)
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
	awaitUserOffRevoked(ctx, t, app, sidecarId)
}

// Waits until the phone lists the device as revoked.
func awaitUserOffRevoked(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		devices := app.GetApprovals().GetDevices()
		if devices == nil {
			return fmt.Errorf("the phone has no device list")
		}
		for i := range devices.Len() {
			if device := devices.Get(i); device.SidecarId != nil && device.SidecarId.String() == sidecarId.String() {
				if device.State != sdk.SidecarDeviceRevoked {
					return fmt.Errorf("the phone lists it as %s", device.State)
				}
				return nil
			}
		}
		return fmt.Errorf("the phone does not list it")
	}); err != nil {
		t.Fatal(err)
	}
}

// ur was cut short on Dana's computer. uninstall.sh takes away what it knows by path and nothing else, names the four
// files that may still hold ur's entries, and keeps ur's data whatever its flags; she removes the device from her phone.
func TestE2eUserInst18(t *testing.T) {
	run := newUserVariantRun(t, "INST-18", "default")
	kit := newReleaseKit(t, 118)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		harnesses := []string{".claude.json", ".claude/settings.json", ".codex/config.toml", ".codex/hooks.json"}
		for _, purge := range []bool{false, true} {
			name, command := "debian", userOffUninstall
			if purge {
				name, command = "debian with --purge", userOffUninstall+" -s -- --purge"
			}
			on := world.SetUp(ctx, tb, name, computetest.FakeInstallByScript, "claude", "codex")
			units := on.Home() + "/.config/systemd/user"
			if err := on.WriteFile(units+"/ur@default.socket", []byte("[Unit]\nDescription=URnetwork sidecar gateway port, instance default\n\n[Socket]\nListenStream=127.0.0.1:47811\n"+
				"FileDescriptorName=gateway\n\n[Install]\nWantedBy=sockets.target\n"), 0o644); err != nil {
				tb.Fatal(err)
			}
			on.Do(ctx, tb, 0, "systemctl", "--user", "enable", "ur@default.socket")
			launcher := on.State() + "/native-host/ur-native-host"
			ours := []string{on.PutManifest(tb, on.Home()+"/.config/google-chrome/NativeMessagingHosts", launcher),
				on.PutManifest(tb, on.Home()+"/.config/BraveSoftware/Brave-Browser/NativeMessagingHosts", launcher), on.PutManifest(tb, on.Home()+"/.mozilla/native-messaging-hosts", launcher)}
			// another program's: a manifest under the same name with its own launcher, and a unit of a tool named ur
			others := []string{on.PutManifest(tb, on.Home()+"/.config/chromium/NativeMessagingHosts", "/opt/other/native-host/ur-native-host"), units + "/ur@other.service", on.Home() + "/bin/ur"}
			for _, file := range others[1:] {
				if err := on.WriteFile(file, []byte("[Service]\nExecStart=/opt/other/bin/tool\n"), 0o755); err != nil {
					tb.Fatal(err)
				}
			}
			on.CutShort(tb)

			before := userOffTree(tb, on)
			data := userOffFiles(tb, on, on.State(), nil)
			steps := len(on.RootSteps())
			// without a ur that runs there is no data question: this script never deletes it
			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", command}, userOffAnswer{userOffRemoveQuestion, "y"})
			tb.Logf("%s:\n%s\nas root: %q", on.Name, screen, on.RootSteps()[steps:])
			if !strings.Contains(screen, userOffBroken) || strings.Contains(screen, userOffDataQuestion) {
				tb.Errorf("%s: the script does not say ur doesn't run, or asks to delete its data", on.Name)
			}

			for _, file := range append([]string{units + "/ur@default.service", units + "/ur@default.socket", units + "/default.target.wants/ur@default.service",
				units + "/sockets.target.wants/ur@default.socket", "/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur"}, ours...) {
				if on.Exists(file) {
					tb.Errorf("%s: %s is still there", on.Name, file)
				}
			}
			on.RequireNoDaemon(ctx, tb)
			// nothing went or changed that is not ur's, the harnesses' files among it
			mine := append([]string{units, "/usr/local/lib/ur", on.Home() + "/.local/state/ur/update.json", on.Home() + "/.cache/ur/update"}, ours...)
			for _, change := range userOffChanges(before, userOffTree(tb, on)) {
				_, file, _ := strings.Cut(change, " ")
				if slices.Contains(others, file) || !strings.HasPrefix(file, "/usr/local/bin/") && !slices.ContainsFunc(mine, func(one string) bool { return file == one || strings.HasPrefix(file, one+"/") }) {
					tb.Errorf("%s: %s", on.Name, change)
				}
			}
			requireUserOffAsItWas(tb, on, data)
			for file := range data {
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
			on.RequireLive(tb)

			// only the data is left now: the script names it and how to remove it, and has nothing to ask
			on.PutAway(tb, others[2])
			again := requireUserOffQuiet(ctx, tb, on, command)
			if !strings.Contains(again, on.State()+" (") || !strings.Contains(again, userOffSafely) {
				tb.Errorf("%s: with only the data left the script says:\n%s", on.Name, again)
			}

			revokeUserOff(ctx, tb, world.Phone.app, on.Binding.SidecarId)
			if tb.Failed() {
				tb.FailNow()
			}
		}
		privacy.Check(ctx, tb)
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

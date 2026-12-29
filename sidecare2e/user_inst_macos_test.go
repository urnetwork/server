//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-15: uninstall.sh on a Mac, over a bundle, its links, a LaunchAgent and a package's receipt.

package sidecare2e

import (
	"context"
	_ "embed"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// macOS's own programs that uninstall.sh and ur ask, as far as they do. The computer's record of what ran is their log.
var (
	//go:embed testdata/inst15/launchctl.py
	userOffLaunchctl []byte
	//go:embed testdata/inst15/pkgutil.sh
	userOffPkgutil []byte
	//go:embed testdata/inst15/codesign.sh
	userOffCodesign []byte
)

const (
	userOffMacLib = "/usr/local/lib/ur"
	// What the release's .pkg writes its receipt as (build's build-ur-macos.sh), and the product around it (§38.14).
	userOffMacReceipt = "network.ur.cli.pkg"
	userOffMacProduct = "network.ur.cli"
	// The Installer's work for the release's .pkg, $2 its receipt and $1 the bundle's archive: the bundle, its
	// postinstall's three links, and the receipt with every folder and file of its own payload.
	userOffMacPackage = `set -e
curl -fsSLo /tmp/ur.tar.gz "$1"
sudo mkdir -p /usr/local/lib/ur /usr/local/bin /var/db/receipts
sudo tar --no-same-owner -xzf /tmp/ur.tar.gz -C /usr/local/lib/ur ur.app
for name in ur git-remote-ur git-credential-ur; do sudo ln -sfn /usr/local/lib/ur/ur.app/Contents/MacOS/ur /usr/local/bin/$name; done
cd /
{ printf '%s\n' usr usr/local usr/local/lib; find usr/local/lib/ur; } | sudo tee "/var/db/receipts/$2.files" > /dev/null
rm /tmp/ur.tar.gz`
	// What codesign.sh compares a bundle with.
	userOffMacSign = `cd "$1" && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k 2`
)

// The release with a Mac's bundle whose ur takes a Mac's folders and a LaunchAgent, and has the extension's id, so that
// it writes the manifests of Chromium's browsers.
func userOffMacRelease(t *testing.T, kit *releaseKit) *computetest.FakeRelease {
	t.Helper()
	return kit.promote(t, kit.release(t, releaseKitFirst, func(args *computetest.FakeReleaseArgs) {
		program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: args.Version, Pair: args.Pair, Goos: "darwin", ChromeIds: []string{userDocExtension}})
		if err != nil {
			t.Fatal(err)
		}
		data, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseTarGz, Version: args.Version, Goos: "darwin", Goarch: computer.MacosGoarch, Program: program})
		if err != nil {
			t.Fatal(err)
		}
		args.Files[computetest.FakeReleaseArtifactName(args.Version, computetest.FakeReleaseTarGz, "darwin", computer.MacosGoarch)] = data
	}))
}

// A Mac with ur on it, by install.sh where receipt is empty and otherwise by the .pkg that leaves receipt, its bundle
// signed. Answers the bundle too.
func (self *userOffWorld) NewMac(ctx context.Context, t testing.TB, name string, receipt string) (*userOffComputer, string) {
	t.Helper()
	on := self.LayOut(t, name, computetest.FakeInstallByScript, &computer.Args{Family: computer.Macos, Programs: map[string][]byte{
		"/usr/bin/launchctl": userOffLaunchctl, "/usr/bin/pkgutil": userOffPkgutil, "/usr/bin/codesign": userOffCodesign,
	}}, "claude")
	bundle := userOffMacLib + "/" + self.release.Version + "/ur.app"
	if receipt == "" {
		if result, err := on.Install(ctx, self.release); err != nil {
			t.Fatalf("install ur on the %s: %v\n%+v", name, err, result)
		}
	} else {
		bundle = userOffMacLib + "/ur.app"
		archive := computetest.FakeReleaseArtifactName(self.release.Version, computetest.FakeReleaseTarGz, "darwin", computer.MacosGoarch)
		on.Do(ctx, t, 0, "/bin/sh", "-c", userOffMacPackage, "installer", computetest.FakeReleaseArtifactUrl+"/v"+self.release.Version+"/"+archive, receipt)
	}
	if err := on.WriteFile("/usr/lib/computer/signed", []byte(on.Do(ctx, t, 0, "/bin/sh", "-c", userOffMacSign, "sign", bundle)), 0o644); err != nil {
		t.Fatal(err)
	}
	return on, bundle
}

// What ur and macOS's programs were asked since from, and each step sudo took, in order: codesign's by the bundle it
// was asked for, and one line for a bundle asked for again at once.
func (self *userOffComputer) MacAsked(t testing.TB, from int) []string {
	t.Helper()
	asked := []string{}
	for _, exec := range self.Execs()[from:] {
		line := exec.String()
		switch path.Base(exec.Path) {
		case "codesign":
			bundle, found := strings.CutPrefix(line, `codesign --verify --strict -R=anchor apple generic and certificate leaf[subject.OU] = "6BGU69Q742" `)
			if !found {
				t.Errorf("%s: codesign was asked %q", self.Name, line)
			}
			line = "codesign " + bundle
		case "ur", "pkgutil", "launchctl", "sudo":
		default:
			continue
		}
		// a step of sudo's is there once, as sudo's own
		if !exec.Root || path.Base(exec.Path) == "sudo" {
			asked = append(asked, line)
		}
	}
	return slices.Compact(asked)
}

// Two Macs of Dana's, one with ur by install.sh and one by the .pkg, each with its LaunchAgent and the browsers'
// manifests: uninstall.sh asks macOS whose each ur is, has ur take its LaunchAgent out, and removes the bundle, its
// links and the package's receipt. A bundle whose signature does not verify stays, and so does a file of the person's
// where the receipt lists one of ur's.
func TestE2eUserInst15(t *testing.T) {
	run := newUserVariantRun(t, "INST-15", "default")
	newCaseClose(t, "INST-15", nil)
	kit := newReleaseKit(t, 115)
	release := userOffMacRelease(t, kit)
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.WriteNote(ctx, tb, privacy)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		folder := userOffMacLib + "/" + release.Version
		const (
			remote     = "rm -f /usr/local/bin/git-remote-ur"
			credential = "rm -f /usr/local/bin/git-credential-ur"
			command    = "rm -f /usr/local/bin/ur"
		)
		for i, test := range []struct {
			name    string
			receipt string
			plan    string
			// what it asks before the person's yes, and what sudo does after ur's own steps
			first []string
			after []string
			root  []string
			gone  []string
		}{
			{
				name: "mac", plan: "Remove /usr/local/bin/ur (script install) under " + userOffMacLib + ".",
				first: []string{"pkgutil --files " + userOffMacReceipt, "pkgutil --files " + userOffMacProduct, "codesign " + folder + "/ur.app"},
				after: []string{"codesign " + folder + "/ur.app", "sudo " + remote, "codesign " + folder + "/ur.app", "sudo " + credential, "codesign " + folder + "/ur.app", "sudo " + command,
					"codesign " + folder + "/ur.app", "sudo rm -rf " + folder + "/ur.app " + folder + "/LICENSE " + folder + "/NOTICE", "sudo rmdir " + folder,
					"sudo rmdir " + userOffMacLib + "/.incoming", "sudo rmdir " + userOffMacLib},
				root: []string{remote, credential, command, "rm -rf " + folder + "/ur.app " + folder + "/LICENSE " + folder + "/NOTICE", "rmdir " + folder,
					"rmdir " + userOffMacLib + "/.incoming", "rmdir " + userOffMacLib},
				gone: []string{"network.ur.ur.default", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/bin/ur", folder},
			},
			{
				name: "mac with the .pkg", receipt: userOffMacReceipt, plan: "Remove /usr/local/bin/ur (installed by the .pkg " + userOffMacReceipt + ") under " + userOffMacLib + ".",
				first: []string{"pkgutil --files " + userOffMacReceipt, "codesign " + userOffMacLib + "/ur.app", "pkgutil --files " + userOffMacReceipt, "codesign " + userOffMacLib + "/ur.app"},
				after: []string{"codesign " + userOffMacLib + "/ur.app", "sudo " + remote, "codesign " + userOffMacLib + "/ur.app", "sudo " + credential, "codesign " + userOffMacLib + "/ur.app", "sudo " + command, "codesign " + userOffMacLib + "/ur.app",
					"sudo rm -rf " + userOffMacLib + "/ur.app", "pkgutil --files " + userOffMacReceipt, "sudo pkgutil --forget " + userOffMacReceipt, "sudo rmdir " + userOffMacLib},
				root: []string{remote, credential, command, "rm -rf " + userOffMacLib + "/ur.app", "pkgutil --forget " + userOffMacReceipt, "rmdir " + userOffMacLib},
				gone: []string{"network.ur.ur.default", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/bin/ur", userOffMacLib + "/ur.app", "The package receipt " + userOffMacReceipt},
			},
		} {
			on, bundle := world.NewMac(ctx, tb, test.name, test.receipt)
			world.Enroll(ctx, tb, on, "claude")
			agent := on.Home() + "/Library/LaunchAgents/network.ur.ur.default.plist"
			if data, err := on.ReadFile(agent); err != nil || !strings.Contains(string(data), "/ur</string>") {
				tb.Fatalf("%s: ur install-daemon wrote no LaunchAgent: %v\n%s", on.Name, err, data)
			}
			support := on.Home() + "/Library/Application Support"
			launcher := on.State() + "/native-host/ur-native-host"
			// ur's own, and Firefox's, which ur writes none for yet
			manifests := []string{on.PutManifest(tb, support+"/Mozilla/NativeMessagingHosts", launcher)}
			for _, browser := range []string{"/Google/Chrome", "/Chromium", "/Microsoft Edge", "/BraveSoftware/Brave-Browser"} {
				name := support + browser + "/NativeMessagingHosts/network.ur.ur.json"
				if data, err := on.ReadFile(name); err != nil || !strings.Contains(string(data), `"`+launcher+`"`) {
					tb.Fatalf("%s: ur install-daemon wrote no manifest at %s: %v\n%s", on.Name, name, err, data)
				}
				manifests = append(manifests, name)
			}
			other := on.PutManifest(tb, support+"/Vivaldi/NativeMessagingHosts", "/opt/other/native-host/ur-native-host")
			on.AwaitListed(ctx, tb, true)
			on.CutUninstall(ctx, tb, run, uint64(i), 2)
			started, steps := len(on.Execs()), len(on.RootSteps())

			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"}, userOffAnswer{Asked: userOffDataQuestion, Typed: ""})
			asked := on.MacAsked(tb, started)
			tb.Logf("%s:\n%s\nasked: %q", on.Name, screen, asked)
			plan, rest, _ := strings.Cut(screen, userOffRemoveQuestion)
			for _, words := range []string{test.plan, "network.ur.ur.default", "Data: " + on.State() + " ("} {
				if !strings.Contains(plan, words) {
					tb.Errorf("%s: the plan does not say %q", on.Name, words)
				}
			}
			for _, file := range manifests {
				if !strings.Contains(plan, "Remove "+file) {
					tb.Errorf("%s: the plan does not name %s", on.Name, file)
				}
			}
			want := slices.Concat(test.first, []string{"ur --version", "ur --instance=default uninstall --all --yes", "ur --instance=default uninstall-daemon",
				"launchctl bootout gui/1000/network.ur.ur.default"}, test.after)
			if !slices.Equal(asked, want) {
				tb.Errorf("%s: what ran in order is\n%s\nwant\n%s", on.Name, strings.Join(asked, "\n"), strings.Join(want, "\n"))
			}
			if removals := on.RootSteps()[steps:]; !slices.Equal(removals, test.root) {
				tb.Errorf("%s: sudo ran %q, want %q", on.Name, removals, test.root)
			}
			if err := on.CheckRoot(on.RootSteps()...); err != nil {
				tb.Errorf("%s: %v", on.Name, err)
			}

			for _, file := range append([]string{bundle, userOffMacLib, "/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", agent,
				"/var/db/receipts/" + userOffMacReceipt + ".files"}, manifests...) {
				if on.Exists(file) {
					tb.Errorf("%s: %s is still there", on.Name, file)
				}
			}
			if !on.Exists(other) || !on.Exists(on.State()) {
				tb.Errorf("%s: another program's manifest or the data is gone", on.Name)
			}
			on.RequireNoDaemon(ctx, tb)
			requireUserOffOwn(tb, on, userOffClaudeFiles...)
			_, gone, _ := strings.Cut(rest, "\nRemoved:\n")
			gone, kept, _ := strings.Cut(gone, "\nKept:\n")
			for _, words := range slices.Concat(test.gone, manifests) {
				if !slices.Contains(strings.Split(gone, "\n"), "  "+words) {
					tb.Errorf("%s: the summary does not say %q went:\n%s", on.Name, words, rest)
				}
			}
			if !strings.Contains(kept, on.State()+" (") {
				tb.Errorf("%s: the summary does not name the data kept:\n%s", on.Name, rest)
			}
			on.AwaitListed(ctx, tb, false)
			on.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)
			on.Showed("uninstall.sh", screen, test.plan, on.State()+" (")
			if tb.Failed() {
				tb.FailNow()
			}
		}

		requireUserOffMacUnverified(ctx, tb, world)
		requireUserOffMacChanged(ctx, tb, world)
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}

// A bundle that no longer holds what was signed is named and left alone, with its links: nothing is asked, and nothing
// changes.
func requireUserOffMacUnverified(ctx context.Context, t testing.TB, world *userOffWorld) {
	t.Helper()
	for _, test := range [][2]string{{"mac with another's bundle", ""}, {"mac with another's .pkg", userOffMacReceipt}} {
		on, bundle := world.NewMac(ctx, t, test[0], test[1])
		if err := on.WriteFile(bundle+"/Contents/Info.plist", []byte("<plist version=\"1.0\"><dict/></plist>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before, started, steps := userOffTree(t, on), len(on.Execs()), len(on.RootSteps())
		screen := on.At(ctx, t, 0, []string{"/bin/sh", "-c", userOffUninstall})
		for _, words := range []string{"Keep " + bundle + ". Its URnetwork signature did not verify.", "/usr/local/bin/ur is not URnetwork's: left alone.", "No ur of URnetwork's is on this computer."} {
			if !strings.Contains(screen, words) {
				t.Errorf("%s: the script does not say %q:\n%s", on.Name, words, screen)
			}
		}
		if changes := userOffChanges(before, userOffTree(t, on)); len(changes) != 0 || len(on.RootSteps()) != steps || len(on.UrRan(started)) != 0 {
			t.Errorf("%s: a bundle nobody can vouch for was run or changed: %q", on.Name, changes)
		}
		on.Showed("uninstall.sh", screen, "Its URnetwork signature did not verify.")
	}
}

// Also: the receipt lists two files the person has changed since. The one in ur's own folder is ur's by its path and
// goes; the one in the folder every program shares is a script of theirs now, and stays as it is.
func requireUserOffMacChanged(ctx context.Context, t testing.TB, world *userOffWorld) {
	t.Helper()
	on, bundle := world.NewMac(ctx, t, "mac with changed files", userOffMacProduct)
	const (
		notice = userOffMacLib + "/NOTICE"
		remote = "/usr/local/bin/git-remote-ur"
		theirs = "#!/bin/sh\necho 'a helper of my own'\n"
	)
	receipt := "/var/db/receipts/" + userOffMacProduct + ".files"
	listed, err := on.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	on.Do(ctx, t, 0, "sudo", "rm", remote)
	for name, data := range map[string]string{receipt: string(listed) + strings.TrimPrefix(notice, "/") + "\n" + strings.TrimPrefix(remote, "/") + "\n", notice: "a note of my own\n", remote: theirs} {
		if err := on.WriteFile(name, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	steps := len(on.RootSteps())
	screen := on.At(ctx, t, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"})
	t.Logf("%s:\n%s", on.Name, screen)
	for _, words := range []string{"(installed by the .pkg " + userOffMacProduct + ")", "Remove " + notice + ".", remote + " is not URnetwork's: left alone."} {
		if !strings.Contains(screen, words) {
			t.Errorf("%s: the script does not say %q", on.Name, words)
		}
	}
	want := []string{"rm -f /usr/local/bin/git-credential-ur", "rm -f /usr/local/bin/ur", "rm -rf " + bundle, "rm -f " + notice, "pkgutil --forget " + userOffMacProduct, "rmdir " + userOffMacLib}
	if removals := on.RootSteps()[steps:]; !slices.Equal(removals, want) {
		t.Errorf("%s: sudo ran %q, want %q", on.Name, removals, want)
	}
	if data, err := on.ReadFile(remote); err != nil || string(data) != theirs {
		t.Errorf("%s: the person's own helper changed: %v\n%s", on.Name, err, data)
	}
	if on.Exists(userOffMacLib) || on.Exists(receipt) {
		t.Errorf("%s: ur's folder or its receipt is still there", on.Name)
	}
	on.Showed("uninstall.sh", screen, remote+" is not URnetwork's: left alone.")
}

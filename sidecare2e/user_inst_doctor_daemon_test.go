//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-23: ur doctor where ur was updated and moved while the daemon of the release before still runs. The app that
// looks for the daemon runs in a process of its own.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The URnetwork app on the desktop: this test binary, started again under the app's name with its release's version.
const (
	userDocApp    = "urnetwork"
	userDocAppEnv = "UR_INST_DESKTOP_APP"
	// The extension's id, which a release's ur names in the browsers' manifests.
	userDocExtension = "abcdefghabcdefghabcdefghabcdefgh"
	userDocUnit      = ".config/systemd/user/ur@default.service"
	userDocManifest  = ".config/google-chrome/NativeMessagingHosts/network.ur.ur.json"
)

// How long the app waits for the daemon before it says what it has.
const userDocAppTimeout = 30 * time.Second

// What the app shows of the computer's daemon.
type userDocAppReport struct {
	Error  string `json:"error,omitempty"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Takes the process over before the test flags parse, where a case starts this binary as the desktop app.
func init() {
	version := os.Getenv(userDocAppEnv)
	if filepath.Base(os.Args[0]) != userDocApp || version == "" {
		return
	}
	sidecar.Version = version
	report := &userDocAppReport{}
	app, err := sdk.NewSidecarRemote(nil, sdk.DefaultSidecarSettings())
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), userDocAppTimeout)
		err = s5Wait(ctx, func() error {
			if report.State, report.Reason = app.GetState(), app.GetStateReason(); report.State != string(sidecar.SidecarStateOnline) {
				return fmt.Errorf("the app shows %s %s", report.State, report.Reason)
			}
			return nil
		})
		cancel()
		app.Close()
	}
	if err != nil {
		report.Error = err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// The desktop app of ur's own release opens, and reaches the computer's daemon.
func (self *userOffComputer) RequireApp(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	result, err := self.Run(ctx, &computer.Command{Argv: []string{self.Home() + userDocRecorded + "/" + userDocApp},
		Env: append(slices.Clone(self.Env), userDocAppEnv+"="+computetest.FakeReleaseBinaryVersion(self.World.release.Version))})
	report := &userDocAppReport{}
	if err == nil {
		err = json.Unmarshal([]byte(result.Stdout), report)
	}
	if err != nil || report.Error != "" {
		t.Errorf("%s: the desktop app does not reach the daemon: %v %s\n%+v", self.Name, err, report.Error, result)
	}
}

// Chrome starts the extension's host as its manifest says, and the extension asks it for ur's status. Holds that the
// daemon of ur's own release answers.
func (self *userOffComputer) RequireExtension(ctx context.Context, t testing.TB) {
	t.Helper()
	data, err := self.ReadFile(self.Home() + "/" + userDocManifest)
	if err != nil {
		t.Errorf("%s: %v", self.Name, err)
		return
	}
	var manifest struct {
		Path           string   `json:"path"`
		AllowedOrigins []string `json:"allowed_origins"`
	}
	origin := "chrome-extension://" + userDocExtension + "/"
	if err := json.Unmarshal(data, &manifest); err != nil || !slices.Contains(manifest.AllowedOrigins, origin) {
		t.Errorf("%s: Chrome's manifest does not let the extension in: %v\n%s", self.Name, err, data)
		return
	}
	const request = `{"jsonrpc":"2.0","id":7,"method":"status"}`
	frame := append(binary.NativeEndian.AppendUint32(nil, uint32(len(request))), request...)
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	result, err := self.Run(ctx, &computer.Command{Argv: []string{manifest.Path, origin}, Env: self.Env, Stdin: bytes.NewReader(frame)})
	if err != nil || len(result.Stdout) < 4 || uint64(len(result.Stdout)-4) < uint64(binary.NativeEndian.Uint32([]byte(result.Stdout))) {
		t.Errorf("%s: the extension's host answers no message: %v\n%+v", self.Name, err, result)
		return
	}
	var reply struct {
		Id     int `json:"id"`
		Result struct {
			Version string `json:"version"`
		} `json:"result"`
	}
	message := result.Stdout[4 : 4+binary.NativeEndian.Uint32([]byte(result.Stdout))]
	if err := json.Unmarshal([]byte(message), &reply); err != nil || reply.Id != 7 || reply.Result.Version != computetest.FakeReleaseBinaryVersion(self.World.release.Version) {
		t.Errorf("%s: the extension's host says %s, %v", self.Name, message, err)
	}
}

// Opens a session of a recorded harness that the person leaves open after its turn, and returns once the turn is over:
// the daemon counts the run from the session's first hook on, while the turn still runs ur. The answer ends the session,
// as the person who closes its window does.
func (self *userOffComputer) OpenSession(ctx context.Context, t testing.TB, harness string, script *inst1Script) func() {
	t.Helper()
	open := *script
	open.Stay = true
	text, err := json.Marshal(&open)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	process, err := self.Start(&computer.Command{Argv: []string{self.Home() + userDocRecorded + "/" + harness}, Stdin: reader,
		Env: append(slices.Clone(self.Env), inst1SessionEnv+"="+string(text))})
	if err != nil {
		t.Fatal(err)
	}
	end := func() {
		writer.Close()
		process.Stop()
	}
	t.Cleanup(end)
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	var report *inst1Report
	if err := s5Wait(ctx, func() error {
		stdout, stderr := process.Output()
		report = &inst1Report{}
		if err := json.NewDecoder(strings.NewReader(stdout)).Decode(report); err != nil {
			return fmt.Errorf("its turn is not over: %w\n%s", err, stderr)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the recorded %s session: %v", self.Name, harness, err)
	}
	if report.Error != "" {
		t.Fatalf("%s: the recorded %s session: %s", self.Name, harness, report.Error)
	}
	return end
}

// Waits until the daemon that runs counts so many open runs, as a restart's preview says them.
func (self *userOffComputer) AwaitOpenRuns(ctx context.Context, t testing.TB, want int) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		var activity struct {
			Open int `json:"open"`
		}
		if err := self.call(ctx, "status.hooks", struct{}{}, &activity); err != nil {
			return err
		}
		if activity.Open != want {
			return fmt.Errorf("it counts %d", activity.Open)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %d open runs: %v", self.Name, want, err)
	}
}

// Dana updated ur while the daemon of the release before still ran, from a unit, a Codex and an extension's launcher
// that name the ur she has since moved, and Chrome's manifest is gone. ur doctor names all of it, says which open run a
// restart ends, and on her yes writes what ur install-daemon and ur install write.
func TestE2eUserInst23(t *testing.T) {
	stamp := &computetest.FakeReleaseUrArgs{ChromeIds: []string{userDocExtension}}
	runUserDoc(t, &userDocCase{Name: "INST-23", Host: 123, Variants: []string{"default"}, Stamp: stamp, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		on := world.NewRecorded(ctx, t, "laptop", "codex")
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if err := on.Symlink(executable, on.Home()+userDocRecorded+"/"+userDocApp); err != nil {
			t.Fatal(err)
		}
		world.Enroll(ctx, t, on, "codex")
		record := world.Record(ctx, t, on)
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
		// what ur install-daemon and ur install wrote, which the fixes have to write again
		templates := func() map[string]string {
			files := map[string]string{}
			for _, name := range []string{on.Home() + "/" + userDocUnit, on.Home() + "/" + userDocManifest, on.State() + "/native-host/ur-native-host", on.Home() + "/.codex/hooks.json"} {
				data, err := on.ReadFile(name)
				if err != nil {
					t.Fatalf("%s: %v", on.Name, err)
				}
				files[name] = string(data)
			}
			return files
		}
		healthy := templates()

		// ur's old place, and everything that names it
		on.InstallOld(ctx, t, "codex")
		on.Do(ctx, t, 0, userDocOldUr, "install-daemon")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.Session(ctx, t, "codex", &inst1Script{Trust: true})
		script := userDocScript(privacy, "a prompt of a session left open")
		end := on.OpenSession(ctx, t, "codex", script)
		on.AwaitOpenRuns(ctx, t, 1)
		on.Do(ctx, t, 0, "sudo", "rm", "-r", "/opt/ur")
		if err := os.Remove(on.Host(on.Home() + "/" + userDocManifest)); err != nil {
			t.Fatal(err)
		}
		second := world.kit.promote(world.t, userDocRelease(world.t, world.kit, releaseKitSecond, stamp))
		if result, err := on.Install(ctx, second); err != nil {
			t.Fatalf("update ur: %v\n%+v", err, result)
		}

		// 1. Every line with its fix, and a no changes nothing: the old daemon and Dana's session go on.
		fails := []string{
			"The daemon runs " + releaseKitFirst + ", this ur is " + releaseKitSecond + ". The unit names " + userDocOldUr + ", which is gone. Restart the unit.",
			"The extension's host manifest for Chrome is missing; launcher is changed.",
			userDocCodexOld,
		}
		daemons := on.daemons(t)
		var screen string
		requireUserOffIdle(t, on, "ur doctor and a no", func() { screen = on.Doctor(ctx, t, 1, userOffAnswer{"Apply these 3 fixes? [y/N] ", "n"}) })
		requireUserDocFails(t, on, screen, fails...)
		if !strings.Contains(screen, "\n1 open run. Restart the default daemon. Open runs may be interrupted (") {
			t.Errorf("the preview does not name the daemon's open run:\n%s", screen)
		}
		if now := on.daemons(t); !maps.Equal(now, daemons) {
			t.Errorf("a no restarted the daemon: %v, was %v", now, daemons)
		}
		on.AwaitOpenRuns(ctx, t, 1)

		// 2. One yes, and each is as its own command writes it.
		screen = on.Doctor(ctx, t, 0, userOffAnswer{"Apply these 3 fixes? [y/N] ", "y"})
		for _, line := range fails {
			requireUserDocSays(t, on, screen, "✓ Fixed "+line)
		}
		end()
		world.release = second
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		// the run the restart cut short is whole in Dana's record
		world.Ran(script)
		record.AwaitRun(ctx, t, "codex", script)
		for pid := range on.daemons(t) {
			if daemons[pid] {
				t.Errorf("the daemon of the release before still runs as %d", pid)
			}
		}
		if changes := userOffChanges(healthy, templates()); len(changes) != 0 {
			t.Errorf("the fixes wrote other than ur install-daemon and ur install: %q", changes)
		}
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		// 3. The app and the extension reach the new daemon. A Codex call through the gateway is TestE2eUserInst23Gateway's.
		on.RequireApp(ctx, t)
		on.RequireExtension(ctx, t)

		// Also: somebody else's program has the gateway's port. ur doctor names it, and has nothing to fix it with.
		if err := on.call(ctx, sidecar.DaemonMethodGatewayGrants, &sidecar.GatewayGrantsParams{Action: sidecar.GatewayGrantsActionMake, Harness: "codex"}, nil); err != nil {
			t.Fatalf("make a gateway grant: %v", err)
		}
		if words := on.Do(ctx, t, 0, "ur", "gateway", "grants"); !strings.Contains(words, "codex") {
			t.Errorf("ur gateway grants does not list Codex's:\n%s", words)
		}
		on.Do(ctx, t, 0, "ur", "install-daemon")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		status := on.AwaitGateway(ctx, t, func(status *sidecar.GatewayServerStatus) bool { return status.Serving })
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
		for _, unit := range []string{"ur@default.service", "ur@default.socket"} {
			on.Do(ctx, t, 0, "systemctl", "--user", "stop", unit)
		}
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(status.Port))
		holder, err := on.Start(&computer.Command{Argv: []string{"python3", "-m", "http.server", "--bind", "127.0.0.1", strconv.Itoa(status.Port)}, Person: "sam"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { holder.Stop() })
		if err := s5Wait(ctx, func() error {
			connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
			if err == nil {
				connection.Close()
			}
			return err
		}); err != nil {
			t.Fatalf("Sam's program does not serve the port: %v", err)
		}
		on.Do(ctx, t, 0, "systemctl", "--user", "start", "ur@default.service")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.AwaitGateway(ctx, t, func(status *sidecar.GatewayServerStatus) bool {
			return slices.ContainsFunc(status.Addresses, func(at sidecar.GatewayAddressStatus) bool { return at.InUse })
		})
		daemons = on.daemons(t)
		screen = on.DoctorIdle(ctx, t, 1)
		failed := userDocLines(screen, "✗")
		if len(failed) != 2 || failed[0] != "Another process holds the gateway port. Check ur gateway status before restarting." ||
			// named by its file, which python3 is a link to
			!strings.Contains(failed[1], fmt.Sprintf("%s is held by another process, pid %d (python3", address, holder.Pid())) ||
			!strings.HasSuffix(failed[1], "Check the port holder with ur gateway status.") {
			t.Errorf("ur doctor does not name who holds the gateway's port: %q", failed)
		}
		if userDocSection(screen, userDocProposed) != nil || !maps.Equal(on.daemons(t), daemons) {
			t.Errorf("ur doctor offers a fix for a port it cannot have:\n%s", screen)
		}
		if err := holder.Stop(); err != nil {
			t.Fatal(err)
		}
		on.Do(ctx, t, 0, "systemctl", "--user", "stop", "ur@default.service")
		for _, unit := range []string{"ur@default.socket", "ur@default.service"} {
			on.Do(ctx, t, 0, "systemctl", "--user", "start", unit)
		}
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.AwaitGateway(ctx, t, func(status *sidecar.GatewayServerStatus) bool { return status.Serving })
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
	}})
}

// Waits until the daemon's gateway is as is asks, and answers its status.
func (self *userOffComputer) AwaitGateway(ctx context.Context, t testing.TB, is func(status *sidecar.GatewayServerStatus) bool) *sidecar.GatewayServerStatus {
	t.Helper()
	status := &sidecar.GatewayServerStatus{}
	if err := s5Wait(ctx, func() error {
		*status = sidecar.GatewayServerStatus{}
		if err := self.call(ctx, sidecar.DaemonMethodGatewayStatus, struct{}{}, status); err != nil {
			return err
		}
		if !is(status) {
			return fmt.Errorf("it is %+v", status)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the gateway: %v", self.Name, err)
	}
	return status
}

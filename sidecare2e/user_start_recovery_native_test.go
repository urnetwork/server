//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// Dana recovers in a terminal, by the stock `ur login --recover` and its daemon, which take the 12 words from the
// terminal alone.
func TestE2eUserStart5Terminal(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be absolute")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git to read the native export")
	}
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range hosts.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and ur with the same synthetic .example host table")
		}
	}
	client := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	api, err := url.Parse(client.ApiUrl)
	if err != nil || !strings.HasPrefix(api.Host, "api.") || !strings.HasSuffix(api.Host, ".example") {
		t.Fatal("the native recovery fixture requires a synthetic API origin")
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		closing.join(settings)
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.Hosts.DnsRoot = client.UserRoot + "."
		settings.KeyResyncInterval = time.Second
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = strings.TrimPrefix(api.Host, "api.")
		settings.T3.Sidecar.ApiOrigin = client.ApiUrl
		settings.T3.Sidecar.AuthOrigin = client.AuthUrl
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
		world := NewWorld(t, settings)
		defer world.Close()
		clock, sequencer := installUserStart5NativeClock(t, world)
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network := newUserRecoveryNetwork(ctx, t, world, "dana-native-recovery")
		owner := network.Owner()
		originalId := owner.Sidecar().Identity().SidecarId

		// Use the local account's real password login, not a fabricated JWT.
		_, login, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
		if !ok {
			t.Fatal("the private network has no locally provisioned owner")
		}
		var signedIn model.AuthLoginWithPasswordResult
		site1LoginCall(t, ctx, world.T3().Api(), http.MethodPost, "/auth/login-with-password", "",
			&model.AuthLoginWithPasswordArgs{UserAuth: login, Password: "password"}, &signedIn)
		if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
			t.Fatal("the private account did not sign in")
		}
		bearer := "Bearer " + *signedIn.Network.ByJwt

		donor := startS5NativeUr(t, ctx, binary, world, client)
		defer donor.close()
		if err := donor.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		lost := enrollS5NativeUrAs(t, ctx, donor, world, network, bearer)
		approveUserStartSelectionDevice(ctx, t, owner, lost, network.MemberId())
		awaitUserStartSelectionNetworks(ctx, t, donor, lost)

		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		const path = "start-five-private.txt"
		const content = "The original private file survives a fresh native profile."
		evs, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		written, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
		if err != nil {
			t.Fatalf("write the pre-loss file: %v", err)
		}
		words, key := makeUserStart5Code(ctx, t, donor, network, false)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		awaitUserStart5NativeWraps(t, ctx, network, key)
		original, err := sequencer.Read(ctx, network.NetworkId, 0)
		if err != nil || len(original.SignedGenesis) == 0 {
			t.Fatalf("read the pre-loss signed genesis: %v", err)
		}
		select {
		case <-donor.done:
			t.Fatalf("the donor had already exited before losing it: %v", donor.err)
		default:
		}
		lostAt := time.Now()
		donor.close()
		if donor.err != nil && !errors.Is(donor.err, context.Canceled) {
			t.Fatalf("stop the native donor: %v", donor.err)
		}
		if err := donor.process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("the native donor process was not reaped by its stop: %v", err)
		}
		owner.Close()

		fresh := startS5NativeUr(t, ctx, binary, world, client)
		defer fresh.close()
		if err := fresh.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		replacement := enrollS5NativeUrAs(t, ctx, fresh, world, network, bearer)
		if replacement.SidecarId == lost.SidecarId || replacement.SidecarId == originalId {
			t.Fatal("the replacement reused a lost identity")
		}
		userRecoveryWait(ctx, t, "rows-only joining by the replacement daemon", func() (bool, error) {
			statuses, err := readUserStartSelectionNetworks(ctx, fresh)
			if err != nil || len(statuses) != 1 {
				return false, err
			}
			status := statuses[0]
			return status.Config == string(sidecar.SidecarConfigFollowerCatchingUp) && strings.Contains(status.Reason, "joining: the log applied rows-only"), nil
		})
		app := openUserStartSelectionRemote(t, fresh)
		defer closeUserStartSelectionRemote(t, app)
		if err := s5Wait(ctx, func() error {
			if id := app.GetSidecarId(); id != nil && id.String() == replacement.SidecarId.String() {
				return nil
			}
			return errors.New("the app has not opened the replacement daemon")
		}); err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(t.TempDir(), "recovered.git")
		assertUserStart5NativeReadHeld(ctx, t, fresh, repoId, destination)

		before, err := sequencer.Tip(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		// her words as arguments, in the environment or on stdin start no recovery
		for given, offer := range map[string]func(command *exec.Cmd){
			"as arguments":    func(command *exec.Cmd) { command.Args = append(command.Args, strings.Fields(string(words))...) },
			"as one argument": func(command *exec.Cmd) { command.Args[len(command.Args)-1] += "=" + string(words) },
			"on stdin":        func(command *exec.Cmd) { command.Stdin = strings.NewReader(string(words) + "\n") },
			"in the environment": func(command *exec.Cmd) {
				command.Env = append(slices.Clone(command.Env), "RECOVERY_CODE="+string(words), "UR_RECOVERY_CODE="+string(words), "URNETWORK_RECOVERY_CODE="+string(words))
			},
		} {
			step, cancel := context.WithTimeout(ctx, 20*time.Second)
			command := fresh.command(step, "login", "--recover")
			command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			offer(command)
			output, err := command.CombinedOutput()
			cancel()
			if command.ProcessState == nil || command.ProcessState.ExitCode() <= 0 || userStart5NativeWindow.Match(output) || bytes.Contains(output, []byte("this device is admitted")) {
				t.Errorf("ur took the words %s: %v", given, err)
			}
			if after, err := sequencer.Tip(ctx, network.NetworkId); err != nil || !proto.Equal(before, after) {
				t.Fatalf("the words %s changed the authorization tip: %v", given, err)
			}
		}
		mistyped := []byte("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon")
		invalid, err := enterUserStart5Native(t, ctx, fresh, mistyped)
		if err == nil || !bytes.Contains(invalid, []byte(sidecar.ErrRecoveryCodeChecksum.Error())) {
			t.Fatalf("the stock recovery command did not return the checksum refusal: %v", err)
		}
		if after, err := sequencer.Tip(ctx, network.NetworkId); err != nil || !proto.Equal(before, after) {
			t.Fatalf("a checksum failure changed the authorization tip: %v", err)
		}
		submitted := clock.Now()
		// api takes the proposal and its answer is lost, so ur finds its own proposal rather than file another
		disturbed := run.Disturb(t, world, 0, 1, userLostConfigDelta())
		pending, err := enterUserStart5Native(t, ctx, fresh, words)
		match := userStart5NativeWindow.FindSubmatch(pending)
		disturbed()
		if err != nil || match == nil {
			t.Fatalf("the native daemon did not file a recoverable pending proposal: %v", err)
		}
		proposal, err := hex.DecodeString(string(match[1]))
		if err != nil {
			t.Fatal("a native recovery proposal did not have a 32-byte ID")
		}
		shown, err := time.Parse(time.RFC3339, string(match[2]))
		if err != nil || shown.Before(submitted.Add(72*time.Hour-2*time.Second)) || shown.After(clock.Now().Add(72*time.Hour+time.Second)) {
			t.Fatal("the native recovery did not display a 72-hour activation deadline")
		}
		clock.advanceTo(shown.Add(-time.Minute))
		early := activateUserRecovery(ctx, t, network.NetworkId, proposal)
		if early.N != nil || early.RunAt == nil || !early.RunAt.Truncate(time.Second).Equal(shown) {
			t.Fatal("the worker did not preserve the full signed 72-hour window")
		}
		if admitted, err := sequencer.Admitted(ctx, network.NetworkId, replacement.SidecarId); err != nil || admitted {
			t.Fatalf("the replacement was admitted before the deadline: %v", err)
		}
		assertUserStart5NativeReadHeld(ctx, t, fresh, repoId, destination)

		clock.advanceTo(*early.RunAt)
		active := activateUserRecovery(ctx, t, network.NetworkId, proposal)
		if active.N == nil {
			t.Fatal("the original signed proposal did not activate at its deadline")
		}
		// Even a signed admission must not release recovered data before anchoring.
		assertUserStart5NativeReadHeld(ctx, t, fresh, repoId, destination)
		userRecoveryWait(ctx, t, "the stock daemon's recovery anchor", func() (bool, error) {
			answer, err := enterUserStart5Native(t, ctx, fresh, words,
				userStart5NativePrompt{"set a new recovery code now?", []byte("n"), false})
			return bytes.Contains(answer, []byte("recovered: this device is admitted and anchored")) &&
				bytes.Contains(answer, []byte("run ur keychain recovery-rotate to replace the code")), err
		})
		if err := s5Wait(ctx, func() error { return fresh.status(ctx, *active.N) }); err != nil {
			t.Fatalf("the native daemon did not reach the activated signed log: %v", err)
		}
		var anchor struct {
			NetworkID     sidecar.Id `json:"network_id"`
			GenesisSha256 []byte     `json:"genesis_sha256"`
		}
		nativeSocket, err := sidecar.DialDaemon(ctx, filepath.Join(fresh.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
			UrLocal: 1, Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: fresh.dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer nativeSocket.Close()
		genesis := bridge.GenesisChain(original.SignedGenesis)
		if err := nativeSocket.Call(ctx, "keychain.recovery_anchor", nil, false, &anchor); err != nil ||
			anchor.NetworkID != sidecar.Id(network.NetworkId) || !bytes.Equal(anchor.GenesisSha256, genesis[:]) {
			t.Fatalf("the recovered daemon did not report the pre-loss signed genesis: %v", err)
		}
		wantHistory := fmt.Sprintf("version %d at ref version %d by sidecar %s,", written.PathVersion, written.Version, originalId)
		userRecoveryWait(ctx, t, "the replacement's native signed file history", func() (bool, error) {
			history, err := fresh.run(ctx, "evs", "log", repoId.String(), path)
			return err == nil && strings.Contains(history, wantHistory), err
		})
		if report, err := fresh.run(ctx, "evs", "export", repoId.String(), destination); err != nil ||
			!strings.Contains(report, "refs/heads/main at ") || strings.Contains(report, " refused:") {
			t.Fatalf("the replacement did not export the recovered signed history: %v", err)
		}
		read := exec.CommandContext(ctx, git, "--git-dir="+destination, "show", "--no-textconv", "refs/heads/main:"+path)
		read.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		data, err := read.Output()
		if err != nil || !bytes.Equal(data, []byte(content)) {
			t.Fatalf("the exported signed file did not match its original bytes: %v", err)
		}
		closing.Plant(world.T3().Net().Capture(), "file", content)
		closing.Screens().Showed("recovered laptop", "file", string(data))
		closing.Screens().Says("recovered laptop", "file", content)
		closing.Screens().Showed("recovered laptop", "recovery", string(pending))
		closing.Screens().Says("recovered laptop", "recovery", "recovery filed as proposal "+hex.EncodeToString(proposal))

		for _, id := range []sidecar.Id{lost.SidecarId, originalId} {
			stdio, tty, err := runUserStart5NativeTerminal(ctx, t, fresh,
				[]string{"devices", "revoke", id.String()}, userStart5NativePrompt{userRevokeStillHave, []byte("no"), false},
				userStart5NativePrompt{userRevokeGoneSince, []byte(lostAt.UTC().Format(time.RFC3339Nano)), false},
				userStart5NativePrompt{"Revoke it?", []byte("y"), false})
			if err != nil || !bytes.Contains(tty, []byte(id.String())) || !bytes.Contains(stdio, []byte("device "+id.String()+" revoked at entry ")) {
				t.Fatalf("the recovered daemon could not revoke lost device %s: %v", id, err)
			}
			if admitted, err := sequencer.Admitted(ctx, network.NetworkId, id); err != nil || admitted {
				t.Fatalf("signed standing survived the old device's revocation: %v", err)
			}
		}
		effects := closing.Effects()
		for _, id := range []sidecar.Id{originalId, lost.SidecarId, replacement.SidecarId} {
			effects.Did("enrollment", id.String())
		}
		effects.Read("enrollment", func(ctx context.Context) ([]string, error) { return caseEnrolledSidecars(ctx, network.NetworkId) })
		historyLine := fmt.Sprintf("version %d at ref version %d by sidecar %s", written.PathVersion, written.Version, originalId)
		effects.Did("file version", historyLine)
		effects.Read("file version", func(ctx context.Context) ([]string, error) {
			history, err := fresh.run(ctx, "evs", "log", repoId.String(), path)
			return userStart5NativeVersion.FindAllString(history, -1), err
		})
		closing.transferLedger(network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(content)))
		closing.leaveOut("no client of this process outlives the loss: the daemon verified the log itself, and TestE2eUserStart5 reads the record",
			sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		t.Log("stock ur checked the checksum, waited 72 hours, verified the original genesis, reopened the signed file, and revoked both lost identities")
		run.Complete()
	})
}

// Each version a file's history lists, up to its signer.
var userStart5NativeVersion = regexp.MustCompile(`version \d+ at ref version \d+ by sidecar [0-9a-f-]{36}`)

var userStart5NativeWindow = regexp.MustCompile(`(?m)^recovery filed as proposal ([0-9a-f]{64}): [^\n]+; it can activate from (\S+)`)

// Puts the world on a clock that the case turns, and has the log's sequencer follow it.
func installUserStart5NativeClock(t testing.TB, world *World) (*caseWorldClock, *model.ConfigLogSequencer) {
	t.Helper()
	clock := newCaseWorldClock(t, world.settings.CaseClose)
	return clock, clock.runSequencer(world)
}

func awaitUserStart5NativeWraps(t testing.TB, ctx context.Context, network *WorldNetwork, key []byte) {
	t.Helper()
	core := network.Owner().Sidecar()
	configRepo, err := sidecar.IdFromBytes(core.ConfigFollower().Client().State().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	userRecoveryWait(ctx, t, "the GKM wraps created by the native command", func() (bool, error) {
		err := gkm.CheckRecoveryCoverage(ctx, network.MemberId(), key)
		return err == nil, err
	})
}

const userStart5NativeCodeHeader = "Your new recovery code, shown this once. Write it down and keep it apart from this device:"

// Dana asks for a new code at native's terminal with `ur keychain recovery-rotate`. A code needs the computer's own unlock
// (owner decisions 1151 and 1230), which this computer has nothing to ask with: it shows no words, binds nothing and says
// so. She makes the code on her other computer then. Answers the words and the hash of the key they bind.
func makeUserStart5Code(ctx context.Context, t testing.TB, native *s5NativeUr, network *WorldNetwork, compromise bool) ([]byte, []byte) {
	t.Helper()
	core := network.Owner().Sidecar()
	config := core.ConfigFollower().Client()
	bound := func() []byte {
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		return config.State().Member(network.MemberId()).GetRecoveryKeySha256()
	}
	before := bound()
	arguments := []string{"keychain", "recovery-rotate"}
	if compromise {
		arguments = append(arguments, "--compromise")
	}
	stdio, terminal, err := runUserStart5NativeTerminal(ctx, t, native, arguments, userStart5NativePrompt{"rotate the recovery code?", []byte("y"), false})
	if err == nil || bytes.Contains(terminal, []byte(userStart5NativeCodeHeader)) || bytes.Contains(stdio, []byte(userStart5NativeCodeHeader)) {
		clear(terminal)
		clear(stdio)
		t.Fatal("a computer that can't ask for its person made a recovery code")
	}
	for _, want := range []string{"no recovery code was bound: ", "Install it, then get your 12 words: ur keychain recovery-rotate"} {
		if !bytes.Contains(stdio, []byte(want)) {
			t.Fatalf("ur does not say %q where it can't ask for the computer's unlock: %v\n%s", want, err, stdio)
		}
	}
	if after := bound(); !bytes.Equal(before, after) {
		t.Fatal("a refused rotation changed the code that counts")
	}
	rotation := rotateUserRecoveryCode(ctx, t, core, network.MemberId(), compromise)
	return []byte(strings.Join(rotation.Words, " ")), rotation.KeySha256
}

func assertUserStart5NativeReadHeld(ctx context.Context, t testing.TB, native *s5NativeUr, repo sidecar.Id, destination string) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// This is the same command and destination the recovered profile uses.
	// The remote SDK does not attach a local EVS component.
	output, err := native.run(callCtx, "evs", "export", repo.String(), destination)
	if err == nil || !strings.Contains(output, "evs client waits for its config follower to stand") {
		t.Fatalf("the native export did not refuse before the replacement anchored: %v", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the pre-anchor export created an output repository: %v", err)
	}
}

type userStart5NativePrompt struct {
	prompt string
	answer []byte
	secret bool
}

func enterUserStart5Native(t testing.TB, ctx context.Context, native *s5NativeUr, words []byte, more ...userStart5NativePrompt) ([]byte, error) {
	t.Helper()
	stdio, terminal, err := runUserStart5NativeTerminal(ctx, t, native, []string{"login", "--recover"},
		append([]userStart5NativePrompt{{"recovery code (12 words):", words, true}}, more...)...)
	defer clear(terminal)
	if bytes.Contains(stdio, words) || bytes.Contains(terminal, words) {
		clear(stdio)
		t.Fatal("a recovery phrase was echoed")
	}
	return stdio, err
}

// The controlling tty is a separate fd. The stock process gets neither the
// recovery phrase on stdin nor its output mixed with stdout or stderr.
func runUserStart5NativeTerminal(ctx context.Context, t testing.TB, native *s5NativeUr, args []string, prompts ...userStart5NativePrompt) ([]byte, []byte, error) {
	t.Helper()
	return runUserStart5OnTerminal(ctx, t, func(ctx context.Context) *exec.Cmd { return native.command(ctx, args...) }, prompts...)
}

// The same for the command that made answers.
func runUserStart5OnTerminal(ctx context.Context, t testing.TB, made func(ctx context.Context) *exec.Cmd, prompts ...userStart5NativePrompt) ([]byte, []byte, error) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	command := made(step)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	command.ExtraFiles = []*os.File{slave}
	command.Stdin = strings.NewReader("non-terminal input cannot contain the recovery code\n")
	var stdio, terminal bytes.Buffer
	command.Stdout, command.Stderr = &stdio, &stdio
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	slave.Close()
	defer func() {
		if command.ProcessState == nil {
			command.Process.Kill()
			command.Wait()
		}
	}()
	var buffer [2048]byte
	next, seen := 0, 0
	for {
		n, readErr := master.Read(buffer[:])
		terminal.Write(buffer[:n])
		if terminal.Len() > 64<<10 {
			t.Fatal("unexpected recovery terminal output size")
		}
		if next < len(prompts) {
			prompt := prompts[next]
			if at := bytes.Index(terminal.Bytes()[seen:], []byte(prompt.prompt)); at >= 0 {
				if prompt.secret {
					if err := s5Wait(step, func() error {
						mode, err := unix.IoctlGetTermios(int(master.Fd()), unix.TCGETS)
						if err != nil {
							return err
						}
						if mode.Lflag&unix.ECHO != 0 {
							return errors.New("the recovery terminal still echoes")
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				line := append(bytes.Clone(prompt.answer), '\n')
				_, err := master.Write(line)
				clear(line)
				if err != nil {
					t.Fatal(err)
				}
				seen += at + len(prompt.prompt)
				next++
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatal(readErr)
			}
			break
		}
	}
	err = command.Wait()
	if next == 0 && len(prompts) != 0 {
		return stdio.Bytes(), terminal.Bytes(), fmt.Errorf("the stock CLI never prompted on its controlling terminal: %w", err)
	}
	return stdio.Bytes(), terminal.Bytes(), err
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-2 on Community: a new laptop joins a network whose store is on a NAS.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userStart2SavedPath = "saved-before-enrollment.txt"
	userStart2NewPath   = "welcome.txt"
)

// START-2 on Community: Dana's network keeps its store on her NAS. She signs in on a new laptop through her browser, and
// the request with its number comes up on her phone by itself; she compares it with the one `ur storage join` shows and
// approves. A second machine on the same login waits as its own device and is refused. With chaos the NAS goes away while
// the phone reads.
func runUserStart2Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "START-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := newUserStart2World(t, closing, userVariantStore)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		saved := privacy.Capture.CanaryText("Dana's saved note")
		repoId := openUserStart2Phone(ctx, t, world, saved, privacy.Capture.CanaryText("repo name"))
		phone, memberId := world.Phone, world.Network.MemberId()
		phoneId := phone.app.Core().Identity().SidecarId
		dana := newCasePerson(closing, "dana", nil)

		// what a login keeps to itself, looked for apart from Dana's notes, which her own machines may hold
		logins := sidecartest.NewPrivacyCapture()
		tokens := keepUserStart2Tokens(t, world, logins)
		laptop, joining, number := joinUserStart2Laptop(ctx, t, world, userVariantLaptop)
		second, secondJoining, secondNumber := joinUserStart2Laptop(ctx, t, world, "second laptop")
		if second.Binding.SidecarId == laptop.Binding.SidecarId || second.Binding.ClientId == laptop.Binding.ClientId || secondNumber == number {
			t.Fatal("two machines on one login share a device or its number")
		}
		if held := tokens(); held != 4 {
			t.Fatalf("two logins used %d tokens and keys, not 4", held)
		}

		// before anyone approved: no config, no repo, and no stream reaches the laptop, whatever its own island lets it serve
		echo := startUserStart2Echo(t)
		requireUserStart2Nothing(ctx, t, world, laptop, repoId)
		requireUserStart2Nothing(ctx, t, world, second, repoId)
		if _, err := listenUserStart2(ctx, laptop, echo); err == nil {
			if output, err := laptop.run(ctx, "socket", "drain", userStart2SocketName); err != nil {
				t.Fatalf("ur socket drain on the laptop's own island: %v\n%s", err, output)
			}
		}
		if err := dialUserStart2(ctx, t, phone.app, "before approval"); err == nil {
			t.Fatal("a stream reached a laptop nobody approved")
		}

		// both requests came up on the phone, each with its own number, and the second machine is refused on both sides
		awaitUserStart2Cards(ctx, t, phone.app, 2)
		dana.decline(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{secondNumber, second.Binding.SidecarId.String()},
		})
		secondJoining.Answer("no")
		words := secondJoining.Finish()
		if !strings.Contains(words, "declined") {
			t.Fatalf("the refused machine does not keep its own storage: %q", words)
		}
		closing.Effects().Refused("admission to "+world.Network.Name, "second laptop")
		closing.Screens().Showed("second laptop", "join", words)
		closing.Screens().Says("second laptop", "join", "declined")

		dana.approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number, laptop.Binding.SidecarId.String()},
		})
		joining.Answer("yes")
		joining.Finish()
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)

		// one signature, the phone's, admits the laptop, and the phone lists it
		state := phone.app.Core().ConfigFollower().Client().VerifiedState()
		row := state.SidecarRow(laptop.Binding.SidecarId)
		if row == nil || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) || !state.IdentityKeyMatches(laptop.Binding.SidecarId, laptop.Binding.IdentityPublicKey) ||
			len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], phoneId.Bytes()) {
			t.Fatal("the laptop is not admitted by the phone's one signature")
		}
		dana.sees(ctx, t, "phone", "devices", casePersonDevices(phone.app),
			casePersonDeviceLine(world.Nas.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(laptop.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(phoneId.String(), sdk.SidecarDeviceLive, true))
		if output, err := laptop.run(ctx, "devices"); err != nil || !strings.Contains(output, phoneId.String()) || !strings.Contains(output, laptop.Binding.SidecarId.String()) {
			t.Errorf("ur devices on the laptop: %v\n%s", err, output)
		}
		if output, err := laptop.run(ctx, "status"); err != nil || !strings.Contains(output, "online") {
			t.Errorf("ur status on the laptop: %v\n%s", err, output)
		}

		// the same dial now carries a stream
		userRecoveryWait(ctx, t, "the approved laptop's listener", func() (bool, error) {
			_, err := listenUserStart2(ctx, laptop, echo)
			return err == nil, err
		})
		userRecoveryWait(ctx, t, "a stream from the phone to the approved laptop", func() (bool, error) {
			err := dialUserStart2(ctx, t, phone.app, "after approval")
			return err == nil, err
		})

		userStart2SshKey(ctx, t, laptop)
		requireUserStart2NoAuthenticator(ctx, t, closing, laptop)
		if output, err := laptop.run(ctx, "keys", "rotate", repoId.String()); err != nil || !strings.Contains(output, "generation") {
			t.Errorf("ur keys rotate on the laptop: %v\n%s", err, output)
		}

		// the laptop reads what Dana's member held before it came
		userRecoveryWait(ctx, t, "the saved note on the laptop", func() (bool, error) {
			var read struct {
				Content  string `json:"content"`
				SignerId string `json:"signer_id"`
			}
			refusal, err := callUserStart2Mcp(ctx, logins, laptop, "evs_read", map[string]any{"repo": repoId.String(), "path": userStart2SavedPath}, &read)
			if err != nil || refusal != nil {
				return false, nil // the repo's key reaches a new device a moment after its admission
			}
			if read.Content != saved || read.SignerId != phoneId.String() {
				t.Fatal("the laptop reads another note than the phone wrote")
			}
			closing.Screens().Showed("laptop", "saved note", read.Content)
			return true, nil
		})

		// she makes a repo in a folder of the laptop and pushes a file, and the phone has both, over the NAS
		journey := &userStore1Journey{
			world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: privacy.Capture.CanaryText("commit author"),
			fileName: userStart2NewPath, holder: world.Nas, desktop: laptop,
		}
		note := privacy.Capture.CanaryText("Dana's laptop note")
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("laptop repo name"))
		journey.awaitRepo(ctx, t, laptop)
		clone := journey.clone(ctx, t, laptop)
		clone.commit(ctx, t, userStart2NewPath, note, privacy.Capture.CanaryText("commit message"))
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		requireUserStart2Repo(ctx, t, phone.app, journey.repoId, laptop.Binding.SidecarId)
		userRecoveryWait(ctx, t, "the laptop's note on the phone", func() (bool, error) {
			// the repo's key reaches the phone a moment after the repo
			_, err := readUserStartHead(ctx, phone.app, journey.repoId, userStart2NewPath)
			return err == nil, err
		})
		if run.Chaos {
			run.AddFaults(loseUserStart2Store(ctx, t, world, journey.repoId, userStart2NewPath))
		}
		file := userFindRead(ctx, t, phone.app.GetEvs(), journey.repoId, userStart2NewPath, 0)
		if string(file.Data) != note || file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptop.Binding.SidecarId.String() {
			t.Fatal("the phone does not read the note the laptop signed")
		}

		// its name on both devices, and its private name on the laptop
		nameUserStart2Laptop(ctx, t, closing, laptop, "dana-laptop")
		requireUserStart2Name(ctx, t, world, laptop, "dana-laptop")
		requireUserStart2PhoneName(ctx, t, world, laptop, "dana-laptop", echo)

		// the second machine still has nothing, and the services hold no log, content or key of this network
		requireUserStart2Nothing(ctx, t, world, second, repoId)
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d, so a server could forge into it", tip)
		}
		privacy.Check(ctx, t)
		addUserStart2Traces(t, logins, laptop, second)
		logins.Add(sidecartest.PrivacyClassLog, "process log", privacy.logged.Bytes())
		for _, finding := range logins.Scan() {
			t.Errorf("a login's token left its process: %s", finding)
		}

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "saved note", saved)
		closing.Plant(capture, "new note", note)
		closing.Screens().Says("laptop", "saved note", saved)
		closing.Screens().Showed("phone", "new note", string(file.Data))
		closing.Screens().Says("phone", "new note", note)
		files := phone.app.Core().EvsClient()
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", phoneId: "phone", laptop.Binding.SidecarId: "laptop"},
			files: []*caseRepoFile{
				{repo: files.Repo(sidecar.Id(repoId.Bytes())), path: userStart2SavedPath, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(saved)}}},
				{repo: files.Repo(sidecar.Id(journey.repoId.Bytes())), path: userStart2NewPath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(note)}}},
			},
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "repo_create by phone", "sidecar_admit by phone",
				"key_register by laptop", "key_revoke by laptop", "repo_create by laptop", "bridge_address by laptop", "bridge_map by laptop", "delegation by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Keeps the token and the key each login takes from api, which only its own process may hold, and answers how many so
// far. What the enrolled device itself exchanges at /oauth/token afterwards is its own.
func keepUserStart2Tokens(t testing.TB, world *userVariantWorld, capture *sidecartest.PrivacyCapture) func() int {
	t.Helper()
	var stateLock sync.Mutex
	kept := 0
	api := world.World.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		login := request.URL.Path == "/network/auth-keys"
		if request.URL.Path == "/oauth/token" {
			asked, err := io.ReadAll(request.Body)
			request.Body.Close()
			request.Body = io.NopCloser(bytes.NewReader(asked))
			if err != nil {
				return nil, err
			}
			form, err := url.ParseQuery(string(asked))
			login = err == nil && form.Get("grant_type") == oauth.DeviceCodeGrantType
		}
		reply, err := serve()
		if err != nil || reply.StatusCode != http.StatusOK || !login {
			return reply, err
		}
		body, err := io.ReadAll(reply.Body)
		reply.Body.Close()
		reply.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil {
			return reply, err
		}
		var answer struct {
			AccessToken string `json:"access_token"`
			AuthKey     string `json:"auth_key"`
		}
		if json.Unmarshal(body, &answer) == nil {
			for _, secret := range []string{answer.AccessToken, answer.AuthKey} {
				if secret != "" {
					capture.AddSecret("login "+request.URL.Path, []byte(secret))
					stateLock.Lock()
					kept += 1
					stateLock.Unlock()
				}
			}
		}
		return reply, nil
	})
	t.Cleanup(func() { api.SetApiHook(nil) })
	return func() int {
		stateLock.Lock()
		defer stateLock.Unlock()
		return kept
	}
}

// A new machine on Dana's login up to its `ur storage join`'s question, with the number it shows there.
func joinUserStart2Laptop(ctx context.Context, t testing.TB, world *userVariantWorld, name string) (*userVariantNative, *userVariantTerminal, string) {
	t.Helper()
	native := world.NewNative(ctx, t, name)
	if words := world.LoginNative(ctx, t, native); !userTerminalEnrolled(words, sidecar.Id(world.Network.NetworkId)) {
		t.Fatalf("the %s's login does not say it is enrolled: %q", name, words)
	}
	joining := native.Terminal(ctx, t, "storage", "join")
	return native, joining, userVariantNumber(t, joining.Await("[y/N] "))
}

// Waits until the phone lists count devices that wait, so a person sees them side by side.
func awaitUserStart2Cards(ctx context.Context, t testing.TB, app *sdk.Sidecar, count int) {
	t.Helper()
	userRecoveryWait(ctx, t, "the waiting devices on the phone", func() (bool, error) {
		pending := app.GetApprovals().GetPending()
		waiting := 0
		for i := range pending.Len() {
			if pending.Get(i).Kind == sdk.SidecarApprovalKindAdmission {
				waiting += 1
			}
		}
		return waiting == count, fmt.Errorf("it shows %d of %d", waiting, count)
	})
}

// The request of a device that waits, as the phone's approvals list shows it: put there with the ids and the key the
// device's own binding names, for a case that is not about how the phone learns of it (identity_waiting_devices.go).
func openUserStart2Request(t testing.TB, world *userVariantWorld, sidecarId sidecar.Id, identityPublicKey []byte) *sdk.SidecarApprovalItem {
	t.Helper()
	app := world.Phone.app
	approvalId, err := app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{SidecarId: sidecarId, MemberId: world.Network.MemberId(), IdentityPublicKey: identityPublicKey})
	if err != nil {
		t.Fatalf("put a waiting device on the phone's list: %v", err)
	}
	pending := app.GetApprovals().GetPending()
	if pending == nil {
		t.Fatal("the phone shows no approvals list")
	}
	for i := range pending.Len() {
		if item := pending.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
			if item.Kind != sdk.SidecarApprovalKindAdmission || item.SidecarId == nil || item.SidecarId.String() != sidecarId.String() {
				t.Fatalf("the phone shows another request than the waiting device's: %+v", item)
			}
			return item
		}
	}
	t.Fatal("the phone does not list the waiting device")
	return nil
}

// Decides about the waiting device on the phone.
func decideUserStart2(ctx context.Context, t testing.TB, world *userVariantWorld, item *sdk.SidecarApprovalItem, decision string) {
	t.Helper()
	userVariantResult(ctx, t, decision+" a waiting device", func(callback sdk.SidecarResultCallback) {
		decideShownApproval(world.Phone.app.GetApprovals(), item, decision, callback)
	})
}

// A device nobody approved is in no log, no group and no repo's readers, and reads nothing of the network's.
func requireUserStart2Nothing(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative, repoId *sdk.Id) {
	t.Helper()
	config := world.Phone.app.Core().ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, sidecarId := config.VerifiedState(), native.Binding.SidecarId
	if state.SidecarRow(sidecarId) != nil || slices.Contains(state.RepoReaders(sidecar.Id(repoId.Bytes())), sidecarId) || userStart2Device(world.Phone.app, sidecarId) != nil {
		t.Fatalf("the network admits the %s", native.Name)
	}
	if output, err := native.run(ctx, "evs", "ls", repoId.String()); err == nil {
		t.Fatalf("the %s lists a repo of a network that did not admit it:\n%s", native.Name, output)
	}
	output, err := native.run(ctx, "devices")
	if err != nil {
		return
	}
	// a device that keeps a storage of its own begins a log of its own there. What it lists then is that log's one device,
	// itself, who signed its genesis, and never Dana's: hers is another's and has no row of this device. Beside it stand
	// her devices as ones that wait to be let in there, which our server says of each of a person's devices that no log it
	// holds admits (owner decision 1232; DESIGN.md 5.9), and nothing else of them
	if bytes.Equal(state.Genesis().GetOwnerSidecarId(), sidecarId.Bytes()) {
		t.Fatalf("the %s signed the genesis of Dana's network", native.Name)
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "admitted ") && !(strings.HasPrefix(line, sidecarId.String()) && strings.Contains(line, "this device") &&
			strings.HasSuffix(line, "the network's first device")) {
			t.Fatalf("the %s reads the config of a network that did not admit it:\n%s", native.Name, output)
		}
		for _, id := range state.SidecarIds() {
			if strings.Contains(line, id.String()) && !strings.Contains(line, "waits to be let in") {
				t.Fatalf("the %s reads the config of a network that did not admit it:\n%s", native.Name, output)
			}
		}
	}
}

// The live device the phone lists under sidecarId, nil for none.
func userStart2Device(app *sdk.Sidecar, sidecarId sidecar.Id) *sdk.SidecarDevice {
	devices := app.GetApprovals().GetDevices()
	if devices == nil {
		return nil
	}
	for i := range devices.Len() {
		if device := devices.Get(i); device.SidecarId != nil && device.SidecarId.String() == sidecarId.String() && device.State == sdk.SidecarDeviceLive {
			return device
		}
	}
	return nil
}

// Dana adds the laptop's SSH key, sees it listed under the fingerprint ssh-keygen shows, and removes it.
func userStart2SshKey(ctx context.Context, t testing.TB, laptop *userVariantNative) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "id_rsa")
	for _, arguments := range [][]string{{"-q", "-t", "rsa", "-b", "3072", "-N", "", "-C", "dana@laptop.example", "-f", path}, {"-l", "-f", path + ".pub"}} {
		output, err := exec.CommandContext(ctx, "ssh-keygen", arguments...).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, output)
		}
		fingerprint := strings.Fields(string(output))
		if len(fingerprint) < 2 {
			continue
		}
		adding := laptop.Terminal(ctx, t, "keys", "add-ssh", path+".pub")
		if screen := adding.Await("[y/N] "); !strings.Contains(screen, fingerprint[1]) {
			t.Fatalf("the laptop asks about another key than %s: %q", fingerprint[1], screen)
		}
		adding.Answer("yes")
		adding.Finish()
		listed, err := laptop.run(ctx, "keys", "ls")
		if err != nil || !strings.Contains(listed, fingerprint[1]) {
			t.Fatalf("ur keys ls does not show the SSH key: %v\n%s", err, listed)
		}
		keyId := ""
		for _, line := range strings.Split(listed, "\n") {
			if strings.Contains(line, fingerprint[1]) {
				keyId = strings.Fields(line)[0]
			}
		}
		removing := laptop.Terminal(ctx, t, "keys", "rm", keyId)
		removing.Await("[y/N] ")
		removing.Answer("yes")
		removing.Finish()
		if listed, err := laptop.run(ctx, "keys", "ls"); err != nil || strings.Contains(listed, fingerprint[1]) {
			t.Fatalf("ur keys ls still shows the removed SSH key: %v\n%s", err, listed)
		}
		return
	}
	t.Fatal("ssh-keygen shows no fingerprint")
}

// One MCP call of an agent on the laptop, its result kept for the check that no login token is in one.
func callUserStart2Mcp(ctx context.Context, capture *sidecartest.PrivacyCapture, native *userVariantNative, tool string, arguments map[string]any, output any) (*userStartSelectionMcpError, error) {
	var data json.RawMessage
	var trust mcp.McpTrust
	refusal, err := callUserStartSelectionMcpResult(ctx, native.s5NativeUr, native.dir, tool, arguments, &data, &trust)
	if err != nil || refusal != nil {
		return refusal, err
	}
	capture.Add(sidecartest.PrivacyClassMcp, "MCP result of "+tool, data)
	return nil, json.Unmarshal(data, output)
}

// The NAS goes away while the phone reads and comes back with everything it held.
func loseUserStart2Store(ctx context.Context, t testing.TB, world *userVariantWorld, repoId *sdk.Id, path string) int {
	t.Helper()
	world.Nas.Stop()
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var received bytes.Buffer
	if file, err := world.Phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(readCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &received); err == nil {
		t.Fatalf("the phone read version %d from a NAS that is off", file.Version)
	}
	world.Nas.Start(ctx, t)
	world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	userRecoveryWait(ctx, t, "the store after the NAS came back", func() (bool, error) {
		received.Reset()
		_, err := world.Phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &received)
		return err == nil, nil
	})
	return 1
}

// The phone's device list and the laptop's own listeners both show the name Dana gave.
func requireUserStart2Name(ctx context.Context, t testing.TB, world *userVariantWorld, laptop *userVariantNative, name string) {
	t.Helper()
	userRecoveryWait(ctx, t, "the laptop's name on the phone and its private name on the laptop", func() (bool, error) {
		device := userStart2Device(world.Phone.app, laptop.Binding.SidecarId)
		if device == nil || device.Name != name {
			return false, fmt.Errorf("the phone lists the laptop as %+v", device)
		}
		output, err := laptop.run(ctx, "listeners")
		if err != nil || !strings.Contains(output, name+".") {
			return false, fmt.Errorf("ur listeners on the laptop: %v\n%s", err, output)
		}
		return true, nil
	})
}

// What the machines leave where another program could look: the environment of each process they run and, once they are
// off, every file of their profiles.
func addUserStart2Traces(t testing.TB, capture *sidecartest.PrivacyCapture, natives ...*userVariantNative) {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/exe")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, entry := range entries {
		target, err := os.Readlink(entry)
		if err != nil || target != natives[0].binary {
			continue
		}
		environ, err := os.ReadFile(filepath.Join(filepath.Dir(entry), "environ"))
		if err != nil {
			continue // it ended meanwhile
		}
		capture.AddEnvironment("process "+entry, strings.Split(string(environ), "\x00"))
		seen += 1
	}
	if seen < len(natives) {
		t.Fatalf("the check saw %d ur processes for %d machines", seen, len(natives))
	}
	for _, native := range natives {
		native.Stop()
		capture.AddDirectory(sidecartest.PrivacyClassStore, native.dir)
	}
}

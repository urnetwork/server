//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-2 on hosted: a new laptop joins by a yes on the phone. What a swapped key and a second machine come to is here
// too.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The socket Dana's laptop serves for her phone.
const userStart2SocketName = "laptop/echo"

// START-2 on hosted: Dana's phone is her network's first device. She signs in on a new laptop through her browser, and
// the request with its number comes up on her phone by itself; she compares it with the one on the laptop and approves.
// A second machine on the same login waits as its own device and is refused. With chaos evs goes away while the phone
// reads the laptop's file.
func runUserStart2Hosted(t *testing.T, run *userVariantRun) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "START-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := newUserStart2World(t, closing, userVariantHosted)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		saved := privacy.Capture.CanaryText("Dana's saved note")
		repoId := openUserStart2Phone(ctx, t, world, saved, privacy.Capture.CanaryText("repo name"))
		phone, memberId := world.Phone, world.Network.MemberId()
		phoneId := phone.app.Core().Identity().SidecarId
		dana := newCasePerson(closing, "dana", nil)

		// what a login keeps to itself, looked for apart from Dana's notes, which her own machines may hold
		logins := sidecartest.NewPrivacyCapture()
		tokens := keepUserStart2Tokens(t, world, logins)
		laptop, number := loginUserStart2Laptop(ctx, t, world, userVariantLaptop)
		second, secondNumber := loginUserStart2Laptop(ctx, t, world, "second laptop")
		if second.Binding.SidecarId == laptop.Binding.SidecarId || second.Binding.ClientId == laptop.Binding.ClientId || secondNumber == number {
			t.Fatal("two machines on one login share a device or its number")
		}
		if held := tokens(); held != 4 {
			t.Fatalf("two logins used %d tokens and keys, not 4", held)
		}

		// before anyone approved: no config, no group, no repo, and no stream reaches the laptop
		echo := startUserStart2Echo(t)
		requireUserStart2Closed(ctx, t, world, laptop, repoId)
		requireUserStart2Closed(ctx, t, world, second, repoId)
		if output, err := listenUserStart2(ctx, laptop, echo); err == nil {
			t.Fatalf("a laptop nobody approved listens in Dana's network:\n%s", output)
		}
		if err := dialUserStart2(ctx, t, phone.app, "before approval"); err == nil {
			t.Fatal("a stream reached a laptop nobody approved")
		}

		// the stranger's request and the laptop's both came up on the phone, each with its own number
		dana.decline(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{secondNumber, second.Binding.SidecarId.String()},
		})
		requireUserStart2Closed(ctx, t, world, second, repoId)
		closing.Effects().Refused("admission to "+world.Network.Name, "second laptop")
		dana.approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number, laptop.Binding.SidecarId.String()},
		})
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

		// one signature, the phone's, admits the laptop, and both devices list both
		config := phone.app.Core().ConfigFollower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state := config.VerifiedState()
		row := state.SidecarRow(laptop.Binding.SidecarId)
		if row == nil || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) || !state.IdentityKeyMatches(laptop.Binding.SidecarId, laptop.Binding.IdentityPublicKey) ||
			len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], phoneId.Bytes()) {
			t.Fatal("the laptop is not admitted by the phone's one signature")
		}
		dana.sees(ctx, t, "phone", "devices", casePersonDevices(phone.app),
			casePersonDeviceLine(laptop.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(phoneId.String(), sdk.SidecarDeviceLive, true))
		if output, err := laptop.run(ctx, "devices"); err != nil || !strings.Contains(output, phoneId.String()) || !strings.Contains(output, laptop.Binding.SidecarId.String()) {
			t.Errorf("ur devices on the laptop: %v\n%s", err, output)
		}
		if output, err := laptop.run(ctx, "status"); err != nil || !strings.Contains(output, "online") {
			t.Errorf("ur status on the laptop: %v\n%s", err, output)
		}

		// the same listen and the same dial now carry a stream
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

		// she makes a repo in a folder of the laptop and pushes a file, and the phone has both
		journey := &userStore1Journey{
			world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: privacy.Capture.CanaryText("commit author"),
			fileName: userStart2NewPath, holder: laptop, desktop: laptop,
		}
		note := privacy.Capture.CanaryText("Dana's laptop note")
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("laptop repo name"))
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
			run.AddFaults(loseUserStart2Evs(ctx, t, world, journey.repoId, userStart2NewPath))
		}
		file := userFindRead(ctx, t, phone.app.GetEvs(), journey.repoId, userStart2NewPath, 0)
		if string(file.Data) != note || file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptop.Binding.SidecarId.String() {
			t.Fatal("the phone does not read the note the laptop signed")
		}

		// its name on both devices, and its private name on the laptop
		nameUserStart2Laptop(ctx, t, closing, laptop, "dana-laptop")
		requireUserStart2Name(ctx, t, world, laptop, "dana-laptop")
		requireUserStart2PhoneName(ctx, t, world, laptop, "dana-laptop", echo)

		// the second machine still has nothing, and no login's token left its process
		requireUserStart2Closed(ctx, t, world, second, repoId)
		if tip := world.HostedTip(ctx, t); tip == 0 {
			t.Error("api holds no log of a hosted network")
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
			network: world.Network, client: config, reached: true,
			deviceNames: map[sidecar.Id]string{phoneId: "phone", laptop.Binding.SidecarId: "laptop"},
			files: []*caseRepoFile{
				{repo: files.Repo(sidecar.Id(repoId.Bytes())), path: userStart2SavedPath, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(saved)}}},
				{repo: files.Repo(sidecar.Id(journey.repoId.Bytes())), path: userStart2NewPath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(note)}}},
			},
			statements: []string{"repo_create by phone", "sidecar_admit by phone", "key_register by laptop", "key_revoke by laptop", "repo_create by laptop",
				"bridge_address by laptop", "bridge_map by laptop", "delegation by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The api answers the phone's look at the waiting laptop with a key of its own, signed as a binding is. The number on
// the phone is then not the laptop's: Dana refuses, and neither the laptop nor the key the api put in its place gets
// anything. With chaos the phone's first look at the key fails.
func TestE2eUserStart2RefusesASwappedKey(t *testing.T) {
	run := newUserVariantRun(t, "START-2", userVariantHosted, userVariantStore)
	variant := run.Variant
	closing := newCaseClose(t, "START-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart2World(t, closing, variant)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		capture := world.World.T3().Net().Capture()
		saved := capture.CanaryText("Dana's saved note")
		repoId := openUserStart2Phone(ctx, t, world, saved, "notes")
		phone := world.Phone
		phoneId := phone.app.Core().Identity().SidecarId
		// what stands before the laptop, and what a device nobody approved is held to
		deviceNames, statements := map[sidecar.Id]string{phoneId: "phone"}, []string{"repo_create by phone"}
		requireNothing := requireUserStart2Closed
		if variant == userVariantStore {
			deviceNames[world.Nas.Binding.SidecarId] = "nas"
			statements = append([]string{"indexer_set by nas", "sidecar_admit by nas"}, statements...)
			requireNothing = requireUserStart2Nothing
		}

		swapped, served := swapUserStart2Key(t, world)
		over := run.Disturb(t, world.World, 0, 1, sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: "/sidecar/identity", Status: run.faultStatus(1),
			Count: 1, Match: userAskedBy(phone.app.Core().Identity().ClientId)})
		var laptop *userVariantNative
		var joining *userVariantTerminal
		var number string
		if variant == userVariantStore {
			laptop, joining, number = joinUserStart2Laptop(ctx, t, world, userVariantLaptop)
		} else {
			laptop, number = loginUserStart2Laptop(ctx, t, world, userVariantLaptop)
		}
		anchor, err := phone.app.Core().LogAnchor()
		if err != nil {
			t.Fatal(err)
		}
		swappedNumber, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(swapped))
		if err != nil {
			t.Fatal(err)
		}
		if swappedNumber == number {
			t.Fatal("a swapped key shows the laptop's own number")
		}
		// Dana reads the card, finds another number than her laptop shows, and refuses
		card := newCasePerson(closing, "dana", nil).decline(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{laptop.Binding.SidecarId.String(), swappedNumber},
		})
		if served.Load() == 0 || card.SafetyNumber == number {
			t.Fatalf("the phone shows the laptop's number after %d swapped answers", served.Load())
		}
		over()
		if joining != nil {
			joining.Answer("no")
			if words := joining.Finish(); !strings.Contains(words, "declined") {
				t.Fatalf("the refused laptop does not keep its own storage: %q", words)
			}
		}
		requireNothing(ctx, t, world, laptop, repoId)
		if state := phone.app.Core().ConfigFollower().Client().VerifiedState(); len(state.SidecarIds()) != len(deviceNames) {
			t.Fatalf("the network holds %d devices after the refusal", len(state.SidecarIds()))
		}
		closing.Effects().Refused("admission to "+world.Network.Name, "laptop")

		closing.Plant(capture, "saved note", saved)
		file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, userStart2SavedPath, 0)
		closing.Screens().Showed("phone", "saved note", string(file.Data))
		closing.Screens().Says("phone", "saved note", saved)
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: variant == userVariantStore,
			deviceNames: deviceNames,
			files: []*caseRepoFile{{
				repo: phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: userStart2SavedPath,
				versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(saved)}},
			}},
			statements: statements,
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// START-2's services and their front, before Dana has an account.
func newUserStart2World(t testing.TB, closing *caseClose, variant string) *userVariantWorld {
	t.Helper()
	settings := DefaultUserVariantSettings(variant)
	settings.Laptop = false // she adds it in the case
	settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentSockets}
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
		// she names her laptop and bridges a port of it within the minute, and api takes one base a minute
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	}, closing.join)
	world := newUserVariantBase(t, settings)
	if world.binary == "" {
		t.Skip("requires the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	return world
}

// Dana's account and her phone, the network's first device or on Community the first beside her NAS, with one note in a
// repo of hers.
func openUserStart2Phone(ctx context.Context, t testing.TB, world *userVariantWorld, note string, repoName string) *sdk.Id {
	t.Helper()
	world.SignUp(ctx, t)
	if world.Settings.Variant == userVariantHosted {
		phone := world.NewPhone(ctx, t)
		enrollUserStart1Phone(ctx, t, phone, 1)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		setUpUserSdkNetwork(ctx, t, phone)
		world.StandPhone(ctx, t)
	} else {
		world.OpenDevices(ctx, t)
	}
	phone := world.Phone
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		phone.app.GetEvs().CreateRepo("general", repoName, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		phone.app.GetEvs().Write(repoId, userStart2SavedPath, []byte(note), "", callback)
	})
	return repoId
}

// `ur login` on a new machine. It ends by saying that the device waits, with the number to compare, which it answers.
func loginUserStart2Laptop(ctx context.Context, t testing.TB, world *userVariantWorld, name string) (*userVariantNative, string) {
	t.Helper()
	native := world.NewNative(ctx, t, name)
	words := world.LoginNative(ctx, t, native)
	words = strings.ReplaceAll(words, "\r", "")
	if !userTerminalEnrolled(words, sidecar.Id(world.Network.NetworkId)) || !strings.HasSuffix(words, userTerminalWaitsWay) {
		t.Fatalf("the %s's login does not say it is enrolled and waits: %q", name, words)
	}
	return native, userTerminalSafetyNumber(t, words, userTerminalWaits)
}

// requireUserStart2Nothing, and that the device's follower stands on no config and the services gave it no content and
// no key. The log itself api serves to every client of the network: its rows are signed, and what they seal is not read
// without the config repo's key.
func requireUserStart2Closed(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative, repoId *sdk.Id) {
	t.Helper()
	requireUserStart2Nothing(ctx, t, world, native, repoId)
	networks, err := readUserStartSelectionNetworks(ctx, native.s5NativeUr)
	if err != nil || len(networks) != 1 || networks[0].Config == string(sidecar.SidecarConfigFollowerStanding) {
		t.Fatalf("the %s follows the config of a network that did not admit it: %+v, %v", native.Name, networks, err)
	}
	for _, call := range slices.Concat(world.Ingress.Calls(native.Name, "evs", ""), world.Ingress.Calls(native.Name, "gkm", "")) {
		if call.Status/100 == 2 && (call.Service == "evs" || call.Method == http.MethodGet) {
			t.Fatalf("%s %s%s answered the %s, which nobody approved", call.Method, call.Service, call.Path, native.Name)
		}
	}
}

// A program on the laptop that sends back what it is sent, and its address.
func startUserStart2Echo(t testing.TB) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

// `ur socket listen` on the laptop for the program at target.
func listenUserStart2(ctx context.Context, laptop *userVariantNative, target string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return laptop.run(ctx, "socket", "listen", userStart2SocketName, target)
}

// How long one stream to the laptop, and its words, may take.
const userStart2StreamTimeout = 5 * time.Second

// One stream from the phone's app to the laptop's socket, and its words back.
func dialUserStart2(ctx context.Context, t testing.TB, app *sdk.Sidecar, words string) error {
	t.Helper()
	var sockets *sdk.SidecarSockets
	userRecoveryWait(ctx, t, "the phone's sockets", func() (bool, error) {
		sockets = app.GetSockets()
		return sockets != nil, nil
	})
	return exchangeUserStart2(sockets, words)
}

// One stream to the laptop's socket through sockets, and its words back.
func exchangeUserStart2(sockets *sdk.SidecarSockets, words string) error {
	stream, err := openUserStartStream(sockets, userStart2SocketName, words)
	if err != nil {
		return err
	}
	return stream.Close()
}

// A stream to the laptop's socket that carried words there and back, and stays open.
func openUserStartStream(sockets *sdk.SidecarSockets, name string, words string) (*sdk.Socket, error) {
	if sockets == nil {
		return nil, errors.New("the app shows no sockets")
	}
	stream, err := sockets.Dial(name, userStart2StreamTimeout.Milliseconds())
	if err != nil {
		return nil, err
	}
	echoed := func() error {
		if err := stream.SetDeadlineMillis(time.Now().Add(userStart2StreamTimeout).UnixMilli()); err != nil {
			return err
		}
		if _, err := stream.Write([]byte(words)); err != nil {
			return err
		}
		received := []byte{}
		for len(received) < len(words) {
			read, err := stream.Read(len(words) - len(received))
			if err != nil {
				return err
			}
			received = append(received, read.Data...)
			if read.Eof {
				break
			}
		}
		if string(received) != words {
			return errors.New("the laptop's program sent other words back")
		}
		return stream.SetDeadlineMillis(0)
	}
	if err := echoed(); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

// `ur keys add-presence` after Dana's yes. The container has no authenticator, which the laptop says plainly, and no key
// is registered. A key on one is a machine's own to prove.
func requireUserStart2NoAuthenticator(ctx context.Context, t testing.TB, closing *caseClose, laptop *userVariantNative) {
	t.Helper()
	adding := laptop.Terminal(ctx, t, "keys", "add-presence")
	adding.Await("[y/N] ")
	adding.Answer("yes")
	words, err := adding.End()
	if err == nil || !strings.Contains(words, sidecar.ErrPresenceUnavailable.Error()) {
		t.Fatalf("ur keys add-presence with no authenticator: %v\n%s", err, words)
	}
	closing.Screens().Showed("laptop", "add-presence", words)
	closing.Screens().Says("laptop", "add-presence", sidecar.ErrPresenceUnavailable.Error())
	if listed, err := laptop.run(ctx, "keys", "ls"); err != nil || !strings.Contains(listed, "no presence key") {
		t.Fatalf("ur keys ls after it: %v\n%s", err, listed)
	}
}

// Dana names the laptop with `ur` on it, after a no and a yes on its terminal.
func nameUserStart2Laptop(ctx context.Context, t testing.TB, closing *caseClose, laptop *userVariantNative, name string) {
	t.Helper()
	for _, answer := range []string{"no", "yes"} {
		naming := laptop.Terminal(ctx, t, "devices", "name", laptop.Binding.SidecarId.String(), name)
		if shown := naming.Await("[y/N] "); !strings.Contains(shown, name) {
			t.Fatalf("the laptop does not say which name it asks about: %q", shown)
		}
		naming.Answer(answer)
		words, says := naming.Finish(), "nothing changed"
		if answer == "yes" {
			says = laptop.Binding.SidecarId.String() + " is " + name + " now"
		}
		if !strings.Contains(words, says) {
			t.Fatalf("the laptop answers Dana's %s with %q", answer, words)
		}
		closing.Screens().Showed("laptop", "name answered "+answer, words)
		closing.Screens().Says("laptop", "name answered "+answer, says)
	}
}

// The laptop serves the program at target in Dana's private network, and her phone's VPN component answers the laptop's
// name with the address it is served on. A name nobody has gets none.
func requireUserStart2PhoneName(ctx context.Context, t testing.TB, world *userVariantWorld, laptop *userVariantNative, name string, target string) {
	t.Helper()
	words, err := laptop.run(ctx, "bridge", "expose", ":80="+target)
	if err != nil {
		t.Fatalf("serve a program of the laptop's in the private network: %v\n%s", err, words)
	}
	_, exposed, _ := strings.Cut(words, "exposed    ")
	shown, _, _ := strings.Cut(exposed, ",")
	endpoint, err := netip.ParseAddrPort(shown)
	if err != nil {
		t.Fatalf("the laptop does not say where it serves the program: %q", words)
	}
	block, err := endpoint.Addr().Prefix(16)
	if err != nil {
		t.Fatal(err)
	}
	component, zone, resolver := startNet1PhonePath(ctx, t, world), net1Zone(ctx, t, world.Phone), net1AddressAt(block, 53)
	settings := defaultUserNetSettings()
	waitCtx, cancel := context.WithTimeout(ctx, settings.StepTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		answer, err := askNet1Name(waitCtx, component.tun.DialContext, resolver, name+"."+zone, dns.TypeA)
		if err != nil {
			return fmt.Errorf("%w, with the VPN component at %+v", err, component.status(sidecar.Id(world.Network.NetworkId)))
		}
		if len(answer.Answer) != 1 {
			return fmt.Errorf("%s answers %v", name, answer)
		}
		if row, ok := answer.Answer[0].(*dns.A); !ok || row.A.String() != endpoint.Addr().String() {
			return fmt.Errorf("%s answers %v, not %s", name, answer.Answer, endpoint.Addr())
		}
		return nil
	}); err != nil {
		t.Fatalf("the laptop's private name on the phone: %v", err)
	}
	// any other name passes through to the internet's DNS (DESIGN 12.9), and her phone has none here
	if answer, err := askNet1Name(ctx, component.tun.DialContext, resolver, "nobody."+zone, dns.TypeA); err != nil || answer.Rcode == dns.RcodeSuccess || len(answer.Answer) != 0 {
		t.Errorf("a name nobody has answers %v, %v on the phone", answer, err)
	}
	// its requests end before the case looks for what is left running
	component.close()
}

// The network the phone verified lists the laptop's new repo, made and administered by the laptop, and gives the phone
// its content. The app has no list of repos of its own to ask (sdk SidecarEvs).
func requireUserStart2Repo(ctx context.Context, t testing.TB, app *sdk.Sidecar, repoId *sdk.Id, laptopId sidecar.Id) {
	t.Helper()
	config, id := app.Core().ConfigFollower().Client(), sidecar.Id(repoId.Bytes())
	userRecoveryWait(ctx, t, "the laptop's repo on the phone", func() (bool, error) {
		if err := config.CatchUp(ctx); err != nil {
			return false, err
		}
		return config.VerifiedState().Repo(id) != nil, nil
	})
	state := config.VerifiedState()
	repo := state.Repo(id)
	if repo.GetKind() != protocol.RepoKind_REPO_KIND_GENERAL || !slices.ContainsFunc(repo.GetAdmins(), func(admin *protocol.AclRepoAdminRow) bool {
		return admin.GetRemovedAt() == 0 && bytes.Equal(admin.GetSidecarId(), laptopId.Bytes())
	}) || !slices.Contains(state.RepoReaders(id), app.Core().Identity().SidecarId) {
		t.Fatal("the phone's network does not show the laptop's repo as the laptop's, readable by the phone")
	}
}

// evs goes away while the phone reads and comes back with everything it held.
func loseUserStart2Evs(ctx context.Context, t testing.TB, world *userVariantWorld, repoId *sdk.Id, path string) int {
	t.Helper()
	if err := world.World.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if content, err := readUserStartHead(readCtx, world.Phone.app, repoId, path); err == nil || content != "" {
		t.Fatalf("the phone read %d bytes from an evs that is off: %v", len(content), err)
	}
	if err := world.World.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the phone's read after evs came back", func() (bool, error) {
		_, err := readUserStartHead(ctx, world.Phone.app, repoId, path)
		return err == nil, err
	})
	return 1
}

// The laptop's new file as the phone's own client reads it at the services now.
func readUserStartHead(ctx context.Context, app *sdk.Sidecar, repoId *sdk.Id, path string) (string, error) {
	var received bytes.Buffer
	_, err := app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &received)
	return received.String(), err
}

// The api answers the phone's reads of the identity of any device its network does not hold yet with a whole binding of a
// key of its own. Answers that key and how many answers it changed.
func swapUserStart2Key(t testing.TB, world *userVariantWorld) ([]byte, *atomic.Int64) {
	t.Helper()
	phone := world.Phone.app.Core().Identity()
	identitySeed, clientSeed := bytes.Repeat([]byte{0x5a}, bridge.SigningKeySeedSize), bytes.Repeat([]byte{0xa5}, 32)
	key, err := bridge.NewSigningKey(identitySeed)
	if err != nil {
		t.Fatal(err)
	}
	swapped, served := key.PublicKey(), &atomic.Int64{}
	api := world.World.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		reply, err := serve()
		if err != nil || request.Method != http.MethodGet || !strings.HasPrefix(request.URL.Path, "/sidecar/identity") || reply.StatusCode != http.StatusOK {
			return reply, err
		}
		bearer, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if claims, err := session.ParseByJwt(request.Context(), bearer); err != nil || claims.ClientId == nil || *claims.ClientId != server.Id(phone.ClientId) {
			return reply, nil
		}
		body, err := io.ReadAll(reply.Body)
		reply.Body.Close()
		if err != nil {
			return nil, err
		}
		answer := map[string]json.RawMessage{}
		var record struct {
			SidecarId *sidecar.Id `json:"sidecar_id"`
			Binding   []byte      `json:"binding"`
		}
		if json.Unmarshal(body, &answer) != nil || json.Unmarshal(body, &record) != nil {
			return nil, errors.New("api answered no identity")
		}
		state := world.Phone.app.Core().ConfigFollower().Client().VerifiedState()
		held := record.SidecarId != nil && state.SidecarRow(*record.SidecarId) != nil
		if named, err := sidecar.ParseId(path.Base(request.URL.Path)); err == nil && state.SidecarRow(named) != nil {
			held = true
		}
		if !held {
			if answer["identity_public_key"], err = json.Marshal(swapped); err != nil {
				return nil, err
			}
			if 0 < len(record.Binding) {
				binding, err := sidecar.VerifySidecarIdentityBinding(record.Binding)
				if err != nil {
					return nil, err
				}
				forged, err := sidecar.NewSidecarIdentityBinding(&sidecar.SidecarIdentityBinding{
					NetworkId: binding.NetworkId, SidecarId: binding.SidecarId, ClientId: binding.ClientId, Generation: binding.Generation, IssuedAt: binding.IssuedAt,
				}, identitySeed, clientSeed)
				if err != nil {
					return nil, err
				}
				if answer["binding"], err = json.Marshal(forged); err != nil {
					return nil, err
				}
				if _, ok := answer["bindings"]; ok {
					if answer["bindings"], err = json.Marshal([][]byte{forged}); err != nil {
						return nil, err
					}
				}
			}
			if body, err = json.Marshal(answer); err != nil {
				return nil, err
			}
			served.Add(1)
		}
		reply.Body = io.NopCloser(bytes.NewReader(body))
		reply.ContentLength = int64(len(body))
		reply.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return reply, nil
	})
	t.Cleanup(func() { api.SetApiHook(nil) })
	return swapped, served
}

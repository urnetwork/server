//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-1: a phone is a network's first device, on hosted and on Community.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	serverapi "github.com/urnetwork/server/api"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// START-1: Dana signs up in the app and her phone is the network's first device, which signs the genesis once she
// presses "Set up", and holds the only keys. On hosted api keeps the log and the services keep her sealed content; on
// Community her phone keeps both on an island of its own. With chaos the answers to both requests of her enrollment are
// lost once. The app sends the mint again by itself, as it does each request of a device's to api (connect's
// HttpSerial), and api answers it with the client it made; the binding fails her tap, and her next one posts the same.
func runUserStart1(t *testing.T, run *userVariantRun) {
	t.Helper()
	cuts := []string{}
	if run.Chaos {
		cuts = append(cuts, userStart1MintPath, userStart1BindPath)
	}
	closing := newCaseClose(t, "START-1", nil)
	hosted := run.Variant == userVariantHosted
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := newUserStart1Base(t, closing, run.Variant)
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		networkId := world.Network.NetworkId
		requireUserEnrollmentCount(ctx, t, networkId, userEnrollmentCount{})

		phone := world.NewPhone(ctx, t)
		faults := []*userVariantFaultRun{}
		for _, path := range cuts {
			faults = append(faults, world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "api", Method: http.MethodPost, PathPrefix: path, Count: 1}))
		}
		states := watchUserStart1States(phone.app)
		wantTaps := 1
		if run.Chaos {
			wantTaps = 2
		}
		taps := enrollUserStart1Phone(ctx, t, phone, wantTaps)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		if taps != wantTaps {
			t.Fatalf("Dana had to enroll her phone %d times, not %d:\n%s", taps, wantTaps, world.recentCalls(userVariantPhone))
		}
		for _, path := range cuts {
			// her device's own client was minted as she signed in
			sent := world.Ingress.Calls(userVariantPhone, "api", path)
			lost := slices.IndexFunc(sent, func(call userVariantCall) bool { return call.Fault == "lost" })
			if lost < 0 || len(sent) != lost+2 || sent[lost+1].Status != http.StatusOK {
				t.Fatalf("the phone did not send %s once more after its answer was lost:\n%s", path, world.recentCalls(userVariantPhone))
			}
		}
		if seen := states.end(); slices.Contains(seen[slices.IndexFunc(seen, userStart1Enrolled)+1:], string(sidecar.SidecarStateUnenrolled)) {
			t.Fatalf("the phone did not go from unenrolled to online in one pass: %q", seen)
		}
		acted := 0
		for _, fault := range faults {
			if fault.Stop() != 1 {
				t.Fatal("an enrollment request's answer was not lost")
			}
			acted += 1
		}
		run.AddFaults(acted)
		want := userEnrollmentCount{identities: 1, bindings: 1, children: 1}
		requireUserEnrollmentCount(ctx, t, networkId, want)
		world.StandPhone(ctx, t)
		want = userStart1StandingCount(run.Variant)
		requireUserEnrollmentCount(ctx, t, networkId, want)
		core := phone.app.Core()
		original := core.Identity()
		binding := requireUserStart1Genesis(ctx, t, world, phone)
		token := requireUserStart1Token(ctx, t, world, phone, binding)

		// what Dana keeps to herself
		privacy.Capture.AddSecret("phone's token", []byte(token))
		privacy.Capture.AddSecret("Dana's session", []byte(world.Credential))
		for name, value := range phone.keyStore.held() {
			secret, err := base64.StdEncoding.DecodeString(value)
			if err != nil {
				t.Fatalf("the key store holds %s as something else than base64: %v", name, err)
			}
			privacy.Capture.AddSecret("phone's key store "+name, secret)
		}

		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		if count := len(strings.Fields(string(words))); count != 12 {
			t.Fatalf("the recovery code has %d words", count)
		}
		privacy.Capture.Forbid("recovery words", words)
		keyHash := userStart5SubmittedKeyHash(t, words)
		userRecoveryWait(ctx, t, "the phone's signed binding of the recovery code", func() (bool, error) {
			row := core.ConfigFollower().Client().VerifiedState().CurrentBinding(world.Network.MemberId())
			return row != nil && bytes.Equal(row.GetKeySha256(), keyHash) && bytes.Equal(row.GetSigner(), original.SidecarId.Bytes()), nil
		})

		world.AllowMail(ctx, t)
		address := makeUserStart1Address(ctx, t, phone.app, "dana")
		pushToken := "fixture-wake-" + sidecar.NewId().String()
		s12SdkResult(ctx, t, "register a push token", func(callback sdk.SidecarResultCallback) {
			phone.app.SetPushToken(sdk.SidecarPushPlatformApns, pushToken, callback)
		})
		requireUserStart1Push(ctx, t, binding.ClientId, pushToken)

		note := privacy.Capture.CanaryText("Dana's note")
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(repoId, "note.txt", []byte(note), "", callback)
		})
		same := func(t testing.TB) {
			t.Helper()
			identity := phone.app.Core().Identity()
			if identity == nil || identity.SidecarId != original.SidecarId || identity.ClientId != original.ClientId || identity.Generation != original.Generation ||
				!bytes.Equal(identity.IdentityPublicKey, original.IdentityPublicKey) {
				t.Fatal("the reopened app has another identity")
			}
		}
		kept := func(t testing.TB) {
			t.Helper()
			same(t)
			if file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, "note.txt", 0); string(file.Data) != note {
				t.Fatal("the reopened app lost Dana's note")
			}
			userRecoveryWait(ctx, t, "Dana's address in the reopened app", func() (bool, error) {
				return userStart1HoldsAddress(phone.app, address), nil
			})
		}

		// she kills the app and opens it with no network, then with one
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		opened := len(world.Ingress.Calls(userVariantPhone, "api", "/network/auth-client"))
		world.Ingress.SetOffline(userVariantPhone, true)
		phone.app = openUserSdkApp(t, phone)
		s12SdkResult(ctx, t, "unlock with no network", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		userRecoveryWait(ctx, t, "the app's enrolled core with no network", func() (bool, error) { return phone.app.Core() != nil && phone.app.Core().Identity() != nil, nil })
		same(t)
		if !hosted {
			// her own store is on the phone, so all of it is there; what hosted keeps she reads again once she is back
			world.StandPhone(ctx, t)
			kept(t)
		}
		closing.Screens().Showed("phone", "state with no network", phone.app.GetState())
		closing.Screens().Says("phone", "state with no network", string(sidecar.SidecarStateOffline))
		if state := phone.app.GetState(); state == string(sidecar.SidecarStateOnline) || state == string(sidecar.SidecarStateUnenrolled) {
			t.Errorf("with no network the app says %q", state)
		}
		world.Ingress.SetOffline(userVariantPhone, false)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StandPhone(ctx, t)
		kept(t)
		requireUserEnrollmentCount(ctx, t, networkId, want)
		if minted := len(world.Ingress.Calls(userVariantPhone, "api", "/network/auth-client")); minted != opened {
			t.Error("the reopened app asked for another client")
		}
		requireUserStart1Push(ctx, t, binding.ClientId, pushToken)

		tip := world.HostedTip(ctx, t)
		content := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...)
		if hosted {
			if tip == 0 || len(content) == 0 {
				t.Errorf("api holds a log to %d and the services took %d requests", tip, len(content))
			}
		} else {
			// The server never had a say in the genesis: it was asked for none, and holds no log, content or key. That is
			// also Community's answer to an api that serves another genesis than the network's.
			if calls := homeLogCallsPastQuestions(world.Ingress.Calls(userVariantPhone, "api", "/network/config")); len(calls) != 0 {
				t.Errorf("the island's phone asked api for its config: %+v", calls)
			}
			if len(content) != 0 {
				t.Errorf("the island's content left the phone: %+v", content)
			}
			if tip != 0 {
				t.Errorf("api holds a log to %d", tip)
			}
		}
		privacy.Check(ctx, t)

		// read while the phone still holds her key: all that follows is the phone without it
		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "note", note)
		closing.plantRecoveryCode([]string{string(words)})
		closing.Screens().Reads("phone", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "note", note)
		closing.Screens().Reads("phone", "addresses", func(ctx context.Context) (string, error) {
			if !userStart1HoldsAddress(phone.app, address) {
				return "", nil
			}
			return address, nil
		})
		closing.Screens().Says("phone", "addresses", address)
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: !hosted,
			deviceNames: map[sidecar.Id]string{original.SidecarId: "phone"},
			files: []*caseRepoFile{{repo: phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: "note.txt",
				versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(note)}}}},
			// and her vault, which her app makes in its own time after she signs up (authorityRecord)
			statements: []string{"recovery_bind by phone", "key_register by phone", "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone",
				"repo_create by phone"},
		})
		closing.finish(ctx, t)

		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app before its key store loses the key: %v", err)
		}
		phone.keyStore = &s12SdkKeyStore{values: map[string]string{}}
		// a recovery code opens the sidecar of the person who is signed in, and of nobody else
		phone.signPersonIn(t, world.Credential)
		phone.app = openUserSdkApp(t, phone)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		if phone.app.GetSidecarId() != nil {
			t.Fatal("the app shows an identity whose key it lost")
		}
		// it offers her the recovery code, and the 12 words she kept bring back the same device and all it holds
		if result := submitUserStart1RecoveryWords(ctx, t, phone.app, []byte("not the words Dana wrote down")); result.Ok || result.Code != sdk.SidecarCodeRecoveryWords {
			t.Fatalf("the phone answers other words with %+v", result)
		}
		if result := submitUserStart1RecoveryWords(ctx, t, phone.app, words); !result.Ok {
			t.Fatalf("Dana's recovery code did not open her phone: %s (%s)", result.Message, result.Code)
		}
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StandPhone(ctx, t)
		kept(t)
		requireUserEnrollmentCount(ctx, t, networkId, want)
		run.Complete()
	})
}

// The two requests of an enrollment: the phone's own client, minted by the app's, and its signed binding.
const (
	userStart1MintPath = "/network/auth-client"
	userStart1BindPath = "/sidecar/bind"
)

// START-1's services, their front and Dana's app before she has an account.
func newUserStart1Base(t testing.TB, closing *caseClose, variant string) *userVariantWorld {
	t.Helper()
	settings := DefaultUserVariantSettings(variant)
	settings.Laptop = false // her phone is the network's first device
	settings.Blocks = userMailWorldBlocks()
	settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
	}, closing.join)
	world := newUserVariantBase(t, settings)
	// an app keeps each network it is in apart, under that network's own instance, and takes a recovery code for no other
	settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.settings.Instance = sidecar.SidecarInstanceForNetwork(sidecar.Id(world.NetworkId()))
		return openUserSdkApp(t, phone)
	}
	return world
}

// The enrollment cut after each of its requests: the first answer of every one the phone makes, from the mint to the
// network's first config, never arrives. Dana taps again where the app says it failed, and the network ends with one
// sidecar id and one genesis, the phone's, and no client but those the start needs. With chaos one of them is refused as well when the phone asks again.
func TestE2eUserStart1EnrollmentResumesAfterEachCut(t *testing.T) {
	run := newUserVariantRun(t, "START-1", userVariantHosted, userVariantIsland)
	variant := run.Variant
	closing := newCaseClose(t, "START-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart1Base(t, closing, variant)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		phone := world.NewPhone(ctx, t)
		cuts := world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, FirstOfEach: true})
		want := []string{http.MethodPost + " " + userStart1MintPath, http.MethodPost + " " + userStart1BindPath}
		if variant == userVariantHosted {
			want = append(want, http.MethodPost+" /network/config/projection")
		}
		tapMaxCount := 8
		var again *userVariantFaultRun
		if run.Chaos {
			method, path, _ := strings.Cut(want[run.Seed%uint64(len(want))], " ")
			again = world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "api", Method: method, PathPrefix: path,
				Status: http.StatusServiceUnavailable, Count: 1})
			tapMaxCount += 1
		}
		// the mint and the binding each fail a tap; what the app reads before them may fail one more each
		taps := enrollUserStart1Phone(ctx, t, phone, tapMaxCount)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StartRetries = tapMaxCount
		world.StandPhone(ctx, t)
		cut := cuts.Stop()
		lost := map[string]bool{}
		for _, call := range world.Ingress.Calls(userVariantPhone, "", "") {
			if call.Fault == "lost" {
				lost[call.Method+" "+call.Path] = true
			}
		}
		t.Logf("%d taps enrolled the phone after %d lost answers: %v", taps, cut, slices.Sorted(maps.Keys(lost)))
		for _, call := range want {
			if !lost[call] {
				t.Errorf("the answer to %s was not lost", call)
			}
		}
		if again != nil {
			if again.Stop() != 1 {
				t.Fatalf("the phone's second %s was not refused", want[run.Seed%uint64(len(want))])
			}
			run.AddFaults(1)
		}
		requireUserEnrollmentCount(ctx, t, world.Network.NetworkId, userStart1StandingCount(variant))
		requireUserStart1Genesis(ctx, t, world, phone)
		closeUserStart1Note(ctx, t, closing, world, phone)
		run.Complete()
	})
}

// The api answers with another genesis than the network's, one a whole key of its own signed for the same network and
// member. The phone, anchored on what it signed itself, refuses it: it raises the alarm, judges nothing on that log and
// enrolls nowhere else. With an honest api again it stands where it was. With chaos api first fails the phone's look at
// the log it lies about, or at the honest one.
func TestE2eUserStart1RefusesAnotherGenesis(t *testing.T) {
	run := newUserVariantRun(t, "START-1", userVariantHosted)
	closing := newCaseClose(t, "START-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart1Base(t, closing, userVariantHosted)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		phone := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, phone)
		world.StandPhone(ctx, t)
		original := phone.app.Core().Identity()
		anchor, err := phone.app.Core().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}

		if err := closing.Surprises().Expect("the api serves another genesis, which the phone raises once, however many pages carry it (DESIGN.md 6.4)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmFork)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("the phone refuses the log the api serves on the other genesis, and says so in its log",
			sidecartest.CaseSurpriseError, `the network's log is refused, and nothing on it is judged: .* api serves another genesis than the anchored one$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		another := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, world.NetworkId(), world.Network.MemberId(), sidecar.NewId())
		served := serveUserStart1Genesis(t, world, another.SignedGenesis())
		phone.app = openUserSdkApp(t, phone)
		alarms := make(chan string, 16)
		sub := phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventHeadAlarm) {
				select {
				case alarms <- event.HeadAlarm:
				default:
				}
			}
		}))
		defer sub.Close()
		read := sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: "/network/config/projection", Status: http.StatusServiceUnavailable, Count: 1}
		over := run.Disturb(t, world.World, 0, 2, read)
		s12SdkResult(ctx, t, "unlock against the other genesis", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		userRecoveryWait(ctx, t, "the phone's refusal of the other genesis", func() (bool, error) {
			core := phone.app.Core()
			if core == nil || core.ConfigFollower() == nil {
				return false, nil
			}
			return core.ConfigFollower().Status().State == sidecar.SidecarConfigFollowerRefused, nil
		})
		if served.Load() == 0 {
			t.Fatal("the api never served the other genesis")
		}
		over()
		select {
		case alarm := <-alarms:
			if alarm != string(sidecar.SidecarHeadAlarmFork) {
				t.Errorf("the phone raised %q for another genesis", alarm)
			}
		case <-ctx.Done():
			t.Fatal("the phone raised no alarm for another genesis")
		}
		core := phone.app.Core()
		if held, err := core.Anchor(); err != nil || !bytes.Equal(held.GenesisSha256, anchor.GenesisSha256) {
			t.Fatalf("the phone moved off its own genesis: %v", err)
		}
		if _, err := core.ConfigFollower().WaitStanding(ctx); !errors.Is(err, sidecar.ErrSidecarConfigRefused) {
			t.Fatalf("the phone judges by a refused log: %v", err)
		}
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		phone.app.GetEvs().CreateRepo("general", "on another genesis", false, callback)
		if answer := <-results; answer.Error == nil && answer.Result != nil && answer.Result.Ok {
			t.Error("the phone made a repo on a refused log")
		}
		if identity := core.Identity(); identity.SidecarId != original.SidecarId || identity.ClientId != original.ClientId {
			t.Error("the other genesis changed the phone's identity")
		}
		requireUserEnrollmentCount(ctx, t, world.Network.NetworkId, userStart1StandingCount(userVariantHosted))

		// the api is honest again
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app that refused: %v", err)
		}
		world.World.T3().Api().SetApiHook(nil)
		phone.app = openUserSdkApp(t, phone)
		over = run.Disturb(t, world.World, 1, 2, read)
		s12SdkResult(ctx, t, "unlock against the honest api", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StandPhone(ctx, t)
		over()
		requireUserStart1Genesis(ctx, t, world, phone)
		closeUserStart1Note(ctx, t, closing, world, phone)
		run.Complete()
	})
}

// Every page of the log api answers names signedGenesis as the network's, until its hook is taken away. Answers how
// many did.
func serveUserStart1Genesis(t testing.TB, world *userVariantWorld, signedGenesis []byte) *atomic.Int64 {
	t.Helper()
	served := &atomic.Int64{}
	api := world.World.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		reply, err := serve()
		if err != nil || request.Method != http.MethodGet || request.URL.Path != "/network/config/projection" || reply.StatusCode != http.StatusOK {
			return reply, err
		}
		body, err := io.ReadAll(reply.Body)
		reply.Body.Close()
		page := map[string]json.RawMessage{}
		if err != nil || json.Unmarshal(body, &page) != nil {
			return nil, errors.New("api answered no page of the log")
		}
		if page["genesis"], err = json.Marshal(signedGenesis); err != nil {
			return nil, err
		}
		if body, err = json.Marshal(page); err != nil {
			return nil, err
		}
		reply.Body = io.NopCloser(bytes.NewReader(body))
		reply.ContentLength = int64(len(body))
		reply.Header.Set("Content-Length", strconv.Itoa(len(body)))
		served.Add(1)
		return reply, nil
	})
	t.Cleanup(func() { api.SetApiHook(nil) })
	return served
}

// Dana writes one note on her enrolled phone, and the case ends with it: its shared close.
func closeUserStart1Note(ctx context.Context, t testing.TB, closing *caseClose, world *userVariantWorld, phone *userSdkPhone) {
	t.Helper()
	capture := world.World.T3().Net().Capture()
	note := capture.CanaryText("Dana's note")
	closing.Plant(capture, "note", note)
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		phone.app.GetEvs().Write(repoId, "note.txt", []byte(note), "", callback)
	})
	file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, "note.txt", 0)
	closing.Screens().Showed("phone", "note", string(file.Data))
	closing.Screens().Says("phone", "note", note)
	closing.expect(&caseNetwork{
		network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: world.Settings.Variant != userVariantHosted,
		deviceNames: map[sidecar.Id]string{phone.app.Core().Identity().SidecarId: "phone"},
		files: []*caseRepoFile{{repo: phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: "note.txt",
			versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(note)}}}},
		statements: []string{"repo_create by phone"},
	})
	closing.finish(ctx, t)
}

// Dana types words where the app that lost its key asks for her recovery code.
func submitUserStart1RecoveryWords(ctx context.Context, t testing.TB, app *sdk.Sidecar, words []byte) *sdk.SidecarResult {
	t.Helper()
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	app.UnlockWithRecoveryCode(bytes.Clone(words), callback)
	select {
	case answer := <-results:
		if answer.Error != nil || answer.Result == nil {
			t.Fatalf("the app did not answer the recovery code: %v", answer.Error)
		}
		return answer.Result
	case <-ctx.Done():
		t.Fatalf("the app did not answer the recovery code: %v", ctx.Err())
		return nil
	}
}

// The states the app went through, each once in a row.
type userStart1States struct {
	app   *sdk.Sidecar
	sub   sdk.Sub
	state chan string
}

// Hears each state of the app, from the one it is in.
func watchUserStart1States(app *sdk.Sidecar) *userStart1States {
	self := &userStart1States{app: app, state: make(chan string, 1024)}
	self.state <- app.GetState()
	self.sub = app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind == string(sidecar.SidecarEventState) {
			select {
			case self.state <- app.GetState():
			default:
			}
		}
	}))
	return self
}

// Every state that was heard, each change once.
func (self *userStart1States) end() []string {
	self.sub.Close()
	seen := []string{}
	for {
		select {
		case state := <-self.state:
			seen = append(seen, state)
		default:
			return slices.Compact(append(seen, self.app.GetState()))
		}
	}
}

// Whether the state is one of an enrolled device.
func userStart1Enrolled(state string) bool {
	return state != string(sidecar.SidecarStateUnenrolled)
}

// Dana taps Enroll until the app says it is done, at most times, and answers how often she did.
func enrollUserStart1Phone(ctx context.Context, t testing.TB, phone *userSdkPhone, times int) int {
	t.Helper()
	for tap := 1; ; tap++ {
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		phone.app.EnrollWithDevice(phone.device, callback)
		select {
		case answer := <-results:
			if answer.Error == nil && answer.Result != nil && answer.Result.Ok {
				return tap
			}
			if tap == times {
				t.Fatalf("the phone did not enroll in %d taps: %v %+v", tap, answer.Error, answer.Result)
			}
		case <-ctx.Done():
			t.Fatalf("enroll the phone: %v", ctx.Err())
		}
	}
}

// What api keeps of the phone once its network stands. On hosted the phone started the network on a client of the account's
// own, which it bound after its app's child, and it is a child again since (owner decision 1148). An island starts on the
// client the phone has.
func userStart1StandingCount(variant string) userEnrollmentCount {
	if variant == userVariantHosted {
		return userEnrollmentCount{identities: 1, bindings: 3, children: 2}
	}
	return userEnrollmentCount{identities: 1, bindings: 1, children: 1}
}

// The genesis the phone follows names it as the network's first device and Dana as its owner, under the phone's own key;
// api knows the phone's one binding.
func requireUserStart1Genesis(ctx context.Context, t testing.TB, world *userVariantWorld, phone *userSdkPhone) *model.SidecarCurrentClient {
	t.Helper()
	core := phone.app.Core()
	identity, state := core.Identity(), core.ConfigFollower().Client().VerifiedState()
	genesis, memberId := state.Genesis(), world.Network.MemberId()
	members, sidecars := state.MemberIds(), state.SidecarIds()
	if !bytes.Equal(genesis.GetNetworkId(), world.NetworkId().Bytes()) || !bytes.Equal(genesis.GetOwnerSidecarId(), identity.SidecarId.Bytes()) ||
		!bytes.Equal(genesis.GetOwnerMemberId(), memberId.Bytes()) || !bytes.Equal(genesis.GetOwnerIdentityPublicKey(), identity.IdentityPublicKey) ||
		len(members) != 1 || members[0] != memberId || len(sidecars) != 1 || sidecars[0] != identity.SidecarId ||
		state.Member(memberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatal("the network's genesis does not name Dana and her phone alone")
	}
	bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{server.Id(identity.SidecarId)})
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings[server.Id(identity.SidecarId)]
	if binding == nil || binding.Generation != int64(userStart1StandingCount(world.Settings.Variant).bindings) || binding.ClientId != server.Id(identity.ClientId) {
		t.Fatalf("api's binding of the phone: %+v", binding)
	}
	return binding
}

// The phone's token administers nothing and ends in 7 days: every administering route refuses it.
func requireUserStart1Token(ctx context.Context, t testing.TB, world *userVariantWorld, phone *userSdkPhone, binding *model.SidecarCurrentClient) string {
	t.Helper()
	api := world.World.T3().Api()
	token := api.ClientToken(sidecar.Id(binding.ClientId))
	claims, err := session.ParseByJwt(ctx, token)
	if err != nil {
		t.Fatal("the phone's client has no valid token")
	}
	parent := phone.device.GetClientId()
	if parent == nil || claims.RootClientId == nil || claims.RootClientId.String() != parent.String() || claims.ClientId == nil ||
		*claims.ClientId != binding.ClientId || claims.NetworkId != world.Network.NetworkId || !claims.AdminRefused || !claims.StrictExp ||
		claims.IssuedAt == nil || claims.ExpiresAt == nil || claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time) != 7*24*time.Hour {
		t.Fatal("the phone's token is not a 7-day child's that administers nothing")
	}
	for _, path := range []string{"/auth/code-create", "/auth/network-delete", "/auth/password-set", "/network/user/update"} {
		status, answer, err := api.Call(ctx, http.MethodPost, path, "Bearer "+token, map[string]any{})
		if err != nil {
			t.Fatalf("call %s: %v", path, err)
		}
		if status != http.StatusForbidden || strings.TrimSpace(string(answer)) != router.StrictExpCredentialRefusedMessage {
			t.Fatalf("%s answered the phone's token %d", path, status)
		}
	}
	// and every other route server's own table keeps from a sidecar's token
	refused := 0
	for _, route := range serverapi.Routes() {
		if !route.RefusesStrictExpCredentials() {
			continue
		}
		path := userStart1RouteNoise.Replace(userStart1RouteParameter.ReplaceAllString(route.Pattern(), server.NewId().String()))
		status, _, err := api.Call(ctx, route.Method(), path, "Bearer "+token, nil)
		if err != nil {
			t.Fatalf("call %s %s: %v", route.Method(), path, err)
		}
		if status != http.StatusForbidden {
			t.Errorf("%s %s answered the phone's token %d", route.Method(), path, status)
		}
		refused += 1
	}
	if refused < 100 {
		t.Fatalf("server's table keeps only %d routes from a sidecar's token", refused)
	}
	return token
}

// A route pattern's parameters and its escaped characters, which an address has none of.
var (
	userStart1RouteParameter = regexp.MustCompile(`\([^()]*\)`)
	userStart1RouteNoise     = strings.NewReplacer(`\`, "", "$", "", "^", "", "?", "")
)

// Burner's first run: mail on, then Dana's address, which she approves where the app asks her to.
func makeUserStart1Address(ctx context.Context, t testing.TB, app *sdk.Sidecar, localPart string) string {
	t.Helper()
	mail := app.GetMail()
	if mail == nil {
		t.Fatal("the enrolled app has no mail")
	}
	userVariantResult(ctx, t, "turn mail on", mail.EnableNetworkMail)
	approvals := make(userStart1Approvals, 1)
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	mail.CreateAddressOnApproval(localPart, approvals, callback)
	for {
		select {
		case approvalId := <-approvals:
			item := awaitUserStart1Approval(ctx, t, app, approvalId)
			userVariantResult(ctx, t, "approve the address", func(callback sdk.SidecarResultCallback) {
				userDecideShown(app.GetApprovals(), item, sdk.SidecarDecisionApprove, callback)
			})
		case answer := <-results:
			if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || !strings.HasPrefix(answer.Result.Value, localPart+"@") {
				t.Fatalf("make Dana's address: %v %+v", answer.Error, answer.Result)
			}
			userRecoveryWait(ctx, t, "Dana's address in the app", func() (bool, error) { return userStart1HoldsAddress(app, answer.Result.Value), nil })
			return answer.Result.Value
		case <-ctx.Done():
			t.Fatalf("make Dana's address: %v", ctx.Err())
		}
	}
}

// Waits until the app lists the request, which is when a person can say yes to it.
func awaitUserStart1Approval(ctx context.Context, t testing.TB, app *sdk.Sidecar, approvalId string) *sdk.SidecarApprovalItem {
	t.Helper()
	var shown *sdk.SidecarApprovalItem
	userRecoveryWait(ctx, t, "the app's request for the address", func() (bool, error) {
		items := app.GetApprovals().GetPending()
		if items == nil {
			return false, errors.New("the app shows no approvals list")
		}
		for i := range items.Len() {
			if item := items.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId {
				shown = item
				return true, nil
			}
		}
		// the app leaves out requests it cannot read, so say why there is none
		approver, err := app.Core().ApprovalApprover()
		if err == nil {
			_, err = approver.ForHost(sidecar.ApprovalHostAppLocal).Pending(ctx)
		}
		return false, err
	})
	return shown
}

// The id of the approval an act of the app waits for.
type userStart1Approvals chan string

// Hands the id on, unless nobody has read the last ones.
func (self userStart1Approvals) OnMailApproval(approvalId string) {
	select {
	case self <- approvalId:
	default:
	}
}

// Whether the app lists the address as the person's.
func userStart1HoldsAddress(app *sdk.Sidecar, address string) bool {
	mail := app.GetMail()
	if mail == nil {
		return false
	}
	aliases := mail.GetAliases()
	if aliases == nil {
		return false
	}
	for i := range aliases.Len() {
		if aliases.Get(i).Address == address {
			return true
		}
	}
	return false
}

// Holds that api keeps the phone's push token.
func requireUserStart1Push(ctx context.Context, t testing.TB, clientId server.Id, token string) {
	t.Helper()
	row, err := model.GetPushToken(ctx, clientId)
	if err != nil || row == nil || row.Platform != sdk.SidecarPushPlatformApns || row.Token != token || row.RemovedTime != nil {
		t.Fatalf("the phone's push registration: %+v, %v", row, err)
	}
}

// The secrets the phone's platform keeps for the app, by name.
func (self *s12SdkKeyStore) held() map[string]string {
	self.mu.Lock()
	defer self.mu.Unlock()
	held := map[string]string{}
	for name, value := range self.values {
		held[name] = value
	}
	return held
}

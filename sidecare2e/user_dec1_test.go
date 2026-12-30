//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-1 (QD-1764): a phone with two networks loses the keychain of one and starts it over as a new device. The old
// device's sealed files leave the live network at the person's confirmation and stay until the new device's
// enrollment commits, through a stop on each side of it. The app opens each network under an instance of its own,
// from the phone's one key store.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// One network as a phone's app has it open, with the note its person keeps there.
type userDecPhone struct {
	*userSdkPhone
	network *WorldNetwork
	repoId  sidecar.Id
	note    string
	// the device this phone was first enrolled as
	sidecarId sidecar.Id
}

const userDecNotePath = "notes/today.txt"

// Opens network on a phone under an instance and a key store the test names, and has the network's desktop admit it.
func openUserDecPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, instance string,
	keyStore *s12SdkKeyStore, repoId sidecar.Id, note string,
) *userDecPhone {
	t.Helper()
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.keyStore, phone.settings.Instance = keyStore, instance
		phone.signPersonIn(t, root)
		return openUserSdkApp(t, phone)
	}, sdk.SidecarComponentEvs)
	self := &userDecPhone{
		userSdkPhone: phone, network: network, repoId: repoId, note: note, sidecarId: phone.app.Core().Identity().SidecarId,
	}
	userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
	self.awaitKey(ctx, t)
	return self
}

// The network's own directory of the phone's state.
func (self *userDecPhone) networkDirectory() string {
	return filepath.Join(self.settings.StateDir, "net", sidecar.Id(self.network.NetworkId).String())
}

// Where the phone keeps the old device's sealed files until its replacement is enrolled.
func (self *userDecPhone) retainedDirectory() string {
	return filepath.Join(self.settings.StateDir, "retained-net", sidecar.Id(self.network.NetworkId).String(), self.sidecarId.String())
}

func (self *userDecPhone) sdkRepoId(t testing.TB) *sdk.Id {
	t.Helper()
	id, err := sdk.ParseId(self.repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A key follows an admission in a wrap of its own, so the phone's own reader says when it is there.
func (self *userDecPhone) awaitKey(ctx context.Context, t testing.TB) {
	t.Helper()
	userRecoveryWait(ctx, t, "the phone's key to its notes", func() (bool, error) {
		evs := self.app.Core().EvsClient()
		if evs == nil {
			return false, nil
		}
		_, err := evs.Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDecNotePath, Fresh: true}, io.Discard)
		return !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing), err
	})
}

func (self *userDecPhone) write(ctx context.Context, t testing.TB) {
	t.Helper()
	s12SdkResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		self.app.GetEvs().Write(self.sdkRepoId(t), userDecNotePath, []byte(self.note), "", callback)
	})
}

func (self *userDecPhone) read(ctx context.Context, t testing.TB) {
	t.Helper()
	if file := userFindRead(ctx, t, self.app.GetEvs(), self.sdkRepoId(t), userDecNotePath, 0); string(file.Data) != self.note {
		t.Fatalf("the phone reads %d bytes that are not its note", len(file.Data))
	}
}

func (self *userDecPhone) stop(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the phone's app: %v", err)
	}
}

// The person opens the app again and finds it at state.
func (self *userDecPhone) open(ctx context.Context, t testing.TB, state sidecar.SidecarState, reason sidecar.SidecarStateReason) {
	t.Helper()
	self.app = openUserSdkApp(t, self.userSdkPhone)
	awaitUserSdkState(ctx, t, self.app, state, reason)
}

// A phone's other network opens and reads whatever became of the first.
func (self *userDecPhone) reopen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stop(ctx, t)
	self.open(ctx, t, sidecar.SidecarStateOnline, "")
	if id := self.app.GetSidecarId(); id == nil || id.String() != self.sidecarId.String() {
		t.Fatal("the other network opened as another device")
	}
	self.awaitKey(ctx, t)
	self.read(ctx, t)
}

// Leaves the account's sign-in in the phone's own store, as an app does: what gives a lost or locked device back, or starts
// it over, goes by whose sign-in the phone holds (sdk's sidecarSignedInPerson), and a test world's space keeps none.
func keepUserSdkSignIn(t testing.TB, phone *userSdkPhone) {
	t.Helper()
	if phone.root == "" {
		t.Fatal("the phone's own store needs its person's sign-in to the account, and the case holds none")
	}
	state := sdk.NewAsyncLocalState(t.TempDir())
	t.Cleanup(state.Close)
	if err := state.GetLocalState().SetByJwt(strings.TrimPrefix(phone.root, "Bearer ")); err != nil {
		t.Fatal(err)
	}
	sdk.SetSpaceSignInForTest(t, phone.space, state)
}

// What the app answers a confirmed start over with.
func (self *userDecPhone) startOver(ctx context.Context, t testing.TB) *sdk.SidecarResult {
	t.Helper()
	answers := make(chan *sdk.SidecarResult, 1)
	self.app.StartOverAsNewDevice(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err != nil {
			result = &sdk.SidecarResult{Message: err.Error()}
		}
		answers <- result
	}))
	select {
	case result := <-answers:
		if result == nil {
			t.Fatal("the start over ended without an answer")
		}
		return result
	case <-ctx.Done():
		t.Fatalf("the start over did not answer: %v", ctx.Err())
		return nil
	}
}

// Every file under directory by its path there, none where the directory is not there.
func userDecFiles(t testing.TB, directory string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		files[relative], err = os.ReadFile(path)
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// The files a start over would move or write. A running device writes its keychain, its caches and its journals of
// its own accord, so of a network that runs only the wrap that decides the loss is held.
func (self *userDecPhone) startOverFiles(t testing.TB, running bool) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	document, err := os.ReadFile(filepath.Join(self.settings.StateDir, "sidecar.json"))
	if err != nil {
		t.Fatal(err)
	}
	files["sidecar.json"] = document
	for path, content := range userDecFiles(t, self.networkDirectory()) {
		if !running || path == "keychain.wrap" {
			files["net/"+path] = content
		}
	}
	for path, content := range userDecFiles(t, filepath.Join(self.settings.StateDir, "retained-net")) {
		files["retained-net/"+path] = content
	}
	return files
}

func userDecSameFiles(before map[string][]byte, after map[string][]byte) bool {
	return maps.EqualFunc(before, after, bytes.Equal)
}

// What became of the files of before in after, by name and size alone.
func userDecFileChanges(before map[string][]byte, after map[string][]byte) string {
	changes := []string{}
	for _, path := range slices.Sorted(maps.Keys(before)) {
		if content, found := after[path]; !found {
			changes = append(changes, fmt.Sprintf("%s (%d bytes) is gone", path, len(before[path])))
		} else if !bytes.Equal(before[path], content) {
			changes = append(changes, fmt.Sprintf("%s went from %d to %d bytes", path, len(before[path]), len(content)))
		}
	}
	for _, path := range slices.Sorted(maps.Keys(after)) {
		if _, found := before[path]; !found {
			changes = append(changes, fmt.Sprintf("%s (%d bytes) is new", path, len(after[path])))
		}
	}
	return strings.Join(changes, "; ")
}

// An attempt the phone refuses with code, and which leaves every file it could have moved as it was.
func (self *userDecPhone) refuseStartOver(ctx context.Context, t testing.TB, running bool, code string) {
	t.Helper()
	before := self.startOverFiles(t, running)
	if result := self.startOver(ctx, t); result.Ok || result.Value != "" || result.Code != code || result.Message == "" {
		t.Errorf("the start over answered %+v, not %s", result, code)
	}
	if !userDecSameFiles(before, self.startOverFiles(t, running)) {
		t.Errorf("a start over refused with %s changed the phone's files", code)
	}
}

// The old device's files are where the start over put them, byte for byte, and none says what the note does.
func (self *userDecPhone) requireRetained(t testing.TB, sealed map[string][]byte) {
	t.Helper()
	if kept := userDecFiles(t, self.retainedDirectory()); !userDecSameFiles(sealed, kept) {
		t.Fatalf("the phone did not keep the old device's sealed files as they were: %s", userDecFileChanges(sealed, kept))
	}
	for path, content := range userDecFiles(t, self.settings.StateDir) {
		if bytes.Contains(content, []byte(self.note)) {
			t.Fatalf("%s holds the note in the clear", path)
		}
	}
}

// A network that waits for its new device names none, signs nothing and takes no anchor.
func (self *userDecPhone) requireWaiting(t testing.TB) {
	t.Helper()
	core := self.app.Core()
	if self.app.GetSidecarId() != nil || core.Identity() != nil || core.BoundGeneration() != 0 {
		t.Fatal("the waiting network shows a device")
	}
	if _, err := core.DpopSigner(); !errors.Is(err, sidecar.ErrSidecarNoIdentity) {
		t.Fatalf("the waiting network gave out a signer: %v", err)
	}
	if number, err := core.SafetyNumber(); err == nil || number != "" {
		t.Fatal("the waiting network gave out a safety number")
	}
	if _, err := core.Anchor(); !errors.Is(err, sidecar.ErrSidecarNoIdentity) {
		t.Fatalf("the waiting network answered an anchor: %v", err)
	}
	genesis := bytes.Repeat([]byte{7}, 32)
	if err := core.TrustFirstUse(genesis); !errors.Is(err, sidecar.ErrSidecarNoIdentity) {
		t.Fatalf("the waiting network took an anchor: %v", err)
	}
}

// Runs the phone's enrollment until its new device is written and nothing says yet that it is enrolled, and stops the
// app there.
func (self *userDecPhone) stopBeforeEnrollmentCommits(ctx context.Context, t testing.TB) {
	t.Helper()
	networkId := sidecar.Id(self.network.NetworkId).String()
	reached, release := make(chan struct{}, 1), make(chan struct{})
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		if name != "keys.record_network.before" || key != networkId {
			return
		}
		select {
		case reached <- struct{}{}:
		default:
		}
		<-release
	}})
	defer sidecar.SetTestHooks(nil)
	answers := make(chan *sdk.SidecarResult, 1)
	self.app.EnrollWithDevice(self.device, s12SdkCallback(func(result *sdk.SidecarResult, err error) { answers <- result }))
	select {
	case <-reached:
	case result := <-answers:
		close(release)
		t.Fatalf("the enrollment ended before its commit: %+v", result)
	case <-ctx.Done():
		close(release)
		t.Fatalf("the enrollment never reached its commit: %v", ctx.Err())
	}
	if _, err := os.Stat(filepath.Join(self.networkDirectory(), "keychain.wrap")); err != nil {
		close(release)
		t.Fatalf("the enrollment had written no new device when it was stopped: %v", err)
	}
	// the app is told to close while the commit waits, so the commit finds it closing
	self.app.Close()
	close(release)
	self.stop(ctx, t)
	select {
	case result := <-answers:
		if result != nil && result.Ok {
			t.Fatal("the stopped enrollment says it enrolled")
		}
	case <-ctx.Done():
		t.Fatalf("the stopped enrollment did not answer: %v", ctx.Err())
	}
}

// A phone whose key store its system has not opened yet.
type userDecLockedKeyStore struct{ *s12SdkKeyStore }

func (self *userDecLockedKeyStore) GetSecret(name string) *sdk.SidecarSecret {
	return &sdk.SidecarSecret{Status: sdk.SidecarSecretLocked}
}

// DEC-1.
func TestE2eUserDec1(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-1", 2)
	closing := newCaseClose(t, "DEC-1", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		const homeNote, workNote = "the spare key is under the blue pot", "the invoice goes out on the ninth"
		networks, repoIds := []*WorldNetwork{}, []sidecar.Id{}
		for _, name := range []string{"dana-home", "dana-work"} {
			network, err := world.AddNetwork(ctx, name, 1, nil)
			if err != nil {
				t.Fatalf("open Dana's network %s: %v", name, err)
			}
			repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
			if err != nil {
				t.Fatalf("open the notes of %s: %v", name, err)
			}
			networks, repoIds = append(networks, network), append(repoIds, repoId)
		}
		keyStore := &s12SdkKeyStore{values: map[string]string{}}
		home := openUserDecPhone(ctx, t, space, networks[0], "dana-home", keyStore, repoIds[0], homeNote)
		defer func() { home.close(t) }()
		work := openUserDecPhone(ctx, t, space, networks[1], "dana-work", keyStore, repoIds[1], workNote)
		defer func() { work.close(t) }()
		second := openUserDecPhone(ctx, t, space, networks[0], "dana-home", &s12SdkKeyStore{values: map[string]string{}}, repoIds[0], homeNote)
		defer func() { second.close(t) }()
		words := readUserStart5PrivateBindingInput(ctx, t, home.app)
		defer clear(words)
		home.write(ctx, t)
		work.write(ctx, t)

		// the phone is signed in to the network whose keychain it loses
		keepUserSdkSignIn(t, home.userSdkPhone)

		// 1. Nothing is lost while the network opens, and nothing says so while the phone is locked.
		home.refuseStartOver(ctx, t, true, sdk.SidecarCodeStartOverNothingLost)
		home.read(ctx, t)
		home.stop(ctx, t)
		locked, err := sdk.NewSidecarLocal(home.space, &userDecLockedKeyStore{keyStore}, nil, home.settings)
		if err != nil {
			t.Fatal(err)
		}
		hearCaseApp(t, locked)
		home.app = locked
		awaitUserSdkState(ctx, t, home.app, sidecar.SidecarStateLocked, "")
		home.refuseStartOver(ctx, t, false, sdk.SidecarCodeStartOverLocked)
		home.stop(ctx, t)

		if err := os.Remove(filepath.Join(home.networkDirectory(), "keychain.wrap")); err != nil {
			t.Fatalf("lose the first network's wrap: %v", err)
		}
		sealed := userDecFiles(t, home.networkDirectory())
		if len(sealed) == 0 {
			t.Fatal("the phone kept nothing of its first network")
		}
		home.open(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		if home.app.GetSidecarId() != nil {
			t.Fatal("the app names the device whose keys it lost")
		}
		lost := home.startOverFiles(t, false)
		// the app offers the recovery code first, which opens the keychain that the phone still has: none brings back one
		// that is gone, and the app says so
		answers := make(chan *sdk.SidecarResult, 1)
		home.app.UnlockWithRecoveryCode(words, s12SdkCallback(func(result *sdk.SidecarResult, err error) { answers <- result }))
		select {
		case result := <-answers:
			if result == nil || result.Ok || result.Code != sdk.SidecarCodeRecoveryUnlockKeychainLost {
				t.Errorf("the recovery code answered %+v for a keychain that is gone", result)
			}
		case <-ctx.Done():
			t.Fatalf("the recovery code was not answered: %v", ctx.Err())
		}
		// no one but the person starts over: not a harness's tool, its hook or a terminal below it, and not an
		// enrollment that was never told the loss is accepted
		signIn := sidecar.SidecarSignIn{MemberId: networks[0].MemberId()}
		for _, attempt := range []struct {
			name            string
			origin          sidecar.SidecarActOrigin
			harnessAncestor bool
		}{
			{name: "a tool", origin: sidecar.SidecarActMcp},
			{name: "a hook", origin: sidecar.SidecarActHook},
			{name: "an unconfirmed call", origin: sidecar.SidecarActUnconfirmed},
			{name: "a confirmation below a harness", origin: sidecar.SidecarActConfirmed, harnessAncestor: true},
		} {
			if started, err := home.app.Core().StartOverAsNewDevice(ctx, signIn, attempt.origin, attempt.harnessAncestor); started != nil || !errors.Is(err, sidecar.ErrSidecarActMode) {
				t.Errorf("%s started over: %v", attempt.name, err)
			}
		}
		enrolled := make(chan *sdk.SidecarResult, 1)
		home.app.EnrollWithDevice(home.device, s12SdkCallback(func(result *sdk.SidecarResult, err error) { enrolled <- result }))
		select {
		case result := <-enrolled:
			if result == nil || result.Ok {
				t.Fatal("the phone enrolled a new device before Dana accepted the loss")
			}
		case <-ctx.Done():
			t.Fatalf("the refused enrollment did not answer: %v", ctx.Err())
		}
		if !userDecSameFiles(lost, home.startOverFiles(t, false)) {
			t.Fatal("an attempt that was refused changed the lost network's files")
		}

		// 2. The phone writes the start over's receipt, moves the old device's files and then writes that the device is gone
		// (DESIGN.md 5.9). The app stops once before the move, where the directory the files go to can't be opened, and once
		// after it, where the state directory takes no new file. The receipt of the first try stands by then, so the move is
		// all that the second one still does.
		interrupt := func(what string, directory string, mode os.FileMode) {
			t.Helper()
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(directory, mode); err != nil {
				t.Fatal(err)
			}
			restored := false
			restore := func() {
				if !restored {
					restored = true
					if err := os.Chmod(directory, 0o700); err != nil {
						t.Errorf("give the phone its directory back: %v", err)
					}
				}
			}
			defer restore()
			if result := home.startOver(ctx, t); result.Ok || result.Code != sdk.SidecarCodeStartOverStoreFailed {
				t.Fatalf("the start over interrupted %s answered %+v", what, result)
			}
			home.stop(ctx, t)
			restore()
		}
		interrupt("before the old files moved", filepath.Dir(home.retainedDirectory()), 0o300)
		if left := userDecFiles(t, home.networkDirectory()); !userDecSameFiles(sealed, left) {
			t.Fatalf("a start over that moved nothing changed the old device's files: %s", userDecFileChanges(sealed, left))
		}
		if kept := userDecFiles(t, home.retainedDirectory()); len(kept) != 0 {
			t.Fatalf("the start over moved %d files before it was stopped", len(kept))
		}
		home.open(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		interrupt("once the old files had moved", filepath.Join(home.settings.StateDir, "tmp"), 0o500)
		home.requireRetained(t, sealed)
		if left := userDecFiles(t, home.networkDirectory()); len(left) != 0 {
			t.Fatalf("the start over left %d files in the live network", len(left))
		}
		home.open(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		home.requireRetained(t, sealed)
		work.reopen(ctx, t)

		result := home.startOver(ctx, t)
		if !result.Ok || result.Value != home.sidecarId.String() {
			t.Fatalf("the confirmed start over answered %+v, not the old device", result)
		}
		awaitUserSdkState(ctx, t, home.app, sidecar.SidecarStateUnenrolled, "")
		home.requireWaiting(t)
		home.stopBeforeEnrollmentCommits(ctx, t)
		home.requireRetained(t, sealed)
		home.open(ctx, t, sidecar.SidecarStateUnenrolled, "")
		home.requireWaiting(t)
		home.requireRetained(t, sealed)
		work.reopen(ctx, t)

		// 3. The old device's files stay through the new one's enrollment, until the network's log shows it let in: until
		// then the start over can be taken back (DESIGN.md 5.9, owner decision 1175).
		if qualification.falls() {
			// api bound the new device and the phone hears nothing of it: it still waits, with the old device's files
			over := qualification.put(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/sidecar/bind", Count: 1})
			result := userDecAnswer(ctx, t, "the enrollment whose answer was lost", func(callback sdk.SidecarResultCallback) {
				home.app.EnrollWithDevice(home.device, callback)
			})
			over()
			if result.Ok {
				t.Fatal("the phone says it enrolled with no answer to its enrollment")
			}
			home.requireRetained(t, sealed)
		}
		enrollUserSdkPhone(ctx, t, home.userSdkPhone)
		replacement := home.app.Core().Identity()
		if replacement.SidecarId == home.sidecarId {
			t.Fatal("the phone enrolled as the device whose keys it lost")
		}
		home.requireRetained(t, sealed)
		dana := newCasePerson(closing, "dana", nil)
		oldId, newId, secondId := home.sidecarId.String(), replacement.SidecarId.String(), second.sidecarId.String()
		dana.sees(ctx, t, "second phone", "devices before the revocation", casePersonDevices(second.app),
			casePersonDeviceLine(oldId, sdk.SidecarDeviceLive, false), casePersonDeviceLine(secondId, sdk.SidecarDeviceLive, true))
		if _, err := second.app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: replacement.SidecarId, MemberId: networks[0].MemberId(), IdentityPublicKey: replacement.IdentityPublicKey,
		}); err != nil {
			t.Fatalf("deliver the new device's admission to the second phone: %v", err)
		}
		// the new device shows its number once it has read which network it waits for
		safetyNumber := ""
		userRecoveryWait(ctx, t, "the new device's safety number", func() (bool, error) {
			var err error
			safetyNumber, err = home.app.Core().SafetyNumber()
			return err == nil && safetyNumber != "", err
		})
		dana.approve(ctx, t, "second phone", second.app, &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{safetyNumber}})
		if _, err := home.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("the approved phone did not verify its network: %v", err)
		}
		// what goes is the old device's files, and nothing of the network
		userRecoveryWait(ctx, t, "the old device's files to go with the new one's admission", func() (bool, error) {
			return len(userDecFiles(t, filepath.Join(home.settings.StateDir, "retained-net"))) == 0, nil
		})
		position := uint64(0)
		if qualification.falls() {
			// the revocation is in the network's log, and the phone that signed it hears nothing: Dana is told that it goes
			// again until it lands, and the log holds it once
			over := qualification.put(t, world, userLostConfigDelta())
			result := askUserLifeRevocation(ctx, t, second.app, home.sidecarId)
			over()
			if result.Value != "" || !strings.Contains(result.Message, "its post goes again") {
				t.Fatalf("a revocation that had no answer: %+v", result)
			}
			client := second.app.Core().ConfigFollower().Client()
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			position = client.Pin().GetVersion()
		} else {
			position = userLifeRevokePhone(ctx, t, second.app, home.sidecarId)
		}
		if err := networks[0].Sync(ctx, position); err != nil {
			t.Fatalf("follow the old device's revocation: %v", err)
		}
		dana.sees(ctx, t, "second phone", "devices", casePersonDevices(second.app),
			casePersonDeviceLine(oldId, sdk.SidecarDeviceRevoked, false), casePersonDeviceLine(newId, sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(secondId, sdk.SidecarDeviceLive, true))
		// what the network keeps comes back to the new device, the phone's own copy having gone with the old one
		home.awaitKey(ctx, t)
		home.read(ctx, t)

		// 1, the revoked phone: the other network's desktop signs it out, and a start over does not undo that.
		work.reopen(ctx, t)
		revoked, err := networks[1].FileStatement(ctx, networks[1].Owner(), bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: work.sidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		if err != nil {
			t.Fatalf("revoke the phone in its other network: %v", err)
		}
		if _, err := work.app.Core().ConfigFollower().Client().WaitFor(ctx, revoked.GetVersion()); err != nil {
			t.Fatalf("the phone did not follow its own revocation: %v", err)
		}
		// the hint that says so, as the device's connection hands it on
		if verified, err := work.app.Core().VerifyRevocationClaim(ctx); err != nil || !verified {
			t.Fatalf("the phone did not verify its own revocation: %v", err)
		}
		awaitUserSdkState(ctx, t, work.app, sidecar.SidecarStateRevoked, sidecar.SidecarReasonSigned)
		work.refuseStartOver(ctx, t, true, sdk.SidecarCodeStartOverRevoked)

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "home note", homeNote)
		closing.Plant(capture, "work note", workNote)
		closing.plantRecoveryCode([]string{string(words)})
		closing.Screens().Reads("phone", "home note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := home.app.Core().EvsClient().Repo(home.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDecNotePath, Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "home note", homeNote)
		closing.Screens().Showed("phone", "work note", workNote)
		closing.Screens().Says("phone", "work note", workNote)
		desktops := []sidecar.Id{}
		files := [][]*caseRepoFile{}
		for index, network := range networks {
			desktops = append(desktops, network.Owner().Sidecar().Identity().SidecarId)
			client, err := network.Owner().EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, []*caseRepoFile{{
				repo: client.Repo(repoIds[index]), path: userDecNotePath, versions: []*caseFileWrite{{"phone", len([]string{homeNote, workNote}[index])}},
			}})
		}
		closing.expect(
			&caseNetwork{
				network: networks[0].T3Network, client: networks[0].Owner().Follower().Client(), files: files[0],
				deviceNames: map[sidecar.Id]string{
					desktops[0]: "desktop", home.sidecarId: "phone", second.sidecarId: "second phone", replacement.SidecarId: "new phone",
				},
				statements: slices.Concat([]string{"repo_create by desktop", "repo_grant by desktop"},
					[]string{"sidecar_admit by desktop", "sidecar_admit by desktop", "recovery_bind by phone"},
					[]string{"sidecar_admit by second phone", "sidecar_revoke by second phone"}),
			},
			&caseNetwork{
				network: networks[1].T3Network, client: networks[1].Owner().Follower().Client(), files: files[1],
				deviceNames: map[sidecar.Id]string{desktops[1]: "desktop", work.sidecarId: "phone"},
				statements:  []string{"repo_create by desktop", "repo_grant by desktop", "sidecar_admit by desktop", "sidecar_revoke by desktop"},
			},
		)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-11 on Community: a phone's island comes back from the phone's own OS backup. The apps run in this process, each
// with a state directory of its own, and userHome11Backup stands for iCloud's or Google's backup service: it takes what
// the app put into it by its own switch, and nothing else of the app's.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's file in the island.
const userHome11Path = "house.txt"

// A phone's OS backup: the directories its app put into it, by the seam the app's storage calls (SetBackupHost).
type userHome11Backup struct {
	stateLock sync.Mutex
	included  map[string]bool
}

// Notes whether the phone's backup is to hold the store.
func (self *userHome11Backup) ApplyBackup(storeRoot string, included bool) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.included[storeRoot] = included
	return 0
}

// The directories in the backup now.
func (self *userHome11Backup) roots() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	roots := []string{}
	for root, included := range self.included {
		if included {
			roots = append(roots, root)
		}
	}
	return roots
}

// One backup, as the service keeps it: each file at its path under the app's directory.
type userHome11Copy struct {
	directory string
	fileCount int
}

// Runs the backup service once over the app's directory. An app's files that no root names never reach it.
func (self *userHome11Backup) take(t testing.TB, stateDirectory string) *userHome11Copy {
	t.Helper()
	copied := &userHome11Copy{directory: t.TempDir()}
	for _, root := range self.roots() {
		name, err := filepath.Rel(stateDirectory, root)
		if err != nil || name != filepath.Join("store", filepath.Base(root)) {
			t.Fatalf("the app put %q of its directory into the backup, not its island alone: %v", name, err)
		}
		copied.fileCount += copyUserHome11Files(t, root, filepath.Join(copied.directory, name))
	}
	return copied
}

// Copies a tree's regular files with their modes, and answers how many.
func copyUserHome11Files(t testing.TB, source string, destination string) int {
	t.Helper()
	count := 0
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(destination, name)
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		count += 1
		return os.WriteFile(target, content, info.Mode().Perm())
	}); err != nil {
		t.Fatalf("copy the backup's files: %v", err)
	}
	return count
}

// The folder Sam picks for an export, as the phone's document provider opens it for the app (Storage().SetFolders).
type userHome11Folders struct{}

// Opens a file under dir as a phone's app does, and answers its descriptor, or -1.
func (self *userHome11Folders) open(dir string, name string, flags int) int32 {
	path := filepath.Join(dir, filepath.FromSlash(name))
	if flags&os.O_CREATE != 0 {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return -1
		}
	}
	descriptor, err := syscall.Open(path, flags|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return -1
	}
	return int32(descriptor)
}

func (self *userHome11Folders) CreateFile(dir string, name string) int32 {
	return self.open(dir, name, os.O_CREATE|os.O_EXCL|os.O_RDWR)
}

func (self *userHome11Folders) OpenFile(dir string, name string) int32 {
	return self.open(dir, name, os.O_RDONLY)
}

// Every file under dir, by its path there.
func (self *userHome11Folders) ListFiles(dir string) *sdk.StringList {
	names := sdk.NewStringList()
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			if name, err := filepath.Rel(dir, path); err == nil {
				names.Add(filepath.ToSlash(name))
			}
		}
		return nil
	})
	return names
}

// Answers -1 where the file can't be moved.
func (self *userHome11Folders) RenameFile(dir string, from string, to string) int32 {
	if os.Rename(filepath.Join(dir, filepath.FromSlash(from)), filepath.Join(dir, filepath.FromSlash(to))) != nil {
		return -1
	}
	return 0
}

// A file that isn't there counts as removed.
func (self *userHome11Folders) RemoveFile(dir string, name string) int32 {
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(name))); err != nil && !os.IsNotExist(err) {
		return -1
	}
	return 0
}

// Sam's phones over one Community network.
type userHome11Phones struct {
	world   *userVariantWorld
	closing *caseClose
	repoId  *sdk.Id
}

// How a phone of Sam's opens its app: on clock, nil for real time, and over the files its OS put back before the app
// first ran, nil for none.
func (self *userHome11Phones) opens(clock *caseWorldClock, restored *userHome11Copy) func(testing.TB, *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		if restored != nil {
			if placed := copyUserHome11Files(t, restored.directory, phone.settings.StateDir); placed != restored.fileCount {
				t.Fatalf("the phone's OS put back %d files of %d", placed, restored.fileCount)
			}
		}
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
			func(settings *sidecar.SidecarSettings) {
				if clock != nil {
					settings.Clock = clock
				}
			})
		if err != nil {
			t.Fatalf("open the phone's app: %v", err)
		}
		hearCaseApp(t, app)
		app.Core().StandForPhoneForTest(t)
		return app
	}
}

// A new phone of Sam's, set up from restored: its app opens for the first time, and he signs it in. lostAnswers is how
// often api's answer to its enrollment is lost, each of which he answers with one more tap.
func (self *userHome11Phones) setUp(ctx context.Context, t testing.TB, clock *caseWorldClock, restored *userHome11Copy, lostAnswers int) *userSdkPhone {
	t.Helper()
	self.world.Settings.OpenApp = self.opens(clock, restored)
	phone := self.world.newApp(ctx, t)
	for tap := 0; ; tap++ {
		result, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
			phone.app.EnrollWithDevice(phone.device, callback)
		})
		if err == nil && result != nil && result.Ok {
			break
		}
		if tap == lostAnswers {
			t.Fatalf("the new phone did not enroll in %d taps: %v %+v", tap+1, err, result)
		}
	}
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	return phone
}

// The storage screen of a phone as its app fills it.
func (self *userHome11Phones) status(ctx context.Context, t testing.TB, phone *userSdkPhone) *sdk.SidecarStorageStatus {
	t.Helper()
	storage := phone.app.Storage()
	if storage == nil {
		t.Fatal("the phone's app has no storage screen")
	}
	status, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarStorageStatus]) { storage.Status(callback) })
	if err != nil || status == nil {
		t.Fatalf("read the phone's storage screen: %v", err)
	}
	return status
}

// Waits until the phone's storage screen says whether the island rides its backup and whether the code opens it.
func (self *userHome11Phones) awaitStatus(ctx context.Context, t testing.TB, name string, phone *userSdkPhone, backup bool, recovery bool) {
	t.Helper()
	userRecoveryWait(ctx, t, name+"'s storage screen", func() (bool, error) {
		status := self.status(ctx, t, phone)
		if status.Mode == string(sidecar.StorageModeIsland) && status.HolderThis && status.Backup == backup && status.BackupRecovery == recovery {
			return true, nil
		}
		return false, fmt.Errorf("it shows mode %s, held here %t, in the backup %t, opened by the code %t", status.Mode, status.HolderThis, status.Backup, status.BackupRecovery)
	})
	self.closing.Screens().Showed(name, "storage", fmt.Sprintf("backup %t, recovery code %t", backup, recovery))
}

// What the phone's app shows for Sam's file at version, 0 for the newest, or why it shows nothing.
func (self *userHome11Phones) read(ctx context.Context, phone *userSdkPhone, version int64) (string, error) {
	evs := phone.app.GetEvs()
	if evs == nil {
		return "", fmt.Errorf("the app shows no files")
	}
	file, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		if version == 0 {
			evs.ReadHead(self.repoId, userHome11Path, callback)
		} else {
			evs.ReadVersion(self.repoId, userHome11Path, version, callback)
		}
	})
	if err != nil {
		return "", err
	}
	if file == nil || !file.Ok {
		return "", fmt.Errorf("the app says %+v", file)
	}
	return string(file.Data), nil
}

// The phone shows Sam's file as versions, oldest first, and no newer one.
func (self *userHome11Phones) requireFile(ctx context.Context, t testing.TB, name string, phone *userSdkPhone, versions ...string) {
	t.Helper()
	for i, want := range versions {
		if shown, err := self.read(ctx, phone, int64(i+1)); err != nil || shown != want {
			t.Errorf("%s shows version %d of Sam's file as %q: %v", name, i+1, shown, err)
		}
	}
	shown, err := self.read(ctx, phone, 0)
	if newest := versions[len(versions)-1]; err != nil || shown != newest {
		t.Errorf("%s shows Sam's file as %q, not %q: %v", name, shown, newest, err)
	}
	self.closing.Screens().Showed(name, "file", shown)
	self.closing.Screens().Says(name, "file", versions[len(versions)-1])
}

// A restored phone without its keys: its app holds the island and opens none of it, lists no device of Sam's, and its
// storage screen points to the recovery code.
func (self *userHome11Phones) requireSealed(ctx context.Context, t testing.TB, name string, phone *userSdkPhone) {
	t.Helper()
	follower := phone.app.Core().ConfigFollower()
	userRecoveryWait(ctx, t, name+"'s look at the restored island", func() (bool, error) {
		return follower.AwaitsAdmission(), fmt.Errorf("its configuration: %+v", follower.Status())
	})
	self.awaitStatus(ctx, t, name, phone, true, true)
	if shown, err := self.read(ctx, phone, 0); err == nil {
		t.Errorf("%s shows %q of an island it has no key to", name, shown)
	} else {
		self.closing.Screens().Showed(name, "file it cannot open", err.Error())
	}
	if devices := phone.app.GetApprovals().GetDevices(); devices != nil && 0 < devices.Len() {
		t.Errorf("%s lists %d devices of an island it has no key to", name, devices.Len())
	}
}

// Sam types the 12 words on a restored phone. The island's log holds his request for its 72 hours, in which the phone
// opens nothing, and then he types them again, as the app asks, and the island is his.
func (self *userHome11Phones) recover(ctx context.Context, t testing.TB, name string, phone *userSdkPhone, clock *caseWorldClock, words []byte) {
	t.Helper()
	capture := self.world.World.T3().Net().Capture()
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
	asked := clock.Now()
	pending := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
	ends := time.UnixMilli(pending.ActivatesAfterMillis)
	if pending.Phase != sdk.SidecarRecoveryPhasePending || !pending.Proposal || ends.Before(asked.Add(72*time.Hour-time.Minute)) || asked.Add(73*time.Hour).Before(ends) {
		t.Fatalf("%s answers the recovery code: %+v, asked at %s", name, pending, asked)
	}
	self.closing.Screens().Showed(name, "recovery", "waits until "+ends.UTC().Format(time.RFC3339))
	// three days go by on this phone, and none of Sam's others confirms its log to it. Woken from them, the app gives the
	// others one more hour to answer before it says so (§6.4)
	clock.advanceTo(ends.Add(-3 * time.Hour))
	userRecoveryWait(ctx, t, name+"'s word of three days with no other device's on its log", func() (bool, error) {
		select {
		case alarm := <-alarms:
			if alarm != string(sidecar.SidecarHeadAlarmUnwitnessed) {
				t.Errorf("%s raised %q while it waited", name, alarm)
			}
			return true, nil
		default:
		}
		now := clock.Now()
		if next := now.Add(5 * time.Minute); next.Before(ends.Add(-time.Hour)) {
			clock.advanceTo(next)
		}
		return false, fmt.Errorf("it says nothing at %s", now.UTC().Format(time.RFC3339))
	})
	clock.advanceTo(ends.Add(-time.Hour))
	if early := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words); early.Ok || early.Phase != sdk.SidecarRecoveryPhasePending {
		t.Errorf("%s recovers an hour before the 72 hours end: %+v", name, early)
	}
	if shown, err := self.read(ctx, phone, 0); err == nil {
		t.Errorf("%s shows %q an hour before the 72 hours end", name, shown)
	}
	clock.advanceTo(ends.Add(time.Minute))
	userRecoveryWait(ctx, t, name+"'s recovery after its 72 hours", func() (bool, error) {
		result := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		return result.Ok && result.Phase == sdk.SidecarRecoveryPhaseAnchored, fmt.Errorf("the app answers %+v", result)
	})
	if _, err := phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("%s does not stand on its restored island: %v", name, err)
	}
	userRecoveryWait(ctx, t, name+"'s first look at Sam's file", func() (bool, error) {
		_, err := self.read(ctx, phone, 0)
		return err == nil, err
	})
	self.closing.Screens().Showed(name, "recovery", "done")
}

// Sam makes a recovery code on the phone and keeps its words, and the island's log binds it.
func (self *userHome11Phones) makeCode(ctx context.Context, t testing.TB, phone *userSdkPhone, privacy *userVariantPrivacy, label string) []byte {
	t.Helper()
	words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
	privacy.Capture.Forbid(label, words)
	self.closing.plantRecoveryCode([]string{string(words)})
	keyHash, memberId := userStart5SubmittedKeyHash(t, words), self.world.Network.MemberId()
	userRecoveryWait(ctx, t, "the island's binding of "+label, func() (bool, error) {
		row := phone.app.Core().ConfigFollower().Client().VerifiedState().CurrentBinding(memberId)
		return row != nil && string(row.GetKeySha256()) == string(keyHash), nil
	})
	return words
}

// Sam's phone is an island, and he restores it onto new phones from what its OS backup took: with the recovery code and
// before he types it, from a backup older than his newest code, and with the switch off. The old phone stays on, and the
// new one removes it.
func runUserHome11Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-11", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		phones := &userHome11Phones{world: world, closing: closing}
		if err := closing.Surprises().Expect("each restored phone waits 72 hours for its recovery, of which no other device confirms its log for more than 24 (§6.4)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmUnwitnessed)+"\\b", 2, 2); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("the calendar steps over the time a job of a restored phone's own storage has while it runs, and the job runs again on its schedule",
			sidecartest.CaseSurpriseError, `\[storage\]job evs\.[a-z_.]+ failed: (.*storage: a request past its deadline|context canceled)$`, 0, 8); err != nil {
			t.Fatal(err)
		}
		first, second := privacy.Canary("Sam's file"), privacy.Canary("Sam's changed file")

		settings.OpenApp = phones.opens(nil, nil)
		old := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, old)
		world.StandPhone(ctx, t)
		oldId, stateDirectory := old.app.Core().Identity().SidecarId, old.settings.StateDir
		backup := &userHome11Backup{included: map[string]bool{}}
		old.app.Storage().SetBackupHost(backup)
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "make a repo", func(callback sdk.SidecarResultCallback) {
			old.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		phones.repoId = repoId
		write := func(content string) {
			t.Helper()
			userVariantResult(ctx, t, "write Sam's file", func(callback sdk.SidecarResultCallback) {
				old.app.GetEvs().Write(repoId, userHome11Path, []byte(content), "", callback)
			})
		}
		write(first)

		// what no backup may hold: the phone's platform keys, its tokens and the words
		privacy.Capture.AddSecret("Sam's session", []byte(world.Credential))
		for name, value := range old.keyStore.held() {
			secret, err := base64.StdEncoding.DecodeString(value)
			if err != nil {
				t.Fatalf("the key store holds %s as something else than base64: %v", name, err)
			}
			privacy.Capture.AddSecret("the old phone's key store "+name, secret)
		}

		// before a code, the screen says that a restored island would stay sealed
		userVariantResult(ctx, t, "switch the backup on", func(callback sdk.SidecarResultCallback) { old.app.Storage().SetBackup(true, callback) })
		phones.awaitStatus(ctx, t, "phone", old, true, false)
		firstWords := phones.makeCode(ctx, t, old, privacy, "the first code")
		defer clear(firstWords)
		phones.awaitStatus(ctx, t, "phone", old, true, true)

		// each night's backup runs while the app is closed
		night := func() *userHome11Copy {
			t.Helper()
			if err := old.app.CloseAndWait(ctx); err != nil {
				t.Fatalf("Sam puts the phone away: %v", err)
			}
			copied := backup.take(t, stateDirectory)
			old.app = phones.opens(nil, nil)(t, old)
			s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { old.app.Unlock("", callback) })
			awaitUserSdkState(ctx, t, old.app, sidecar.SidecarStateOnline, "")
			world.StandPhone(ctx, t)
			old.app.Storage().SetBackupHost(backup)
			return copied
		}
		older := night()

		// a new code and a changed file, which the older backup knows nothing of
		secondWords := phones.makeCode(ctx, t, old, privacy, "the second code")
		defer clear(secondWords)
		// a backup from before the new code's wraps stand opens with neither code (§10.5), and the screen says so till then
		phones.awaitStatus(ctx, t, "phone", old, true, true)
		write(second)
		newest := night()
		for _, copied := range []*userHome11Copy{older, newest} {
			if copied.fileCount == 0 {
				t.Fatal("the backup holds nothing of the island with the switch on")
			}
			privacy.Capture.AddDirectory(sidecartest.PrivacyClassBackup, copied.directory)
		}

		// the switch off takes the island out, and Sam keeps an export in a folder of his own instead
		userVariantResult(ctx, t, "switch the backup off", func(callback sdk.SidecarResultCallback) { old.app.Storage().SetBackup(false, callback) })
		phones.awaitStatus(ctx, t, "phone", old, false, true)
		off := night()
		if off.fileCount != 0 {
			t.Errorf("with the switch off the backup holds %d files of the island", off.fileCount)
		}
		phones.awaitStatus(ctx, t, "phone", old, false, true)
		folder := t.TempDir()
		old.app.Storage().SetFolders(&userHome11Folders{})
		userVariantResult(ctx, t, "export the island", func(callback sdk.SidecarResultCallback) { old.app.Storage().Export(folder, callback) })
		if exported := (&userHome11Folders{}).ListFiles(folder); exported.Len() == 0 {
			t.Error("the export left Sam's folder empty")
		}
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, folder)

		// the new phone: sealed until he types the words, his once their 72 hours ran
		lost, faults := 0, []*userVariantFaultRun{}
		if run.Chaos {
			lost = 1
			faults = append(faults, world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "api", Method: http.MethodPost, PathPrefix: "/sidecar/bind", Count: 1}))
		}
		newClock := newCaseWorldClock(t, closing)
		fresh := phones.setUp(ctx, t, newClock, newest, lost)
		for _, fault := range faults {
			run.AddFaults(fault.Stop())
		}
		freshId := fresh.app.Core().Identity().SidecarId
		phones.requireSealed(ctx, t, "new phone", fresh)
		if wrong := submitUserStart5RecoveryInput(ctx, t, world.World.T3().Net().Capture(), fresh.app, firstWords); wrong.Ok || wrong.Code != sdk.SidecarCodeRecoveryCodeNotCurrent {
			t.Errorf("the new phone answers the code Sam replaced: %+v", wrong)
		}
		phones.recover(ctx, t, "new phone", fresh, newClock, secondWords)
		phones.requireFile(ctx, t, "new phone", fresh, first, second)

		// the old phone stayed on: both are Sam's, and the new one's list says which is which
		phones.requireFile(ctx, t, "phone", old, first, second)
		devices, listed := fresh.app.GetApprovals().GetDevices(), []string{}
		if devices != nil {
			for i := range devices.Len() {
				device := devices.Get(i)
				listed = append(listed, fmt.Sprintf("%s this %t %s", device.SidecarId, device.This, device.State))
			}
		}
		if want := []string{fmt.Sprintf("%s this true live", freshId), fmt.Sprintf("%s this false live", oldId)}; strings.Join(listed, "\n") != strings.Join(want, "\n") {
			t.Errorf("the new phone lists %q, not %q", listed, want)
		}
		closing.Screens().Showed("new phone", "devices", strings.Join(listed, "\n"))
		closing.Screens().Says("new phone", "devices", oldId.String())
		api := world.World.T3().Api()
		bearer := "Bearer " + api.ClientToken(old.app.Core().Identity().ClientId)
		requireUserLife4Identity(ctx, t, api, oldId, bearer, true)
		removeUserHomeDevice(ctx, t, fresh.app, oldId)
		requireUserLife4Identity(ctx, t, api, oldId, bearer, false)
		userRecoveryWait(ctx, t, "the removed phone to say so", func() (bool, error) {
			state := old.app.GetState()
			return state != string(sidecar.SidecarStateOnline), fmt.Errorf("its app says %s", state)
		})
		closing.Screens().Showed("phone", "state after its removal", old.app.GetState())
		phones.requireFile(ctx, t, "new phone", fresh, first, second)

		// the backup from before the new code opens with the code of its night alone, as it then was
		olderClock := newCaseWorldClock(t, closing)
		aged := phones.setUp(ctx, t, olderClock, older, 0)
		phones.requireSealed(ctx, t, "phone from the older backup", aged)
		if wrong := submitUserStart5RecoveryInput(ctx, t, world.World.T3().Net().Capture(), aged.app, secondWords); wrong.Ok || wrong.Code != sdk.SidecarCodeRecoveryCodeNotCurrent {
			t.Errorf("a backup from before Sam's newest code answers it: %+v", wrong)
		}
		phones.recover(ctx, t, "phone from the older backup", aged, olderClock, firstWords)
		phones.requireFile(ctx, t, "phone from the older backup", aged, first)

		// with the switch off a new phone starts an island of its own, with nothing of Sam's
		bare := phones.setUp(ctx, t, nil, off, 0)
		setUpUserSdkNetwork(ctx, t, bare)
		if _, err := bare.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("a phone with no island in its backup does not start one: %v", err)
		}
		bareId := bare.app.Core().Identity().SidecarId
		state := bare.app.Core().ConfigFollower().Client().VerifiedState()
		if sidecars := state.SidecarIds(); len(sidecars) != 1 || sidecars[0] != bareId || string(state.Genesis().GetOwnerSidecarId()) != string(bareId.Bytes()) {
			t.Errorf("a phone with no island in its backup starts one that names %v", sidecars)
		}
		phones.awaitStatus(ctx, t, "phone with no backup", bare, true, false)
		closing.Screens().Says("phone with no backup", "storage", "recovery code false")
		if shown, err := phones.read(ctx, bare, 0); err == nil {
			t.Errorf("a phone with no island in its backup shows %q", shown)
		}

		// what the services keep: no log, file or key of this network
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("an island's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		closing.expect(&caseNetwork{
			network: world.Network, client: fresh.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{oldId: "phone", freshId: "new phone"},
			files: []*caseRepoFile{{repo: fresh.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: userHome11Path, versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)},
			}}},
			statements: []string{
				"repo_create by phone", "recovery_bind by phone", "recovery_rebind by phone",
				"authority_proposal by " + caseRecoverySigner, "sidecar_revoke by new phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-6 (INTEGRATION.md): a store exported to a disk that is too small at first, and what a changed or a stranger's
// export comes to. TestE2eUserHome6Restore reads one in on a new laptop.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the container's own memory volume, small enough for a case to fill, stands for Sam's USB disk
	userHome6Volume = "/dev/shm"
	// a volume past this size is a person's, which the case must not fill
	userHome6VolumeMaxByteCount = 2 * 1024 * 1024 * 1024
	// what the disk has free at first, less than the store, and what each later try adds while it is still too little
	userHome6SmallRoomByteCount = 900 * 1024
	// the photos Sam's store holds, of userHome5FileByteCount each
	userHome6FileCount = 6
)

// What `ur storage import` says of a whole export of the store in use, of a folder that holds none, and of somebody
// else's.
const (
	userHome6AllThere       = "All of it that can come back is in your storage already."
	userHome6NoExport       = "this isn't an export or a takeout, or files are missing"
	userHome6AnothersExport = "this is another network's export"
)

// Sam's USB disk.
type userHome6Disk struct {
	dir     string
	ballast string
}

// An empty disk of its own, whose size the volume under it bounds.
func newUserHome6Disk(t testing.TB) *userHome6Disk {
	t.Helper()
	dir, err := os.MkdirTemp(userHome6Volume, "ur-usb-")
	if err != nil {
		t.Fatal(err)
	}
	self := &userHome6Disk{dir: filepath.Join(dir, "backups"), ballast: filepath.Join(dir, "ballast")}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	if err := os.Mkdir(self.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return self
}

// Fills the disk until byteCount is free on it.
func (self *userHome6Disk) leave(t testing.TB, byteCount int64) {
	t.Helper()
	self.clear(t)
	var stat unix.Statfs_t
	if err := unix.Statfs(self.dir, &stat); err != nil {
		t.Fatal(err)
	}
	if size := int64(stat.Blocks) * stat.Bsize; userHome6VolumeMaxByteCount < size {
		t.Fatalf("%s holds %d bytes, which is no small test disk", userHome6Volume, size)
	}
	fill := int64(stat.Bavail)*stat.Bsize - byteCount
	if fill <= 0 {
		t.Fatalf("%s has only %d bytes free", userHome6Volume, int64(stat.Bavail)*stat.Bsize)
	}
	file, err := os.OpenFile(self.ballast, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := unix.Fallocate(int(file.Fd()), 0, 0, fill); err != nil {
		t.Fatalf("fill the disk with %d bytes: %v", fill, err)
	}
}

// Frees everything the exports do not take.
func (self *userHome6Disk) clear(t testing.TB) {
	t.Helper()
	if err := os.Remove(self.ballast); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// The device that holds Sam's store: his NAS, at its terminal, or on island his phone, in its app.
type userHome6Holder struct {
	world *userVariantWorld
}

// What the holder says of an export: its words, and whether it finished.
func (self *userHome6Holder) export(ctx context.Context, t testing.TB, dir string) (string, bool) {
	t.Helper()
	if nas := self.world.Nas; nas != nil {
		words, err := nas.run(ctx, "storage", "export", dir)
		return words, err == nil
	}
	return exportUserHome6InApp(ctx, t, self.world.Phone.app, dir)
}

// The same in an app on Sam's phone, whether it holds the store or his NAS does.
func exportUserHome6InApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, dir string) (string, bool) {
	t.Helper()
	storage := app.Storage()
	result := userDecAnswer(ctx, t, "export from the phone", func(callback sdk.SidecarResultCallback) { storage.Export(dir, callback) })
	state := &struct {
		Export *struct {
			State            string `json:"state"`
			ObjectCount      int64  `json:"object_count"`
			WrittenByteCount int64  `json:"written_byte_count"`
			KeptByteCount    int64  `json:"kept_byte_count"`
			Code             string `json:"code"`
			Message          string `json:"message"`
		} `json:"export"`
	}{}
	text := storage.State()
	if err := json.Unmarshal([]byte(text), state); err != nil || state.Export == nil {
		t.Fatalf("the phone's storage screen after an export: %v, %s", err, text)
	}
	if strings.Contains(text, userHome6Volume) || strings.Contains(result.Message, userHome6Volume) {
		t.Errorf("the phone's storage screen names the person's folder: %s, %q", text, result.Message)
	}
	shown := state.Export
	if !result.Ok {
		if shown.State != "failed" || shown.Code != result.Code || shown.Message != result.Message {
			t.Errorf("the phone shows %+v of an export that ended as %+v", shown, result)
		}
		return result.Code + ": " + result.Message, false
	}
	if shown.State != "done" || fmt.Sprint(shown.WrittenByteCount) != result.Value {
		t.Errorf("the phone shows %+v of an export that ended as %+v", shown, result)
	}
	// the app draws these figures as the terminal prints them
	words := fmt.Sprintf("exported %d objects, %d bytes written now", shown.ObjectCount, shown.WrittenByteCount)
	if 0 < shown.KeptByteCount {
		words += fmt.Sprintf(", %d already there", shown.KeptByteCount)
	}
	return words, true
}

// What the holder says of the export in dir as Sam asks to import it: its words, and whether it checked whole. A whole
// one is a copy of the very store in use, so all that it has is there already and nothing of it comes in (owner decision
// 1593). A device that uses another store reads one in: TestE2eUserHome6Restore and TestE2eUserHome6ExportIntoTheStore.
func (self *userHome6Holder) check(ctx context.Context, t testing.TB, dir string) (string, bool) {
	t.Helper()
	nas := self.world.Nas
	if nas == nil {
		return checkUserHome6InApp(ctx, t, self.world.Phone.app, dir)
	}
	importing := nas.Terminal(ctx, t, "storage", "import", dir)
	importing.Await("[y/N] ")
	importing.Answer("yes")
	words, _ := importing.End()
	whole := strings.Contains(words, userHome6AllThere)
	if refused := strings.Contains(words, userHome6NoExport) || strings.Contains(words, userHome6AnothersExport); whole == refused {
		t.Fatalf("ur storage import neither checked the export whole nor refused it: %s", words)
	}
	return words, whole
}

// The same in an app, whichever device it runs on: a whole export of the store in use is then on its page "Bring files
// back", which has nothing of it to choose.
func checkUserHome6InApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, dir string) (string, bool) {
	t.Helper()
	words, whole := importUserHome6InApp(ctx, t, app, dir)
	if !whole {
		return words, false
	}
	var page *sidecar.StorageBringBackPage
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the app to compare the export with the storage", func(ctx context.Context) (_ bool, err error) {
		if page, err = app.Core().StorageBringBackPage(ctx); err != nil {
			return false, err
		}
		if page.Error != sidecar.StorageBringBackErrorNone {
			t.Fatalf("the app stopped comparing a whole export: %+v", page)
		}
		return page.Stage == sidecar.StorageBringBackChoose, nil
	})
	if !page.Own || page.SourceKind != sidecar.StorageBringBackExport || page.UnknownCount != 0 {
		t.Errorf("the app takes a copy of the store in use for %+v", page)
	}
	for _, part := range page.Parts {
		if part.CanChoose {
			t.Errorf("the app would bring back what is there already: %+v", part)
		}
	}
	dropUserHome6InApp(ctx, t, app)
	return words, true
}

// Has an app check the export in dir, which is of the store it uses, and answers its words and whether it checked whole.
func importUserHome6InApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, dir string) (string, bool) {
	t.Helper()
	result := userDecAnswer(ctx, t, "import an export", func(callback sdk.SidecarResultCallback) { app.Storage().Import(dir, callback) })
	if result.Ok && result.Value != "" || !result.Ok && result.Code != sidecar.StorageRefusalExportInvalid {
		t.Fatalf("the app neither checked the export whole nor refused it: %+v", result)
	}
	return result.Code + ": " + result.Message, result.Ok
}

// Lets go of what an app had picked to bring back.
func dropUserHome6InApp(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	act := &sidecar.StorageBringBackAct{Act: sidecar.StorageBringBackActGiveUp}
	if err := app.Core().ActOnStorageBringBack(ctx, act, sidecar.SidecarActConfirmed); err != nil {
		t.Fatalf("let go of the checked export: %v", err)
	}
}

// The holder is switched off and on again.
func (self *userHome6Holder) restart(ctx context.Context, t testing.TB) {
	t.Helper()
	if nas := self.world.Nas; nas != nil {
		nas.Stop()
		nas.Start(ctx, t)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		return
	}
	phone := &userDecPhone{userSdkPhone: self.world.Phone}
	phone.stop(ctx, t)
	phone.open(ctx, t, sidecar.SidecarStateOnline, "")
	self.world.StandPhone(ctx, t)
}

// The one export the folder holds, by its directory's name.
func userHome6Directory(t testing.TB, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	directories := []string{}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), sidecar.StorageExportDirectoryPrefix) {
			directories = append(directories, entry.Name())
		}
	}
	if len(directories) != 1 {
		t.Fatalf("the folder holds the exports %v, not one", directories)
	}
	return directories[0]
}

// Puts files back under a new directory, a copy of the export that a case may damage.
func copyUserHome6(t testing.TB, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Puts Sam's note and photos in the store, from his phone: the note, its file's name, and the photos' names.
func fillUserHome6(ctx context.Context, t testing.TB, journey *userHome5Journey, privacy *userVariantPrivacy) (note string, fileName string, names []string) {
	t.Helper()
	journey.repoId = journey.makeRepo(ctx, t, privacy.Capture.CanaryText("photos repo name"))
	note, fileName = privacy.Canary("travel note"), privacy.Canary("file name")+".txt"
	if result := journey.save(ctx, t, journey.repoId, fileName, []byte(note)); !result.Ok {
		t.Fatalf("save the note: %+v", result)
	}
	for index := range userHome6FileCount {
		names = append(names, fmt.Sprintf("photo-%d.bin", index+1))
		journey.saved(ctx, t, journey.repoId, names[index])
	}
	return note, fileName, names
}

// Sam's network as the close asks for it: his devices, and each file written once by his phone.
func userHome6Network(journey *userHome5Journey, paths []string) *caseNetwork {
	world, core := journey.world, journey.world.Phone.app.Core()
	repo := core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
	sam := &caseNetwork{network: world.Network, client: core.ConfigFollower().Client(), community: true,
		deviceNames: map[sidecar.Id]string{core.Identity().SidecarId: "phone"},
		statements:  []string{"repo_create by phone", "repo_grant by phone"}}
	if world.Nas != nil {
		sam.deviceNames[world.Nas.Binding.SidecarId] = "nas"
		sam.statements = append([]string{"indexer_set by nas", "sidecar_admit by nas"}, sam.statements...)
	}
	for _, path := range paths {
		sam.files = append(sam.files, &caseRepoFile{repo: repo, path: path, versions: []*caseFileWrite{
			{deviceName: "phone", byteCount: len(journey.landed[journey.repoId.String()+"/"+path][0])},
		}})
	}
	return sam
}

// HOME-6: Sam exports the store his NAS holds, or on island his phone, to a USB disk. The disk is too small, so the
// export stops, the holder goes off, and once there is room it goes on where it stopped. The export opens for nobody
// without his keys, an altered, missing or added file is found, and so is a neighbour's export. Reading it in on a new
// laptop is TestE2eUserHome6Restore's.
func TestE2eUserHome6(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantStore, userVariantIsland)
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		journey := &userHome5Journey{world: world, run: run, closing: closing, landed: map[string][][]byte{}}
		holder, disk := &userHome6Holder{world: world}, newUserHome6Disk(t)
		note, fileName, names := fillUserHome6(ctx, t, journey, privacy)
		phone := world.Phone

		// the disk is smaller than the store: the export stops and says why, and what it wrote is no export
		tries := 1
		if run.Chaos {
			tries = 2 // a second time there is more room, and still too little
			run.AddFaults(1)
		}
		for try := range tries {
			disk.leave(t, userHome6SmallRoomByteCount)
			words, done := holder.export(ctx, t, disk.dir)
			if done || !strings.Contains(words, sidecar.StorageRefusalFolder) || !strings.Contains(words, "disk is full") {
				t.Fatalf("an export to a disk with %d bytes free says %q", userHome6SmallRoomByteCount, words)
			}
			closing.Screens().Showed("holder", "export", words)
			held := 0
			for name := range userDecFiles(t, disk.dir) {
				if strings.Contains(name, "/seg/") {
					held += 1
				}
			}
			if held <= try {
				t.Fatalf("try %d of the export left %d of the photos on the disk", try+1, held)
			}
			disk.clear(t)
			if words, whole := holder.check(ctx, t, disk.dir); whole {
				t.Fatalf("an export that stopped checks whole: %s", words)
			}
			// Sam takes one more photo, and the holder goes off
			names = append(names, fmt.Sprintf("later-%d.bin", try+1))
			journey.saved(ctx, t, journey.repoId, names[len(names)-1])
			holder.restart(ctx, t)
		}
		closing.Screens().SaysError("holder", "export", "disk is full", "make room")

		// with room it goes on in the same directory from what is there, and holds the photos taken meanwhile
		directory := userHome6Directory(t, disk.dir)
		words, done := holder.export(ctx, t, disk.dir)
		if !done || !strings.Contains(words, "already there") {
			t.Fatalf("the export with room says %q", words)
		}
		if after := userHome6Directory(t, disk.dir); after != directory {
			t.Fatalf("the resumed export went to %s, not on in %s", after, directory)
		}
		repo := phone.app.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		var history *sidecar.EvsHistory
		journey.awaitReached(ctx, t, "the phone to reach the store again", func(ctx context.Context) (err error) {
			history, err = repo.History(ctx, &sidecar.EvsReadArgs{Path: names[len(names)-1], Fresh: true, NoWait: true})
			return err
		})
		exported := userDecFiles(t, disk.dir)
		requireUserHome6Whole(t, disk.dir, directory, world.NetworkId(), sidecar.Id(journey.repoId.Bytes()), history.HeadVersion, exported)
		if words, whole := holder.check(ctx, t, disk.dir); !whole {
			t.Fatalf("the finished export does not check whole: %s", words)
		}
		if words, whole := checkUserHome6InApp(ctx, t, phone.app, disk.dir); !whole {
			t.Fatalf("the finished export does not check whole on the phone: %s", words)
		}

		// one file altered, missing or added, the manifest among them, and it is no export of Sam's
		photo := ""
		for name, content := range exported {
			if strings.Contains(name, "/seg/") && len(exported[photo]) < len(content) {
				photo = name
			}
		}
		manifest := directory + "/" + sidecar.StorageExportManifestName
		flip := func(name string) func(files map[string][]byte) {
			return func(files map[string][]byte) {
				files[name] = bytes.Clone(files[name])
				files[name][len(files[name])/2] ^= 1
			}
		}
		for what, damage := range map[string]func(files map[string][]byte){
			"an altered photo":    flip(photo),
			"an altered manifest": flip(manifest),
			"a missing photo":     func(files map[string][]byte) { delete(files, photo) },
			"a missing manifest":  func(files map[string][]byte) { delete(files, manifest) },
			"an added file":       func(files map[string][]byte) { files[photo+"-added"] = []byte("a file Sam never exported") },
			"an added photo":      func(files map[string][]byte) { files[photo+"-copy"] = files[photo] },
		} {
			files := maps.Clone(exported)
			damage(files)
			if words, whole := holder.check(ctx, t, copyUserHome6(t, files)); whole {
				t.Errorf("an export with %s checks whole: %s", what, words)
			}
		}

		// a neighbour's own export is whole for him and nothing of Sam's
		neighborSettings := DefaultUserVariantSettings(userVariantIsland)
		neighbor := &userVariantWorld{World: world.World, Space: world.Space, Settings: neighborSettings, Ingress: world.Ingress,
			Now: time.Now, binary: world.binary, mailbox: newUserStart1SignupMailbox(t)}
		neighbor.SignUp(ctx, t)
		neighbor.OpenPhone(ctx, t)
		neighborHolder, neighborDir := &userHome6Holder{world: neighbor}, t.TempDir()
		if words, done := neighborHolder.export(ctx, t, neighborDir); !done {
			t.Fatalf("the neighbour's export: %s", words)
		}
		if words, whole := neighborHolder.check(ctx, t, neighborDir); !whole {
			t.Errorf("the neighbour's export does not check whole for him: %s", words)
		}
		if words, whole := holder.check(ctx, t, neighborDir); whole || !strings.Contains(words, "another network's export") {
			t.Errorf("Sam's device says of a neighbour's export %s", words)
		}
		if words, whole := neighborHolder.check(ctx, t, disk.dir); whole || !strings.Contains(words, "another network's export") {
			t.Errorf("the neighbour's device says of Sam's export %s", words)
		}

		// no check wrote to the disk, and every photo still reads from the store
		if after := userDecFiles(t, disk.dir); !maps.EqualFunc(exported, after, bytes.Equal) {
			t.Error("checking the export changed it")
		}
		for _, name := range names {
			journey.requireLanded(ctx, t, journey.repoId, name)
		}
		closing.Screens().Showed("phone", "note", fileName+"\n"+string(userFindRead(ctx, t, phone.app.GetEvs(), journey.repoId, fileName, 0).Data))
		closing.Screens().Says("phone", "note", fileName, note)

		// sealed: nothing Sam wrote, no name of his either, can be read off the disk
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk.dir)
		requireUserHome5Local(ctx, t, world)
		privacy.Check(ctx, t)
		closing.expect(
			userHome6Network(journey, append([]string{fileName}, names...)),
			&caseNetwork{network: neighbor.Network, client: neighbor.Phone.app.Core().ConfigFollower().Client(), community: true,
				deviceNames: map[sidecar.Id]string{neighbor.Phone.app.Core().Identity().SidecarId: "the neighbour's phone"},
				unwritten:   "a neighbour's network, whose export Sam only tried"},
		)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Holds the finished export in directory of dir to its manifest: Sam's network, the repo at its newest version, and no
// file beside the ones its list names, each once and of its size.
func requireUserHome6Whole(t testing.TB, dir string, directory string, networkId sidecar.Id, repoId sidecar.Id, headVersion uint64, files map[string][]byte) {
	t.Helper()
	folder, err := sidecar.NewStorageDirFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := sidecar.OpenStorageExportReadOnly(folder, directory, nil)
	if err != nil {
		t.Fatalf("open the finished export: %v", err)
	}
	defer reader.Close()
	if reader.NetworkId() != networkId {
		t.Fatalf("the export is of network %s", reader.NetworkId())
	}
	versions := []uint64{}
	for _, repo := range reader.Manifest().GetRepos() {
		if bytes.Equal(repo.GetRepoId(), repoId.Bytes()) {
			for _, ref := range repo.GetRefs() {
				versions = append(versions, ref.GetVersion())
			}
		}
	}
	if !slices.Contains(versions, headVersion) {
		t.Errorf("the export holds the photos at the versions %v, not at %d", versions, headVersion)
	}
	listed := 0
	if err := reader.Objects(t.Context(), func(object *sidecar.StorageObject) error {
		listed += 1
		body, err := reader.Open(t.Context(), object)
		if err != nil {
			return err
		}
		defer body.Close()
		// a body is held to its hash as it ends
		if count, err := io.Copy(io.Discard, body); err != nil || count != object.ByteCount {
			return fmt.Errorf("%s has %d bytes of %d: %w", object.Key, count, object.ByteCount, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("read the finished export: %v", err)
	}
	// the list and the manifest beside the objects
	if len(files) != listed+2 {
		t.Errorf("the export's list names %d objects and the disk holds %s", listed, strings.Join(slices.Sorted(maps.Keys(files)), ", "))
	}
}

// HOME-6's third Also: Sam's phone exports the store his NAS holds, to a disk of the phone's. The disk fills up, the NAS
// goes off, and once both are back the phone goes on where it stopped. The export is whole on both devices. With chaos the
// NAS goes off once more: before the export goes on, before the phone checks it or before the NAS does.
func TestE2eUserHome6ThroughTheHolder(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantStore)
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		journey := &userHome5Journey{world: world, run: run, closing: closing, landed: map[string][][]byte{}}
		disk, app := newUserHome6Disk(t), world.Phone.app
		note, fileName, names := fillUserHome6(ctx, t, journey, privacy)

		// the phone's disk is smaller than the NAS's store
		disk.leave(t, userHome6SmallRoomByteCount)
		words, done := exportUserHome6InApp(ctx, t, app, disk.dir)
		if done || !strings.Contains(words, sidecar.StorageRefusalFolder) || !strings.Contains(words, "disk is full") {
			t.Fatalf("an export to a disk with %d bytes free says %q", userHome6SmallRoomByteCount, words)
		}
		closing.Screens().Showed("phone", "export", words)
		closing.Screens().SaysError("phone", "export", "disk is full", "make room")
		disk.clear(t)
		directory := userHome6Directory(t, disk.dir)
		if words, whole := checkUserHome6InApp(ctx, t, app, disk.dir); whole {
			t.Fatalf("an export that stopped checks whole: %s", words)
		}

		// Sam takes one more photo and the NAS goes off: the phone says so, and the folder keeps what it had
		names = append(names, "later-1.bin")
		journey.saved(ctx, t, journey.repoId, names[len(names)-1])
		before := userDecFiles(t, disk.dir)
		store := &par15Store{world: world, run: run, repoId: journey.repoId}
		store.away(ctx, t)
		away := userDecAnswer(ctx, t, "export with the NAS off", func(callback sdk.SidecarResultCallback) { app.Storage().Export(disk.dir, callback) })
		if away.Ok || !strings.Contains(away.Message, sidecar.EvsHolderOfflineCode) {
			t.Fatalf("with the NAS off an export from the phone answers %+v", away)
		}
		if after := userDecFiles(t, disk.dir); !maps.EqualFunc(before, after, bytes.Equal) {
			t.Error("an export with the NAS off changed what the disk held")
		}
		store.back(ctx, t)
		repo := app.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		var history *sidecar.EvsHistory
		reached := func() {
			t.Helper()
			journey.awaitReached(ctx, t, "the phone to reach the NAS again", func(ctx context.Context) (err error) {
				history, err = repo.History(ctx, &sidecar.EvsReadArgs{Path: names[len(names)-1], Fresh: true, NoWait: true})
				return err
			})
		}
		cut := func(at uint64) {
			t.Helper()
			if store.cut(ctx, t, at); run.Chaos {
				reached()
			}
		}
		reached()
		cut(0)

		// it goes on in the same directory, and holds the photo taken meanwhile
		words, done = exportUserHome6InApp(ctx, t, app, disk.dir)
		if !done || !strings.Contains(words, "already there") {
			t.Fatalf("the export with room says %q", words)
		}
		if after := userHome6Directory(t, disk.dir); after != directory {
			t.Fatalf("the resumed export went to %s, not on in %s", after, directory)
		}
		cut(1)
		exported := userDecFiles(t, disk.dir)
		requireUserHome6Whole(t, disk.dir, directory, world.NetworkId(), sidecar.Id(journey.repoId.Bytes()), history.HeadVersion, exported)
		if words, whole := checkUserHome6InApp(ctx, t, app, disk.dir); !whole {
			t.Fatalf("the finished export does not check whole on the phone: %s", words)
		}
		cut(2)
		holder := &userHome6Holder{world: world}
		if words, whole := holder.check(ctx, t, disk.dir); !whole {
			t.Fatalf("the phone's export does not check whole on the NAS: %s", words)
		}
		if after := userDecFiles(t, disk.dir); !maps.EqualFunc(exported, after, bytes.Equal) {
			t.Error("checking the export changed it")
		}
		for _, name := range names {
			journey.requireLanded(ctx, t, journey.repoId, name)
		}
		closing.Screens().Showed("phone", "note", fileName+"\n"+string(userFindRead(ctx, t, app.GetEvs(), journey.repoId, fileName, 0).Data))
		closing.Screens().Says("phone", "note", fileName, note)

		// sealed, as the NAS's own export is
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk.dir)
		requireUserHome5Local(ctx, t, world)
		privacy.Check(ctx, t)
		closing.expect(userHome6Network(journey, append([]string{fileName}, names...)))
		closing.finish(ctx, t)
		run.Complete()
	})
}
